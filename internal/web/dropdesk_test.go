package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dixie/internal/agent"
	_ "dixie/internal/tools/dossiers" // add_to_dossier, the drop desk's tool
)

// dropFix is the chat fixture with the drop desk, its trigger, a watched page and two of its checks' documents.
// The catalog is Go's (add_to_dossier runs for real), the embeddings the dossier's library copy needs are fake.
func dropFix(t *testing.T, reply func([]map[string]any) chReply) (*chFix, int64) {
	t.Helper()
	f := newChFix(t, reply)
	ctx := context.Background()
	off := agent.Fallback{}
	f.srv.SetChat(ChatOptions{DefaultModel: "openai/default", Models: dcModels{}, Fallback: &off})
	for _, q := range []string{
		"INSERT INTO agents(id, name, model, system_prompt, temperature, use_rag, tools) VALUES(20, 'drop-desk', NULL, 'You write drop reports.', 0.2, false, '{add_to_dossier}')",
		"SELECT setval('collections_id_seq', 10)", "SELECT setval('documents_id_seq', 200)",
		"INSERT INTO feeds(id, name, url, collection) VALUES(5, 'pursue', 'https://www.war.gov/ufo/', 'PURSUE releases')",
		"INSERT INTO documents(id, title, source, kind) VALUES(101, 'PURSUE memo 101', 'x', 'pdf'), (102, 'Range clip 102', 'y', 'video')",
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES(101, 0, '1', 'The memo records two radar tracks over the range on 3 May.'), (101, 1, '2', 'Page two is withheld under b(1).'), (102, 0, '1', 'A white object crosses the frame.')",
	} {
		if _, err := f.pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	msg, err := SeedDropTrigger(ctx, f.pool)
	if err != nil || !strings.Contains(msg, "trigger added") {
		t.Fatalf("seed: %q %v", msg, err)
	}
	var tid int64
	f.pool.QueryRow(ctx, "SELECT id FROM agent_triggers WHERE agent_id=20 AND event='drop'").Scan(&tid)
	return f, tid
}

func (f *chFix) drop(imported int, docs string) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO feed_checks(feed_id, feed_name, collection, checked_at, links,
		new_links, downloaded, imported, document_ids, report) VALUES(5, 'pursue', 'PURSUE releases', '2026-11-30 12:00+00', 9,
		$1, $1, $1, $2, 'r')`, imported, docs); err != nil {
		f.t.Fatal(err)
	}
}

// The seed: the drop desk's trigger, switched on, on the event "drop", once (a deleted one stays deleted).
func TestSeedDropTrigger(t *testing.T) {
	f, tid := dropFix(t, nil)
	ctx := context.Background()
	tr, err := scanTrigger(f.pool.QueryRow(ctx, "SELECT "+triggerCols+" FROM agent_triggers WHERE id=$1", tid))
	if err != nil || !tr.Enabled || tr.Kind != "event" || *tr.Event != "drop" || tr.AllowApproval || tr.describe() != "New files found by a watched source" {
		t.Fatalf("trigger %+v %v", tr, err)
	}
	f.pool.Exec(ctx, "DELETE FROM agent_triggers WHERE id=$1", tid)
	if msg, err := SeedDropTrigger(ctx, f.pool); msg != "" || err != nil {
		t.Errorf("seeded again: %q %v", msg, err)
	}
	var n int
	f.pool.QueryRow(ctx, "SELECT count(*) FROM agent_triggers").Scan(&n)
	if n != 0 {
		t.Error("a deleted trigger came back")
	}
	// an area without the drop desk: nothing, and nothing recorded
	pool := triggerDB(t)
	if msg, err := SeedDropTrigger(ctx, pool); msg != "" || err != nil {
		t.Errorf("no drop desk: %q %v", msg, err)
	}
	// the trigger form offers the event
	s := New(pool, "Test", "test", "")
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tok')")
	rec := httpGet(t, s, "/system/agents/1/triggers?t=tok")
	if !strings.Contains(rec, `<option value="drop">New files found by a watched source</option>`) {
		t.Error("the trigger form has no drop event")
	}
}

func httpGet(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://x"+path, nil)
	w := &bodyRecorder{h: http.Header{}}
	h.ServeHTTP(w, req)
	return w.b.String()
}

type bodyRecorder struct {
	h    http.Header
	b    strings.Builder
	code int
}

func (r *bodyRecorder) Header() http.Header         { return r.h }
func (r *bodyRecorder) Write(p []byte) (int, error) { return r.b.Write(p) }
func (r *bodyRecorder) WriteHeader(c int)           { r.code = c }

// The event "drop" fires only for a check that imported files, with the check's ids for the run.
func TestDropEventFiresOnImports(t *testing.T) {
	f, tid := dropFix(t, nil)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := evaluateTriggers(ctx, f.pool, now); err != nil { // the start: past checks don't fire it
		t.Fatal(err)
	}
	f.drop(0, "{}") // nothing new
	f.pool.Exec(ctx, `INSERT INTO feed_checks(feed_id, feed_name, baseline, links) VALUES(5, 'pursue', true, 9)`)
	evaluateTriggers(ctx, f.pool, now.Add(time.Minute))
	evaluateTriggers(ctx, f.pool, now.Add(20*time.Minute))
	if r := runs(t, f.pool); len(r) != 0 {
		t.Fatalf("fired without imports: %v", r)
	}
	f.drop(2, "{101,102}")
	evaluateTriggers(ctx, f.pool, now.Add(21*time.Minute)) // the merge window opens
	if r := runs(t, f.pool); len(r) != 0 {
		t.Fatalf("fired inside the merge window: %v", r)
	}
	evaluateTriggers(ctx, f.pool, now.Add(27*time.Minute))
	r := runs(t, f.pool)
	if len(r) != 1 {
		t.Fatalf("runs %v", r)
	}
	ev := fmt.Sprint(r[0]["events"])
	if fmt.Sprint(r[0]["check_ids"]) != "[3]" || fmt.Sprint(r[0]["trigger_id"]) != fmt.Sprint(tid) ||
		!strings.Contains(ev, "pursue: 2 new file(s) imported into PURSUE releases (docs 101, 102; 2 new link(s), 2 downloaded, 0 failed; check 3)") {
		t.Errorf("run args %v", r[0])
	}
}

func dropJob(t *testing.T, f *chFix, tid int64) (map[string]any, error) {
	t.Helper()
	var id int64
	f.pool.QueryRow(context.Background(), "SELECT max(id) FROM feed_checks").Scan(&id)
	raw, _ := json.Marshal(map[string]any{"trigger_id": tid, "agent_id": 20, "reason": "New files found by a watched source",
		"events": []string{"pursue: 2 new file(s) imported"}, "check_ids": []int64{id}})
	res, err := f.srv.AgentRunJob(context.Background(), raw)
	if err != nil {
		return nil, err
	}
	return res.(map[string]any), nil
}

type dropAtt struct{ Agent, Answer, Note, Question string }

func dropAtts(t *testing.T, f *chFix, slug string) []dropAtt {
	rows, _ := f.pool.Query(context.Background(), "SELECT coalesce(agent, ''), answer, note, question FROM dossier_attachments WHERE dossier_slug=$1 ORDER BY id", slug)
	defer rows.Close()
	var out []dropAtt
	for rows.Next() {
		var a dropAtt
		rows.Scan(&a.Agent, &a.Answer, &a.Note, &a.Question)
		out = append(out, a)
	}
	return out
}

// The drop desk's run: it is told what arrived and where to file; its add_to_dossier goes through without an
// approval; the report lands in the dossier named after the source and the date.
func TestDropDeskReport(t *testing.T) {
	const slug = "drop-pursue-2026-11-30"
	report := "Two files arrived: a memo [doc 101 p. 1] with two radar tracks over the range, and a clip. Page 2 of the memo is withheld under b(1) [doc 101 p. 2]."
	f, tid := dropFix(t, func(msgs []map[string]any) chReply {
		if msgs[len(msgs)-1]["role"] == "tool" {
			return chReply{text: []string{"Filed. ", report}}
		}
		args, _ := json.Marshal(map[string]any{"dossier": slug, "answer": report})
		return chReply{calls: [][2]string{{"add_to_dossier", string(args)}}}
	})
	f.drop(2, "{101,102}")
	res, err := dropJob(t, f, tid)
	if err != nil {
		t.Fatal(err)
	}
	if res["dossier"] != slug || res["tool_calls"] != 1 || fmt.Sprint(res["refused"]) != "[]" {
		t.Errorf("result %v", res)
	}
	reqs := f.llm.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d model calls", len(reqs))
	}
	first, _ := json.Marshal(reqs[0]["messages"])
	for _, want := range []string{"What arrived:", "doc 101: PURSUE memo 101 (pdf, 2 pages)", "doc 102: Range clip 102 (video, 1 page)",
		`dossier \"` + slug + `\"`, "from https://www.war.gov/ufo/"} {
		if !strings.Contains(string(first), want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
	atts := dropAtts(t, f, slug)
	if len(atts) != 1 || atts[0].Agent != "drop-desk" || atts[0].Answer != report {
		t.Fatalf("attachments %+v", atts)
	}
	b, err := os.ReadFile(filepath.Join(f.srv.chWorkspace(), "dossiers", slug+".json"))
	if err != nil || !strings.Contains(string(b), `"label": "Drop: pursue, 2026-11-30"`) {
		t.Errorf("dossier %s %v", b, err)
	}
	if md, err := os.ReadFile(filepath.Join(f.srv.chWorkspace(), "dossiers", slug+".md")); err != nil || !strings.Contains(string(md), "two radar tracks") {
		t.Errorf("the dossier's text has no report: %v", err)
	}
	// a second drop the same day goes into the same dossier
	f.drop(1, "{102}")
	if res, err := dropJob(t, f, tid); err != nil || res["dossier"] != slug {
		t.Errorf("second drop %v %v", res, err)
	}
	if n := len(dropAtts(t, f, slug)); n != 2 {
		t.Errorf("%d attachments after the second drop", n)
	}
}

// An agent that answers without filing: the job files its answer, saying so.
func TestDropDeskFilesTheAnswer(t *testing.T) {
	f, tid := dropFix(t, func(msgs []map[string]any) chReply {
		return chReply{text: []string{"One memo arrived [doc 101 p. 1]."}}
	})
	f.drop(1, "{101}")
	res, err := dropJob(t, f, tid)
	if err != nil {
		t.Fatal(err)
	}
	atts := dropAtts(t, f, "drop-pursue-2026-11-30")
	if len(atts) != 1 || atts[0].Answer != "One memo arrived [doc 101 p. 1]." || !strings.Contains(atts[0].Note, "filed by the trigger") ||
		res["dossier"] != "drop-pursue-2026-11-30" || len(res["errors"].([]string)) != 0 {
		t.Errorf("%+v %v", atts, res)
	}
}

// No chat model ready: no model call, the plain file list in the dossier, and the skip recorded on the run and
// the trigger.
func TestDropDeskNoModel(t *testing.T) {
	f, tid := dropFix(t, nil)
	ctx := context.Background()
	f.pool.Exec(ctx, "UPDATE agents SET model='gone' WHERE name='drop-desk'")
	f.drop(2, "{101,102}")
	res, err := dropJob(t, f, tid)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.llm.requests()); n != 0 {
		t.Errorf("%d model calls", n)
	}
	if res["skipped"] != DropSkipped || !strings.Contains(res["summary"].(string), "drop-desk: drop report skipped: no chat model ready; the list of 2 documents is in the dossier “Drop: pursue, 2026-11-30”") {
		t.Errorf("result %v", res)
	}
	atts := dropAtts(t, f, "drop-pursue-2026-11-30")
	if len(atts) != 1 || !strings.HasPrefix(atts[0].Answer, "drop report skipped: no chat model ready (gone") ||
		!strings.Contains(atts[0].Answer, "- [PURSUE memo 101](/doc/101) (pdf, 2 pages; document 101)") || !strings.Contains(atts[0].Answer, "- [Range clip 102](/doc/102)") ||
		atts[0].Note != "the file list only: no model was called" {
		t.Errorf("attachments %+v", atts)
	}
	var cits int
	f.pool.QueryRow(ctx, "SELECT jsonb_array_length(citations) FROM dossier_attachments WHERE dossier_slug='drop-pursue-2026-11-30'").Scan(&cits)
	if cits != 0 {
		t.Errorf("the file list has %d citations: titles are not claims to check", cits)
	}
	var lastErr string
	f.pool.QueryRow(ctx, "SELECT coalesce(last_error, '') FROM agent_triggers WHERE id=$1", tid).Scan(&lastErr)
	if !strings.HasPrefix(lastErr, DropSkipped) {
		t.Errorf("trigger last_error %q", lastErr)
	}
	// the dossier page shows it
	code, page := dcGet(f, "/dossier/view/drop-pursue-2026-11-30")
	if code != 200 || !strings.Contains(page, "PURSUE memo 101") {
		t.Errorf("dossier page %d", code)
	}
}

func dcGet(f *chFix, path string) (int, string) {
	resp, err := http.Get(f.ts.URL + path + "?t=tok")
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}
