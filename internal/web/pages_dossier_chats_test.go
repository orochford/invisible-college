package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	_ "dixie/internal/clijobs" // installs dossierchat.Refresh (the files and the library copy)
	"dixie/internal/db"
	"dixie/internal/dossierchat"
	"dixie/internal/sourcecheck"
	"dixie/internal/testdb"
	"dixie/migrations"
)

// dcModels embeds every text as the same unit vector (the dimension the test databases are migrated with).
type dcModels struct{}

func (dcModels) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, 1024)
		v[i%1024] = 1
		out[i] = v
	}
	return out, nil
}
func (dcModels) Rerank(_ context.Context, _, _ string, p []string) ([]float64, error) {
	return make([]float64, len(p)), nil
}

// dcPageTransport serves the web page an answer links to (the source checker fetches nothing else in tests).
func dcPageTransport(_ context.Context, u string, _ float64, _ int) (sourcecheck.Response, error) {
	if u != "https://example.org/bb/8766" {
		return sourcecheck.Response{}, &sourcecheck.TransportError{Name: "ConnectError", Msg: "no network in tests"}
	}
	st := 200
	page := "<html><head><title>Blue Book case file 8766</title></head><body><article><h1>Blue Book case file 8766</h1><p>" +
		dcCard + "</p></article></body></html>"
	return sourcecheck.Response{Status: &st, FinalURL: u, HTML: &page, ContentType: "text/html; charset=utf-8"}, nil
}

type dcFix struct {
	t    *testing.T
	pool *pgxpool.Pool
	srv  *Server
	ts   *httptest.Server
	ws   string
}

const dcPage = "On April 24, 1964 police officer Lonnie Zamora saw a shiny object land near Socorro. He reported two small " +
	"figures in white coveralls beside it. The Air Force investigator Hector Quintanilla called it the best documented case."

// the record card's text, as stored and as the web page serves it (long enough for the source checker's quality bar)
const dcCard = "PROJECT 10073 RECORD CARD. Socorro, New Mexico. 24 April 1964. Conclusion: Unidentified. Witness: Patrolman L. Zamora, " +
	"the witness of the landing, a police officer of the city of Socorro. The file holds the officer statement, a sketch of the " +
	"object with its insignia, the notes of the investigation by the Air Force, the interviews with residents who saw a flame, " +
	"the soil samples taken at the site and the measurements of four depressions where the legs of the object rested. The case " +
	"was reviewed again in 1965 and the conclusion was kept. Copies went to the Air Defense Command and to the base at Kirtland " +
	"near Albuquerque, where the samples were examined. No radar returns were found for the time of the sighting."

const dcBase = "# Dossier: Socorro, 1964\n\nGenerated text with [a report](/doc/1?p=0).\n"

func newDcFix(t *testing.T, seed bool) *dcFix {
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
	qs := []string{"INSERT INTO settings(key, value) VALUES('web_token', 'tok')"}
	if seed {
		qs = append(qs,
			"INSERT INTO agents(id, name, model, system_prompt) VALUES (1, 'Dixie', 'fake', 'You answer.')",
			"INSERT INTO documents(id, title, source) VALUES (1, 'The Socorro Landing', 'book:socorro')",
			"INSERT INTO documents(id, title, source, url) VALUES (2, 'Blue Book case file 8766', 'bb:8766', 'https://example.org/bb/8766')",
			"INSERT INTO doc_pages(document_id, idx, label, text) VALUES (1, 0, '12', '"+dcPage+"'), (2, 0, '1', "+
				"'"+dcCard+"')",
			"SELECT setval('documents_id_seq', 50)",
			"INSERT INTO conversations(id, title) VALUES (1, 'Socorro questions')",
			`INSERT INTO messages(id, conversation_id, role, content, agent_id, model) VALUES
				(1, 1, 'user', 'What did Lonnie Zamora see at Socorro?', NULL, NULL),
				(2, 1, 'reasoning', 'Look it up.', 1, 'fake'),
				(3, 1, 'assistant', 'He saw “a shiny object land near Socorro” in April 1964 [doc 1 p. 12].', 1, 'fake'),
				(4, 1, 'tool', '✓ **search_knowledge(query=Socorro)**', 1, 'fake'),
				(5, 1, 'assistant', 'The Air Force file names Hector Quintanilla and Roswell [doc 1 p. 12]. See also [the record card](https://example.org/bb/8766) that lists Patrolman Zamora as the witness of the landing.', 1, 'fake'),
				(6, 1, 'user', 'And the sky?', NULL, NULL),
				(7, 1, 'assistant', 'Venus was bright that evening [doc 9 p. 1].', 1, 'fake')`,
			"SELECT setval('messages_id_seq', 50)", "SELECT setval('conversations_id_seq', 50)")
	}
	for _, q := range qs {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	f := &dcFix{t: t, pool: pool, ws: t.TempDir()}
	if seed {
		d := filepath.Join(f.ws, "dossiers")
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "socorro-1964.md"), []byte(dcBase), 0o644)
		os.WriteFile(filepath.Join(d, "socorro-1964.json"), []byte("{\n \"query\": \"e:1\",\n \"label\": \"Socorro, 1964\",\n \"reports\": 3,\n"+
			" \"made\": \"2026-11-07 22:02\",\n \"check\": {\n  \"verified\": 2\n },\n \"dropped\": 0\n}"), 0o644)
	}
	f.srv = New(pool, "Test", "test", "")
	f.srv.Profile = ProfileInfo{Name: "area", Conversation: "console", Workspace: f.ws}
	f.srv.SetChat(ChatOptions{Models: dcModels{}})
	f.ts = httptest.NewServer(f.srv)
	t.Cleanup(f.ts.Close)
	return f
}

func (f *dcFix) req(method, path string, body any, hdr map[string]string) (int, string) {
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
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (f *dcFix) ok(method, path string, body any) map[string]any {
	f.t.Helper()
	code, b := f.req(method, path, body, nil)
	if code != 200 {
		f.t.Fatalf("%s %s: %d %s", method, path, code, b)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(b), &m); err != nil {
		f.t.Fatalf("%s: %s", path, b)
	}
	return m
}

func (f *dcFix) file(name string) string {
	b, err := os.ReadFile(filepath.Join(f.ws, "dossiers", name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

// the library copy: its title, page text and number of chunks
func (f *dcFix) libDoc(slug string) (string, string, int) {
	var title, text string
	var n int
	err := f.pool.QueryRow(context.Background(), `SELECT d.title, p.text, (SELECT count(*) FROM chunks c WHERE c.document_id=d.id)
		FROM documents d JOIN doc_pages p ON p.document_id=d.id JOIN collections k ON k.id=d.collection_id
		WHERE d.source=$1 AND k.name='Dossiers'`, "dossier:"+slug).Scan(&title, &text, &n)
	if err != nil {
		f.t.Fatalf("library copy of %s: %v", slug, err)
	}
	return title, text, n
}

func TestDossierChats(t *testing.T) {
	old := dcCheckOpts
	dcCheckOpts = func(s *Server) dossierchat.CheckOpts {
		h := sourcecheck.NewDixieHost(s.Pool, s.dcSite())
		h.Guard = func(context.Context, string) (bool, string) { return true, "" }
		h.Transport = dcPageTransport
		return dossierchat.CheckOpts{Site: s.dcSite(), Host: h}
	}
	t.Cleanup(func() { dcCheckOpts = old })
	ctx := context.Background()
	f := newDcFix(t, true)

	// the picker
	m := f.ok("GET", "/dossier/chats/find", nil)
	if l := m["dossiers"].([]any); len(l) != 1 || l[0].(map[string]any)["slug"] != "socorro-1964" || l[0].(map[string]any)["chats"] != 0.0 {
		t.Fatalf("find: %v", m)
	}
	if l := f.ok("GET", "/dossier/chats/find?q=nowhere", nil)["dossiers"].([]any); len(l) != 0 {
		t.Errorf("find nowhere: %v", l)
	}

	// one answer, from its second segment's message
	m = f.ok("POST", "/dossier/chats/add", map[string]any{"message_id": 5, "slug": "socorro-1964", "note": "  Ask the police. "})
	if m["slug"] != "socorro-1964" || m["label"] != "Socorro, 1964" || m["created"] != false || m["url"] != "/dossier/view/socorro-1964#chats" ||
		m["warning"] != nil {
		t.Fatalf("add: %v", m)
	}
	id := int64(m["ids"].([]any)[0].(float64))
	a, err := dossierchat.Get(ctx, f.pool, id)
	if err != nil || a == nil {
		t.Fatal(err)
	}
	if a.Question != "What did Lonnie Zamora see at Socorro?" || !strings.HasPrefix(a.Answer, "He saw “a shiny") ||
		!strings.Contains(a.Answer, "].\n\nThe Air Force") || a.Agent != "Dixie" || a.Model != "fake" || a.Note != "Ask the police." ||
		a.AddedBy != "you" || *a.ConversationID != 1 || len(a.MessageIDs) != 3 || a.MessageIDs[0] != 1 || a.MessageIDs[2] != 5 {
		t.Fatalf("frozen copy: %+v", a)
	}
	verdicts := map[string]string{}
	for _, c := range a.Citations {
		verdicts[c.Ref] = c.Verdict
		t.Logf("%s %s %s: %s (%s)", c.Ref, c.Href, c.Claim, c.Verdict, c.Why)
	}
	if len(a.Citations) != 3 || verdicts["D1"] != "verified" || verdicts["D2"] != "mismatch" || verdicts["L1"] != "verified" {
		t.Fatalf("checks: %v", verdicts)
	}
	if !strings.Contains(a.Citations[1].Why, "Roswell") {
		t.Errorf("D2 why: %q", a.Citations[1].Why)
	}

	// the exports, rewritten without a build
	md := f.file("socorro-1964.md")
	if !strings.HasPrefix(md, dcBase+"\n## From research chats\n") {
		t.Fatalf("md:\n%s", md)
	}
	mustContain(t, "md", md, "### What did Lonnie Zamora see at Socorro?", "_2026-", " · Dixie · [the conversation](/chat?c=1&m=5)_",
		"He saw “a shiny object land near Socorro” in April 1964 [doc 1 p. 12](/doc/1?label=12).",
		"- [doc 1 p. 12](/doc/1?label=12): verified (the quoted words are on doc 1 p. 12)",
		"- [the record card](https://example.org/bb/8766): verified", "**Note:** Ask the police.")
	html := f.file("socorro-1964.html")
	mustContain(t, "html", html, "<title>Dossier: Socorro, 1964</title>", "<h2>From research chats</h2>",
		`<a href="/doc/1?label=12">doc 1 p. 12</a>`, "<b>Note:</b> Ask the police.")
	js := f.file("socorro-1964.json")
	var meta map[string]any
	if err := json.Unmarshal([]byte(js), &meta); err != nil {
		t.Fatal(err)
	}
	chats := meta["chats"].([]any)
	if len(chats) != 1 || meta["label"] != "Socorro, 1964" || meta["reports"] != 3.0 || strings.Index(js, `"chats"`) < strings.Index(js, `"dropped"`) {
		t.Fatalf("json: %s", js)
	}
	c0 := chats[0].(map[string]any)
	if c0["question"] != a.Question || c0["note"] != "Ask the police." || c0["citations"].([]any)[1].(map[string]any)["verdict"] != "mismatch" {
		t.Errorf("json chat: %v", c0)
	}
	title, text, chunks := f.libDoc("socorro-1964")
	if title != "Dossier: Socorro, 1964" || !strings.Contains(text, "## From research chats") || !strings.Contains(text, "Hector Quintanilla") || chunks == 0 {
		t.Errorf("library copy: %q %d\n%s", title, chunks, text)
	}

	// the view: the generated part, then one card
	code, view := f.req("GET", "/dossier/view/socorro-1964", nil, nil)
	if code != 200 {
		t.Fatalf("view: %d", code)
	}
	mustContain(t, "view", view, "<h1>Dossier: Socorro, 1964</h1>", `<a href="/doc/1?p=0&amp;t=tok">a report</a>`,
		`<h2 id="chats-h">From research chats</h2>`, `<article class="card chat" id="chat-1" data-id="1">`,
		`<span class="pill info">Dixie</span>`, `<h3 class="q">What did Lonnie Zamora see at Socorro?</h3>`,
		`in April 1964 <a href="/doc/1?label=12&amp;t=tok">doc 1 p. 12</a>.</p>`,
		`<span class="pill dot ok" title="the quoted words are on doc 1 p. 12">verified</span> <a href="/doc/1?label=12&amp;t=tok">doc 1 p. 12</a>`,
		`<span class="pill dot bad" title="not on doc 1 p. 12: Roswell">mismatch</span>`,
		`<a href="https://example.org/bb/8766" rel="noreferrer" target="_blank">the record card</a>`,
		`<p class="ntext">Ask the police.</p>`, `<a class="btn ghost" href="/chat?c=1&amp;m=5&amp;t=tok" title="Open the conversation this answer came from">Open in chat</a>`,
		`data-act="remove" title="Take this answer out of the dossier; the conversation stays in Chat">Remove</button>`, `id="dcconfirm"`)
	if strings.Count(view, "From research chats") != 1 {
		t.Error("the file's own section is not shown as well as the cards")
	}
	if _, idx := f.req("GET", "/dossier", nil, nil); !strings.Contains(idx, `#chats" title="answers filed from the chat">1 from chats</a>`) {
		t.Error("index: no chats count")
	}

	// edit the note
	if m := f.ok("POST", "/dossier/chats/note", map[string]any{"id": id, "note": "Ask the Socorro police."}); m["slug"] != "socorro-1964" || m["warning"] != nil {
		t.Fatalf("note: %v", m)
	}
	mustContain(t, "md after the note", f.file("socorro-1964.md"), "**Note:** Ask the Socorro police.")
	_, view = f.req("GET", "/dossier/view/socorro-1964", nil, nil)
	mustContain(t, "view after the note", view, `<p class="ntext">Ask the Socorro police.</p>`)

	// a whole conversation into a new dossier from chats
	m = f.ok("POST", "/dossier/chats/add", map[string]any{"conversation_id": 1, "new_title": "Socorro: chats"})
	if m["slug"] != "socorro-chats" || m["created"] != true || len(m["ids"].([]any)) != 2 || m["label"] != "Socorro: chats" {
		t.Fatalf("add conversation: %v", m)
	}
	cmd := f.file("socorro-chats.md")
	if !strings.HasPrefix(cmd, "# Dossier: Socorro: chats\n\nA dossier made from research chats on ") {
		t.Errorf("chat-only md:\n%s", cmd)
	}
	mustContain(t, "chat-only md", cmd, "### What did Lonnie Zamora see at Socorro?", "### And the sky?",
		"- [doc 9 p. 1](/doc/9?label=1): unchecked (the library has no doc 9)")
	_, idx := f.req("GET", "/dossier", nil, nil)
	mustContain(t, "index", idx, `>Socorro: chats</a></td><td class="n"><span class="k">—</span></td>`, `no case part</span>`, `2 from chats</a>`)
	_, view = f.req("GET", "/dossier/view/socorro-chats", nil, nil)
	mustContain(t, "chat-only view", view, "<h1>Dossier: Socorro: chats</h1>", `<span class="pill dot muted" title="the library has no doc 9">unchecked</span>`,
		`/chat?c=1&amp;m=7&amp;t=tok`)
	if l := f.ok("GET", "/dossier/chats/find?q=chats", nil)["dossiers"].([]any); len(l) != 1 || l[0].(map[string]any)["chat_only"] != true {
		t.Errorf("find chats: %v", l)
	}

	// remove: the files are the build's again
	if m := f.ok("POST", "/dossier/chats/remove", map[string]any{"id": id}); m["slug"] != "socorro-1964" {
		t.Fatalf("remove: %v", m)
	}
	if md := f.file("socorro-1964.md"); md != dcBase {
		t.Errorf("md after remove:\n%q", md)
	}
	if js := f.file("socorro-1964.json"); strings.Contains(js, "chats") || !strings.Contains(js, `"dropped": 0`) {
		t.Errorf("json after remove: %s", js)
	}
	if _, text, _ := f.libDoc("socorro-1964"); strings.Contains(text, "research chats") {
		t.Error("library copy still has the section")
	}
	if _, view := f.req("GET", "/dossier/view/socorro-1964", nil, nil); strings.Contains(view, "From research chats") {
		t.Error("view still has the section")
	}

	// the guard and the errors
	before := 0
	f.pool.QueryRow(ctx, "SELECT count(*) FROM dossier_attachments").Scan(&before)
	add := map[string]any{"message_id": 3, "slug": "socorro-1964"}
	for _, h := range []map[string]string{{"Origin": "", "Referer": ""}, {"Origin": "http://evil.example"}, {"Content-Type": "text/plain"}} {
		if code, _ := f.req("POST", "/dossier/chats/add", add, h); code != 403 {
			t.Errorf("guard %v: %d", h, code)
		}
	}
	req, _ := http.NewRequest("POST", f.ts.URL+"/dossier/chats/remove?t=wrong", strings.NewReader(`{"id": 2}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", f.ts.URL)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode == 200 {
		t.Errorf("bad token: %v %v", resp, err)
	}
	for _, c := range []struct {
		body map[string]any
		code int
		msg  string
	}{{map[string]any{"message_id": 1, "slug": "socorro-1964"}, 400, "that message is not an answer"},
		{map[string]any{"message_id": 999, "slug": "socorro-1964"}, 400, "no message 999"},
		{map[string]any{"message_id": 3, "slug": "nope"}, 400, "no such dossier"},
		{map[string]any{"message_id": 3}, 400, "pick a dossier"},
		{map[string]any{"slug": "socorro-1964"}, 400, "say which answer"},
		{map[string]any{"message_id": 3, "new_title": "  "}, 400, "pick a dossier"}} {
		if code, b := f.req("POST", "/dossier/chats/add", c.body, nil); code != c.code || !strings.Contains(b, c.msg) {
			t.Errorf("%v: %d %s", c.body, code, b)
		}
	}
	if code, _ := f.req("POST", "/dossier/chats/remove", map[string]any{"id": 999}, nil); code != 404 {
		t.Errorf("remove 999: %d", code)
	}
	if code, _ := f.req("GET", "/dossier/chats/add", nil, nil); code != 405 {
		t.Errorf("GET add: %d", code)
	}
	if code, _ := f.req("GET", "/dossier/chats/other", nil, nil); code != 404 {
		t.Errorf("other: %d", code)
	}
	after := 0
	f.pool.QueryRow(ctx, "SELECT count(*) FROM dossier_attachments").Scan(&after)
	if after != before || after != 2 {
		t.Errorf("refused writes stored rows: %d -> %d", before, after)
	}

	// another research area: its own database and workspace
	g := newDcFix(t, false)
	if l := g.ok("GET", "/dossier/chats/find", nil)["dossiers"].([]any); len(l) != 0 {
		t.Errorf("area B sees A's dossiers: %v", l)
	}
	if code, _ := g.req("POST", "/dossier/chats/remove", map[string]any{"id": 2}, nil); code != 404 {
		t.Errorf("area B removed A's attachment: %d", code)
	}
	if code, _ := g.req("POST", "/dossier/chats/note", map[string]any{"id": 2, "note": "x"}, nil); code != 404 {
		t.Errorf("area B edited A's attachment: %d", code)
	}
	if code, b := g.req("POST", "/dossier/chats/add", map[string]any{"message_id": 5, "slug": "socorro-chats"}, nil); code != 400 {
		t.Errorf("area B added to A's dossier: %d %s", code, b)
	}
	if a, _ := dossierchat.Get(ctx, f.pool, 2); a == nil || a.Note != "" {
		t.Error("area A's attachment changed")
	}
}
