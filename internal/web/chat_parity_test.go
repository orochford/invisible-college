package web

// Parity of the Go chat with web_chat.py: both servers run the same scenarios against the same fake model and the
// same throwaway database, and the test compares, scenario by scenario, the NDJSON events, the stored rows and the
// requests each side sent to the model (system prompt, history, tool schemas, temperature).
//
// It needs the Python environment, so it only runs with DIXIE_CHAT_PARITY=1:
//
//	DIXIE_CHAT_PARITY=1 go test ./internal/web -run TestChatParityWithPython -v
//
// Python's web UI (dixie.webui.WebUI) is started on the test database, with the provider keys removed from its
// environment; the Go server uses it as its tool bridge, so tools really run (in Python) on both sides.

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/testdb"
)

// chParityJobPy runs jobs_runner.run_agent_run once and prints its result as JSON.
const chParityJobPy = `
import asyncio, json, os, sys
from pathlib import Path
import dixie.config as config
for k in list(os.environ):
    if k.endswith(("_API_KEY", "_TOKEN")) or k in ("HF_TOKEN", "ANTHROPIC_BASE_URL", "OPENAI_BASE_URL"):
        os.environ.pop(k, None)
config.settings.dixie_fallback_model = ""
config.settings.dixie_rerank_model = ""
from dixie.db import Database
from dixie.repo import Repo
from dixie.rag import RAG
from dixie.profile import Profile
from dixie import jobs_runner
dsn, ws, args = sys.argv[1], Path(sys.argv[2]), json.loads(sys.argv[3])
async def main():
    db = Database(dsn)
    await db.connect()
    repo = Repo(db)
    jobs_runner.PROFILE = Profile(workspace=ws)
    try:
        res = await jobs_runner.run_agent_run(repo, RAG(repo, ws), ws, args)
    except Exception as exc:
        res = {"error": f"{type(exc).__name__}: {exc}"}
    await db.close()
    print(json.dumps(res, default=str))
asyncio.run(main())
`

const chParityPy = `
import asyncio, os, sys
from pathlib import Path
import dixie.config as config
for k in list(os.environ):
    if k.endswith(("_API_KEY", "_TOKEN")) or k in ("HF_TOKEN", "ANTHROPIC_BASE_URL", "OPENAI_BASE_URL"):
        os.environ.pop(k, None)
config.settings.dixie_fallback_model = ""
config.settings.dixie_rerank_model = ""
config.settings.dixie_embedding_model = "parity/no-embeddings"
from dixie.db import Database
from dixie.repo import Repo
from dixie.webui import WebUI
from dixie.profile import Profile
dsn, port, ws = sys.argv[1], int(sys.argv[2]), sys.argv[3]
async def prep():
    db = Database(dsn)
    await db.connect()
    await Repo(db).seed_defaults()
    await db.close()
asyncio.run(prep())
async def unset_alias_envs():   # the Go test process has none of the .env's endpoints either
    db = Database(dsn)
    await db.connect()
    for a in await Repo(db).list_aliases():
        if (a.api_base or "").startswith("env:"):
            os.environ.pop(a.api_base[4:], None)
    await db.close()
asyncio.run(unset_alias_envs())
w = WebUI(dsn, "tok", port=port, title="Test College", profile=Profile(workspace=Path(ws)))
w.start()
print("ready", flush=True)
sys.stdin.read()
w.stop()
`

// chParityLLM is a deterministic fake: the answer depends only on the request's messages, tool call ids are
// derived from the prompt, and each side's requests are recorded separately.
type chParityLLM struct {
	*httptest.Server
	mu   sync.Mutex
	side string
	reqs map[string][]map[string]any
	// blocked: "slow" requests waiting for the client to give up (Stop)
	started chan struct{}
}

func chHash(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:4])
}

func newChParityLLM(t *testing.T) *chParityLLM {
	f := &chParityLLM{reqs: map[string][]map[string]any{}, started: make(chan struct{}, 10)}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		f.mu.Lock()
		side := f.side
		f.reqs[side] = append(f.reqs[side], body)
		f.mu.Unlock()
		msgs, _ := body["messages"].([]any)
		last, _ := msgs[len(msgs)-1].(map[string]any)
		content, _ := last["content"].(string)
		firstUser := ""
		for i := len(msgs) - 1; i >= 0; i-- {
			if m := msgs[i].(map[string]any); m["role"] == "user" {
				firstUser, _ = m["content"].(string)
				break
			}
		}
		if i := strings.Index(content, "tool:"); i > 0 && strings.HasPrefix(content, "[Automatic run") && last["role"] == "user" {
			content, _, _ = strings.Cut(content[i:], "\n")
		}
		var rp chReply
		switch {
		case strings.HasPrefix(content, "Tool budget exhausted"):
			rp = chReply{text: []string{"Out of steps; ", "here is what I have."}}
		case last["role"] == "tool" && strings.HasPrefix(firstUser, "loop"):
			rp = chReply{text: []string{"Again."}, calls: [][2]string{{"list_documents", `{}`}}}
		case last["role"] == "tool":
			rp = chReply{text: []string{"Done: ", strings.Join(strings.Fields(chSlice(content, 0, 40)), " ")}}
		case strings.HasPrefix(content, "tool:"):
			name, args, _ := strings.Cut(strings.TrimPrefix(content, "tool:"), " ")
			rp = chReply{reasoning: "I should look.", text: []string{"Looking."}, calls: [][2]string{{name, args}}}
		case strings.HasPrefix(content, "loop"):
			rp = chReply{calls: [][2]string{{"list_documents", `{}`}}}
		case strings.HasPrefix(content, "boom"):
			w.WriteHeader(400)
			io.WriteString(w, `{"error": {"message": "bad request from the fake"}}`)
			return
		default:
			rp = chReply{text: []string{"Answer to ", chSlice(content, 0, 40)}}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		send := func(delta map[string]any, finish any) {
			b, _ := json.Marshal(map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "model": "fake-model",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		}
		if strings.HasPrefix(content, "slow") {
			send(map[string]any{"role": "assistant", "content": "Part one."}, nil)
			f.started <- struct{}{}
			<-r.Context().Done() // until Stop cancels the call
			return
		}
		if rp.reasoning != "" {
			send(map[string]any{"role": "assistant", "reasoning_content": rp.reasoning}, nil)
		}
		for _, p := range rp.text {
			send(map[string]any{"role": "assistant", "content": p}, nil)
		}
		for i, c := range rp.calls {
			send(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": "call_" + chHash(fmt.Sprint(len(msgs), content, i)),
				"type": "function", "function": map[string]any{"name": c[0], "arguments": c[1]}}}}, nil)
		}
		finish := "stop"
		if len(rp.calls) > 0 {
			finish = "tool_calls"
		}
		send(map[string]any{}, finish)
		b, _ := json.Marshal(map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "model": "fake-model",
			"choices": []any{}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *chParityLLM) take(side string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.reqs[side]
	f.reqs[side] = nil
	return out
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type chSide struct {
	name string
	base string
}

func (s chSide) post(t *testing.T, path string, body any) (int, string) {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", s.base+path+"?t=tok", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", s.base)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (s chSide) get(t *testing.T, path string) any {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	resp, err := http.Get(s.base + path + sep + "t=tok")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v any
	json.NewDecoder(resp.Body).Decode(&v)
	return v
}

// send runs one turn; approvals are answered with allow, and "stop" stops the turn once the model has started.
func (s chSide) send(t *testing.T, llm *chParityLLM, body map[string]any, allow bool, stop bool) []map[string]any {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", s.base+"/chat/send?t=tok", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", s.base)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s send %v: %d %s", s.name, body, resp.StatusCode, raw)
	}
	if stop {
		go func() {
			<-llm.started
			time.Sleep(200 * time.Millisecond)
			cid := body["conversation_id"]
			if code, msg := s.post(t, "/chat/stop", map[string]any{"conversation_id": cid}); code != 200 {
				t.Errorf("%s stop: %d %s", s.name, code, msg)
			}
		}()
	}
	var out []map[string]any
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var e map[string]any
		json.Unmarshal(sc.Bytes(), &e)
		out = append(out, e)
		if e["t"] == "approve" {
			s.post(t, "/chat/approve", map[string]any{"id": e["id"], "allow": allow})
		}
	}
	return out
}

var chTimeRe = regexp.MustCompile(`\d{4}-\d\d-\d\d[ T]\d\d:\d\d:\d\d(\.\d+)?(\+00:00)?`)

// chNorm replaces what differs by nature between two runs: ids the database or the server hands out, times.
func chNorm(v any, ids map[string]bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if ids[k] && e != nil {
				out[k] = "<id>"
				continue
			}
			out[k] = chNorm(e, ids)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = chNorm(e, ids)
		}
		return out
	case string:
		return chTimeRe.ReplaceAllString(x, "<time>")
	}
	return v
}

func chEvents(evs []map[string]any) []any {
	out := make([]any, len(evs))
	for i, e := range evs {
		out[i] = chNorm(e, map[string]bool{"user_id": true, "conversation_id": true, "id": e["t"] == "saved" || e["t"] == "approve" || e["t"] == "approved"})
	}
	return out
}

// chModelView is what a model request carries that both sides must agree on.
func chModelView(reqs []map[string]any) []any {
	var out []any
	for _, r := range reqs {
		var tools []any
		if tl, ok := r["tools"].([]any); ok {
			for _, x := range tl {
				tools = append(tools, x.(map[string]any)["function"])
			}
		}
		sort.Slice(tools, func(i, j int) bool {
			return tools[i].(map[string]any)["name"].(string) < tools[j].(map[string]any)["name"].(string)
		})
		var msgs []any
		for _, m := range r["messages"].([]any) {
			mm := map[string]any{}
			for k, v := range m.(map[string]any) {
				if k == "content" && v == nil {
					v = ""
				}
				mm[k] = v
			}
			if tc, ok := mm["tool_calls"].([]any); ok {
				for _, c := range tc {
					delete(c.(map[string]any), "index")
				}
			}
			msgs = append(msgs, chNorm(mm, nil))
		}
		out = append(out, map[string]any{"messages": msgs, "tools": tools, "temperature": r["temperature"]})
	}
	return out
}

func chDiff(t *testing.T, what string, py, gov any) bool {
	pj, _ := json.MarshalIndent(py, "", " ")
	gj, _ := json.MarshalIndent(gov, "", " ")
	if string(pj) == string(gj) {
		return true
	}
	pl, gl := strings.Split(string(pj), "\n"), strings.Split(string(gj), "\n")
	for i := 0; i < max(len(pl), len(gl)); i++ {
		a, b := "", ""
		if i < len(pl) {
			a = pl[i]
		}
		if i < len(gl) {
			b = gl[i]
		}
		if a != b {
			t.Errorf("%s differ at line %d:\n  python: %s\n  go:     %s", what, i+1, a, b)
			return false
		}
	}
	return reflect.DeepEqual(py, gov)
}

func TestChatParityWithPython(t *testing.T) {
	if os.Getenv("DIXIE_CHAT_PARITY") == "" {
		t.Skip("set DIXIE_CHAT_PARITY=1 to compare with Python's web_chat (needs ~/dixie/.venv)")
	}
	root, _ := filepath.Abs("../..")
	dsn := testdb.New(t)
	ctx := context.Background()
	llm := newChParityLLM(t)
	ws := t.TempDir()
	port := freePort(t)
	cmd := exec.Command(filepath.Join(root, ".venv/bin/python"), "-c", chParityPy, dsn, fmt.Sprint(port), ws)
	cmd.Dir = t.TempDir() // no .env here for litellm's load_dotenv() to find
	cmd.Env = append(os.Environ(), "PYTHONPATH="+root)
	cmd.Stderr = os.Stderr
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close(); cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("python web UI: %q %v", line, err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	for _, q := range []string{
		"INSERT INTO settings(key, value) VALUES('web_token', 'tok') ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value",
		"INSERT INTO model_aliases(alias, model, api_base, description) VALUES('fake', 'openai/fake-model', '" + llm.URL + "/v1', 'The fake.')",
		"INSERT INTO settings(key, value) VALUES('default_model', 'fake') ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value",
		"INSERT INTO settings(key, value) VALUES('max_tool_steps', '2') ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value",
		`INSERT INTO agents(id, name, model, system_prompt, temperature, use_rag, tools) VALUES
			(101, 'Parity Curator', NULL, 'You keep the record. Second sentence.', 0.4, false, '{read_document,write_file,list_documents,call_api}')`,
		"INSERT INTO integrations(name, base_url, approval) VALUES('FakeAPI', 'http://127.0.0.1:9/api/', 'always')",
		"INSERT INTO settings(key, value) VALUES('current_agent', 'Parity Curator') ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value",
		"INSERT INTO collections(id, name, slug) VALUES(901, 'Books', 'books-p')",
		"INSERT INTO documents(id, title, source, collection_id, kind, meta, author, published) VALUES(901, 'The Book', 'mem://b', 901, 'pdf', '{}', 'Ann Author', '1999')",
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES(901, 0, 'i', 'Front matter.'), (901, 1, '12', 'The lights were seen over the base at night by two guards.')",
		"INSERT INTO entities(id, name, type, aliases, description, attrs) VALUES(905, 'Rendlesham', 'place', '{RAF Woodbridge}', 'A forest.', '{\"country\": \"UK\", \"n\": 3, \"f\": 0.5}'), (906, 'Halt', 'person', '{}', '', '{}')",
		"INSERT INTO relations(id, src_id, rel, dst_id, confidence, date_from, note) VALUES(901, 906, 'visited', 905, 0.8, '1980', 'at night  ')",
		"INSERT INTO evidence(entity_id, document_id, page_idx, quote) VALUES(905, 901, 1, 'The lights were seen')",
		"INSERT INTO events(id, date, place, country, n_reports, n_documents, n_collections, summary) VALUES(903, '1980-12-26', 'Rendlesham Forest', 'UK', 2, 1, 1, 'Lights in the forest.')",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	pyURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	up, _ := url.Parse(pyURL)
	gs := New(pool, "Test College", up, "test", "")
	gs.Profile = ProfileInfo{Conversation: "console", Workspace: ws}
	off := agent.Fallback{}
	gs.SetChat(ChatOptions{Models: chFakeModels{}, Fallback: &off})
	gts := httptest.NewServer(gs)
	t.Cleanup(gts.Close)
	sides := []chSide{{"python", pyURL}, {"go", gts.URL}}

	type step struct {
		body  map[string]any // conversation_id / side_of filled in
		allow bool
		stop  bool
		retry bool // from: the last prompt
	}
	scenarios := []struct {
		name  string
		newC  map[string]any
		steps []step
		side  bool
	}{
		{"plain", map[string]any{"title": "plain"}, []step{{body: map[string]any{"text": "hello there"}}, {body: map[string]any{"text": "and again"}}}, false},
		{"tool", nil, []step{{body: map[string]any{"text": `tool:read_document {"document_id": 901}`}}}, false},
		{"approve-yes", nil, []step{{body: map[string]any{"text": `tool:write_file {"path": "parity.txt", "content": "<b>hi</b> é"}`}, allow: true}}, false},
		{"approve-no", nil, []step{{body: map[string]any{"text": `tool:write_file {"path": "denied.txt", "content": "x"}`}, allow: false}}, false},
		{"call-api-denied", nil, []step{{body: map[string]any{"text": `tool:call_api {"integration": "fakeapi", "method": "post", "path": "/v1/things", "json_body": {"z": 1, "a": [true, null, 2.50]}, "query": {"q": "é"}}`}, allow: false}}, false},
		{"bad-tool-args", nil, []step{{body: map[string]any{"text": `tool:read_document {"document_id": 901`}}}, false},
		{"budget", nil, []step{{body: map[string]any{"text": "loop over the documents"}}}, false},
		{"model-command", nil, []step{{body: map[string]any{"text": "/model"}}, {body: map[string]any{"text": "/model jev"}}, {body: map[string]any{"text": "  /model fake "}}}, false},
		{"mentions", nil, []step{{body: map[string]any{"text": "see @[doc 901: The Book], @[entity 905: R], @[incident 903], @[doc 999] and @[entity 999]"}}}, false},
		{"retry", nil, []step{{body: map[string]any{"text": "first question"}}, {body: map[string]any{"text": "second question"}}, {body: map[string]any{"text": "second, edited"}, retry: true}}, false},
		{"side", nil, []step{{body: map[string]any{"text": "main question"}}, {body: map[string]any{"text": "what did I ask?"}}}, true},
		{"ask-doc", map[string]any{"doc_id": 901}, []step{{body: map[string]any{"text": `tool:read_document {"document_id": 901}`, "doc": map[string]any{"id": 901, "page": 1}}},
			{body: map[string]any{"text": "the collection?", "doc": map[string]any{"id": 901, "page": 0, "scope": "collection"}}},
			{body: map[string]any{"text": "the library?", "doc": map[string]any{"id": 901, "scope": "library"}}},
			{body: map[string]any{"text": "missing", "doc": map[string]any{"id": 999}}}}, false},
		{"conv-agent-model", map[string]any{"agent_id": 101, "model": "fake"}, []step{{body: map[string]any{"text": "with my own model"}}}, false},
		{"error", nil, []step{{body: map[string]any{"text": "boom now"}}}, false},
		{"stop", nil, []step{{body: map[string]any{"text": "slow answer"}, stop: true}}, false},
	}
	// Known differences, where the text comes from a library's error: the exception's class name and wording
	// (Python's provider error vs Go's llm.APIError; json.JSONDecodeError's message vs Go's). For these the
	// events and rows must have the same shape (event kinds, row roles); the texts are logged.
	knownDiffs := map[string]string{"error": "provider error text", "bad-tool-args": "JSON error text"}
	var shape func(v any) any
	shape = func(v any) any {
		switch x := v.(type) {
		case []any:
			out := make([]any, len(x))
			for i, e := range x {
				out[i] = shape(e)
			}
			return out
		case map[string]any:
			if t, ok := x["t"]; ok {
				return t
			}
		}
		return v
	}
	rowShape := func(v any) any {
		var out []any
		for _, r := range v.([]any) {
			out = append(out, r.([]any)[1])
		}
		return out
	}
	for _, sc := range scenarios {
		var evs, rows, reqs, convs [2]any
		for i, sd := range sides {
			llm.mu.Lock()
			llm.side = sd.name
			llm.mu.Unlock()
			newBody := sc.newC
			if newBody == nil {
				newBody = map[string]any{"title": sc.name}
			}
			code, raw := sd.post(t, "/chat/new", newBody)
			if code != 200 {
				t.Fatalf("%s %s new: %d %s", sd.name, sc.name, code, raw)
			}
			var nc map[string]any
			json.Unmarshal([]byte(raw), &nc)
			cid := nc["id"]
			var all []any
			for j, st := range sc.steps {
				body := map[string]any{}
				for k, v := range st.body {
					body[k] = v
				}
				if sc.side && j > 0 {
					body["side_of"] = cid
				} else {
					body["conversation_id"] = cid
				}
				if st.retry {
					var last int64
					pool.QueryRow(ctx, "SELECT max(id) FROM messages WHERE conversation_id=$1 AND role='user'", cid).Scan(&last)
					body["from"] = last
				}
				all = append(all, chEvents(sd.send(t, llm, body, st.allow, st.stop)))
			}
			evs[i] = all
			// the stored rows of the conversation (and of its side thread)
			rs, _ := pool.Query(ctx, `SELECT c.parent_id IS NOT NULL, m.role, m.content, m.agent_id, m.model FROM messages m
				JOIN conversations c ON c.id=m.conversation_id WHERE c.id=$1 OR c.parent_id=$1 ORDER BY m.id`, cid)
			var rl []any
			for rs.Next() {
				var side bool
				var role, content string
				var aid *int64
				var model *string
				rs.Scan(&side, &role, &content, &aid, &model)
				rl = append(rl, []any{side, role, chTimeRe.ReplaceAllString(content, "<time>"), chPtr(aid), chPtr(model)})
			}
			rs.Close()
			rows[i] = rl
			reqs[i] = chModelView(llm.take(sd.name))
			c := sd.get(t, fmt.Sprintf("/chat/c/%v", cid))
			convs[i] = chNorm(c, map[string]bool{"id": true, "side_id": true, "context_from": true, "parent_id": true})
		}
		ok := true
		if why, known := knownDiffs[sc.name]; known {
			ok = chDiff(t, sc.name+": event kinds", shape(evs[0]), shape(evs[1])) && ok
			ok = chDiff(t, sc.name+": row roles", rowShape(rows[0]), rowShape(rows[1])) && ok
			pj, _ := json.Marshal(rows[0])
			gj, _ := json.Marshal(rows[1])
			t.Logf("%s: known difference (%s):\n  python rows %s\n  go rows     %s", sc.name, why, pj, gj)
		} else {
			ok = chDiff(t, sc.name+": events", evs[0], evs[1]) && ok
			ok = chDiff(t, sc.name+": rows", rows[0], rows[1]) && ok
			ok = chDiff(t, sc.name+": model requests", reqs[0], reqs[1]) && ok
			ok = chDiff(t, sc.name+": /chat/c/<id>", convs[0], convs[1]) && ok
		}
		if kinds := fmt.Sprint(shape(evs[1])); (strings.HasPrefix(sc.name, "approve") || sc.name == "call-api-denied") &&
			!strings.Contains(kinds, "approve approved") {
			t.Errorf("%s: no approval asked: %s", sc.name, kinds)
		}
		if ok {
			t.Logf("%-16s same (%d turn(s)): %v", sc.name, len(sc.steps), shape(evs[1]))
		}
	}
	// trigger runs (job agent.run): Python's run_agent_run and Go's AgentRunJob on twin triggers
	for _, tc := range []struct{ name, message, mode string }{
		{"refused", `tool:write_file {"path": "t.txt", "content": "x"}`, "thread"},
		{"template", "Check {count} for {trigger}: {events} ({reason})", "thread"},
		{"default", "", "new"},
	} {
		var res [2]map[string]any
		var rows [2]any
		for i, side := range []string{"python", "go"} {
			var tid int64
			if err := pool.QueryRow(ctx, `INSERT INTO agent_triggers(agent_id, name, kind, event, message, conversation_mode)
				VALUES(101, $1, 'event', 'news_sighting', $2, $3) RETURNING id`, "trig "+tc.name, tc.message, tc.mode).Scan(&tid); err != nil {
				t.Fatal(err)
			}
			args := fmt.Sprintf(`{"trigger_id": %d, "agent_id": 101, "events": ["item A", "item B"], "reason": "News reports a sighting"}`, tid)
			for run := 0; run < 2; run++ { // twice: the thread is reused
				var out map[string]any
				if side == "python" {
					c := exec.Command(filepath.Join(root, ".venv/bin/python"), "-c", chParityJobPy, dsn, ws, args)
					c.Dir = t.TempDir()
					c.Env = append(os.Environ(), "PYTHONPATH="+root)
					raw, err := c.Output()
					if err != nil {
						t.Fatalf("python job: %v", err)
					}
					ls := strings.Split(strings.TrimSpace(string(raw)), "\n")
					json.Unmarshal([]byte(ls[len(ls)-1]), &out)
				} else {
					r, err := gs.AgentRunJob(ctx, json.RawMessage(args))
					if err != nil {
						out = map[string]any{"error": err.Error()}
					} else {
						b, _ := json.Marshal(r)
						json.Unmarshal(b, &out)
					}
				}
				res[i] = out
			}
			cid := res[i]["conversation_id"]
			rs, _ := pool.Query(ctx, "SELECT m.role, m.content, m.agent_id, m.model, c.title FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.id=$1 ORDER BY m.id", cid)
			var rl []any
			for rs.Next() {
				var role, content, title string
				var aid *int64
				var model *string
				rs.Scan(&role, &content, &aid, &model, &title)
				rl = append(rl, []any{role, content, chPtr(aid), chPtr(model), chTimeRe.ReplaceAllString(regexp.MustCompile(`\d+ \w{3} \d\d:\d\d`).ReplaceAllString(title, "<when>"), "<time>")})
			}
			rs.Close()
			rows[i] = rl
		}
		ids := map[string]bool{"conversation_id": true}
		if chDiff(t, "trigger "+tc.name+": result", chNorm(res[0], ids), chNorm(res[1], ids)) &&
			chDiff(t, "trigger "+tc.name+": rows", rows[0], rows[1]) {
			t.Logf("trigger %-8s same: %v", tc.name, res[1]["summary"])
		}
	}
	// the GET pages and lists over what the scenarios left
	for _, p := range []string{"/chat/list", "/chat/list?q=question", "/chat/list?agent=101", "/chat/mentions?q=rend",
		"/chat/mentions?q=book", "/chat/todos", "/doc/901/chat",
		"/chat/sources?refs=" + url.QueryEscape(`[{"doc": 901, "page": "12", "quote": "seen over the base at night"}, {"doc": 901, "page": 3}, {"doc": "x"}]`)} {
		a, b := sides[0].get(t, p), sides[1].get(t, p)
		ids := map[string]bool{}
		if strings.HasPrefix(p, "/doc/") {
			ids = map[string]bool{"id": true}
		}
		if chDiff(t, p, chNorm(a, ids), chNorm(b, ids)) {
			t.Logf("%-16s same", p)
		}
	}
}
