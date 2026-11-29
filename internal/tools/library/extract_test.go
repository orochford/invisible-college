package library

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dixie/internal/llm"
)

type canned struct{ Needle, Reply string }

// fakeModel answers chat completions (behind the alias "small") with the first reply whose needle the prompt
// contains; pyFakeModel gives Python the same replies by replacing litellm.acompletion.
func fakeModel(t *testing.T, d *tdb, replies []canned) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		prompt := body.Messages[len(body.Messages)-1].Content
		for _, c := range replies {
			if strings.Contains(prompt, c.Needle) {
				json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": c.Reply}, "finish_reason": "stop"}},
					"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20}})
				return
			}
		}
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error": {"message": "no canned reply"}}`)
		t.Errorf("fake model: no canned reply for %q", prompt)
	}))
	t.Cleanup(srv.Close)
	d.exec(t, `INSERT INTO model_aliases(alias, model, api_base) VALUES('small', 'openai/fake-small', $1)
		ON CONFLICT(alias) DO UPDATE SET model=EXCLUDED.model, api_base=EXCLUDED.api_base`, srv.URL+"/v1")
}

func pyFakeModel(replies []canned) string {
	js, _ := json.Marshal(replies)
	return fmt.Sprintf(`
import json as _json, types as _types, litellm as _litellm
_CANNED = _json.loads(%q)
async def _fake_acompletion(**kw):
    prompt = kw["messages"][-1]["content"]
    for c in _CANNED:
        if c["Needle"] in prompt:
            msg = _types.SimpleNamespace(content=c["Reply"])
            u = _types.SimpleNamespace(prompt_tokens=100, completion_tokens=20, completion_tokens_details=None)
            return _types.SimpleNamespace(choices=[_types.SimpleNamespace(message=msg)], usage=u)
    raise RuntimeError("no canned reply for prompt: " + prompt[:300])
_litellm.acompletion = _fake_acompletion
`, string(js))
}

func TestGraphExtractParity(t *testing.T) {
	replies := []canned{
		{"Close encounters of the first kind", `Here: {"entities": [{"name": "J. Allen Hynek", "type": "person", "aliases": ["Hynek"], "description": "astronomer"},
			{"name": "close encounter", "type": "concept"}, {"name": "TOP SECRET", "type": "concept"}, {"name": "Weird", "type": "alien"}],
			"relations": [{"src": "J. Allen Hynek", "rel": "authored", "dst": "close encounter", "date_from": "1972", "quote": "Close encounters of the first kind"},
			{"src": "Hynek", "rel": "mentions", "dst": "Brand New Thing", "quote": "not in the text"}, {"src": "", "dst": "x"}]}`},
		{"physical traces", "```json\n{\"entities\": [], \"relations\": []}\n```"},
		{"Preface", `no json at all`},
		{"occupants", `{"entities": [{"name": "Occupant", "type": "person"}], "relations": []}`},
	}
	calls := []tcall{
		call("graph_extract", `{"document_id": 1}`),
		call("graph_extract", `{"document_id": 1, "scope": "pages", "start": 1, "count": 4}`),
		call("graph_extract", `{"document_id": 3}`),
		call("graph_extract", `{"document_id": 99}`),
		call("graph_entity", `{"entity": "Hynek"}`),
	}
	dp, dg := newDB(t), newDB(t)
	for _, d := range []*tdb{dp, dg} {
		seedLibrary(t, d)
		fakeModel(t, d, replies)
	}
	py := pyTools(t, dp, calls, pyFakeModel(replies))
	env := goEnv(dg)
	env.LLM = llm.New(llm.PGRecorder{DB: dg.Pool})
	gol := goToolsEnv(t, dg, env, calls)
	same(t, calls, py, gol)
	sameRows(t, "SELECT id, name, type, aliases, description, created_by FROM entities ORDER BY id", dp, dg)
	sameRows(t, "SELECT id, src_id, rel, dst_id, date_from, date_to, created_by FROM relations ORDER BY id", dp, dg)
	sameRows(t, "SELECT id, entity_id, relation_id, document_id, page_idx, quote, created_by FROM evidence ORDER BY id", dp, dg)
	sameRows(t, "SELECT model, kind, agent, prompt_tokens, completion_tokens FROM llm_usage WHERE kind <> 'embed' ORDER BY id", dp, dg)
}
