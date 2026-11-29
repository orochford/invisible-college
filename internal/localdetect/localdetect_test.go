package localdetect

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(t *testing.T, routes map[string]string) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		if r.URL.Path == "/api/show" {
			var req struct{ Model string }
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &req)
			key += " " + req.Model
		}
		body, ok := routes[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestDetectEachKind(t *testing.T) {
	bases := map[string]string{
		"ollama": serve(t, map[string]string{
			"GET /api/tags":               `{"models":[{"name":"qwen3:4b"},{"name":"phi4-mini:latest"}]}`,
			"POST /api/show qwen3:4b":     `{"capabilities":["completion","tools"]}`,
			"POST /api/show phi4-mini:latest": `{"capabilities":["completion"]}`,
		}),
		"lmstudio": serve(t, map[string]string{
			"GET /api/v0/models": `{"data":[{"id":"qwen3-8b","type":"llm","capabilities":["tool_use"]},{"id":"nomic-embed","type":"embeddings"},{"id":"gemma-3-4b","type":"vlm"}]}`,
		}),
		"llamacpp": serve(t, map[string]string{
			"GET /v1/models": `{"data":[{"id":"Qwen3.5-4B-Q4_K_M.gguf"}]}`,
			"GET /props":     `{"chat_template":"{% if tools %}...{% endif %}"}`,
		}),
		"vllm": serve(t, map[string]string{"GET /v1/models": `{"data":[{"id":"Qwen/Qwen3-8B"}]}`}),
		"jan":  serve(t, map[string]string{"GET /v1/models": `{"data":[{"id":"llama3.2-3b-instruct"}]}`}),
	}
	got := Detect(context.Background(), bases)
	if len(got) != 5 {
		t.Fatalf("found %d servers: %+v", len(got), got)
	}
	want := []struct {
		kind   string
		models string
	}{
		{"ollama", "qwen3:4b=native phi4-mini:latest=json"},
		{"lmstudio", "qwen3-8b=native gemma-3-4b=json"},
		{"llamacpp", "Qwen3.5-4B-Q4_K_M.gguf=native"},
		{"vllm", "Qwen/Qwen3-8B=json"},
		{"jan", "llama3.2-3b-instruct=json"},
	}
	for i, w := range want {
		s := got[i]
		var ms []string
		for _, m := range s.Models {
			ms = append(ms, m.ID+"="+ToolMode(m))
		}
		if s.Kind != w.kind || strings.Join(ms, " ") != w.models {
			t.Errorf("%d: %s %v, want %s %s", i, s.Kind, ms, w.kind, w.models)
		}
		if !strings.HasSuffix(s.APIBase, "/v1") || !strings.HasPrefix(s.APIBase, bases[s.Kind]) {
			t.Errorf("%s api_base %s", s.Kind, s.APIBase)
		}
	}
	if got[0].AliasModel(got[0].Models[0]) != "openai/qwen3:4b" {
		t.Error(got[0].AliasModel(got[0].Models[0]))
	}
}

func TestDetectNothingQuickly(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	bases := map[string]string{}
	for _, k := range Kinds {
		bases[k.ID] = dead.URL
	}
	if got := Detect(context.Background(), bases); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	// LM Studio without its v0 API falls back to the OpenAI list
	b := serve(t, map[string]string{"GET /v1/models": `{"data":[{"id":"x"}]}`})
	got := Detect(context.Background(), map[string]string{"ollama": "", "lmstudio": b, "llamacpp": "", "vllm": "", "jan": ""})
	if len(got) != 1 || got[0].Kind != "lmstudio" || got[0].Models[0].ID != "x" {
		t.Fatalf("%+v", got)
	}
}
