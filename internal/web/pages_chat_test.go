package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

// ---- a fake OpenAI-compatible model: reply decides each answer from the request

type chReply struct {
	reasoning string
	text      []string
	calls     [][2]string // name, arguments JSON
	delay     time.Duration
	status    int
}

type chFakeLLM struct {
	*httptest.Server
	mu    sync.Mutex
	reqs  []map[string]any
	reply func(msgs []map[string]any) chReply
}

func newChFakeLLM(t *testing.T, reply func(msgs []map[string]any) chReply) *chFakeLLM {
	f := &chFakeLLM{reply: reply}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		var msgs []map[string]any
		if l, ok := body["messages"].([]any); ok {
			for _, m := range l {
				mm, _ := m.(map[string]any)
				msgs = append(msgs, mm)
			}
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, body)
		n := len(f.reqs)
		f.mu.Unlock()
		rp := f.reply(msgs)
		if rp.status != 0 {
			w.WriteHeader(rp.status)
			io.WriteString(w, `{"error": {"message": "boom"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		send := func(delta map[string]any, finish any) {
			b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		}
		if rp.reasoning != "" {
			send(map[string]any{"reasoning_content": rp.reasoning}, nil)
		}
		for _, p := range rp.text {
			send(map[string]any{"content": p}, nil)
			if rp.delay > 0 {
				select {
				case <-time.After(rp.delay):
				case <-r.Context().Done():
					return
				}
			}
		}
		for i, c := range rp.calls {
			send(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": fmt.Sprintf("call_%d_%d", n, i),
				"type": "function", "function": map[string]any{"name": c[0], "arguments": c[1]}}}}, nil)
		}
		finish := "stop"
		if len(rp.calls) > 0 {
			finish = "tool_calls"
		}
		send(map[string]any{}, finish)
		b, _ := json.Marshal(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *chFakeLLM) requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.reqs...)
}

// chScript is the default script: a "tool:<name> <json>" prompt calls that tool once, then answers with the
// start of the tool's output; "slow" streams slowly; anything else is answered in two pieces.
func chScript(msgs []map[string]any) chReply {
	last := msgs[len(msgs)-1]
	content, _ := last["content"].(string)
	if last["role"] == "tool" {
		return chReply{text: []string{"Done: ", chSlice(content, 0, 30)}}
	}
	if strings.HasPrefix(content, "tool:") {
		name, args, _ := strings.Cut(strings.TrimPrefix(content, "tool:"), " ")
		return chReply{reasoning: "I should look.", text: []string{"Looking."}, calls: [][2]string{{name, args}}}
	}
	if strings.HasPrefix(content, "slow") {
		return chReply{text: []string{"Part one. ", "part two. ", "part three."}, delay: 400 * time.Millisecond}
	}
	if strings.HasPrefix(content, "boom") {
		return chReply{status: 400}
	}
	return chReply{text: []string{"Answer to ", chSlice(content, 0, 40)}}
}

// ---- a fake tool bridge (the worker's /tools and /tools/call)

const chCatalog = `{"tools": [
 {"name": "read_document", "group": "library", "description": "Read a document.", "approval_default": false,
  "source": "built-in", "parameters": {"type": "object", "properties": {"document_id": {"type": "integer"}}},
  "summary_keys": ["document_id"], "self_approves": false, "enabled": true, "approval": null},
 {"name": "search_knowledge", "group": "library", "description": "Search.", "approval_default": false,
  "source": "built-in", "parameters": {"type": "object", "properties": {"query": {"type": "string"}}},
  "summary_keys": ["query"], "self_approves": false, "enabled": true, "approval": null},
 {"name": "write_file", "group": "files", "description": "Write a file.", "approval_default": true,
  "source": "built-in", "parameters": {"type": "object", "properties": {"path": {"type": "string"}, "content": {"type": "string"}}},
  "summary_keys": [], "self_approves": false, "enabled": true, "approval": null},
 {"name": "mcp_thing", "group": "other", "description": "An MCP tool.", "approval_default": false,
  "source": "mcp:box", "parameters": {"type": "object", "properties": {}}, "summary_keys": [], "self_approves": false,
  "enabled": true, "approval": null}
], "presets": {"read_only": ["read_document", "search_knowledge"]}}`

type chFakeBridge struct {
	*httptest.Server
	mu    sync.Mutex
	calls []agent.CallRequest
}

func newChFakeBridge(t *testing.T) *chFakeBridge {
	f := &chFakeBridge{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Dixie-Web-Token") != "tok" || r.URL.RawQuery != "" {
			http.Error(w, `{"error":"denied"}`, 403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tools":
			io.WriteString(w, chCatalog)
		case "/tools/call":
			var body agent.CallRequest
			json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.calls = append(f.calls, body)
			f.mu.Unlock()
			json.NewEncoder(w).Encode(agent.Output{OK: true, Output: "Result of " + body.Name + "\nsecond line", Args: body.Args})
		default:
			w.WriteHeader(404)
			io.WriteString(w, `{"error": "not found"}`)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *chFakeBridge) got() []agent.CallRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agent.CallRequest(nil), f.calls...)
}

type chFakeModels struct{}

func (chFakeModels) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	return nil, fmt.Errorf("no embeddings in tests")
}
func (chFakeModels) Rerank(_ context.Context, _, _ string, p []string) ([]float64, error) {
	return make([]float64, len(p)), nil
}

// ---- the fixture

type chFix struct {
	t      *testing.T
	pool   *pgxpool.Pool
	srv    *Server
	ts     *httptest.Server
	llm    *chFakeLLM
	bridge *chFakeBridge
}

func newChFix(t *testing.T, reply func([]map[string]any) chReply) *chFix {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	if reply == nil {
		reply = chScript
	}
	f := &chFix{t: t, pool: pool, llm: newChFakeLLM(t, reply), bridge: newChFakeBridge(t)}
	for _, q := range []string{
		"INSERT INTO settings(key, value) VALUES('web_token', 'tok')",
		"INSERT INTO model_aliases(alias, model, api_base, description) VALUES('fake', 'openai/fake-model', '" + f.llm.URL + "/v1', 'The fake.'), ('gone', 'openai/x', 'env:DIXIE_TEST_UNSET_VAR', 'Unset.')",
		"INSERT INTO settings(key, value) VALUES('default_model', 'fake')",
		`INSERT INTO agents(id, name, model, system_prompt, temperature, use_rag, tools) VALUES
			(1, 'Curator', NULL, 'You keep the record. Second sentence.', 0.4, false, '{read_document,write_file,mcp:box}'),
			(2, 'Scribe Two', 'fake', 'Writes notes', 0.7, false, '{write_file}')`,
		"SELECT setval('agents_id_seq', 10)",
		"INSERT INTO settings(key, value) VALUES('current_agent', 'Curator')",
		"INSERT INTO collections(id, name, slug) VALUES(1, 'Books', 'books')",
		"INSERT INTO documents(id, title, source, collection_id, kind, meta, author, published) VALUES(1, 'The Book', 'mem://b', 1, 'pdf', '{}', 'Ann Author', '1999'), (2, 'Other', 'mem://o', 1, 'pdf', '{}', NULL, NULL)",
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES(1, 0, 'i', 'Front matter.'), (1, 1, '12', 'The lights   were seen over the base at night by two guards.')",
		"INSERT INTO entities(id, name, type, aliases, description, attrs) VALUES(5, 'Rendlesham', 'place', '{RAF Woodbridge}', 'A forest.', '{\"country\": \"UK\", \"n\": 3}'), (6, 'Halt', 'person', '{}', '', '{}')",
		"INSERT INTO relations(id, src_id, rel, dst_id, confidence, date_from) VALUES(1, 6, 'visited', 5, 0.8, '1980')",
		"INSERT INTO evidence(entity_id, document_id, page_idx, quote) VALUES(5, 1, 1, 'The lights were seen')",
		"INSERT INTO tasks(title, status, agent_id, position) VALUES('Open one', 'backlog', 1, 1), ('Busy', 'in_progress', NULL, 2), ('Old', 'done', NULL, 0)",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	f.srv = New(pool, "Test College", "test", f.bridge.URL)
	f.srv.Profile = ProfileInfo{Conversation: "console", Workspace: t.TempDir()}
	off := agent.Fallback{}
	// the catalog is Go's in production (agent.GoCatalog); these tests run the loop over the fake bridge's tools
	reg, err := agent.LoadRegistry(ctx, &agent.Bridge{Base: f.bridge.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	f.srv.SetChat(ChatOptions{DefaultModel: "openai/default", Models: chFakeModels{}, Fallback: &off, Registry: reg})
	f.ts = httptest.NewServer(f.srv)
	t.Cleanup(f.ts.Close)
	return f
}

type chResp struct {
	Code int
	Body string
}

func (f *chFix) do(method, path string, body any) chResp {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req, _ := http.NewRequest(method, f.ts.URL+path+sep+"t=tok", rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", f.ts.URL)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return chResp{resp.StatusCode, string(b)}
}

func (f *chFix) json(method, path string, body any) any {
	f.t.Helper()
	r := f.do(method, path, body)
	if r.Code != 200 {
		f.t.Fatalf("%s %s: %d %s", method, path, r.Code, r.Body)
	}
	var v any
	if err := json.Unmarshal([]byte(r.Body), &v); err != nil {
		f.t.Fatalf("%s %s: not JSON: %s", method, path, r.Body)
	}
	return v
}

// send posts /chat/send and reads the events; onEvent may act on each (e.g. answer an approval).
func (f *chFix) send(body map[string]any, onEvent func(map[string]any)) []map[string]any {
	f.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", f.ts.URL+"/chat/send?t=tok", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", f.ts.URL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		f.t.Fatalf("send: %d %s", resp.StatusCode, raw)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-ndjson" {
		f.t.Errorf("content type %q", ct)
	}
	var out []map[string]any
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var e map[string]any
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			f.t.Fatalf("bad line %q", sc.Text())
		}
		out = append(out, e)
		if onEvent != nil {
			onEvent(e)
		}
	}
	return out
}

func chKinds(evs []map[string]any) string {
	var ks []string
	for _, e := range evs {
		ks = append(ks, e["t"].(string))
	}
	return strings.Join(ks, " ")
}

type chRow struct {
	Role, Content string
	AgentID       *int64
	Model         *string
}

func (f *chFix) rows(cid int64) []chRow {
	f.t.Helper()
	rs, err := f.pool.Query(context.Background(), "SELECT role, content, agent_id, model FROM messages WHERE conversation_id=$1 ORDER BY id", cid)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rs.Close()
	var out []chRow
	for rs.Next() {
		var r chRow
		rs.Scan(&r.Role, &r.Content, &r.AgentID, &r.Model)
		out = append(out, r)
	}
	return out
}

func (f *chFix) newConv(body map[string]any) int64 {
	f.t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	v := f.json("POST", "/chat/new", body).(map[string]any)
	return int64(v["id"].(float64))
}

func lastSystem(f *chFix) string {
	reqs := f.llm.requests()
	msgs := reqs[len(reqs)-1]["messages"].([]any)
	return msgs[0].(map[string]any)["content"].(string)
}

// ---- turns

func TestChatTurnWithToolCall(t *testing.T) {
	f := newChFix(t, nil)
	cid := f.newConv(map[string]any{"title": "First"})
	evs := f.send(map[string]any{"conversation_id": cid, "text": `tool:read_document {"document_id": 1}`}, nil)
	if got, want := chKinds(evs), "meta ctx think text saved call result text text saved final"; got != want {
		t.Fatalf("events %q, want %q", got, want)
	}
	m := evs[0]
	if m["agent"] != "Curator" || m["model"] != "fake→openai/fake-model" || m["note"] != "MCP tools (mcp_thing) only work in the terminal." ||
		m["trimmed"].(float64) != 0 || int64(m["conversation_id"].(float64)) != cid {
		t.Errorf("meta %v", m)
	}
	if evs[5]["label"] != "read_document(document_id=1)" || evs[6]["v"] != "Result of read_document\nsecond line" || evs[6]["more"].(float64) != 0 {
		t.Errorf("call/result %v %v", evs[5], evs[6])
	}
	if f := evs[10]; f["steps"].(float64) != 2 || f["budget_hit"] != false || f["max_steps"].(float64) != 30 {
		t.Errorf("final %v", f)
	}
	rows := f.rows(cid)
	roles := []string{}
	for _, r := range rows {
		roles = append(roles, r.Role)
	}
	if strings.Join(roles, " ") != "user reasoning assistant tool assistant" {
		t.Fatalf("rows %v", roles)
	}
	if rows[0].AgentID != nil || rows[0].Model != nil || rows[1].Content != "I should look." || rows[2].Content != "Looking." ||
		*rows[2].Model != "fake→openai/fake-model" || *rows[2].AgentID != 1 {
		t.Errorf("rows %+v", rows[:3])
	}
	if want := "⚙ **read_document(document_id=1)** — Result of read_document\n\n```\nResult of read_document\nsecond line\n```"; rows[3].Content != want {
		t.Errorf("tool note %q", rows[3].Content)
	}
	if rows[4].Content != "Done: Result of read_document\nsecond" {
		t.Errorf("answer %q", rows[4].Content)
	}
	// the web agent drops MCP tools; the bridge got the loop's grants and library scope
	calls := f.bridge.got()
	if len(calls) != 1 || strings.Join(calls[0].Tools, ",") != "read_document,write_file" || calls[0].LibraryScope == nil ||
		calls[0].Kind != "chat" || calls[0].MaxSteps != 30 || calls[0].DefaultModel == nil || *calls[0].DefaultModel != "fake" {
		t.Errorf("bridge calls %+v", calls)
	}
	// the conversation as the page reads it
	c := f.json("GET", fmt.Sprintf("/chat/c/%d", cid), nil).(map[string]any)
	if c["agent"] != "Curator" || c["model_label"] != "fake" || len(c["messages"].([]any)) != 5 || c["running"] != false ||
		c["history"].(float64) != 30 || c["context_from"] != nil {
		t.Errorf("conv %v", c)
	}
	msg := c["messages"].([]any)[2].(map[string]any)
	if msg["agent"] != "Curator" || msg["feedback"] != nil || !strings.HasSuffix(msg["at"].(string), "+00:00") {
		t.Errorf("message %v", msg)
	}
}

func TestChatApprovals(t *testing.T) {
	f := newChFix(t, nil)
	cid := f.newConv(nil)
	answer := func(allow bool) func(map[string]any) {
		return func(e map[string]any) {
			if e["t"] == "approve" {
				if r := f.do("POST", "/chat/send", map[string]any{"conversation_id": cid, "text": "again"}); r.Code != 409 {
					t.Errorf("busy send: %d", r.Code)
				}
				f.json("POST", "/chat/approve", map[string]any{"id": e["id"], "allow": allow})
			}
		}
	}
	evs := f.send(map[string]any{"conversation_id": cid, "text": `tool:write_file {"path": "a.txt", "content": "<b>hi</b>"}`}, answer(true))
	if got := chKinds(evs); got != "meta ctx think text saved call approve approved result text text saved final" {
		t.Fatalf("events %q", got)
	}
	ap := evs[6]
	if ap["tool"] != "write_file" || ap["label"] != `write_file(path=a.txt, content=<b>hi</b>)` || ap["timeout"].(float64) != 600 ||
		ap["args"] != "{\n \"path\": \"a.txt\",\n \"content\": \"<b>hi</b>\"\n}" {
		t.Errorf("approve %v", ap)
	}
	if evs[7]["ok"] != true || len(f.bridge.got()) != 1 || !f.bridge.got()[0].Approved {
		t.Errorf("approved %v %+v", evs[7], f.bridge.got())
	}
	if r := f.do("POST", "/chat/approve", map[string]any{"id": ap["id"], "allow": true}); r.Code != 404 {
		t.Errorf("answered twice: %d %s", r.Code, r.Body)
	}
	evs = f.send(map[string]any{"conversation_id": cid, "text": `tool:write_file {"path": "b.txt"}`}, answer(false))
	if evs[7]["ok"] != false || evs[8]["v"] != agent.DeniedText || evs[8]["ok"] != false || len(f.bridge.got()) != 1 {
		t.Errorf("denied: %v %v", evs[7], evs[8])
	}
	// unanswered: denied after the timeout
	old := chApprovalTimeout
	chApprovalTimeout = 300 * time.Millisecond
	defer func() { chApprovalTimeout = old }()
	evs = f.send(map[string]any{"conversation_id": cid, "text": `tool:write_file {"path": "c.txt"}`}, nil)
	if evs[7]["t"] != "approved" || evs[7]["ok"] != false || evs[8]["v"] != agent.DeniedText {
		t.Errorf("timeout: %v", evs[6:9])
	}
}

func TestChatStopAndReattach(t *testing.T) {
	f := newChFix(t, nil)
	cid := f.newConv(nil)
	done := make(chan []map[string]any)
	go func() { done <- f.send(map[string]any{"conversation_id": cid, "text": "slow please"}, nil) }()
	deadline := time.Now().Add(5 * time.Second)
	for !f.srv.chat().running(cid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	list := f.json("GET", "/chat/list", nil).([]any)
	if list[0].(map[string]any)["running"] != true {
		t.Errorf("list should show it running: %v", list[0])
	}
	// a reloaded page re-attaches and gets every event so far
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/chat/c/%d/live?from=0&t=tok", f.ts.URL, cid), nil)
	live, err := http.DefaultClient.Do(req)
	if err != nil || live.StatusCode != 200 {
		t.Fatalf("live: %v %v", err, live.StatusCode)
	}
	if r := f.do("POST", "/chat/stop", map[string]any{"conversation_id": cid}); r.Code != 200 {
		t.Fatalf("stop: %d %s", r.Code, r.Body)
	}
	evs := <-done
	raw, _ := io.ReadAll(live.Body)
	live.Body.Close()
	if got := chKinds(evs); got != "meta ctx text saved stopped" && got != "meta ctx text text saved stopped" {
		t.Fatalf("events %q", got)
	}
	if n := strings.Count(string(raw), "\n"); n != len(evs) {
		t.Errorf("live got %d lines, the sender %d", n, len(evs))
	}
	rows := f.rows(cid)
	if len(rows) != 3 || rows[1].Role != "assistant" || !strings.HasPrefix(rows[1].Content, "Part one.") ||
		rows[2].Role != "system" || rows[2].Content != "_Stopped before the reply was finished._" {
		t.Errorf("rows %+v", rows)
	}
	if r := f.do("POST", "/chat/stop", map[string]any{"conversation_id": cid}); r.Code != 404 {
		t.Errorf("stop again: %d", r.Code)
	}
	if r := f.do("GET", fmt.Sprintf("/chat/c/%d/live", cid), nil); r.Code != 404 || !strings.Contains(r.Body, "nothing running") {
		t.Errorf("live after: %d %s", r.Code, r.Body)
	}
}

func TestChatRetrySideQuestionAndErrors(t *testing.T) {
	f := newChFix(t, nil)
	cid := f.newConv(nil)
	f.send(map[string]any{"conversation_id": cid, "text": "first question"}, nil)
	f.send(map[string]any{"conversation_id": cid, "text": "second question"}, nil)
	rows := f.rows(cid)
	if len(rows) != 4 {
		t.Fatalf("rows %+v", rows)
	}
	var second int64
	f.pool.QueryRow(context.Background(), "SELECT id FROM messages WHERE conversation_id=$1 AND content='second question'", cid).Scan(&second)
	// edit: the prompt and everything after it go
	f.send(map[string]any{"conversation_id": cid, "text": "edited question", "from": second}, nil)
	rows = f.rows(cid)
	if len(rows) != 4 || rows[2].Content != "edited question" || rows[3].Content != "Answer to edited question" {
		t.Fatalf("after edit %+v", rows)
	}
	var firstAnswer int64
	f.pool.QueryRow(context.Background(), "SELECT id FROM messages WHERE conversation_id=$1 AND role='assistant' ORDER BY id LIMIT 1", cid).Scan(&firstAnswer)
	if r := f.do("POST", "/chat/send", map[string]any{"conversation_id": cid, "text": "x", "from": firstAnswer}); r.Code != 404 {
		t.Errorf("from an answer: %d", r.Code)
	}
	// the model saw the history
	reqs := f.llm.requests()
	if n := len(reqs[len(reqs)-1]["messages"].([]any)); n != 4 {
		t.Errorf("history: %d messages", n)
	}
	// a side question: its own thread, the parent's messages as context, read-only, nothing added to the parent
	evs := f.send(map[string]any{"side_of": cid, "text": "what was that?"}, nil)
	if got := chKinds(evs); got != "meta ctx text text saved final" {
		t.Fatalf("side events %q", got)
	}
	if evs[0]["note"] != "" || !strings.HasSuffix(lastSystem(f), chSideNote) {
		t.Errorf("side meta %v / system %q", evs[0], lastSystem(f))
	}
	reqs = f.llm.requests()
	last := reqs[len(reqs)-1]
	if n := len(last["messages"].([]any)); n != 6 {
		t.Errorf("side context: %d messages", n)
	}
	var names []string
	for _, tl := range last["tools"].([]any) {
		names = append(names, tl.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "read_document,search_knowledge" {
		t.Errorf("side tools %v", names)
	}
	if len(f.rows(cid)) != 4 {
		t.Error("the side question went into the parent")
	}
	side := f.json("GET", fmt.Sprintf("/chat/c/%d/side", cid), nil).(map[string]any)
	if len(side["messages"].([]any)) != 2 || side["running"] != false {
		t.Errorf("side thread %v", side)
	}
	sid := int64(side["id"].(float64))
	c := f.json("GET", fmt.Sprintf("/chat/c/%d", cid), nil).(map[string]any)
	if int64(c["side_id"].(float64)) != sid {
		t.Errorf("side_id %v", c["side_id"])
	}
	// side threads aren't listed
	for _, x := range f.json("GET", "/chat/list", nil).([]any) {
		if int64(x.(map[string]any)["id"].(float64)) == sid {
			t.Error("side thread listed")
		}
	}
	if r := f.do("POST", "/chat/send", map[string]any{"side_of": sid, "text": "x"}); r.Code != 404 {
		t.Errorf("side of a side: %d", r.Code)
	}
	// a provider error is saved and shown
	evs = f.send(map[string]any{"conversation_id": cid, "text": "boom"}, nil)
	if got := chKinds(evs); got != "meta ctx error" {
		t.Fatalf("error events %q", got)
	}
	rows = f.rows(cid)
	if r := rows[len(rows)-1]; r.Role != "system" || !strings.HasPrefix(r.Content, "**Error:** `APIError: ") {
		t.Errorf("error row %+v", r)
	}
	// bad requests
	for _, c := range []struct {
		body map[string]any
		code int
		msg  string
	}{
		{map[string]any{"text": "x"}, 400, "conversation_id needed"},
		{map[string]any{"conversation_id": cid, "text": "  "}, 400, "empty message"},
		{map[string]any{"conversation_id": 9999, "text": "x"}, 404, "no such conversation"},
		{map[string]any{"conversation_id": cid, "text": "x", "doc": map[string]any{"page": 1}}, 400, "doc must be {id, page}"},
		{map[string]any{"side_of": cid, "text": "x", "doc": map[string]any{"id": 1}}, 400, "side questions don't take doc"},
	} {
		if r := f.do("POST", "/chat/send", c.body); r.Code != c.code || !strings.Contains(r.Body, c.msg) {
			t.Errorf("%v: %d %s", c.body, r.Code, r.Body)
		}
	}
	req, _ := http.NewRequest("POST", f.ts.URL+"/chat/send?t=tok", strings.NewReader(`{"conversation_id": 1, "text": "x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://evil.example")
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 403 {
		t.Errorf("cross-origin: %d", resp.StatusCode)
	}
}

func TestChatModelCommandAndConversationAgent(t *testing.T) {
	f := newChFix(t, nil)
	cid := f.newConv(map[string]any{"agent_id": 2})
	evs := f.send(map[string]any{"conversation_id": cid, "text": "/model"}, nil)
	if len(evs) != 1 || evs[0]["t"] != "text" {
		t.Fatalf("events %v", evs)
	}
	want := "Current default model: **fake**\n\nChoose with `/model <name>`:\n- **fake** (local): The fake.\n- **gone** (local, not set up): Unset."
	if evs[0]["v"] != want {
		t.Errorf("listing %q", evs[0]["v"])
	}
	evs = f.send(map[string]any{"conversation_id": cid, "text": "/model gone"}, nil)
	if !strings.HasPrefix(evs[0]["v"].(string), "Can't use `gone`: model alias 'gone' needs DIXIE_TEST_UNSET_VAR") {
		t.Errorf("unavailable %q", evs[0]["v"])
	}
	evs = f.send(map[string]any{"conversation_id": cid, "text": "/model openai/other"}, nil)
	if evs[0]["v"] != "Default model set to **openai/other** (`openai/other`). The terminal picks this up when it next starts (or use `/model` there)." {
		t.Errorf("set %q", evs[0]["v"])
	}
	var v string
	f.pool.QueryRow(context.Background(), "SELECT value FROM settings WHERE key='default_model'").Scan(&v)
	if v != "openai/other" || len(f.rows(cid)) != 0 {
		t.Errorf("setting %q, rows %v", v, f.rows(cid))
	}
	// the conversation's own agent (with its own model) answers
	evs = f.send(map[string]any{"conversation_id": cid, "text": "hello"}, nil)
	if evs[0]["agent"] != "Scribe Two" || evs[0]["model"] != "fake→openai/fake-model" || evs[0]["note"] != "" {
		t.Errorf("meta %v", evs[0])
	}
	// a conversation model override
	f.json("POST", "/chat/update", map[string]any{"id": cid, "agent_id": nil, "model": "fake"})
	evs = f.send(map[string]any{"conversation_id": cid, "text": "again"}, nil)
	if evs[0]["agent"] != "Curator" || evs[0]["model"] != "fake→openai/fake-model" {
		t.Errorf("meta %v", evs[0])
	}
	// no agents at all
	f.pool.Exec(context.Background(), "DELETE FROM agents")
	evs = f.send(map[string]any{"conversation_id": cid, "text": "hi"}, nil)
	if len(evs) != 1 || evs[0]["v"] != "No agent is set up. Create one in the terminal's Agents tab." {
		t.Errorf("no agent %v", evs)
	}
}

func TestChatAskPanelAndMentions(t *testing.T) {
	f := newChFix(t, nil)
	cid := f.newConv(map[string]any{"doc_id": 1})
	c := f.json("GET", fmt.Sprintf("/chat/c/%d", cid), nil).(map[string]any)
	if c["title"] != "📖 The Book" || c["document_id"].(float64) != 1 {
		t.Errorf("conv %v", c)
	}
	evs := f.send(map[string]any{"conversation_id": cid, "text": `tool:search_knowledge {"query": "lights"}`,
		"doc": map[string]any{"id": 1, "page": 1}}, nil)
	if got := chKinds(evs); got != "meta ctx think text saved call result text text saved final" {
		t.Fatalf("events %q", got)
	}
	call := f.bridge.got()[0]
	if strings.Join(call.Tools, ",") != "read_document,search_knowledge" || fmt.Sprint(call.LibraryDocuments) != "[1]" ||
		call.LibraryScope == nil || len(call.LibraryScope) != 0 {
		t.Errorf("ask panel bridge call %+v", call)
	}
	sys := lastSystem(f)
	for _, want := range []string{`The user is reading document 1: "The Book" (Ann Author, 1999), 2 page(s), in Books.`,
		"The page on screen is p. 12 (page index 1):\n<page>\nThe lights   were seen", "read_pages(document_id=1, start=<page number>)"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lacks %q:\n%s", want, sys)
		}
	}
	f.send(map[string]any{"conversation_id": cid, "text": "and the collection?", "doc": map[string]any{"id": 1, "scope": "collection"}}, nil)
	if sys := lastSystem(f); !strings.Contains(sys, `the whole collection "Books" (2 documents)`) || strings.Contains(sys, "<page>") {
		t.Errorf("collection note:\n%s", sys)
	}
	evs = f.send(map[string]any{"conversation_id": cid, "text": "x", "doc": map[string]any{"id": 77}}, nil)
	if len(evs) != 1 || evs[0]["v"] != "No document 77." {
		t.Errorf("no doc %v", evs)
	}
	d := f.json("GET", "/doc/1/chat", nil).(map[string]any)
	if int64(d["id"].(float64)) != cid || len(d["messages"].([]any)) != 6 {
		t.Errorf("doc chat %v", d)
	}
	if d := f.json("GET", "/doc/2/chat", nil).(map[string]any); d["id"] != nil || len(d["messages"].([]any)) != 0 {
		t.Errorf("no doc chat %v", d)
	}
	// keep an answer as a note on the page
	n := f.json("POST", "/doc/1/note", map[string]any{"page": 1, "question": "What?", "answer": " Lights. ", "model": "fake"}).(map[string]any)
	var quote, note, by string
	var tags []string
	f.pool.QueryRow(context.Background(), "SELECT quote, note, tags, created_by FROM annotations WHERE id=$1", int64(n["id"].(float64))).Scan(&quote, &note, &tags, &by)
	if quote != "What?" || !strings.HasPrefix(note, "Lights.\n\n(Ask panel, fake, ") || fmt.Sprint(tags) != "[ask]" || by != "ask panel" {
		t.Errorf("note %q %q %v %q", quote, note, tags, by)
	}
	if r := f.do("POST", "/doc/1/note", map[string]any{"page": 9, "answer": "x"}); r.Code != 404 {
		t.Errorf("no page: %d", r.Code)
	}
	// mentions are spelled out in the system prompt
	cid2 := f.newConv(nil)
	f.send(map[string]any{"conversation_id": cid2, "text": "see @[doc 1: The Book] and @[entity 5: Rendlesham], @[doc 99] @[incident 3]"}, nil)
	sys = lastSystem(f)
	for _, want := range []string{chMentionPreface,
		`- @[doc 1] is document 1: "The Book" (Ann Author, 1999), 2 page(s), in Books. Read it with read_pages(document_id=1, start=1)`,
		"- @[entity 5] is graph entity 5:\n<entity>\nRendlesham [place] (entity 5)\naka RAF Woodbridge\nA forest.\nn: 3 · country: UK\n\n1 links\n  ←visited— Halt (person, entity 6, rel 1) [1980] (p=0.80)\n\nevidence\n  doc 1 The Book p. 12 \"The lights were seen\"\n</entity>",
		"- @[doc 99]: no such document.\n- @[incident 3]: no such incident."} {
		if !strings.Contains(sys, want) {
			t.Errorf("mentions lack %q:\n%s", want, sys)
		}
	}
}

func TestChatPagesAndJSON(t *testing.T) {
	f := newChFix(t, nil)
	r := f.do("GET", "/chat", nil)
	if r.Code != 200 || !strings.Contains(r.Body, "<title>Chat · Test College</title>") || !strings.Contains(r.Body, `const CFG = {"token": "tok", "home": "console", "initial": "T", "agents": [{"id": 1, "name": "Curator", "slug": "curator", "model": null, "desc": "You keep the record."}`) ||
		strings.Contains(r.Body, "__CFG__") || strings.Contains(r.Body, "__TOPBAR__") {
		t.Errorf("page %d %s", r.Code, chSlice(r.Body, 0, 300))
	}
	if r := f.do("GET", "/chat", nil); !strings.Contains(r.Body, `"slug": "scribe-two", "model": "fake", "desc": "Writes notes"}], "models": [{"alias": "fake", "desc": "The fake.", "ok": true}, {"alias": "gone", "desc": "Unset.", "ok": false}], "agent_id": 1, "agent": "Curator", "default_model": "fake"}`) {
		t.Errorf("page cfg: %s", r.Body[strings.Index(r.Body, "const CFG"):][:600])
	}
	a := f.newConv(map[string]any{"title": "  Alpha  "})
	b := f.newConv(map[string]any{"agent_id": 2, "model": "fake"})
	f.send(map[string]any{"conversation_id": a, "text": "about the lights_over the base"}, nil)
	f.json("POST", "/chat/update", map[string]any{"id": b, "pinned": true, "title": "  Beta \n two "})
	list := f.json("GET", "/chat/list", nil).([]any)
	if len(list) != 2 || list[0].(map[string]any)["title"] != "Beta two" || list[1].(map[string]any)["title"] != "Alpha" {
		t.Fatalf("list %v", list)
	}
	l1 := list[1].(map[string]any)
	if l1["n"].(float64) != 2 || l1["last_user"] != "about the lights_over the base" || l1["agent_id"].(float64) != 1 || l1["own_agent"] != nil {
		t.Errorf("list row %v", l1)
	}
	hits := f.json("GET", "/chat/list?q=lights_over", nil).([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["match"] == nil {
		t.Errorf("search %v", hits)
	}
	if hits := f.json("GET", "/chat/list?q=lights%25over", nil).([]any); len(hits) != 0 {
		t.Errorf("escaped search %v", hits)
	}
	if mine := f.json("GET", "/chat/list?agent=2", nil).([]any); len(mine) != 1 {
		t.Errorf("agent filter %v", mine)
	}
	if r := f.do("GET", "/chat/list?agent=x", nil); r.Code != 400 {
		t.Errorf("bad agent %d", r.Code)
	}
	// update errors
	for _, c := range []struct {
		body map[string]any
		code int
	}{{map[string]any{"id": a, "agent_id": 99}, 404}, {map[string]any{"id": a, "model": "nope"}, 404}, {map[string]any{"id": a}, 400},
		{map[string]any{"id": a, "title": " "}, 400}, {map[string]any{"id": a, "pinned": "yes"}, 400}, {map[string]any{"id": 999, "pinned": true}, 404}} {
		if r := f.do("POST", "/chat/update", c.body); r.Code != c.code {
			t.Errorf("update %v: %d %s", c.body, r.Code, r.Body)
		}
	}
	u := f.json("POST", "/chat/update", map[string]any{"id": a, "model": "FAKE"}).(map[string]any)
	if u["model"] != "FAKE" || u["pinned"] != false || u["updated_at"] == nil {
		t.Errorf("update %v", u)
	}
	// feedback
	var ans int64
	f.pool.QueryRow(context.Background(), "SELECT id FROM messages WHERE conversation_id=$1 AND role='assistant'", a).Scan(&ans)
	f.json("POST", "/chat/feedback", map[string]any{"message_id": ans, "value": -1})
	c := f.json("GET", fmt.Sprintf("/chat/c/%d", a), nil).(map[string]any)
	if c["messages"].([]any)[1].(map[string]any)["feedback"].(float64) != -1 {
		t.Errorf("feedback %v", c["messages"])
	}
	f.json("POST", "/chat/feedback", map[string]any{"message_id": ans, "value": 0})
	if r := f.do("POST", "/chat/feedback", map[string]any{"message_id": ans, "value": 2}); r.Code != 400 {
		t.Errorf("value 2: %d", r.Code)
	}
	if r := f.do("POST", "/chat/feedback", map[string]any{"message_id": ans - 1, "value": 1}); r.Code != 404 {
		t.Errorf("feedback on a prompt: %d", r.Code)
	}
	// mentions, sources, todos
	ms := f.json("GET", "/chat/mentions?q=rend", nil).([]any)
	if len(ms) != 1 || ms[0].(map[string]any)["sub"] != "place · 1 links" {
		t.Errorf("mentions %v", ms)
	}
	if ms := f.json("GET", "/chat/mentions?q=book", nil).([]any); len(ms) != 1 || ms[0].(map[string]any)["sub"] != "Ann Author · Books" {
		t.Errorf("doc mentions %v", ms)
	}
	refs := url.QueryEscape(`[{"doc": 1, "page": "12", "quote": "were seen over the base"}, {"doc": 1, "page": "i"}, {"doc": 5, "page": "1"}, "x", {"doc": "y"}]`)
	src := f.json("GET", "/chat/sources?refs="+refs, nil).([]any)
	if len(src) != 3 {
		t.Fatalf("sources %v", src)
	}
	if s0 := src[0].(map[string]any); s0["found"] != true || s0["idx"].(float64) != 1 || s0["excerpt"] != "The lights were seen over the base at night by two guards.…" {
		t.Errorf("source 0 %v", s0)
	}
	if s1 := src[1].(map[string]any); s1["found"] != false || s1["excerpt"] != "Front matter." {
		t.Errorf("source 1 %v", s1)
	}
	if s2 := src[2].(map[string]any); s2["title"] != nil || s2["idx"] != nil {
		t.Errorf("source 2 %v", s2)
	}
	if r := f.do("GET", "/chat/sources?refs={}", nil); r.Code != 400 {
		t.Errorf("refs object: %d", r.Code)
	}
	todos := f.json("GET", "/chat/todos", nil).([]any)
	if len(todos) != 2 || todos[0].(map[string]any)["title"] != "Busy" || todos[1].(map[string]any)["agent"] != "Curator" {
		t.Errorf("todos %v", todos)
	}
	// delete: with the side thread; a running conversation is refused
	f.send(map[string]any{"side_of": a, "text": "side"}, nil)
	if r := f.do("POST", "/chat/delete", map[string]any{"ids": []any{a, "x"}}); r.Code != 400 {
		t.Errorf("bad ids: %d", r.Code)
	}
	if del := f.json("POST", "/chat/delete", map[string]any{"ids": []any{a, a}}).(map[string]any); fmt.Sprint(del["deleted"]) != fmt.Sprintf("[%d]", a) {
		t.Errorf("deleted %v", del)
	}
	if r := f.do("POST", "/chat/delete", map[string]any{"ids": []any{}}); r.Code != 400 {
		t.Errorf("no ids: %d", r.Code)
	}
	got := f.json("POST", "/chat/delete", map[string]any{"ids": []any{a}}).(map[string]any)
	if fmt.Sprint(got["deleted"]) != "[]" {
		t.Errorf("deleted twice %v", got)
	}
	var n int
	f.pool.QueryRow(context.Background(), "SELECT count(*) FROM conversations WHERE id=$1 OR parent_id=$1", a).Scan(&n)
	if n != 0 {
		t.Errorf("%d left", n)
	}
	// unknown paths are 404, other methods 405 (no Python behind it any more)
	if r := f.do("GET", "/chat/nothing", nil); r.Code != 404 {
		t.Errorf("unknown path: %d %s", r.Code, r.Body)
	}
	if r := f.do("GET", "/chat/send", nil); r.Code != 404 {
		t.Errorf("GET send: %d %s", r.Code, r.Body)
	}
	if r := f.do("PUT", "/chat/list", nil); r.Code != 405 {
		t.Errorf("PUT list: %d %s", r.Code, r.Body)
	}
	if r := f.do("GET", "/doc/1/chatx", nil); r.Code != 404 {
		t.Errorf("doc path: %d %s", r.Code, r.Body)
	}
}

func TestChatDeleteRefusesRunning(t *testing.T) {
	f := newChFix(t, nil)
	cid := f.newConv(nil)
	done := make(chan bool)
	go func() { f.send(map[string]any{"conversation_id": cid, "text": "slow"}, nil); done <- true }()
	for !f.srv.chat().running(cid) {
		time.Sleep(10 * time.Millisecond)
	}
	if r := f.do("POST", "/chat/delete", map[string]any{"ids": []any{cid}}); r.Code != 409 ||
		!strings.Contains(r.Body, fmt.Sprintf("a reply is still being written in conversation %d", cid)) {
		t.Errorf("delete running: %d %s", r.Code, r.Body)
	}
	<-done
}

func TestAgentRunJob(t *testing.T) {
	f := newChFix(t, nil)
	ctx := context.Background()
	var tid int64
	f.pool.QueryRow(ctx, `INSERT INTO agent_triggers(agent_id, name, kind, event, message) VALUES(2, 'news sightings', 'event',
		'news_sighting', 'Check {count}: {events}') RETURNING id`).Scan(&tid)
	f.pool.Exec(ctx, "UPDATE agents SET tools='{read_document,write_file}' WHERE id=2")
	// the real turn: write_file needs approval and nobody is there
	f.llm.reply = func(msgs []map[string]any) chReply {
		if msgs[len(msgs)-1]["role"] == "tool" {
			return chReply{text: []string{"Two new reports; one matches Rendlesham."}}
		}
		return chReply{calls: [][2]string{{"write_file", `{"path": "x"}`}}}
	}
	res, err := f.srv.AgentRunJob(ctx, json.RawMessage(fmt.Sprintf(`{"trigger_id": %d, "agent_id": 2, "events": ["item A", "item B"], "reason": "News reports a sighting"}`, tid)))
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["summary"] != "Scribe Two: Two new reports; one matches Rendlesham. — refused (needs approval): write_file" ||
		m["tool_calls"] != 1 || fmt.Sprint(m["refused"]) != "[write_file]" || m["events"] != 2 {
		t.Errorf("result %v", m)
	}
	cid := m["conversation_id"].(int64)
	rows := f.rows(cid)
	if len(rows) != 3 || !strings.HasPrefix(rows[0].Content, "[Automatic run · trigger “news sightings”]\n\nCheck 2: - item A\n- item B") ||
		!strings.Contains(rows[1].Content, agent.DeniedText) {
		t.Errorf("rows %+v", rows)
	}
	var title string
	var aid, linked int64
	f.pool.QueryRow(ctx, "SELECT title, agent_id FROM conversations WHERE id=$1", cid).Scan(&title, &aid)
	f.pool.QueryRow(ctx, "SELECT conversation_id FROM agent_triggers WHERE id=$1", tid).Scan(&linked)
	if title != "⚡ news sightings" || aid != 2 || linked != cid {
		t.Errorf("conversation %q %d %d", title, aid, linked)
	}
	// one conversation for every run of a thread trigger; the default message for an empty one
	f.pool.Exec(ctx, "UPDATE agent_triggers SET message='', allow_approval_tools=true WHERE id=$1", tid)
	res2, err := f.srv.AgentRunJob(ctx, json.RawMessage(fmt.Sprintf(`{"trigger_id": %d, "events": [], "reason": "x"}`, tid)))
	if err != nil {
		t.Fatal(err)
	}
	if m2 := res2.(map[string]any); m2["conversation_id"] != cid || fmt.Sprint(m2["refused"]) != "[]" {
		t.Errorf("second run %v", m2)
	}
	rows = f.rows(cid)
	if !strings.Contains(rows[3].Content, "The trigger \"news sightings\" fired: x.\n\n- (no items: a scheduled run)") {
		t.Errorf("default message %q", rows[3].Content)
	}
	// a turn that only fails fails the job
	old := chatTriggerRun
	defer func() { chatTriggerRun = old }()
	chatTriggerRun = func(s *Server, ctx context.Context, cid int64, text string, turn *chatTurn, approve agent.ApproveFunc) error {
		turn.emit(ev("error", "v", "provider down"))
		return nil
	}
	if _, err := f.srv.AgentRunJob(ctx, json.RawMessage(fmt.Sprintf(`{"trigger_id": %d}`, tid))); err == nil || err.Error() != "provider down" {
		t.Errorf("error %v", err)
	}
	if _, err := f.srv.AgentRunJob(ctx, json.RawMessage(`{"trigger_id": 999}`)); err == nil || err.Error() != "trigger 999 no longer exists" {
		t.Errorf("missing trigger %v", err)
	}
	// a 'new' trigger opens a conversation each run, with the time in its title
	f.pool.Exec(ctx, "UPDATE agent_triggers SET conversation_mode='new' WHERE id=$1", tid)
	chatTriggerRun = old
	res3, _ := f.srv.AgentRunJob(ctx, json.RawMessage(fmt.Sprintf(`{"trigger_id": %d}`, tid)))
	f.pool.QueryRow(ctx, "SELECT title FROM conversations WHERE id=$1", res3.(map[string]any)["conversation_id"]).Scan(&title)
	if res3.(map[string]any)["conversation_id"] == cid || !strings.HasPrefix(title, "⚡ news sightings · ") {
		t.Errorf("new mode %v %q", res3, title)
	}
}

func TestChatHelpers(t *testing.T) {
	if got := chAgentBlurb("  You are the Curator.  You keep it.", 140); got != "You are the Curator." {
		t.Errorf("blurb %q", got)
	}
	if got := chAgentBlurb(strings.Repeat("word ", 40), 20); got != "word word word word…" {
		t.Errorf("long blurb %q", got)
	}
	if got := chSnippet(strings.Repeat("a ", 100)+"needle"+strings.Repeat(" b", 100), "NEEDLE", 20); got != "…a a a a a needle b b…" {
		t.Errorf("snippet %q", got)
	}
	if got := chDumps(grObj{{"t", "text"}, {"v", "é—\U0001F600"}}); got != `{"t": "text", "v": "\u00e9\u2014\ud83d\ude00"}` {
		t.Errorf("dumps %s", got)
	}
	o, _ := agent.PreviewArgs(`{"b": [1, {"c": null}], "a": {}, "f": 1.50}`)
	if got := chIndent1(o); got != "{\n \"b\": [\n  1,\n  {\n   \"c\": null\n  }\n ],\n \"a\": {},\n \"f\": 1.5\n}" {
		t.Errorf("indent %s", got)
	}
	msgs := make([]chMsg, 0, 40)
	for i := 0; i < 34; i++ {
		role := []string{"user", "assistant", "assistant", "tool"}[i%4]
		msgs = append(msgs, chMsg{ID: int64(i), Role: role, Content: fmt.Sprint(i)})
	}
	if n := chTrimmed(msgs); n != 3 {
		t.Errorf("trimmed %d", n)
	}
	h := chHistoryFrom(msgs)
	if len(h) != 16 || h[1].Content != "5\n\n6" {
		t.Errorf("history %d %v", len(h), h[:2])
	}
}
