package sourcecheck

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// DixieHost.jev against a fake OpenJev endpoint: letters' logprobs, softmax over the options, a missing letter at
// the floor; no JEV_API_BASE, no reading.
func TestDixieJev(t *testing.T) {
	var prompts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Content string } `json:"messages"`
			Grammar  string                     `json:"grammar"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		prompts = append(prompts, body.Messages[1].Content+"\n"+body.Grammar)
		top := []map[string]any{{"token": "A", "logprob": -0.1}, {"token": " B", "logprob": -2.5}, {"token": "x", "logprob": -6.0}}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"logprobs": map[string]any{"content": []any{map[string]any{"top_logprobs": top}}}}}})
	}))
	defer srv.Close()
	h := &DixieHost{}
	t.Setenv("JEV_API_BASE", "")
	if out, err := h.Jev(bg, O("claim", "c", "sources", []any{}), jevQuestions(1), jevUseCase); out != nil || err != nil {
		t.Fatal(out, err)
	}
	t.Setenv("JEV_API_BASE", srv.URL+"/v1")
	out, err := h.Jev(bg, O("claim", "Oviva raised money", "sources", []any{O("ref", "chunk 0", "text", "Oviva raised 60 million euros.")}),
		jevQuestions(1), jevUseCase)
	if err != nil {
		t.Fatal(err)
	}
	a := out.Get("answers").(*Obj)
	rel := a.Get("relation").(*Obj)
	if rel.Get("choice") != "supports" || out.Get("model") != "jev:minicpm5-2b" {
		t.Fatal(PyJSON(out))
	}
	if p := a.Get("src_0").(*Obj).Get("noul").(float64); p < 0.5 {
		t.Fatal(p)
	}
	if !strings.Contains(prompts[0], "Allowed options:\nA. supports: ") || !strings.Contains(prompts[0], `root ::= "A" | "B" | "C"`) ||
		!strings.Contains(prompts[0], "sources[0] (chunk 0):\nOviva raised 60 million euros.") {
		t.Fatal(prompts[0])
	}
}
