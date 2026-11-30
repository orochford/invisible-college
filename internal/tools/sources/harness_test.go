package sources

// Test harness: a throwaway database (internal/testdb), a fake worker for embeddings, a scripted
// OpenAI-compatible model (no paid model calls), and the app's config folder moved into a temp dir (DIXIE_HOME),
// so nothing touches ~/.config/dixie.

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
	"dixie/internal/db"
	"dixie/internal/llm"
	"dixie/internal/rag"
	"dixie/internal/testdb"
	"dixie/migrations"
)

const dim = 1024

// isolate moves the app's folders into a temp dir and lets fetches reach the local test servers.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("DIXIE_HOME", home)
	t.Setenv("HOME", home)
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
		t.Setenv(k, "")
	}
	t.Cleanup(clijobs.SetPublicOnly(false))
	return home
}

func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	p, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	c, err := p.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, dim, ""); err != nil {
		t.Fatal(err)
	}
	return p
}

func fakeVector(s string) []float32 {
	h := fnv.New32a()
	h.Write([]byte(s))
	v := make([]float32, dim)
	v[int(h.Sum32())%dim] = 1
	return v
}

// newWorker is the embedding worker's /embed and /rerank.
func newWorker(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/embed":
			var body struct {
				Model string   `json:"model"`
				Texts []string `json:"texts"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			vs := make([][]float32, len(body.Texts))
			for i, s := range body.Texts {
				vs[i] = fakeVector(s)
			}
			json.NewEncoder(w).Encode(map[string]any{"model": body.Model, "dim": dim, "vectors": vs})
		case "/rerank":
			var body struct {
				Passages []string `json:"passages"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			json.NewEncoder(w).Encode(map[string]any{"scores": make([]float64, len(body.Passages))})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newEnv(t *testing.T, pool *pgxpool.Pool) *agent.NativeEnv {
	ws := filepath.Join(t.TempDir(), "ws")
	os.MkdirAll(ws, 0o755)
	w := newWorker(t)
	return &agent.NativeEnv{DB: pool, Workspace: ws, Profile: "invisible-college", Models: &rag.Worker{URL: w.URL},
		Worker: w.URL, Has: func(string) bool { return true }, Extra: map[string]any{}}
}

// step is one scripted model reply: tool calls (name, JSON arguments), else the final text.
type step struct {
	calls [][2]string
	text  string
}

// scriptLLM replays the steps in order (the last one repeats) and records what it was sent.
type scriptLLM struct {
	*httptest.Server
	mu    sync.Mutex
	steps []step
	n     int
	tools [][]string // the tool names offered at each request
}

func newScript(t *testing.T, steps ...step) *scriptLLM {
	f := &scriptLLM{steps: steps}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Stream bool `json:"stream"`
			Tools  []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		json.Unmarshal(raw, &body)
		f.mu.Lock()
		var names []string
		for _, x := range body.Tools {
			names = append(names, x.Function.Name)
		}
		f.tools = append(f.tools, names)
		st := f.steps[min(f.n, len(f.steps)-1)]
		f.n++
		f.mu.Unlock()
		if !body.Stream {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
				"message": map[string]any{"role": "assistant", "content": st.text}, "finish_reason": "stop"}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta map[string]any, finish any) {
			b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		if st.text != "" {
			send(map[string]any{"content": st.text}, nil)
		}
		for i, c := range st.calls {
			send(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": fmt.Sprintf("call_%d_%d", f.n, i),
				"type": "function", "function": map[string]any{"name": c[0], "arguments": c[1]}}}}, nil)
		}
		finish := "stop"
		if len(st.calls) > 0 {
			finish = "tool_calls"
		}
		send(map[string]any{}, finish)
		b, _ := json.Marshal(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *scriptLLM) ref() llm.ModelRef {
	return llm.ModelRef{Model: "openai/test-model", APIBase: f.URL + "/v1", Alias: "local", ToolMode: "native"}
}

// call is one tool call through agent.Execute, as the chat loop runs it; approve answers the approval prompt.
func call(t *testing.T, env *agent.NativeEnv, name, args string, approve bool) (ok bool, out string, asked bool) {
	t.Helper()
	reg := agent.NativeRegistry(context.Background(), env)
	ex := agent.Executing{Registry: reg, Overrides: agent.Overrides{}, DB: env.DB,
		Approve: func(context.Context, agent.Agent, string, map[string]any) bool { asked = true; return approve }}
	ok, out, _ = agent.Execute(context.Background(), ex, agent.Agent{Name: "source-builder", Tools: reg.Names()}, name, args)
	return ok, out, asked
}

func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
