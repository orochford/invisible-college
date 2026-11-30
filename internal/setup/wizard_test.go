package setup

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"dixie/internal/paths"
	"dixie/internal/starter"
	"dixie/internal/update"
)

func wizardServer(t *testing.T, d Deps) (*httptest.Server, func(path string, body any) (int, string)) {
	t.Helper()
	d.Authorized = func(r *http.Request) bool { return r.URL.Query().Get("t") == "tok" }
	if d.Areas == nil {
		d.Areas = func() []Area { return nil }
	}
	if d.StarterPack == nil {
		d.StarterPack = func() string { return "" }
	}
	ts := httptest.NewServer(Handler(d))
	t.Cleanup(ts.Close)
	post := func(path string, body any) (int, string) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", ts.URL+path+"?t=tok", strings.NewReader(string(b)))
		req.Header.Set("X-Setup", "1")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	return ts, post
}

func state(t *testing.T, ts *httptest.Server) map[string]any {
	resp, err := http.Get(ts.URL + "/setup/api/state?t=tok")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	json.NewDecoder(resp.Body).Decode(&v)
	return v
}

// The starter collection from a signed feed: offered with its summary, downloaded, checked and installed; a feed
// that is not there says "not available yet"; skipping is recorded.
func TestStarterFromFeed(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	pack := []byte(strings.Repeat("zip bytes ", 3000))
	sum := sha256.Sum256(pack)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	oldKeys := starter.Keys
	starter.Keys = func() map[string]ed25519.PublicKey { return map[string]ed25519.PublicKey{"k": pub} }
	defer func() { starter.Keys = oldKeys }()
	var feed []byte
	fs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/starter.json":
			if feed == nil {
				http.NotFound(w, r)
				return
			}
			w.Write(feed)
		case "/pack.zip":
			w.Write(pack)
		}
	}))
	defer fs.Close()
	installed := make(chan string, 1)
	ts, post := wizardServer(t, Deps{
		StarterFeed: func() string { return fs.URL + "/starter.json" },
		InstallStarter: func(_ context.Context, p string, say func(string)) error {
			say("installed 594 documents")
			installed <- p
			return nil
		},
	})
	st := state(t, ts)["starter"].(map[string]any)
	if st["available"] != false || st["error"] != "not available yet" {
		t.Fatalf("before the feed is published: %v", st)
	}
	payload, _ := json.Marshal(starter.Index{Product: starter.IndexProduct, Name: "Starter", URL: fs.URL + "/pack.zip",
		Size: int64(len(pack)), SHA256: hex.EncodeToString(sum[:]), Documents: 594,
		Collections: []string{"PURSUE releases", "AARO imagery", "Project Blue Book index"}, Licence: "public domain"})
	feed, _ = json.Marshal(update.Sign(payload, "k", priv))
	ixAt = time.Time{}
	st = state(t, ts)["starter"].(map[string]any)
	if st["available"] != true || !strings.Contains(st["summary"].(string), "594 documents") {
		t.Fatalf("published: %v", st)
	}
	if code, body := post("/setup/api/starter", nil); code != 200 {
		t.Fatalf("install: %d %s", code, body)
	}
	select {
	case p := <-installed:
		if b, _ := os.ReadFile(p); string(b) != string(pack) {
			t.Error("installed a different file")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("not installed")
	}
	for i := 0; i < 50 && !strings.HasPrefix(Load().Starter, "installed"); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.HasPrefix(Load().Starter, "installed") {
		t.Errorf("state %q", Load().Starter)
	}
	if code, _ := post("/setup/api/starter/skip", nil); code != 200 || !strings.HasPrefix(Load().Starter, "installed") {
		t.Error("skip after install overwrote the state")
	}
}

// "Use for chat" on a server found on this computer: only loopback servers, and the tool mode is kept.
func TestUseFoundModel(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	var got []string
	_, post := wizardServer(t, Deps{UseModel: func(_ context.Context, alias, model, base, mode string) error {
		got = append(got, alias+"|"+model+"|"+base+"|"+mode)
		return nil
	}})
	if code, body := post("/setup/api/usemodel", map[string]string{"alias": "ollama-qwen3-4b", "model": "openai/qwen3:4b",
		"api_base": "http://127.0.0.1:11434/v1", "tool_mode": "native"}); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := post("/setup/api/usemodel", map[string]string{"alias": "x", "model": "openai/x", "api_base": "https://evil.example/v1"}); code != 400 {
		t.Error("a remote api_base was accepted")
	}
	if len(got) != 1 || got[0] != "ollama-qwen3-4b|openai/qwen3:4b|http://127.0.0.1:11434/v1|native" {
		t.Fatalf("%q", got)
	}
}

// The "Your models" step: the roles and suggestions come from the server; its buttons reach RoleAction; saving
// a key asks for the roles to be picked again (KeysChanged) and never echoes the key.
func TestWizardRolesStep(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	t.Setenv("OPENROUTER_API_KEY", "")
	var actions []string
	changed := 0
	ts, post := wizardServer(t, Deps{
		Roles: func(context.Context) map[string]any {
			return map[string]any{"roles": []map[string]any{{"id": "chat", "label": "Chat", "name": "Claude Sonnet 5.5", "mode": "auto"}}}
		},
		RoleAction: func(_ context.Context, do, role, id, provider, hash string) error {
			actions = append(actions, do+":"+role+":"+id+":"+provider)
			return nil
		},
		KeysChanged: func(context.Context) { changed++ },
	})
	v := state(t, ts)
	if r, _ := v["roles"].(map[string]any); r == nil || r["roles"] == nil {
		t.Fatalf("state roles %v", v["roles"])
	}
	if code, body := post("/setup/api/role", map[string]string{"Do": "use", "Role": "small", "ID": "anthropic/claude-haiku-5-5"}); code != 200 {
		t.Fatalf("role: %d %s", code, body)
	}
	if code, _ := post("/setup/api/role", map[string]string{"Do": "dismiss", "Provider": "huggingface", "Hash": "abc"}); code != 200 {
		t.Fatal("dismiss")
	}
	if strings.Join(actions, ",") != "use:small:anthropic/claude-haiku-5-5:,dismiss:::huggingface" {
		t.Errorf("actions %v", actions)
	}
	code, body := post("/setup/api/keys", map[string]string{"OPENROUTER_API_KEY": "sk-or-secret"})
	if code != 200 || changed != 1 || strings.Contains(body, "secret") {
		t.Errorf("keys: %d %q changed %d", code, body, changed)
	}
	if !Load().Has("roles") {
		t.Error("the roles step is not marked done")
	}
}
