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

// The bridge talks to the worker: /tools and /tools/call, the worker token and the web token as headers, nothing
// in the URL; refusals and unreachable workers come back as BridgeError without either token.
func TestBridgeTalksToTheWorker(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.String())
		if r.Header.Get("X-Dixie-Worker-Token") != "wk" || r.Header.Get("X-Dixie-Web-Token") != "web" {
			w.WriteHeader(403)
			io.WriteString(w, `{"error":"forbidden"}`)
			return
		}
		switch r.URL.Path {
		case "/tools":
			io.WriteString(w, testCatalog)
		case "/tools/call":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			if body["name"] != "list_tags" || body["agent_id"] != float64(7) || body["approved"] != true {
				t.Errorf("body %v", body)
			}
			if args, _ := json.Marshal(body["args"]); string(args) != "{}" {
				t.Errorf("args %s", args)
			}
			io.WriteString(w, `{"ok": true, "output": "3 tags", "args": {}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	b := &Bridge{Base: srv.URL + "/", WorkerToken: "wk", Token: "web"}
	r, err := LoadRegistry(context.Background(), b)
	if err != nil || len(r.Names()) != 6 {
		t.Fatalf("registry %v %v", err, r)
	}
	out, err := b.Call(context.Background(), CallRequest{AgentID: 7, Name: "list_tags", Approved: true})
	if err != nil || !out.OK || out.Output != "3 tags" {
		t.Fatalf("call %+v %v", out, err)
	}
	if strings.Join(seen, "|") != "GET /tools|POST /tools/call" {
		t.Errorf("requests %v", seen)
	}
	for _, bad := range []*Bridge{{Base: srv.URL, WorkerToken: "nope", Token: "web"}, {Base: srv.URL, Token: "web"}} {
		_, err := bad.Catalog(context.Background())
		var be *BridgeError
		if !asBridgeError(err, &be) || be.Status != 403 || be.Path != "/tools" || be.Msg != "forbidden" ||
			strings.Contains(err.Error(), "nope") || strings.Contains(err.Error(), "web") {
			t.Errorf("refused %v", err)
		}
	}
	down := &Bridge{Base: "http://127.0.0.1:1", WorkerToken: "wk", Token: "web"}
	if _, err := down.Call(context.Background(), CallRequest{Name: "x"}); err == nil ||
		!strings.HasPrefix(err.Error(), "tool bridge /tools/call: ") || strings.Contains(err.Error(), "wk") {
		t.Errorf("down %v", err)
	}
}

func asBridgeError(err error, out **BridgeError) bool {
	be, ok := err.(*BridgeError)
	*out = be
	return ok
}
