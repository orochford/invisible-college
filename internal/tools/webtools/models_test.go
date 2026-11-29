package webtools

import (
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

// fakeModel is an OpenAI-compatible server: the reply is the first rule whose needle is in the last message (or
// in the whole request), streamed when asked; logprobs requests get the canned top tokens.
type fakeModel struct {
	*httptest.Server
	mu    sync.Mutex
	rules [][2]string
	tops  []map[string]any // top_logprobs for decide's direct mode (nil = error 400)
	n     int
}

func newFakeModel(t *testing.T, rules ...[2]string) *fakeModel {
	f := &fakeModel{rules: rules}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.n++
		f.mu.Unlock()
		if body["logprobs"] == true {
			if f.tops == nil {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"message":"no logprobs here"}}`)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "A"},
				"logprobs": map[string]any{"content": []any{map[string]any{"token": "A", "logprob": -0.1, "top_logprobs": f.tops}}}, "finish_reason": "length"}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 1}})
			return
		}
		reply := "(no rule)"
		for _, rl := range f.rules {
			if strings.Contains(string(raw), rl[0]) {
				reply = rl[1]
				break
			}
		}
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, part := range []string{reply[:len(reply)/2], reply[len(reply)/2:]} {
				b, _ := json.Marshal(map[string]any{"id": "x", "object": "chat.completion.chunk", "model": "fake",
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": part}, "finish_reason": nil}}})
				fmt.Fprintf(w, "data: %s\n\n", b)
			}
			b, _ := json.Marshal(map[string]any{"id": "x", "object": "chat.completion.chunk", "model": "fake",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "x", "object": "chat.completion", "model": "fake",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}})
	}))
	t.Cleanup(f.Close)
	return f
}

func TestModelToolsParity(t *testing.T) {
	d := newDB(t)
	f := newFakeModel(t,
		[2]string{"Estimate the probability", `<think>hmm</think> Sure: {"A: weather balloon": 0.2, "B: aircraft": "0.5", "C": 0.3}`},
		[2]string{"broken json please", `no json here at all`},
		[2]string{"Summarise Socorro", "Zamora saw an egg-shaped craft."},
	)
	d.exec(t, "INSERT INTO model_aliases(alias, model, api_base, description) VALUES"+
		"('small', 'openai/fake-small', $1, 'cheap bulk work'), ('jev', 'openai/fake-jev', 'env:DIXIE_TEST_UNSET_BASE', 'local decisions'),"+
		"('decider', 'openai/fake-decider', $1, '')", f.URL+"/v1")
	calls := []tcall{
		{Name: "list_models", Args: `{}`},
		{Name: "ask_model", Args: `{"model":"small","prompt":"Summarise Socorro","system":"Be brief.","max_tokens":50}`},
		{Name: "ask_model", Args: `{"model":"jev","prompt":"x"}`},
		{Name: "ask_model", Args: `{"prompt":"x"}`},
		{Name: "decide", Args: `{"state":"A light in the sky","question":"What was it?","options":["weather balloon","aircraft","satellite"]}`},
		{Name: "decide", Args: `{"state":"s","question":"broken json please","options":["a","b"],"model":"small"}`},
		{Name: "decide", Args: `{"state":"s","question":"q","options":["only one"]}`},
		{Name: "decide", Args: `{"state":"s","question":"q","options":["a","b"],"model":"jev"}`},
	}
	py := pyRun(t, d, calls, nil)
	gol := goRun(t, d.env(), d.AgentID, calls)
	same(t, calls, py, gol)
	// The direct (logprob) route, when the endpoint gives them.
	f.tops = []map[string]any{{"token": "B", "logprob": -0.3}, {"token": " A", "logprob": -1.5}, {"token": "x", "logprob": -4.0}}
	calls = calls[4:5]
	py = pyRun(t, d, calls, nil)
	gol = goRun(t, d.env(), d.AgentID, calls)
	same(t, calls, py, gol)
	t.Log(gol[0].Output)
	var n int
	d.Pool.QueryRow(t.Context(), "SELECT count(*) FROM llm_usage WHERE kind IN ('ask_model','decide')").Scan(&n)
	if n == 0 {
		t.Error("Go recorded no usage")
	}
	_ = llm.Labels
}

func TestDelegateParity(t *testing.T) {
	d := newDB(t)
	f := newFakeModel(t, [2]string{"Find the Lubbock lights", "The Lubbock Lights were seen in 1951."})
	d.exec(t, "INSERT INTO model_aliases(alias, model, api_base) VALUES('small', 'openai/fake', $1)", f.URL+"/v1")
	d.exec(t, "INSERT INTO agents(name, model, system_prompt, temperature, use_rag, tools) VALUES('helper', 'small', 'You help.', 0.2, false, '{}')")
	calls := []tcall{
		{Name: "delegate", Args: `{"agent":"Helper","prompt":"Find the Lubbock lights"}`},
		{Name: "delegate", Args: `{"agent":"nobody","prompt":"x"}`},
		{Name: "delegate", Args: `{"agent":"helper"}`},
	}
	py := pyRun(t, d, calls, nil)
	gol := goRun(t, d.env(), d.AgentID, calls)
	same(t, calls, py, gol)
}
