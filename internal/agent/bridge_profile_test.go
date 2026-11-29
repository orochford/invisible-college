package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The Go server serves several research areas: the bridge names the one it works for, on the catalog and on
// every call, and the registry keeps only the tools and presets of that area's modules.
func TestBridgeNamesTheResearchArea(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tools":
			seen = append(seen, "catalog "+r.URL.Query().Get("profile"))
			io.WriteString(w, strings.Replace(testCatalog, `{"tools": [`, `{"profile": "`+r.URL.Query().Get("profile")+`", "tools": [`, 1))
		case "/tools/call":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			seen = append(seen, "call "+body["profile"].(string))
			io.WriteString(w, `{"ok": true, "output": "ok", "args": {}}`)
		}
	}))
	defer srv.Close()
	b := &Bridge{Base: srv.URL, Profile: "esoteric"}
	r, err := LoadRegistry(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := r.Get("search_knowledge")
	if _, err := tool.Exec.Exec(context.Background(), Call{Name: "search_knowledge", Agent: Agent{ID: 1}}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(seen, "|") != "catalog esoteric|call esoteric" {
		t.Errorf("requests %v", seen)
	}

	// a worker that answers for another area (one that predates research areas) is refused
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, testCatalog) }))
	defer old.Close()
	if _, err := LoadRegistry(context.Background(), &Bridge{Base: old.URL, Profile: "esoteric"}); err == nil ||
		!strings.Contains(err.Error(), "needs updating") {
		t.Errorf("old worker: %v", err)
	}
	if _, err := LoadRegistry(context.Background(), &Bridge{Base: old.URL}); err != nil {
		t.Errorf("no profile named: %v", err)
	}

	r.Presets["analysis"] = []string{"search_knowledge", "run_shell"}
	r.Presets["read_only"] = []string{"search_knowledge", "read_document"}
	r.Keep(func(n string) bool { return n != "read_document" }, func(p string) bool { return p != "analysis" })
	if _, ok := r.Get("read_document"); ok {
		t.Error("read_document kept")
	}
	if _, ok := r.Presets["analysis"]; ok || strings.Join(r.Presets["read_only"], ",") != "search_knowledge" {
		t.Errorf("presets %v", r.Presets)
	}
}
