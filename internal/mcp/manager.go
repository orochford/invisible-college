package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"dixie/internal/agent"
	sc "dixie/internal/sourcecheck"
)

// Status values, as ServerState.status.
const (
	Disconnected = "disconnected"
	Connecting   = "connecting"
	Connected    = "connected"
	Login        = "login"
	Failed       = "error"
	Disabled     = "disabled"
)

// RetryAfter is how long a failed server waits before the next connection attempt.
var RetryAfter = 30 * time.Second

// ConnectTimeout bounds one connection attempt (start, initialize, list tools).
var ConnectTimeout = 30 * time.Second

// Version is what Dixie says it is in initialize.
var Version = "0.1"

type server struct {
	name   string
	cfg    ServerConfig
	status string
	err    string
	info   string
	c      *client.Client
	tools  []mcp.Tool
	tried  time.Time
	oauth  *transport.OAuthHandler // the handler of the last "authorization required" answer
	done   chan struct{}           // closed when the current attempt ends
}

// Manager runs the configured servers; Default is the process's.
type Manager struct {
	mu      sync.Mutex
	servers map[string]*server
	logins  map[string]*pendingLogin // by OAuth state
	// RedirectBase overrides where the OAuth redirect lands (DIXIE_PUBLIC_URL), e.g. https://dixie.example.
	RedirectBase string
}

var Default = NewManager()

func NewManager() *Manager {
	return &Manager{servers: map[string]*server{}, logins: map[string]*pendingLogin{}, RedirectBase: os.Getenv("DIXIE_PUBLIC_URL")}
}

func init() {
	agent.AddDynamic(func(ctx context.Context, env *agent.NativeEnv) []agent.NativeTool {
		Default.Sync(ctx, 10*time.Second)
		return Default.Tools()
	})
}

// Sync reads mcp.json, drops servers no longer configured, and starts a connection to every enabled server that
// is not connected (and has not failed in the last RetryAfter). It waits up to wait for the attempts it started.
func (m *Manager) Sync(ctx context.Context, wait time.Duration) {
	cfgs, err := LoadConfig()
	if err != nil {
		return
	}
	var started []chan struct{}
	m.mu.Lock()
	for name, s := range m.servers {
		if c, ok := cfgs[name]; !ok || !reflect.DeepEqual(c, s.cfg) {
			m.stopLocked(s)
			delete(m.servers, name)
		}
	}
	for name, c := range cfgs {
		s := m.servers[name]
		if s == nil {
			s = &server{name: name, cfg: c, status: Disconnected}
			m.servers[name] = s
		}
		if !c.IsEnabled() {
			s.status = Disabled
			continue
		}
		if s.status == Connected || s.status == Connecting || s.status == Login {
			continue
		}
		if !s.tried.IsZero() && time.Since(s.tried) < RetryAfter {
			continue
		}
		started = append(started, m.startLocked(s))
	}
	m.mu.Unlock()
	deadline := time.After(wait)
	for _, ch := range started {
		select {
		case <-ch:
		case <-deadline:
			return
		case <-ctx.Done():
			return
		}
	}
}

// startLocked begins one connection attempt in the background (m.mu held).
func (m *Manager) startLocked(s *server) chan struct{} {
	s.status, s.err, s.tried = Connecting, "", time.Now()
	done := make(chan struct{})
	s.done = done
	cfg, name := s.cfg, s.name
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer cancel()
		c, info, tools, err := connect(ctx, name, cfg, "")
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.servers[name] != s { // removed or replaced meanwhile
			if c != nil {
				c.Close()
			}
			return
		}
		if err != nil {
			if c != nil {
				c.Close()
			}
			s.c, s.tools = nil, nil
			if h := client.GetOAuthHandler(err); h != nil || client.IsAuthorizationRequiredError(err) {
				s.status, s.oauth = Login, h
				s.err = "login needed: open System → MCP and log in to " + name
				return
			}
			s.status, s.err = Failed, errText(err)
			return
		}
		s.c, s.info, s.tools, s.status, s.oauth = c, info, tools, Connected, nil
		c.OnConnectionLost(func(e error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if s.c == c {
				s.c, s.tools, s.status, s.err = nil, nil, Failed, "connection lost: "+errText(e)
				c.Close()
			}
		})
	}()
	return done
}

func errText(err error) string {
	t := reflect.TypeOf(err)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	name := "Error"
	if t != nil && t.Name() != "" && t.Name() != "errorString" && t.Name() != "wrapError" {
		name = t.Name()
	}
	s := name + ": " + err.Error()
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300])
	}
	return s
}

func (m *Manager) stopLocked(s *server) {
	if s.c != nil {
		s.c.Close()
	}
	s.c, s.tools, s.status = nil, nil, Disconnected
}

// Close disconnects every server (stops stdio processes).
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.servers {
		m.stopLocked(s)
	}
}

// Reconnect drops a server's connection and starts a new attempt now.
func (m *Manager) Reconnect(ctx context.Context, name string) error {
	m.mu.Lock()
	s := m.servers[name]
	if s == nil {
		m.mu.Unlock()
		m.Sync(ctx, 0)
		m.mu.Lock()
		s = m.servers[name]
		if s == nil {
			m.mu.Unlock()
			return fmt.Errorf("no MCP server '%s' in %s", name, configFile())
		}
	}
	m.stopLocked(s)
	ch := m.startLocked(s)
	m.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(ConnectTimeout):
	case <-ctx.Done():
	}
	return nil
}

// Logout forgets a server's tokens and client registration and disconnects it.
func (m *Manager) Logout(name string) {
	authFor(name).clear()
	m.mu.Lock()
	if s := m.servers[name]; s != nil {
		m.stopLocked(s)
		s.tried = time.Time{}
	}
	m.mu.Unlock()
}

// connect opens one server and lists its tools. redirect is the OAuth redirect URI to use ("" = the one saved
// with the client registration, else the default).
func connect(ctx context.Context, name string, cfg ServerConfig, redirect string) (*client.Client, string, []mcp.Tool, error) {
	c, err := newClient(name, cfg, redirect)
	if err != nil {
		return nil, "", nil, err
	}
	if cfg.URL != "" { // stdio clients start on creation
		if err := c.Start(ctx); err != nil {
			return c, "", nil, err
		}
	}
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: "Dixie", Version: Version}
	res, err := c.Initialize(ctx, init)
	if err != nil {
		return c, "", nil, err
	}
	info := strings.TrimSpace(res.ServerInfo.Name + " " + res.ServerInfo.Version)
	lt, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		return c, info, nil, err
	}
	return c, info, lt.Tools, nil
}

// oauthConfig is the server's OAuth client: the saved registration (or dynamic registration on login), PKCE,
// the file token store.
func oauthConfig(name string, cfg ServerConfig, redirect string) transport.OAuthConfig {
	ci, g := authFor(name).client()
	if redirect == "" {
		redirect = g.RedirectURI
	}
	if redirect == "" {
		redirect = DefaultRedirect()
	}
	oc := transport.OAuthConfig{RedirectURI: redirect, TokenStore: authFor(name), PKCEEnabled: true,
		CredentialsIssuer: g.CredentialsIssuer, TokenEndpointAuthMethod: g.AuthMethod}
	if g.RedirectURI == "" || g.RedirectURI == redirect { // a registration is bound to its redirect
		oc.ClientID, oc.ClientSecret = ci.ClientID, ci.ClientSecret
	}
	if cfg.Scope != "" {
		oc.Scopes = strings.Fields(cfg.Scope)
	}
	return oc
}

// DefaultRedirect is where the login lands without a request to take the address from: DIXIE_PUBLIC_URL, or the
// default local server.
func DefaultRedirect() string {
	base := os.Getenv("DIXIE_PUBLIC_URL")
	if base == "" {
		port := os.Getenv("DIXIE_WEB_PORT")
		if port == "" {
			port = "8766"
		}
		base = "http://localhost:" + port
	}
	return strings.TrimRight(base, "/") + CallbackPath
}

func newClient(name string, cfg ServerConfig, redirect string) (*client.Client, error) {
	if cfg.URL != "" {
		headers := map[string]string{}
		for k, v := range cfg.Headers {
			headers[k] = expand(str(v))
		}
		oauth := cfg.Auth == "oauth"
		if cfg.Transport == "sse" {
			opts := []transport.ClientOption{transport.WithHeaders(headers)}
			if oauth {
				return client.NewOAuthSSEClient(cfg.URL, oauthConfig(name, cfg, redirect), opts...)
			}
			return client.NewSSEMCPClient(cfg.URL, opts...)
		}
		opts := []transport.StreamableHTTPCOption{transport.WithHTTPHeaders(headers)}
		if oauth {
			return client.NewOAuthStreamableHttpClient(cfg.URL, oauthConfig(name, cfg, redirect), opts...)
		}
		return client.NewStreamableHttpClient(cfg.URL, opts...)
	}
	if cfg.Command == "" {
		return nil, errors.New("neither a url nor a command is configured")
	}
	var env []string
	for k, v := range cfg.Env {
		env = append(env, k+"="+expand(str(v)))
	}
	sort.Strings(env)
	args := make([]string, len(cfg.Args))
	for i, a := range cfg.Args {
		args[i] = str(a)
	}
	os.MkdirAll(ConfigDir, 0o755)
	logf, _ := os.OpenFile(filepath.Join(ConfigDir, "mcp-"+name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	opts := []transport.StdioOption{transport.WithCommandFunc(func(ctx context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
		cmd := exec.CommandContext(ctx, command, args...)
		cmd.Env = append(os.Environ(), env...)
		cmd.Dir = cfg.Cwd
		return cmd, nil
	})}
	if logf != nil {
		opts = append(opts, transport.WithCommandStderrWriter(logf))
	}
	return client.NewStdioMCPClientWithOptions(cfg.Command, env, args, opts...)
}

// ServerStatus is one server for the System page (nothing secret).
type ServerStatus struct {
	ServerInfo
	Status   string   `json:"status"`
	Error    string   `json:"error,omitempty"`
	Server   string   `json:"server,omitempty"` // serverInfo name and version
	Tools    []string `json:"tools"`
	OAuth    bool     `json:"oauth"`
	LoggedIn bool     `json:"logged_in"`
}

// Status lists the servers in mcp.json with their connection state.
func (m *Manager) Status() []ServerStatus {
	cfgs, _ := LoadConfig()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []ServerStatus{}
	for _, info := range Servers() {
		st := ServerStatus{ServerInfo: info, Status: Disconnected, Tools: []string{}}
		c := cfgs[info.Name]
		st.OAuth = c.Auth == "oauth"
		if st.OAuth {
			st.LoggedIn = authFor(info.Name).hasTokens()
		}
		if !info.Enabled {
			st.Status = Disabled
		}
		if s := m.servers[info.Name]; s != nil {
			st.Status, st.Error, st.Server = s.status, s.err, s.info
			for _, t := range s.tools {
				st.Tools = append(st.Tools, ToolName(info.Name, t.Name))
			}
		}
		out = append(out, st)
	}
	return out
}

// Tools are the connected servers' tools as agent tools.
func (m *Manager) Tools() []agent.NativeTool {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []agent.NativeTool
	names := make([]string, 0, len(m.servers))
	for n := range m.servers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		s := m.servers[n]
		if s.status != Connected {
			continue
		}
		mode := s.cfg.ApprovalMode()
		for _, t := range s.tools {
			out = append(out, m.toolFor(n, mode, t))
		}
	}
	return out
}

func (m *Manager) toolFor(server, mode string, t mcp.Tool) agent.NativeTool {
	desc := t.Description
	if desc == "" {
		desc = t.Title
	}
	if desc == "" {
		desc = t.Name
	}
	desc = "[MCP " + server + "] " + desc
	if r := []rune(desc); len(r) > 1000 {
		desc = string(r[:1000])
	}
	params := json.RawMessage(t.RawInputSchema)
	if len(params) == 0 {
		if raw, err := json.Marshal(t.InputSchema); err == nil {
			params = raw
		}
	}
	if len(params) == 0 || string(params) == "null" || string(params) == "{}" {
		params = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	readOnly := t.Annotations.ReadOnlyHint != nil && *t.Annotations.ReadOnlyHint
	needs := !readOnly
	switch mode {
	case "ask":
		needs = true
	case "never":
		needs = false
	}
	spec := agent.Spec{Name: ToolName(server, t.Name), Group: "other", Description: desc, ApprovalDefault: needs,
		Source: "mcp:" + server, Parameters: params, SummaryKeys: []string{}, Enabled: true}
	tool := t.Name
	return agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
		return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
			return m.Call(ctx, server, tool, call.Args)
		})
	}}
}

// Call runs one tool on a connected server and formats the result (mcp_client.format_result, truncated).
func (m *Manager) Call(ctx context.Context, server, tool string, args json.RawMessage) (string, error) {
	m.mu.Lock()
	s := m.servers[server]
	var c *client.Client
	if s != nil && s.status == Connected {
		c = s.c
	}
	m.mu.Unlock()
	if c == nil {
		return "", agent.Errorf("MCP server '%s' is not connected", server)
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	res, err := c.CallTool(ctx, req)
	if err != nil {
		return "", err
	}
	return agent.Truncate(FormatResult(res), agent.MaxOutput), nil
}

// FormatResult is mcp_client.format_result.
func FormatResult(r *mcp.CallToolResult) string {
	var parts []string
	for _, c := range r.Content {
		switch x := c.(type) {
		case mcp.TextContent:
			parts = append(parts, x.Text)
		case *mcp.TextContent:
			parts = append(parts, x.Text)
		case mcp.EmbeddedResource:
			parts = append(parts, resourceText(x.Resource))
		case *mcp.EmbeddedResource:
			parts = append(parts, resourceText(x.Resource))
		case mcp.ResourceLink:
			parts = append(parts, "[link "+x.Name+": "+x.URI+"]")
		case *mcp.ResourceLink:
			parts = append(parts, "[link "+x.Name+": "+x.URI+"]")
		default:
			parts = append(parts, "["+contentType(c)+" content omitted]")
		}
	}
	if r.StructuredContent != nil && len(parts) == 0 {
		raw := r.RawStructuredContent
		if len(raw) == 0 {
			raw, _ = json.Marshal(r.StructuredContent)
		}
		parts = append(parts, indent1(raw))
	}
	text := strings.Join(parts, "\n")
	if text == "" {
		text = "(empty result)"
	}
	if r.IsError {
		text = "Error from the MCP server: " + text
	}
	return text
}

func resourceText(rc mcp.ResourceContents) string {
	switch x := rc.(type) {
	case mcp.TextResourceContents:
		if x.Text != "" {
			return x.Text
		}
		return "[resource " + x.URI + "]"
	case *mcp.TextResourceContents:
		if x.Text != "" {
			return x.Text
		}
		return "[resource " + x.URI + "]"
	case mcp.BlobResourceContents:
		return "[resource " + x.URI + "]"
	case *mcp.BlobResourceContents:
		return "[resource " + x.URI + "]"
	}
	return "[resource ]"
}

func contentType(c mcp.Content) string {
	raw, _ := json.Marshal(c)
	var t struct {
		Type string `json:"type"`
	}
	json.Unmarshal(raw, &t)
	return t.Type
}

// indent1 is json.dumps(v, ensure_ascii=False, indent=1).
func indent1(raw []byte) string {
	v, err := sc.DecodeOrdered(raw)
	if err != nil {
		return string(raw)
	}
	var b strings.Builder
	writeIndent(&b, v, 0)
	return b.String()
}

func writeIndent(b *strings.Builder, v any, depth int) {
	pad := func(d int) { b.WriteString("\n" + strings.Repeat(" ", d)) }
	switch x := v.(type) {
	case *sc.Obj:
		if len(x.Keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{")
		for i, k := range x.Keys {
			if i > 0 {
				b.WriteString(",")
			}
			pad(depth + 1)
			b.WriteString(sc.PyJSONUnicode(k) + ": ")
			writeIndent(b, x.Vals[i], depth+1)
		}
		pad(depth)
		b.WriteString("}")
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteString("[")
		for i, e := range x {
			if i > 0 {
				b.WriteString(",")
			}
			pad(depth + 1)
			writeIndent(b, e, depth+1)
		}
		pad(depth)
		b.WriteString("]")
	default:
		b.WriteString(sc.PyJSONUnicode(x))
	}
}

var _ = url.Values{}
