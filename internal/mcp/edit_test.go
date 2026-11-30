package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

func readJSON(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(ConfigDir, "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// Add, edit, rename and remove round-trip mcp.json: fields the form doesn't know stay, the file stays private
// and reads back as the client reads it.
func TestEditRoundTrip(t *testing.T) {
	writeConfig(t, map[string]any{
		"keep": map[string]any{"url": "https://keep.example/mcp", "x-custom": map[string]any{"a": 1.0}, "description": "d",
			"headers": map[string]any{"Authorization": "Bearer sk-literal-secret", "X-Ref": "${KEEP_REF}"}},
	})
	// an unknown top-level key too
	raw, _ := os.ReadFile(filepath.Join(ConfigDir, "mcp.json"))
	var doc map[string]any
	json.Unmarshal(raw, &doc)
	doc["$schema"] = "x"
	raw, _ = json.Marshal(doc)
	os.WriteFile(filepath.Join(ConfigDir, "mcp.json"), raw, 0o644)

	// add
	if err := Save(Edit{Name: "intel", Transport: "http", URL: "https://intel.example/mcp", Approval: "ask", Enabled: true,
		Headers: []Pair{{Key: "Authorization", Value: "Bearer ${INTEL_KEY}"}}}, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := Save(Edit{Name: "intel", Transport: "http", URL: "https://x.example", Approval: "auto", Enabled: true}, "", nil); err == nil {
		t.Fatal("a duplicate name must be refused")
	}
	// edit the kept server: change approval, keep the secret header by its row, drop X-Ref
	if err := Save(Edit{Name: "keep", Transport: "sse", URL: "https://keep.example/mcp", Approval: "never", Enabled: false,
		Headers: []Pair{{Key: "Authorization", Keep: "Authorization"}}}, "keep", nil); err != nil {
		t.Fatal(err)
	}
	v := readJSON(t)
	if v["$schema"] != "x" {
		t.Fatalf("top-level key lost: %v", v)
	}
	srv := v["mcpServers"].(map[string]any)
	keep := srv["keep"].(map[string]any)
	if keep["x-custom"] == nil || keep["description"] != "d" || keep["transport"] != "sse" || keep["approval"] != "never" || keep["enabled"] != false {
		t.Fatalf("keep: %v", keep)
	}
	if h := keep["headers"].(map[string]any); h["Authorization"] != "Bearer sk-literal-secret" || h["X-Ref"] != nil {
		t.Fatalf("headers: %v", h)
	}
	intel := srv["intel"].(map[string]any)
	if intel["approval"] != "ask" || intel["enabled"] != nil || intel["transport"] != nil {
		t.Fatalf("intel: %v", intel)
	}
	if st, _ := os.Stat(filepath.Join(ConfigDir, "mcp.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	cfgs, err := LoadConfig()
	if err != nil || cfgs["keep"].IsEnabled() || cfgs["intel"].ApprovalMode() != "ask" {
		t.Fatalf("%v %+v", err, cfgs)
	}

	// what a page sees: the literal secret only as set, the reference as itself
	t.Setenv("INTEL_KEY", "")
	es, _ := Entries()
	b, _ := json.Marshal(es)
	if strings.Contains(string(b), "sk-literal-secret") {
		t.Fatalf("secret in entries: %s", b)
	}
	for _, e := range es {
		switch e.Name {
		case "keep":
			if len(e.Headers) != 1 || !e.Headers[0].Set || e.Headers[0].Ref != "" {
				t.Fatalf("keep headers %+v", e.Headers)
			}
		case "intel":
			if len(e.Headers) != 1 || e.Headers[0].Ref != "Bearer ${INTEL_KEY}" || e.Headers[0].RefSet {
				t.Fatalf("intel headers %+v", e.Headers)
			}
		}
	}

	// switch to stdio: url-only fields go, the unknown ones stay
	if err := Save(Edit{Name: "keep", Transport: "stdio", Command: "/bin/true", Args: []string{"-x", "two words"}, Approval: "auto", Enabled: true,
		Env: []Pair{{Key: "TOKEN", Value: "${KEEP_TOKEN}"}}}, "keep", nil); err != nil {
		t.Fatal(err)
	}
	keep = readJSON(t)["mcpServers"].(map[string]any)["keep"].(map[string]any)
	if keep["url"] != nil || keep["headers"] != nil || keep["transport"] != nil || keep["command"] != "/bin/true" || keep["x-custom"] == nil ||
		len(keep["args"].([]any)) != 2 || keep["enabled"] != true || keep["approval"] != "auto" {
		t.Fatalf("stdio: %v", keep)
	}
	// rename, then remove
	if err := Save(Edit{Name: "kept", Transport: "stdio", Command: "/bin/true", Approval: "auto", Enabled: true,
		Env: []Pair{{Key: "TOKEN", Keep: "TOKEN"}}}, "keep", nil); err != nil {
		t.Fatal(err)
	}
	srv = readJSON(t)["mcpServers"].(map[string]any)
	if srv["keep"] != nil || srv["kept"].(map[string]any)["env"].(map[string]any)["TOKEN"] != "${KEEP_TOKEN}" {
		t.Fatalf("rename: %v", srv)
	}
	if err := Remove("kept"); err != nil {
		t.Fatal(err)
	}
	if err := Remove("kept"); err == nil {
		t.Fatal("removing twice")
	}
	if srv = readJSON(t)["mcpServers"].(map[string]any); len(srv) != 1 || srv["intel"] == nil {
		t.Fatalf("after remove: %v", srv)
	}
}

func TestEditValidate(t *testing.T) {
	ok := Edit{Name: "a", Transport: "http", URL: "https://a.example", Approval: "auto"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, e := range []Edit{
		{Name: "a b", Transport: "http", URL: "https://a.example", Approval: "auto"},
		{Name: "a", Transport: "http", URL: "file:///etc/passwd", Approval: "auto"},
		{Name: "a", Transport: "stdio", Approval: "auto"},
		{Name: "a", Transport: "stdio", Command: "x", Auth: "oauth", Approval: "auto"},
		{Name: "a", Transport: "http", URL: "https://a.example", Approval: "sometimes"},
		{Name: "a", Transport: "http", URL: "https://a.example", Approval: "auto", Headers: []Pair{{Key: "X", Value: "a\nb"}}},
		{Name: "a", Transport: "stdio", Command: "x", Approval: "auto", Env: []Pair{{Key: "1BAD", Value: "v"}}},
	} {
		if e.Validate() == nil {
			t.Errorf("accepted %+v", e)
		}
	}
	// a kept row with nothing stored is an error, not an empty header
	writeConfig(t, map[string]any{})
	if err := Save(Edit{Name: "n", Transport: "http", URL: "https://a.example", Approval: "auto", Headers: []Pair{{Key: "X", Keep: "X"}}}, "", nil); err == nil {
		t.Fatal("empty header accepted")
	}
}

// Test connection lists the tools of an unsaved server, and says what went wrong in words.
func TestTestConnection(t *testing.T) {
	writeConfig(t, map[string]any{})
	hs := httptest.NewServer(mcpserver.NewStreamableHTTPServer(testServer()))
	defer hs.Close()
	cfg, err := Edit{Name: "probe", Transport: "http", URL: hs.URL + "/mcp", Approval: "auto", Enabled: true}.Config("")
	if err != nil {
		t.Fatal(err)
	}
	res := Test(context.Background(), "probe", cfg, 10*time.Second)
	if !res.OK || res.Server != "dixie-test 1.2.3" || strings.Join(res.Tools, ",") != "echo,facts,fails,shout.loud" {
		t.Fatalf("%+v", res)
	}
	t.Setenv("DIXIE_MCP_TEST_VALUE", "here")
	cfg, _ = Edit{Name: "local", Transport: "stdio", Command: os.Args[0], Args: []string{"-test.run=^$"}, Approval: "auto",
		Env: []Pair{{Key: "DIXIE_MCP_TEST_SERVER", Value: "1"}, {Key: "DIXIE_MCP_TEST_NEED", Value: "${DIXIE_MCP_TEST_VALUE}"}}}.Config("")
	if res := Test(context.Background(), "local", cfg, 20*time.Second); !res.OK || len(res.Tools) != 4 {
		t.Fatalf("stdio: %+v", res)
	}
	hs.Close()
	res = Test(context.Background(), "probe", ServerConfig{URL: hs.URL + "/mcp"}, 5*time.Second)
	if res.OK || res.Error == "" {
		t.Fatalf("closed: %+v", res)
	}
	res = Test(context.Background(), "nocmd", ServerConfig{Command: filepath.Join(t.TempDir(), "missing")}, 5*time.Second)
	if res.OK || !strings.Contains(res.Error, "missing") {
		t.Fatalf("missing command: %+v", res)
	}
}

// "Store in .env": a typed token and a literal stored before both move to .env; mcp.json keeps references.
func TestEditSecretsToEnv(t *testing.T) {
	writeConfig(t, map[string]any{"old": map[string]any{"url": "https://old.example/mcp", "headers": map[string]any{"X-Key": "plain-old-secret"}}})
	got := map[string]string{}
	save := func(m map[string]string) error {
		for k, v := range m {
			got[k] = v
		}
		return nil
	}
	t.Cleanup(func() {
		os.Unsetenv("MCP_OLD_X_KEY")
		os.Unsetenv("MCP_NEW_SRV_AUTHORIZATION")
		os.Unsetenv("MCP_NEW_SRV_API_KEY")
	})
	if err := Save(Edit{Name: "old", Transport: "http", URL: "https://old.example/mcp", Approval: "auto", Enabled: true,
		Headers: []Pair{{Key: "X-Key", Keep: "X-Key", Secret: true}}}, "old", save); err != nil {
		t.Fatal(err)
	}
	if err := Save(Edit{Name: "new-srv", Transport: "http", URL: "https://new.example/mcp", Approval: "auto", Enabled: true,
		Headers: []Pair{{Key: "Authorization", Value: "Bearer tok-123", Secret: true}, {Key: "Api-Key", Value: "k-9", Secret: true},
			{Key: "X-Plain", Value: "visible"}}}, "", save); err != nil {
		t.Fatal(err)
	}
	if got["MCP_OLD_X_KEY"] != "plain-old-secret" || got["MCP_NEW_SRV_AUTHORIZATION"] != "tok-123" || got["MCP_NEW_SRV_API_KEY"] != "k-9" {
		t.Fatalf("secrets: %v", got)
	}
	raw, _ := os.ReadFile(filepath.Join(ConfigDir, "mcp.json"))
	for _, s := range []string{"plain-old-secret", "tok-123", "k-9"} {
		if strings.Contains(string(raw), s) {
			t.Fatalf("%s left in mcp.json: %s", s, raw)
		}
	}
	srv := readJSON(t)["mcpServers"].(map[string]any)
	h := srv["new-srv"].(map[string]any)["headers"].(map[string]any)
	if h["Authorization"] != "Bearer ${MCP_NEW_SRV_AUTHORIZATION}" || h["Api-Key"] != "${MCP_NEW_SRV_API_KEY}" || h["X-Plain"] != "visible" {
		t.Fatalf("headers: %v", h)
	}
	// set in this process, so the reference works at once
	cfgs, _ := LoadConfig()
	if expand(str(cfgs["old"].Headers["X-Key"])) != "plain-old-secret" {
		t.Fatal("reference not set in the environment")
	}
	// a reference is shown as itself, and as set
	es, _ := Entries()
	for _, e := range es {
		if e.Name == "new-srv" {
			for _, sv := range e.Headers {
				if sv.Key == "Authorization" && (sv.Ref != "Bearer ${MCP_NEW_SRV_AUTHORIZATION}" || !sv.RefSet) {
					t.Fatalf("%+v", sv)
				}
				if sv.Key == "X-Plain" && sv.Ref != "" {
					t.Fatalf("a literal value is shown: %+v", sv)
				}
			}
		}
	}
	// without a place for secrets, nothing is written
	if err := Save(Edit{Name: "third", Transport: "http", URL: "https://t.example", Approval: "auto", Enabled: true,
		Headers: []Pair{{Key: "K", Value: "v", Secret: true}}}, "", nil); err == nil {
		t.Fatal("saved without a secrets store")
	}
	if srv := readJSON(t)["mcpServers"].(map[string]any); srv["third"] != nil {
		t.Fatal("written anyway")
	}
}
