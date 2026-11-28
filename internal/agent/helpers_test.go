package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"dixie/internal/llm"
)

// turn is one scripted model reply.
type turn struct {
	reasoning string
	text      []string    // streamed text pieces
	calls     [][2]string // tool calls: name, arguments JSON
	status    int         // non-zero: reply with this HTTP error
	errBody   string
	content   string // JSON mode (non-streaming): the message content
}

type req struct {
	Path string
	Body map[string]any
}

// fakeLLM is an OpenAI-compatible server replaying turns in order; after the last it repeats it.
type fakeLLM struct {
	*httptest.Server
	mu    sync.Mutex
	turns []turn
	reqs  []req
}

func newLLM(t *testing.T, turns ...turn) *fakeLLM {
	t.Helper()
	f := &fakeLLM{turns: turns}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.reqs = append(f.reqs, req{r.URL.Path, body})
		i := min(len(f.reqs)-1, len(f.turns)-1)
		tr := f.turns[i]
		f.mu.Unlock()
		if tr.status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tr.status)
			io.WriteString(w, tr.errBody)
			return
		}
		if body["stream"] != true {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
				"message": map[string]any{"role": "assistant", "content": tr.content}, "finish_reason": "stop"}},
				"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta map[string]any, finish any) {
			b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		if tr.reasoning != "" {
			send(map[string]any{"reasoning_content": tr.reasoning}, nil)
		}
		for _, p := range tr.text {
			send(map[string]any{"content": p}, nil)
		}
		for i, c := range tr.calls {
			send(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": fmt.Sprintf("call_%d_%d", len(f.reqs), i),
				"type": "function", "function": map[string]any{"name": c[0], "arguments": c[1]}}}}, nil)
		}
		finish := "stop"
		if len(tr.calls) > 0 {
			finish = "tool_calls"
		}
		send(map[string]any{}, finish)
		b, _ := json.Marshal(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeLLM) requests() []req {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]req(nil), f.reqs...)
}

// ref is a local (api_base) model on the fake server.
func (f *fakeLLM) ref() llm.ModelRef {
	return llm.ModelRef{Model: "openai/test-model", APIBase: f.URL + "/v1", Alias: "local", ToolMode: "native"}
}

// fakeBridge serves the catalog and records tool calls; reply decides each call's answer.
type fakeBridge struct {
	*httptest.Server
	mu    sync.Mutex
	calls []CallRequest
	reply func(CallRequest) Output
	token string
}

const testCatalog = `{"tools": [
 {"name": "search_knowledge", "group": "library", "description": "Search the library.", "approval_default": false,
  "source": "built-in", "parameters": {"type": "object", "properties": {"query": {"type": "string"}, "top_k": {"type": "integer"}}, "required": ["query"]},
  "summary_keys": ["query"], "self_approves": false, "enabled": true, "approval": null},
 {"name": "read_document", "group": "library", "description": "Read a document.", "approval_default": false,
  "source": "built-in", "parameters": {"type": "object", "properties": {"document_id": {"type": "integer"}}, "required": ["document_id"]},
  "summary_keys": [], "self_approves": false, "enabled": true, "approval": null},
 {"name": "run_shell", "group": "other", "description": "Run a shell command.", "approval_default": true,
  "source": "built-in", "parameters": {"type": "object", "properties": {"command": {"type": "string"}}, "required": ["command"]},
  "summary_keys": ["command"], "self_approves": false, "enabled": true, "approval": null},
 {"name": "call_api", "group": "integrations", "description": "Call an integration.", "approval_default": false,
  "source": "built-in", "parameters": {"type": "object", "properties": {"integration": {"type": "string"}, "method": {"type": "string"}, "path": {"type": "string"}}, "required": ["integration", "method", "path"]},
  "summary_keys": ["integration", "method", "path"], "self_approves": true, "enabled": true, "approval": null},
 {"name": "web_search", "group": "recon", "description": "Search the web.", "approval_default": false,
  "source": "built-in", "parameters": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"]},
  "summary_keys": ["query"], "self_approves": false, "enabled": false, "approval": null},
 {"name": "mcp_thing", "group": "other", "description": "An MCP tool.", "approval_default": false,
  "source": "mcp:box", "parameters": {"type": "object", "properties": {}}, "summary_keys": [], "self_approves": false,
  "enabled": true, "approval": null}
], "presets": {"read_only": ["search_knowledge", "read_document", "list_tags"]}}`

func newBridge(t *testing.T, reply func(CallRequest) Output) *fakeBridge {
	t.Helper()
	f := &fakeBridge{reply: reply, token: "tok-123"}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Dixie-Web-Token") != f.token || r.URL.RawQuery != "" {
			http.Error(w, `{"error":"denied"}`, 403)
			return
		}
		switch r.URL.Path {
		case "/tools":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, testCatalog)
		case "/tools/call":
			var body CallRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, `{"error":"JSON body required"}`, 400)
				return
			}
			f.mu.Lock()
			f.calls = append(f.calls, body)
			f.mu.Unlock()
			out := Output{OK: true, Output: "result of " + body.Name, Args: body.Args}
			if f.reply != nil {
				out = f.reply(body)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(out)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeBridge) bridge() *Bridge { return &Bridge{Base: f.URL, Token: f.token} }

func (f *fakeBridge) got() []CallRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]CallRequest(nil), f.calls...)
}

func registry(t *testing.T, b *fakeBridge) *Registry {
	t.Helper()
	r, err := LoadRegistry(context.Background(), b.bridge())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

type memRecorder struct {
	mu   sync.Mutex
	recs []llm.UsageRecord
}

func (m *memRecorder) RecordUsage(_ context.Context, r *llm.UsageRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs = append(m.recs, *r)
	return nil
}

func (m *memRecorder) all() []llm.UsageRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]llm.UsageRecord(nil), m.recs...)
}

// collect drains Run.
func collect(t *testing.T, seq func(func(Event, error) bool)) ([]Event, error) {
	t.Helper()
	var evs []Event
	var err error
	seq(func(e Event, e2 error) bool {
		if e2 != nil {
			err = e2
			return false
		}
		evs = append(evs, e)
		return true
	})
	return evs, err
}

func finalOf(t *testing.T, evs []Event) Final {
	t.Helper()
	if len(evs) == 0 {
		t.Fatal("no events")
	}
	f, ok := evs[len(evs)-1].(Final)
	if !ok {
		t.Fatalf("last event is %T, not Final", evs[len(evs)-1])
	}
	return f
}

func texts(evs []Event) string {
	var b strings.Builder
	for _, e := range evs {
		if d, ok := e.(TextDelta); ok {
			b.WriteString(d.Text)
		}
	}
	return b.String()
}

func toolNames(body map[string]any) []string {
	ts, _ := body["tools"].([]any)
	var out []string
	for _, x := range ts {
		f, _ := x.(map[string]any)["function"].(map[string]any)
		out = append(out, f["name"].(string))
	}
	return out
}

// noKeys clears provider settings from the developer's environment.
func noKeys(t *testing.T) {
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_API_BASE", "ANTHROPIC_BASE_URL", "HF_TOKEN",
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_API_BASE", "JEV_API_KEY", "HOSTED_VLLM_API_BASE",
		"DIXIE_FALLBACK_MODEL", "DIXIE_MAX_TOOL_STEPS", "DIXIE_WORKSPACE"} {
		t.Setenv(k, "")
	}
}

var researcher = Agent{ID: 7, Name: "researcher", SystemPrompt: "You research.", Temperature: 0.4, UseRAG: true,
	Tools: []string{"search_knowledge", "read_document", "run_shell", "call_api", "web_search"}}
