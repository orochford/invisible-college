package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcpproto "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"dixie/internal/mcp"
	"dixie/internal/paths"
	"dixie/internal/profile"
)

// settingsHome points the config folder (mcp.json, .env, areas.json) at a temporary app folder.
func settingsHome(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	paths.SetRoot(root)
	old := mcp.ConfigDir
	mcp.ConfigDir = paths.Config()
	t.Cleanup(func() { paths.SetRoot(""); mcp.ConfigDir = old })
	return root
}

// a server with a fixed token and no database (the MCP and areas pages need none)
func tokenServer(name string, f profile.Features) *Server {
	s := New(nil, strings.ToUpper(name), "test", "")
	s.Profile = ProfileInfo{Name: name, Features: f}
	s.TokenSource = func(context.Context) string { return "tok" }
	return s
}

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code, rec.Body.String()
}

func post(t *testing.T, h http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	form.Set("t", "tok")
	req := httptest.NewRequest("POST", path+"?t=tok", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func flashOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != http.StatusSeeOther {
		t.Fatalf("%d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	return u.Query().Get("flash")
}

func fakeMCP() *mcpserver.MCPServer {
	s := mcpserver.NewMCPServer("fake-intel", "0.9", mcpserver.WithToolCapabilities(false))
	for _, n := range []string{"lookup", "search_cases"} {
		s.AddTool(mcpproto.NewTool(n), func(ctx context.Context, r mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
			return mcpproto.NewToolResultText("ok"), nil
		})
	}
	return s
}

// System → MCP: add with a secret kept in .env, test the connection, edit, remove; no secret value ever comes
// back in a page; stdio needs the confirmation.
func TestMCPForm(t *testing.T) {
	settingsHome(t)
	os.MkdirAll(mcp.ConfigDir, 0o700)
	os.WriteFile(filepath.Join(mcp.ConfigDir, "mcp.json"), []byte(`{"mcpServers": {"legacy": {"url": "https://legacy.example/mcp", "headers": {"X-Api-Key": "literal-legacy-key"}, "future_field": [1, 2]}}, "other": true}`), 0o600)
	hs := httptest.NewServer(mcpserver.NewStreamableHTTPServer(fakeMCP()))
	defer hs.Close()
	s := tokenServer("uap", nil)
	t.Cleanup(func() { os.Unsetenv("MCP_INTEL_AUTHORIZATION"); os.Unsetenv("MCP_LEGACY_X_API_KEY") })

	code, body := get(t, s, "/system/mcp/edit?t=tok")
	if code != 200 || !strings.Contains(body, "Add an MCP server") || !strings.Contains(body, "runs on this computer") {
		t.Fatalf("%d", code)
	}
	// test connection on the unsaved form
	form := url.Values{"name": {"intel"}, "transport": {"http"}, "url": {hs.URL + "/mcp"}, "approval": {"ask"}, "enabled": {"1"},
		"auth": {"none"}, "h0k": {"Authorization"}, "h0v": {"Bearer very-secret-token"}, "h0s": {"1"}}
	rec := post(t, s, "/system/mcp/test", form)
	var res mcp.TestResult
	json.Unmarshal(rec.Body.Bytes(), &res)
	if !res.OK || strings.Join(res.Tools, ",") != "lookup,search_cases" || res.Server != "fake-intel 0.9" {
		t.Fatalf("test: %s", rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(mcp.ConfigDir, ".env")); err == nil {
		t.Fatal("testing wrote .env")
	}
	// save
	if f := flashOf(t, post(t, s, "/system/mcp/save", form)); f != "added intel" {
		t.Fatal(f)
	}
	raw, _ := os.ReadFile(filepath.Join(mcp.ConfigDir, "mcp.json"))
	env, _ := os.ReadFile(paths.EnvFile())
	if strings.Contains(string(raw), "very-secret-token") || !strings.Contains(string(raw), "Bearer ${MCP_INTEL_AUTHORIZATION}") ||
		!strings.Contains(string(env), "MCP_INTEL_AUTHORIZATION=very-secret-token") || !strings.Contains(string(raw), "future_field") ||
		!strings.Contains(string(raw), `"other": true`) {
		t.Fatalf("mcp.json %s\n.env %s", raw, env)
	}
	if st, _ := os.Stat(paths.EnvFile()); st.Mode().Perm() != 0o600 {
		t.Fatalf(".env mode %v", st.Mode())
	}
	// the pages: list, both edit forms, the JSON status: no secret values
	for _, p := range []string{"/system/mcp?t=tok", "/system/mcp?t=tok&format=json", "/system/mcp/edit?t=tok&server=intel", "/system/mcp/edit?t=tok&server=legacy"} {
		code, body := get(t, s, p)
		if code != 200 {
			t.Fatalf("%s: %d", p, code)
		}
		for _, secret := range []string{"very-secret-token", "literal-legacy-key"} {
			if strings.Contains(body, secret) {
				t.Fatalf("%s shows %s", p, secret)
			}
		}
		if strings.Contains(p, "server=legacy") && !strings.Contains(body, "set (in mcp.json)") {
			t.Fatalf("legacy header not shown as set: %s", p)
		}
		if strings.Contains(p, "server=intel") && !strings.Contains(body, "Bearer ${MCP_INTEL_AUTHORIZATION}") {
			t.Fatal("reference not shown")
		}
	}
	if _, body := get(t, s, "/system/mcp?t=tok"); !strings.Contains(body, "lookup") || !strings.Contains(body, "connected") {
		t.Fatal("the saved server did not connect")
	}
	// edit legacy: move its stored key to .env, keep the unknown field
	if f := flashOf(t, post(t, s, "/system/mcp/save", url.Values{"old": {"legacy"}, "name": {"legacy"}, "transport": {"http"},
		"url": {"https://legacy.example/mcp"}, "approval": {"auto"}, "auth": {"none"}, "h0k": {"X-Api-Key"}, "h0o": {"X-Api-Key"}, "h0s": {"1"}})); f != "saved legacy" {
		t.Fatal(f)
	}
	raw, _ = os.ReadFile(filepath.Join(mcp.ConfigDir, "mcp.json"))
	if strings.Contains(string(raw), "literal-legacy-key") || !strings.Contains(string(raw), "future_field") || !strings.Contains(string(raw), `"enabled": false`) {
		t.Fatalf("legacy: %s", raw)
	}
	// stdio: refused without the confirmation, and from another computer in the app
	stdio := url.Values{"name": {"local"}, "transport": {"stdio"}, "command": {"/bin/echo"}, "approval": {"auto"}}
	if f := flashOf(t, post(t, s, "/system/mcp/save", stdio)); !strings.Contains(f, "tick the box") {
		t.Fatal(f)
	}
	stdio.Set("confirm_stdio", "1")
	req := httptest.NewRequest("POST", "/system/mcp/save?t=tok", strings.NewReader(stdio.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.RemoteAddr = "192.168.1.20:4000"
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if f := flashOf(t, rec); !strings.Contains(f, "only be added from this computer") {
		t.Fatal(f)
	}
	if f := flashOf(t, post(t, s, "/system/mcp/save", stdio)); f != "added local" {
		t.Fatal(f)
	}
	// a cross-site post is refused
	req = httptest.NewRequest("POST", "/system/mcp/remove?t=tok", strings.NewReader("server=intel&t=tok"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site remove: %d", rec.Code)
	}
	for _, n := range []string{"intel", "local"} {
		if f := flashOf(t, post(t, s, "/system/mcp/remove", url.Values{"server": {n}})); f != "removed "+n {
			t.Fatal(f)
		}
	}
	cfgs, _ := mcp.LoadConfig()
	if len(cfgs) != 1 || cfgs["legacy"].URL == "" {
		t.Fatalf("%+v", cfgs)
	}
	mcp.Default.Sync(context.Background(), 0)
}

type fakeAreas struct {
	profiles []AreaProfile
	reloads  int
	created  []string
}

func (f *fakeAreas) Profiles() []AreaProfile { return f.profiles }
func (f *fakeAreas) Reload(context.Context) error {
	f.reloads++
	return nil
}
func (f *fakeAreas) Create(_ context.Context, name string) error {
	f.created = append(f.created, name)
	return nil
}

// System → Research areas: switches write the override file for that area only, dependencies hold, a reload
// applies them, "Create" goes to the server; the page says nothing is deleted.
func TestResearchAreasPage(t *testing.T) {
	settingsHome(t)
	uapF, _ := profile.ParseFeatures([]string{"sightings", "uap-stats", "sky"})
	esoF, _ := profile.ParseFeatures([]string{"texts"})
	fake := &fakeAreas{profiles: []AreaProfile{
		{Name: "uap", Title: "Invisible College", Database: "dixie", Features: uapF, ProfileFeatures: uapF, Served: true},
		{Name: "eso", Title: "Scriptorium", Database: "dixie_esoteric", Features: esoF, ProfileFeatures: esoF, Served: true},
		{Name: "crypto", Title: "Bestiary", Database: "dixie_crypto", Features: esoF, ProfileFeatures: esoF, Experimental: true},
	}}
	AreaCtl = fake
	defer func() { AreaCtl = nil }()
	s := tokenServer("uap", uapF)
	code, body := get(t, s, "/system/areas?t=tok")
	if code != 200 {
		t.Fatal(code)
	}
	for _, want := range []string{"nothing is deleted", "dixie_esoteric", "experimental", "Create Bestiary", `name="m_uap-stats"`, "Needs Sightings"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// the menu has the entry; it is an install page, so it answers in an area without any optional module
	if !strings.Contains(s.Nav("tok", "", "", ""), `data-slug="areas"`) {
		t.Error("nav entry")
	}
	if code, _ := get(t, tokenServer("eso", profile.Features{profile.Core: true}), "/system/areas?t=tok"); code != 200 {
		t.Errorf("core-only area: %d", code)
	}

	// uap-stats without sightings is refused, and nothing is written
	if f := flashOf(t, post(t, s, "/system/areas", url.Values{"do": {"modules"}, "area": {"uap"}, "m_uap-stats": {"1"}})); !strings.HasPrefix(f, "!UAP statistics needs Sightings") {
		t.Fatal(f)
	}
	if _, err := os.Stat(profile.AreasFile()); err == nil {
		t.Fatal("written anyway")
	}
	// sky off for uap
	if f := flashOf(t, post(t, s, "/system/areas", url.Values{"do": {"modules"}, "area": {"uap"}, "m_sightings": {"1"}, "m_uap-stats": {"1"}})); !strings.HasSuffix(f, "applied") {
		t.Fatal(f)
	}
	if fake.reloads != 1 {
		t.Fatal("not reloaded")
	}
	if f, ok, _ := profile.OverrideFeatures("uap"); !ok || strings.Join(f.List(), ",") != "core,sightings,uap-stats" {
		t.Fatal(f)
	}
	if _, ok, _ := profile.OverrideFeatures("eso"); ok {
		t.Fatal("another area got an override")
	}
	// choosing exactly the profile's modules removes the override
	fake.profiles[0].Features, fake.profiles[0].Overridden = profile.Features{profile.Core: true, profile.Sightings: true, profile.UAPStats: true}, true
	if _, body := get(t, s, "/system/areas?t=tok"); !strings.Contains(body, "Back to the profile") {
		t.Fatal("no reset button")
	}
	flashOf(t, post(t, s, "/system/areas", url.Values{"do": {"modules"}, "area": {"uap"}, "m_sightings": {"1"}, "m_uap-stats": {"1"}, "m_sky": {"1"}}))
	if _, ok, _ := profile.OverrideFeatures("uap"); ok {
		t.Fatal("override kept for the profile's own modules")
	}
	// create
	if f := flashOf(t, post(t, s, "/system/areas", url.Values{"do": {"create"}, "area": {"crypto"}})); !strings.HasPrefix(f, "created Bestiary") || strings.Join(fake.created, ",") != "crypto" {
		t.Fatal(f, fake.created)
	}
	if f := flashOf(t, post(t, s, "/system/areas", url.Values{"do": {"create"}, "area": {"uap"}})); !strings.Contains(f, "set up already") {
		t.Fatal(f)
	}
	// without a server that can reopen the areas: saved, restart needed
	AreaCtl = nil
	if f := flashOf(t, post(t, s, "/system/areas", url.Values{"do": {"modules"}, "area": {"uap"}, "m_sightings": {"1"}})); !strings.Contains(f, "restart Dixie") {
		t.Fatal(f)
	}
}
