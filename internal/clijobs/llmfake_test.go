package clijobs

// A fake model for the commands that ask one: an OpenAI-compatible server (httptest) answering each prompt with
// the first canned reply whose needle the prompt contains, behind the alias "small" (and any others given), so
// the real llm.Client runs, records llm_usage rows and sends the call's options. The Python side gets the same
// replies by replacing litellm.acompletion (below the usage recording of llm.complete). No real model is called.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dixie/internal/llm"
)

type canned struct {
	Needle, Reply string
	Status        int // non-zero: answer with this HTTP status (an error)
	// Rule "both:WORD": the reply is {"same": [...]} with the numbered pairs (lines `N. "a"  vs  "b"`) whose two
	// sides both contain WORD, whatever order the pairs come in. Reply is ignored.
	Rule string
}

var pairLineRe = regexp.MustCompile(`(?m)^(\d+)\. (.*)  vs  (.*)$`)

// ruleReply answers a Rule.
// Rule "any:w1,x~y,...": a pair is the same when both sides contain w1, or one side x and the other y.
func ruleSame(rule, a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	if w, ok := strings.CutPrefix(rule, "both:"); ok {
		w = strings.ToLower(w)
		return strings.Contains(a, w) && strings.Contains(b, w)
	}
	for _, tok := range strings.Split(strings.TrimPrefix(rule, "any:"), ",") {
		tok = strings.ToLower(tok)
		if x, y, ok := strings.Cut(tok, "~"); ok {
			if (strings.Contains(a, x) && strings.Contains(b, y)) || (strings.Contains(a, y) && strings.Contains(b, x)) {
				return true
			}
		} else if strings.Contains(a, tok) && strings.Contains(b, tok) {
			return true
		}
	}
	return false
}

func ruleReply(rule, prompt string) string {
	same := []int{}
	for _, m := range pairLineRe.FindAllStringSubmatch(prompt, -1) {
		if ruleSame(rule, m[2], m[3]) {
			n, _ := strconv.Atoi(m[1])
			same = append(same, n)
		}
	}
	b, _ := json.Marshal(map[string]any{"same": same})
	return string(b)
}

type fakeReq struct {
	Model       string
	Prompt      string
	Temperature *float64
	MaxTokens   int
	Format      json.RawMessage
}

type fakeModel struct {
	mu     sync.Mutex
	Reqs   []fakeReq
	srv    *httptest.Server
	canned []canned
}

func (f *fakeModel) requests() []fakeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeReq(nil), f.Reqs...)
}

// fakeContentText is a message's text: the string, or the text parts of a content array (vision calls).
func fakeContentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	json.Unmarshal(raw, &parts)
	out := ""
	for _, p := range parts {
		if p.Type == "text" {
			out += p.Text
		}
	}
	return out
}

// newFakeModel starts the server and points the aliases (default "small") at it, in this database.
func newFakeModel(t *testing.T, d *tdb, replies []canned, aliases ...string) *fakeModel {
	t.Helper()
	f := &fakeModel{canned: replies}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model       string   `json:"model"`
			Temperature *float64 `json:"temperature"`
			MaxTokens   int      `json:"max_tokens"`
			Messages    []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			ResponseFormat json.RawMessage `json:"response_format"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		prompt := ""
		if n := len(body.Messages); n > 0 {
			prompt = fakeContentText(body.Messages[n-1].Content)
		}
		f.mu.Lock()
		f.Reqs = append(f.Reqs, fakeReq{body.Model, prompt, body.Temperature, body.MaxTokens, body.ResponseFormat})
		f.mu.Unlock()
		for _, c := range f.canned {
			if strings.Contains(prompt, c.Needle) {
				if c.Status != 0 {
					w.WriteHeader(c.Status)
					fmt.Fprintf(w, `{"error": {"message": %q}}`, c.Reply)
					return
				}
				reply := c.Reply
				if c.Rule != "" {
					reply = ruleReply(c.Rule, prompt)
				}
				json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": reply},
						"finish_reason": "stop"}},
					"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20}})
				return
			}
		}
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"error": {"message": "no canned reply for this prompt"}}`)
		t.Errorf("fake model: no canned reply for prompt %q", Trunc(prompt, 300))
	}))
	t.Cleanup(f.srv.Close)
	if len(aliases) == 0 {
		aliases = []string{"small"}
	}
	for _, a := range aliases {
		d.exec(t, `INSERT INTO model_aliases(alias, model, api_base) VALUES($1, $2, $3)
			ON CONFLICT(alias) DO UPDATE SET model=EXCLUDED.model, api_base=EXCLUDED.api_base`, a, "openai/fake-"+a, f.srv.URL+"/v1")
	}
	old := retryScale
	retryScale = 0
	t.Cleanup(func() { retryScale = old })
	return f
}

// env is an Env on the test database whose model calls go to the fake (through the real llm.Client).
func (f *fakeModel) env(d *tdb, lines *[]string) *Env {
	return &Env{Pool: d.Pool, Workspace: d.WS, Repo: repoDir(), DSN: d.DSN, LLM: llm.New(llm.PGRecorder{DB: d.Pool}),
		HTTP: &http.Client{Timeout: 5 * time.Second},
		say: func(m string) {
			if lines != nil {
				fakeSayMu.Lock()
				*lines = append(*lines, m)
				fakeSayMu.Unlock()
			}
		}}
}

var fakeSayMu sync.Mutex

// pyFakeModel is Python code (after pyGuard) that answers litellm.acompletion from the same canned replies, with
// the same usage counts, and no retry waits.
func pyFakeModel(replies []canned) string {
	js, _ := json.Marshal(replies)
	return fmt.Sprintf(`
import json as _json, types as _types, litellm as _litellm, asyncio as _asyncio, re as _re
_CANNED = _json.loads(%q)
def _rule_same(rule, a, b):
    a, b = a.lower(), b.lower()
    if rule.startswith("both:"):
        w = rule[5:].lower()
        return w in a and w in b
    for tok in rule[len("any:"):].split(","):
        tok = tok.lower()
        if "~" in tok:
            x, y = tok.split("~", 1)
            if (x in a and y in b) or (y in a and x in b):
                return True
        elif tok in a and tok in b:
            return True
    return False
def _rule_reply(rule, prompt):
    same = [int(m.group(1)) for m in _re.finditer(r'(?m)^(\d+)\. (.*)  vs  (.*)$', prompt)
            if _rule_same(rule, m.group(2), m.group(3))]
    return _json.dumps({"same": same})
async def _fake_acompletion(**kw):
    prompt = kw["messages"][-1]["content"]
    if isinstance(prompt, list):                 # vision: the text parts
        prompt = "".join(p.get("text", "") for p in prompt if p.get("type") == "text")
    for c in _CANNED:
        if c["Needle"] in prompt:
            if c["Status"]:
                raise _litellm.exceptions.BadRequestError(c["Reply"], model=kw["model"], llm_provider="openai")
            msg = _types.SimpleNamespace(content=_rule_reply(c["Rule"], prompt) if c["Rule"] else c["Reply"])
            u = _types.SimpleNamespace(prompt_tokens=100, completion_tokens=20, completion_tokens_details=None)
            return _types.SimpleNamespace(choices=[_types.SimpleNamespace(message=msg)], usage=u)
    raise RuntimeError("no canned reply for prompt: " + prompt[:300])
_litellm.acompletion = _fake_acompletion
_real_sleep = _asyncio.sleep
async def _no_sleep(s, *a, **k):
    return await _real_sleep(0)
_asyncio.sleep = _no_sleep
`, string(js))
}

// runPythonScript runs a Python script (guarded, with the fake model) on the test database; it returns stdout.
func runPythonScript(t *testing.T, d *tdb, replies []canned, code string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := pyCmd(ctx, t, d, pyFakeModel(replies)+code)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s\n%s", err, out.String(), errb.String())
	}
	return out.String()
}

// usageRows are the llm_usage rows as comparable values (no timings or ids).
func usageRows(t *testing.T, d *tdb) []map[string]any {
	return rows(t, d, `SELECT model, kind, prompt_tokens, completion_tokens, ok, estimated, count(*) AS n FROM llm_usage
		GROUP BY 1,2,3,4,5,6 ORDER BY 1,2,3,4,5,6`)
}

func usageKey(r map[string]any) string {
	return fmt.Sprint(r["model"], r["kind"], r["prompt_tokens"], r["completion_tokens"], r["ok"], r["estimated"])
}
