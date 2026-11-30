package mcp

// Editing mcp.json from System → MCP: add, change and remove servers, keeping every field this code does not
// know (top level and per server) as it was, and writing the file atomically in the format LoadConfig (and
// dixie/mcp_client.py) reads. Secret values (header and env values that are not ${NAME} references) never
// leave this package towards a page: Entry shows them as set, with their reference when they are one.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/client"
)

// ConfigPath is the mcp.json this process reads and writes.
func ConfigPath() string { return configFile() }

// ServerName is what a server may be called: it is part of every tool name (mcp__<server>__<tool>).
var ServerName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)

// EnvName is a valid name for a key in the app's .env.
var EnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Pair is one header or environment variable. Value is the new value ("" with Keep = leave the stored one).
type Pair struct {
	Key   string
	Value string
	Keep  string // the stored entry's key whose value to keep when Value is empty (a renamed or unchanged row)
	// Secret: keep a literal value (typed now, or stored before) in the app's .env and put a ${NAME} reference
	// in mcp.json instead ("Bearer xyz" becomes "Bearer ${NAME}" with xyz in .env).
	Secret bool
}

// SecretName is the .env key a server's header or env value is stored under: MCP_<SERVER>_<KEY>.
func SecretName(server, key string) string {
	clean := func(s string) string { return strings.ToUpper(nonIdent.ReplaceAllString(s, "_")) }
	return "MCP_" + clean(server) + "_" + clean(key)
}

// Edit is the form's server, as the person entered it.
type Edit struct {
	Name      string
	Transport string // http | sse | stdio
	URL       string
	Command   string
	Args      []string
	Headers   []Pair
	Env       []Pair
	Auth      string // "" | "oauth"
	Scope     string
	Approval  string // auto | ask | never
	Enabled   bool
}

// ShownValue is a header or env value as a page may show it: a ${NAME} reference (with whether NAME is set),
// or just "set" for a literal value, which is never shown.
type ShownValue struct {
	Key    string `json:"key"`
	Ref    string `json:"ref,omitempty"` // the whole value when it is exactly ${NAME} or "Bearer ${NAME}"-like text
	RefSet bool   `json:"ref_set"`       // every ${NAME} in Ref is set in the environment
	Set    bool   `json:"set"`           // a value is stored
}

// Entry is one configured server for the edit form, without secrets.
type Entry struct {
	Name      string       `json:"name"`
	Transport string       `json:"transport"`
	URL       string       `json:"url,omitempty"`
	Command   string       `json:"command,omitempty"`
	Args      []string     `json:"args,omitempty"`
	Headers   []ShownValue `json:"headers,omitempty"`
	Env       []ShownValue `json:"env,omitempty"`
	Auth      string       `json:"auth,omitempty"`
	Scope     string       `json:"scope,omitempty"`
	Approval  string       `json:"approval"`
	Enabled   bool         `json:"enabled"`
}

// shown hides a literal value: only text made of ${NAME} references and words without digits or long
// tokens is a reference worth showing ("Bearer ${INTEL_KEY}"); anything else is a secret.
func shown(k string, v any) ShownValue {
	s := str(v)
	sv := ShownValue{Key: k, Set: s != ""}
	if !envRef.MatchString(s) {
		return sv
	}
	rest := strings.TrimSpace(envRef.ReplaceAllString(s, ""))
	if rest != "" && !plainWords.MatchString(rest) {
		return sv
	}
	sv.Ref, sv.RefSet = s, true
	for _, m := range envRef.FindAllStringSubmatch(s, -1) {
		if os.Getenv(m[1]) == "" {
			sv.RefSet = false
		}
	}
	return sv
}

var plainWords = regexp.MustCompile(`^[A-Za-z]{1,12}( [A-Za-z]{1,12})?:?$`)

func shownMap(m map[string]any) []ShownValue {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []ShownValue
	for _, k := range keys {
		out = append(out, shown(k, m[k]))
	}
	return out
}

// Entries lists the configured servers for the edit form, by name.
func Entries() ([]Entry, error) {
	cfgs, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(cfgs))
	for n := range cfgs {
		names = append(names, n)
	}
	sort.Strings(names)
	out := []Entry{}
	for _, n := range names {
		c := cfgs[n]
		e := Entry{Name: n, Transport: c.TransportName(), URL: c.URL, Command: c.Command, Auth: c.Auth, Scope: c.Scope,
			Approval: c.ApprovalMode(), Enabled: c.IsEnabled(), Headers: shownMap(c.Headers), Env: shownMap(c.Env)}
		if c.URL == "" {
			e.Transport = "stdio"
		}
		for _, a := range c.Args {
			e.Args = append(e.Args, str(a))
		}
		out = append(out, e)
	}
	return out, nil
}

// readDoc reads mcp.json as raw JSON: the top level and each server, so unknown fields survive a write.
func readDoc() (map[string]json.RawMessage, map[string]map[string]json.RawMessage, error) {
	doc := map[string]json.RawMessage{}
	servers := map[string]map[string]json.RawMessage{}
	raw, err := os.ReadFile(configFile())
	if os.IsNotExist(err) || (err == nil && strings.TrimSpace(string(raw)) == "") {
		return doc, servers, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("%s is not valid JSON: %w", configFile(), err)
	}
	if s, ok := doc["mcpServers"]; ok && string(s) != "null" {
		if err := json.Unmarshal(s, &servers); err != nil {
			return nil, nil, fmt.Errorf("%s: mcpServers: %w", configFile(), err)
		}
	}
	return doc, servers, nil
}

func writeDoc(doc map[string]json.RawMessage, servers map[string]map[string]json.RawMessage) error {
	s, err := json.Marshal(servers)
	if err != nil {
		return err
	}
	doc["mcpServers"] = s
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(ConfigDir, 0o755); err != nil {
		return err
	}
	// the file may hold literal tokens in headers: keep it private
	tmp, err := os.CreateTemp(ConfigDir, ".mcp.json.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// the result must read back as the client reads it
	var check struct {
		Servers map[string]ServerConfig `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &check); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(ConfigDir, "mcp.json"))
}

func rawString(m map[string]json.RawMessage, k string) string {
	var s string
	json.Unmarshal(m[k], &s)
	return s
}

func rawMap(m map[string]json.RawMessage, k string) map[string]any {
	out := map[string]any{}
	json.Unmarshal(m[k], &out)
	return out
}

func setRaw(m map[string]json.RawMessage, k string, v any, keep bool) {
	if !keep {
		delete(m, k)
		return
	}
	b, _ := json.Marshal(v)
	m[k] = b
}

// Validate checks an edit before it is saved or tested.
func (e Edit) Validate() error {
	if !ServerName.MatchString(e.Name) {
		return fmt.Errorf("the name %q may use letters, digits, - and _ only (at most 40)", e.Name)
	}
	switch e.Transport {
	case "http", "sse":
		u, err := url.Parse(strings.TrimSpace(e.URL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("the URL must start with https:// (or http://)")
		}
	case "stdio":
		if strings.TrimSpace(e.Command) == "" {
			return fmt.Errorf("a stdio server needs the command to run")
		}
		if e.Auth == "oauth" {
			return fmt.Errorf("OAuth is for servers reached by URL, not stdio commands")
		}
	default:
		return fmt.Errorf("unknown transport %q", e.Transport)
	}
	if e.Auth != "" && e.Auth != "oauth" {
		return fmt.Errorf("unknown auth %q", e.Auth)
	}
	if e.Approval != "auto" && e.Approval != "ask" && e.Approval != "never" {
		return fmt.Errorf("unknown approval %q", e.Approval)
	}
	seen := map[string]bool{}
	for _, p := range e.Headers {
		if p.Key == "" || strings.ContainsAny(p.Key, " :\r\n") {
			return fmt.Errorf("header name %q is not valid", p.Key)
		}
		if seen[strings.ToLower(p.Key)] {
			return fmt.Errorf("header %q is listed twice", p.Key)
		}
		seen[strings.ToLower(p.Key)] = true
		if strings.ContainsAny(p.Value, "\r\n") {
			return fmt.Errorf("header %q: the value must be one line", p.Key)
		}
	}
	seen = map[string]bool{}
	for _, p := range e.Env {
		if !EnvName.MatchString(p.Key) {
			return fmt.Errorf("environment variable name %q is not valid", p.Key)
		}
		if seen[p.Key] {
			return fmt.Errorf("environment variable %q is listed twice", p.Key)
		}
		seen[p.Key] = true
	}
	return nil
}

// pairs builds a headers or env map from the form's rows, taking kept values from the stored map. Rows marked
// Secret with a literal value go to secrets (name -> value) and are replaced by their reference.
func pairs(server string, rows []Pair, old map[string]any, secrets map[string]string) (map[string]any, error) {
	out := map[string]any{}
	for _, p := range rows {
		var v any
		switch {
		case p.Value != "":
			v = p.Value
		case p.Keep != "" && old[p.Keep] != nil:
			v = old[p.Keep]
		default:
			return nil, fmt.Errorf("%s has no value", p.Key)
		}
		if s, ok := v.(string); ok && p.Secret && !envRef.MatchString(s) {
			name := SecretName(server, p.Key)
			if tok, ok := strings.CutPrefix(s, "Bearer "); ok && strings.TrimSpace(tok) != "" {
				secrets[name] = strings.TrimSpace(tok)
				v = "Bearer ${" + name + "}"
			} else {
				secrets[name] = s
				v = "${" + name + "}"
			}
		}
		out[p.Key] = v
	}
	return out, nil
}

// apply puts the edit into one server's raw fields; fields the form does not own are left alone. It returns
// the values to keep in .env (Pair.Secret).
func (e Edit) apply(sv map[string]json.RawMessage) (map[string]string, error) {
	secrets := map[string]string{}
	oldHeaders, oldEnv := rawMap(sv, "headers"), rawMap(sv, "env")
	if e.Transport == "stdio" {
		for _, k := range []string{"url", "headers", "auth", "scope", "transport"} {
			delete(sv, k)
		}
		setRaw(sv, "command", strings.TrimSpace(e.Command), true)
		setRaw(sv, "args", e.Args, len(e.Args) > 0)
		env, err := pairs(e.Name, e.Env, oldEnv, secrets)
		if err != nil {
			return nil, err
		}
		setRaw(sv, "env", env, len(env) > 0)
	} else {
		for _, k := range []string{"command", "args", "env", "cwd"} {
			delete(sv, k)
		}
		setRaw(sv, "url", strings.TrimSpace(e.URL), true)
		// the client's default for a url is http; say sse only when it is
		setRaw(sv, "transport", e.Transport, e.Transport == "sse" || rawString(sv, "transport") != "")
		h, err := pairs(e.Name, e.Headers, oldHeaders, secrets)
		if err != nil {
			return nil, err
		}
		setRaw(sv, "headers", h, len(h) > 0)
		setRaw(sv, "auth", e.Auth, e.Auth != "")
		setRaw(sv, "scope", strings.TrimSpace(e.Scope), e.Auth == "oauth" && strings.TrimSpace(e.Scope) != "")
	}
	setRaw(sv, "approval", e.Approval, e.Approval != "auto" || rawString(sv, "approval") != "")
	_, had := sv["enabled"]
	setRaw(sv, "enabled", e.Enabled, !e.Enabled || had)
	return secrets, nil
}

// Config is the edit as a ServerConfig (for Test), with kept values filled in from the stored server named
// old ("" = a new server). Values marked Secret are used as they are: nothing is written.
func (e Edit) Config(old string) (ServerConfig, error) {
	plain := func(rows []Pair) []Pair {
		out := append([]Pair(nil), rows...)
		for i := range out {
			out[i].Secret = false
		}
		return out
	}
	e.Headers, e.Env = plain(e.Headers), plain(e.Env)
	_, servers, err := readDoc()
	if err != nil {
		return ServerConfig{}, err
	}
	sv := map[string]json.RawMessage{}
	for k, v := range servers[old] {
		sv[k] = v
	}
	if _, err := e.apply(sv); err != nil {
		return ServerConfig{}, err
	}
	b, _ := json.Marshal(sv)
	var c ServerConfig
	err = json.Unmarshal(b, &c)
	return c, err
}

// Save writes the edit to mcp.json. old is the server's current name ("" for a new one); a different Name
// renames it (its login is kept under the new name; a new URL drops it). saveSecrets stores the values marked
// Secret in the app's .env (setup.SaveKeys) before mcp.json refers to them; they are set in this process too.
func Save(e Edit, old string, saveSecrets func(map[string]string) error) error {
	if err := e.Validate(); err != nil {
		return err
	}
	doc, servers, err := readDoc()
	if err != nil {
		return err
	}
	if old == "" {
		if _, dup := servers[e.Name]; dup {
			return fmt.Errorf("a server called %q exists already", e.Name)
		}
	} else if _, ok := servers[old]; !ok {
		return fmt.Errorf("no MCP server %q in %s", old, configFile())
	} else if old != e.Name {
		if _, dup := servers[e.Name]; dup {
			return fmt.Errorf("a server called %q exists already", e.Name)
		}
	}
	sv := servers[old]
	if sv == nil {
		sv = map[string]json.RawMessage{}
	}
	oldURL := rawString(sv, "url")
	secrets, err := e.apply(sv)
	if err != nil {
		return err
	}
	if len(secrets) > 0 {
		if saveSecrets == nil {
			return fmt.Errorf("no place to keep secrets")
		}
		if err := saveSecrets(secrets); err != nil {
			return fmt.Errorf("storing the secret in .env: %w", err)
		}
		for k, v := range secrets {
			os.Setenv(k, v)
		}
	}
	delete(servers, old)
	servers[e.Name] = sv
	if err := writeDoc(doc, servers); err != nil {
		return err
	}
	switch {
	case old == "":
	case oldURL != rawString(sv, "url"):
		// a login belongs to the server it was made with: never send its token to another address
		authFor(old).clear()
	case old != e.Name:
		a, b := authFor(old), authFor(e.Name)
		a.mu.Lock()
		if _, err := os.Stat(a.path); err == nil {
			os.MkdirAll(filepath.Dir(b.path), 0o700)
			os.Rename(a.path, b.path)
		}
		a.mu.Unlock()
	}
	return nil
}

// Remove deletes a server from mcp.json and forgets its login.
func Remove(name string) error {
	doc, servers, err := readDoc()
	if err != nil {
		return err
	}
	if _, ok := servers[name]; !ok {
		return fmt.Errorf("no MCP server %q in %s", name, configFile())
	}
	delete(servers, name)
	if err := writeDoc(doc, servers); err != nil {
		return err
	}
	authFor(name).clear()
	return nil
}

// TestResult is what "Test connection" shows.
type TestResult struct {
	OK     bool     `json:"ok"`
	Server string   `json:"server,omitempty"`
	Tools  []string `json:"tools"`
	Error  string   `json:"error,omitempty"`
	Login  bool     `json:"login,omitempty"` // the server wants an OAuth login first
}

// Test connects to a server as configured (not necessarily saved), lists its tools and disconnects. It uses the
// saved login of the server called name, if any, and never starts a login itself.
func Test(ctx context.Context, name string, cfg ServerConfig, timeout time.Duration) TestResult {
	if timeout <= 0 {
		timeout = ConnectTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, info, tools, err := connect(ctx, name, cfg, "")
	if c != nil {
		defer c.Close()
	}
	res := TestResult{Server: info, Tools: []string{}}
	if err != nil {
		res.Error = errText(err)
		if h := client.GetOAuthHandler(err); cfg.Auth == "oauth" && (h != nil || client.IsAuthorizationRequiredError(err)) {
			res.Login, res.Error = true, "the server wants a login: save it, then use Log in"
		} else if ctx.Err() != nil {
			res.Error = fmt.Sprintf("no answer within %s (%s)", timeout, res.Error)
		}
		return res
	}
	res.OK = true
	for _, t := range tools {
		res.Tools = append(res.Tools, t.Name)
	}
	sort.Strings(res.Tools)
	return res
}
