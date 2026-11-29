package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"dixie/internal/agent"
)

// testServer is a small MCP server: echo (read-only), shout (writes), structured, failing.
func testServer() *mcpserver.MCPServer {
	s := mcpserver.NewMCPServer("dixie-test", "1.2.3", mcpserver.WithToolCapabilities(false))
	s.AddTool(mcp.NewTool("echo", mcp.WithDescription("Echo the text"), mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithString("text", mcp.Required())), func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("echo: " + r.GetString("text", "")), nil
	})
	s.AddTool(mcp.NewTool("shout.loud", mcp.WithDescription("Shout"), mcp.WithString("text")),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(strings.ToUpper(r.GetString("text", ""))), nil
		})
	s.AddTool(mcp.NewTool("facts", mcp.WithReadOnlyHintAnnotation(true)), func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{}, StructuredContent: map[string]any{"name": "Socorro", "year": 1964, "witnesses": []any{"Zamora"}}}, nil
	})
	s.AddTool(mcp.NewTool("fails"), func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("no such case"), nil
	})
	return s
}

// TestMain doubles as the stdio MCP server when the test binary is started with DIXIE_MCP_TEST_SERVER=1.
func TestMain(m *testing.M) {
	if os.Getenv("DIXIE_MCP_TEST_SERVER") == "1" {
		if os.Getenv("DIXIE_MCP_TEST_NEED") != "here" {
			fmt.Fprintln(os.Stderr, "env not passed")
			os.Exit(3)
		}
		mcpserver.ServeStdio(testServer())
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func writeConfig(t *testing.T, servers map[string]any) {
	t.Helper()
	ConfigDir = t.TempDir()
	raw, _ := json.Marshal(map[string]any{"mcpServers": servers})
	if err := os.WriteFile(filepath.Join(ConfigDir, "mcp.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func toolsByName(ts []agent.NativeTool) map[string]agent.NativeTool {
	out := map[string]agent.NativeTool{}
	for _, t := range ts {
		out[t.Spec.Name] = t
	}
	return out
}

func call(t *testing.T, nt agent.NativeTool, args string) agent.Output {
	t.Helper()
	out, err := nt.New(&agent.NativeEnv{}).Exec(context.Background(), agent.Call{Name: nt.Spec.Name, Args: json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStdioServerTools(t *testing.T) {
	t.Setenv("DIXIE_MCP_TEST_VALUE", "here")
	writeConfig(t, map[string]any{
		"local": map[string]any{"command": os.Args[0], "args": []any{"-test.run=^$"},
			"env": map[string]any{"DIXIE_MCP_TEST_SERVER": "1", "DIXIE_MCP_TEST_NEED": "${DIXIE_MCP_TEST_VALUE}"}},
		"quiet": map[string]any{"command": os.Args[0], "enabled": false},
		"asker": map[string]any{"command": os.Args[0], "args": []any{"-test.run=^$"}, "approval": "ask",
			"env": map[string]any{"DIXIE_MCP_TEST_SERVER": "1", "DIXIE_MCP_TEST_NEED": "here"}},
	})
	m := NewManager()
	defer m.Close()
	m.Sync(context.Background(), 20*time.Second)
	st := map[string]ServerStatus{}
	for _, s := range m.Status() {
		st[s.Name] = s
	}
	if st["local"].Status != Connected || st["local"].Server != "dixie-test 1.2.3" {
		t.Fatalf("local: %+v", st["local"])
	}
	if st["quiet"].Status != Disabled {
		t.Fatalf("quiet: %+v", st["quiet"])
	}
	tools := toolsByName(m.Tools())
	echo, ok := tools["mcp__local__echo"]
	if !ok {
		t.Fatalf("tools: %v", tools)
	}
	if echo.Spec.Source != "mcp:local" || echo.Spec.ApprovalDefault || echo.Spec.Description != "[MCP local] Echo the text" {
		t.Fatalf("echo spec: %+v", echo.Spec)
	}
	if !strings.Contains(string(echo.Spec.Parameters), `"text"`) {
		t.Fatalf("params: %s", echo.Spec.Parameters)
	}
	shout := tools["mcp__local__shout_loud"]
	if !shout.Spec.ApprovalDefault || shout.Spec.Description != "[MCP local] Shout" {
		t.Fatalf("shout spec: %+v", shout.Spec)
	}
	if !tools["mcp__asker__echo"].Spec.ApprovalDefault {
		t.Fatal("approval=ask must ask for read-only tools too")
	}
	if out := call(t, echo, `{"text":"hi"}`); !out.OK || out.Output != "echo: hi" {
		t.Fatalf("echo: %+v", out)
	}
	if out := call(t, tools["mcp__local__facts"], `{}`); out.Output != "{\n \"name\": \"Socorro\",\n \"witnesses\": [\n  \"Zamora\"\n ],\n \"year\": 1964\n}" {
		t.Fatalf("facts: %q", out.Output)
	}
	if out := call(t, tools["mcp__local__fails"], `{}`); out.Output != "Error from the MCP server: no such case" {
		t.Fatalf("fails: %q", out.Output)
	}
	// Through the registry and Execute: granted by server, approval asked for the writing tool.
	reg := agent.NewRegistry()
	for _, nt := range m.Tools() {
		reg.Register(nt.Spec, nt.New(&agent.NativeEnv{}))
	}
	asked := ""
	ex := agent.Executing{Registry: reg, Overrides: agent.Overrides{}, Approve: func(ctx context.Context, a agent.Agent, tool string, args map[string]any) bool {
		asked = tool
		return false
	}}
	ag := agent.Agent{Name: "t", Tools: []string{"mcp:local"}}
	ok2, out, _ := agent.Execute(context.Background(), ex, ag, "mcp__local__echo", `{"text":"x"}`)
	if !ok2 || out != "echo: x" || asked != "" {
		t.Fatalf("echo via Execute: %v %q asked=%q", ok2, out, asked)
	}
	ok2, out, _ = agent.Execute(context.Background(), ex, ag, "mcp__local__shout_loud", `{"text":"x"}`)
	if ok2 || out != agent.DeniedText || asked != "mcp__local__shout_loud" {
		t.Fatalf("shout via Execute: %v %q asked=%q", ok2, out, asked)
	}
	web, dropped := reg.WebAgent(ag)
	if len(dropped) != 0 || len(web.Tools) != 4 {
		t.Fatalf("web agent: %v dropped %v", web.Tools, dropped)
	}
	// Disconnected: the tool says so.
	m.Close()
	if out := call(t, echo, `{"text":"hi"}`); out.OK || out.Output != "Error: MCP server 'local' is not connected" {
		t.Fatalf("after close: %+v", out)
	}
}

func TestToolNameAndServers(t *testing.T) {
	if n := ToolName("srv", "a.b-c d"); n != "mcp__srv__a_b_c_d" {
		t.Fatal(n)
	}
	if n := ToolName("s", strings.Repeat("x", 80)); len(n) != 64 {
		t.Fatal(len(n))
	}
	writeConfig(t, map[string]any{"b": map[string]any{"url": "https://x/mcp", "headers": map[string]any{"Authorization": "Bearer ${K}"}},
		"a": map[string]any{"command": "x", "approval": "never", "transport": "weird"}, "c": map[string]any{"url": "https://y", "transport": "sse", "approval": "bogus"}})
	got, _ := json.Marshal(Servers())
	want := `[{"name":"a","transport":"http","approval":"never","enabled":true},{"name":"b","transport":"http","approval":"auto","enabled":true},` +
		`{"name":"c","transport":"sse","approval":"auto","enabled":true}]`
	if string(got) != want {
		t.Fatalf("%s", got)
	}
	if strings.Contains(string(got), "Bearer") {
		t.Fatal("secrets in the server list")
	}
}

// fakeAuth is an OAuth 2.1 authorization server and an MCP server behind it (streamable HTTP).
type fakeAuth struct {
	*httptest.Server
	mu         sync.Mutex
	registered int
	codes      map[string]string // code -> PKCE challenge
	redirect   string
}

func newFakeAuth(t *testing.T) *fakeAuth {
	f := &fakeAuth{codes: map[string]string{}}
	mcpHTTP := mcpserver.NewStreamableHTTPServer(testServer())
	mux := http.NewServeMux()
	f.Server = httptest.NewServer(mux)
	base := f.Server.URL
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good-token" {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/.well-known/oauth-protected-resource"`)
			w.WriteHeader(401)
			return
		}
		mcpHTTP.ServeHTTP(w, r)
	})
	js := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		js(w, map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}})
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		js(w, map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		js(w, map[string]any{"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token",
			"registration_endpoint": base + "/register", "response_types_supported": []string{"code"},
			"grant_types_supported": []string{"authorization_code", "refresh_token"}, "code_challenge_methods_supported": []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"}, "authorization_response_iss_parameter_supported": true})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.registered++
		if uris, _ := body["redirect_uris"].([]any); len(uris) > 0 {
			f.redirect, _ = uris[0].(string)
		}
		f.mu.Unlock()
		w.WriteHeader(201)
		js(w, map[string]any{"client_id": "dixie-client", "redirect_uris": body["redirect_uris"], "token_endpoint_auth_method": "none"})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		f.codes["the-code"] = q.Get("code_challenge")
		f.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {"the-code"}, "state": {q.Get("state")}, "iss": {base}}.Encode(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.PostForm.Get("code") != "the-code" || r.PostForm.Get("code_verifier") == "" {
			w.WriteHeader(400)
			js(w, map[string]any{"error": "invalid_grant"})
			return
		}
		js(w, map[string]any{"access_token": "good-token", "token_type": "Bearer", "expires_in": 3600, "refresh_token": "refresh-me"})
	})
	t.Cleanup(f.Close)
	return f
}

func TestOAuthLoginThroughCallback(t *testing.T) {
	f := newFakeAuth(t)
	writeConfig(t, map[string]any{"remote": map[string]any{"url": f.URL + "/mcp", "auth": "oauth"}})
	m := NewManager()
	defer m.Close()
	old := Default
	Default = m
	defer func() { Default = old }()
	m.Sync(context.Background(), 20*time.Second)
	if st := m.Status()[0]; st.Status != Login || st.LoggedIn {
		t.Fatalf("before login: %+v", st)
	}
	redirect := "http://localhost:8766" + CallbackPath
	authURL, err := m.StartLogin(context.Background(), "remote", redirect)
	if err != nil || !strings.HasPrefix(authURL, f.URL+"/authorize?") {
		t.Fatalf("start: %q %v", authURL, err)
	}
	if f.redirect != redirect {
		t.Fatalf("registered redirect %q", f.redirect)
	}
	// The browser: the authorization server redirects to Dixie's callback.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	resp.Body.Close()
	if loc.Path != CallbackPath {
		t.Fatalf("redirected to %s", loc)
	}
	rec := httptest.NewRecorder()
	callback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv, err := m.FinishLogin(r.Context(), r.URL.Query())
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.Write([]byte("ok " + srv))
	})
	callback.ServeHTTP(rec, httptest.NewRequest("GET", loc.String(), nil))
	if rec.Code != 200 || rec.Body.String() != "ok remote" {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body.String())
	}
	// The state is single-use.
	rec = httptest.NewRecorder()
	callback.ServeHTTP(rec, httptest.NewRequest("GET", loc.String(), nil))
	if rec.Code != 400 {
		t.Fatalf("replayed callback accepted: %d", rec.Code)
	}
	// Tokens saved 0600 in the shared auth file; the server reconnects with them.
	fi, err := os.Stat(filepath.Join(ConfigDir, "mcp_auth", "remote.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("auth file: %v %v", fi, err)
	}
	var saved map[string]map[string]any
	raw, _ := os.ReadFile(filepath.Join(ConfigDir, "mcp_auth", "remote.json"))
	json.Unmarshal(raw, &saved)
	if saved["tokens"]["access_token"] != "good-token" || saved["client_info"]["client_id"] != "dixie-client" {
		t.Fatalf("saved: %v", saved)
	}
	var echo agent.NativeTool
	for i := 0; i < 100; i++ {
		if ts := toolsByName(m.Tools()); ts["mcp__remote__echo"].New != nil {
			echo = ts["mcp__remote__echo"]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if echo.New == nil {
		t.Fatalf("not reconnected: %+v", m.Status())
	}
	if out := call(t, echo, `{"text":"after login"}`); out.Output != "echo: after login" {
		t.Fatalf("%+v", out)
	}
	if st := m.Status()[0]; !st.LoggedIn || strings.Contains(fmt.Sprint(st), "good-token") {
		t.Fatalf("status: %+v", st)
	}
	// A fresh manager (a restart) connects with the saved tokens, without logging in again.
	m2 := NewManager()
	defer m2.Close()
	m2.Sync(context.Background(), 20*time.Second)
	if st := m2.Status()[0]; st.Status != Connected {
		t.Fatalf("after restart: %+v", st)
	}
	if f.registered != 1 {
		t.Fatalf("registered %d times", f.registered)
	}
	m.Logout("remote")
	if _, err := os.Stat(filepath.Join(ConfigDir, "mcp_auth", "remote.json")); !os.IsNotExist(err) {
		t.Fatal("logout kept the tokens")
	}
}

func TestStartLoginRefusesPlainHTTPHost(t *testing.T) {
	f := newFakeAuth(t)
	writeConfig(t, map[string]any{"remote": map[string]any{"url": f.URL + "/mcp", "auth": "oauth"}, "plain": map[string]any{"url": f.URL + "/mcp"}})
	m := NewManager()
	defer m.Close()
	if _, err := m.StartLogin(context.Background(), "remote", "http://192.168.1.5:8766"+CallbackPath); err == nil ||
		!strings.Contains(err.Error(), "DIXIE_PUBLIC_URL") {
		t.Fatalf("%v", err)
	}
	if _, err := m.StartLogin(context.Background(), "plain", "http://localhost:1"+CallbackPath); err != ErrNotOAuth {
		t.Fatalf("%v", err)
	}
}

func TestFormatResultLikePython(t *testing.T) {
	r := &mcp.CallToolResult{Content: []mcp.Content{
		mcp.TextContent{Type: "text", Text: "one"},
		mcp.EmbeddedResource{Type: "resource", Resource: mcp.TextResourceContents{URI: "file:///a", Text: "body"}},
		mcp.EmbeddedResource{Type: "resource", Resource: mcp.BlobResourceContents{URI: "file:///b", Blob: "AAAA"}},
		mcp.ResourceLink{Type: "resource_link", Name: "doc", URI: "https://x/doc"},
		mcp.ImageContent{Type: "image", Data: "AAAA", MIMEType: "image/png"},
	}}
	want := "one\nbody\n[resource file:///b]\n[link doc: https://x/doc]\n[image content omitted]"
	if got := FormatResult(r); got != want {
		t.Fatalf("%q", got)
	}
	if got := FormatResult(&mcp.CallToolResult{IsError: true}); got != "Error from the MCP server: (empty result)" {
		t.Fatalf("%q", got)
	}
}
