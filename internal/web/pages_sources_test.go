package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/clijobs" // installs linkimport.List (and dossierchat.Refresh)
	"dixie/internal/db"
	"dixie/internal/feedpack"
	"dixie/internal/testdb"
	"dixie/migrations"
)

type srcFix struct {
	t    *testing.T
	pool *pgxpool.Pool
	srv  *Server
	ts   *httptest.Server
}

// newSrcFix is a throwaway database, the UAP area's server (its default pack) and a request helper; the
// public-address check lets httptest servers through.
func newSrcFix(t *testing.T) *srcFix {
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
	if _, err := pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tok')"); err != nil {
		t.Fatal(err)
	}
	old := newsPublicURL
	newsPublicURL = func(_ context.Context, raw string) string {
		if strings.Contains(raw, "10.0.0.1") {
			return "10.0.0.1 is a local address"
		}
		return ""
	}
	t.Cleanup(func() { newsPublicURL = old })
	t.Cleanup(clijobs.SetPublicOnly(false))
	f := &srcFix{t: t, pool: pool}
	f.srv = New(pool, "Test College", "test", "")
	f.srv.Profile = ProfileInfo{Name: "invisible-college", Conversation: "college", Workspace: t.TempDir()}
	f.ts = httptest.NewServer(f.srv)
	t.Cleanup(f.ts.Close)
	return f
}

// do sends a request; a body is JSON from this page's origin (the guard) unless origin is false.
func (f *srcFix) do(method, path string, body any, origin bool) (int, string) {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req, _ := http.NewRequest(method, f.ts.URL+path+sep+"t=tok", rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		if origin {
			req.Header.Set("Origin", f.ts.URL)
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

func (f *srcFix) ok(method, path string, body any) map[string]any {
	f.t.Helper()
	code, out := f.do(method, path, body, true)
	if code != 200 {
		f.t.Fatalf("%s %s: %d %s", method, path, code, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		f.t.Fatalf("%s %s: %s", method, path, out)
	}
	return m
}

func (f *srcFix) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

// The Sources tab: list, add (a baseline first check unless asked), edit, enable/disable, check now (the cli
// job `watch check NAME`), history with the imported documents, remove; the default pack's watches offered and
// added; the guard on every write.
func TestSourcesTab(t *testing.T) {
	f := newSrcFix(t)
	ctx := context.Background()
	code, page := f.do("GET", "/news", nil, false)
	if code != 200 || !strings.Contains(page, `id="t-sources"`) || !strings.Contains(page, `id="p-sources"`) ||
		!strings.Contains(page, "Watch a page…") {
		t.Fatalf("news page %d", code)
	}
	l := f.ok("GET", "/news/sources", nil)
	pack := l["pack"].(map[string]any)
	if len(l["sources"].([]any)) != 0 || pack["have_watches"].(float64) != 0 || len(pack["watches"].([]any)) != 2 ||
		fmt.Sprint(l["default_types"]) != "[pdf zip docx image video]" {
		t.Fatalf("empty list %v", l)
	}
	// the guard: no origin, no token, not JSON
	if code, _ := f.do("POST", "/news/source", map[string]any{"url": "https://example.org/r/"}, false); code != 403 {
		t.Errorf("no origin: %d", code)
	}
	// add
	if code, out := f.do("POST", "/news/source", map[string]any{"url": "http://10.0.0.1/x"}, true); code != 400 || !strings.Contains(out, "local address") {
		t.Errorf("local address: %d %s", code, out)
	}
	if code, out := f.do("POST", "/news/source", map[string]any{"url": "https://example.org/r/", "name": "Bad Name!"}, true); code != 400 {
		t.Errorf("bad name: %d %s", code, out)
	}
	src := f.ok("POST", "/news/source", map[string]any{"url": "https://www.example.gov/releases/", "every_hours": 12,
		"collection": "Releases"})["source"].(map[string]any)
	if src["name"] != "example-gov-releases" || src["every_hours"].(float64) != 12 || src["collection"] != "Releases" ||
		fmt.Sprint(src["types"]) != "[pdf zip docx image video]" || src["first_check_baseline"] != true || src["enabled"] != true {
		t.Errorf("added %v", src)
	}
	id := int64(src["id"].(float64))
	var match string
	f.pool.QueryRow(ctx, "SELECT match FROM feeds WHERE id=$1", id).Scan(&match)
	if !strings.Contains(match, "pdf") || strings.Contains(match, "txt") {
		t.Errorf("match %q", match)
	}
	if code, _ := f.do("POST", "/news/source", map[string]any{"url": "https://www.example.gov/other/", "name": "example-gov-releases"}, true); code != 409 {
		t.Errorf("a taken name: %d", code)
	}
	src2 := f.ok("POST", "/news/source", map[string]any{"url": "https://example.org/cases", "name": "cases", "types": []any{"pdf"},
		"import_existing": true, "every_hours": 0.2})["source"].(map[string]any)
	if src2["first_check_baseline"] != false || src2["every_hours"].(float64) != 1 || src2["collection"] != "Watched: cases" ||
		fmt.Sprint(src2["types"]) != "[pdf]" {
		t.Errorf("second %v", src2)
	}
	// edit: types, interval, name (its baseline goes with it), off
	e := f.ok("POST", fmt.Sprintf("/news/source/%d", id), map[string]any{"types": []any{"pdf", "video"}, "every_hours": 48,
		"name": "releases", "enabled": false})["source"].(map[string]any)
	if e["name"] != "releases" || fmt.Sprint(e["types"]) != "[pdf video]" || e["every_hours"].(float64) != 48 || e["enabled"] != false ||
		e["first_check_baseline"] != true || e["next_check"] != nil {
		t.Errorf("edited %v", e)
	}
	if b := feedpack.BaselinePending(ctx, f.pool); b["example-gov-releases"] || !b["releases"] {
		t.Errorf("baseline after the rename %v", b)
	}
	if code, _ := f.do("POST", fmt.Sprintf("/news/source/%d", id), map[string]any{"types": []any{}}, true); code != 400 {
		t.Errorf("no types: %d", code)
	}
	if code, _ := f.do("POST", "/news/source/999", map[string]any{"enabled": true}, true); code != 404 {
		t.Errorf("unknown source: %d", code)
	}
	// check now: the shell's command, as a job the page follows
	ck := f.ok("POST", fmt.Sprintf("/news/source/%d/check", id), map[string]any{})
	jid := int64(ck["job"].(float64))
	var argv, runner string
	f.pool.QueryRow(ctx, "SELECT args->>'argv', coalesce(args->>'runner', '') FROM jobs WHERE id=$1", jid).Scan(&argv, &runner)
	if argv != `["watch", "check", "releases"]` || runner != "go" {
		t.Errorf("check job %s runner %q", argv, runner)
	}
	if j := f.ok("GET", fmt.Sprintf("/news/source/job/%d", jid), nil); j["status"] != "queued" || j["kind"] != "cli" {
		t.Errorf("job %v", j)
	}
	pid := int64(0)
	f.pool.QueryRow(ctx, "INSERT INTO jobs(kind, args) VALUES('cli', '{\"argv\": [\"process\", \"-c\", \"x\"]}') RETURNING id").Scan(&pid)
	if code, _ := f.do("GET", fmt.Sprintf("/news/source/job/%d", pid), nil, false); code != 404 {
		t.Errorf("another cli job: %d", code)
	}
	// history: checks newest first, with the documents a drop brought (and one deleted since)
	f.exec("INSERT INTO documents(id, title, source) VALUES(7, 'PURSUE memo 7', 'x'), (8, 'Clip 8', 'y')")
	f.exec(`INSERT INTO feed_checks(feed_id, feed_name, collection, checked_at, links, new_links, baseline, report) VALUES($1, 'releases', 'Releases', '2026-11-28 10:00+00', 5, 5, true, 'baseline')`, id)
	f.exec(`INSERT INTO feed_checks(feed_id, feed_name, collection, checked_at, links, new_links, downloaded, imported, document_ids, report)
		VALUES($1, 'releases', 'Releases', '2026-11-29 10:00+00', 8, 3, 3, 3, '{7,8,9}', '3 new')`, id)
	h := f.ok("GET", fmt.Sprintf("/news/source/%d/history", id), nil)["checks"].([]any)
	first := h[0].(map[string]any)
	if len(h) != 2 || first["imported"].(float64) != 3 || first["docs_gone"].(float64) != 1 ||
		fmt.Sprint(first["docs"]) != "[map[id:7 title:PURSUE memo 7] map[id:8 title:Clip 8]]" || h[1].(map[string]any)["baseline"] != true {
		t.Errorf("history %v", h)
	}
	l = f.ok("GET", "/news/sources", nil)
	for _, x := range l["sources"].([]any) {
		s := x.(map[string]any)
		if s["name"] == "releases" && (s["imported"].(float64) != 3 || s["checks"].(float64) != 2) {
			t.Errorf("counts %v", s)
		}
	}
	// the default pack's watches
	if r := f.ok("POST", "/news/pack", map[string]any{"part": "watches"}); r["watches"].(float64) != 2 || r["feeds"].(float64) != 0 {
		t.Errorf("pack %v", r)
	}
	l = f.ok("GET", "/news/sources", nil)
	if len(l["sources"].([]any)) != 4 || l["pack"].(map[string]any)["have_watches"].(float64) != 2 {
		t.Errorf("after the pack %v", l)
	}
	if b := feedpack.BaselinePending(ctx, f.pool); !b["pursue"] || !b["aaro-imagery"] {
		t.Errorf("the pack's watches start with a baseline: %v", b)
	}
	if code, _ := f.do("POST", "/news/pack", map[string]any{"part": "x"}, true); code != 400 {
		t.Errorf("bad part %d", code)
	}
	// remove
	if r := f.ok("POST", fmt.Sprintf("/news/source/%d/remove", id), map[string]any{}); r["removed"] != true {
		t.Errorf("remove %v", r)
	}
	var n int
	f.pool.QueryRow(ctx, "SELECT count(*) FROM feed_checks").Scan(&n)
	if n != 0 || feedpack.BaselinePending(ctx, f.pool)["releases"] {
		t.Errorf("after removing: %d checks", n)
	}
	// an area without a pack
	f.srv.Profile.Name = "esoteric"
	if l := f.ok("GET", "/news/sources", nil); l["pack"] != nil {
		t.Errorf("pack for the Scriptorium %v", l["pack"])
	}
}

// urlSite serves a release page, its files and a zip.
func addURLSite(t *testing.T) *httptest.Server {
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	w, _ := zw.Create("a.txt")
	w.Write([]byte("text"))
	zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rel/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<title>Release 4</title><a href="r.pdf">r</a> <a href="notes.txt">n</a> <a href="all.zip">z</a> <a href="v.mov">v</a>`)
		case "/rel/r.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			w.Write([]byte("%PDF-1.4 x"))
		case "/rel/all.zip":
			w.Header().Set("Content-Type", "application/zip")
			w.Write(zb.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Import from a link: a file and a zip are files; a page lists its documents, the default types ticked; the
// import queues `urlimport` with the picked links and `process -c` behind it, shows in /add/status, and can
// add a watch on the page (a Source whose first check is a baseline).
func TestAddURLImport(t *testing.T) {
	f := newSrcFix(t)
	site := addURLSite(t)
	ctx := context.Background()
	if code, page := f.do("GET", "/add", nil, false); code != 200 || !strings.Contains(page, "Import from a link") {
		t.Fatalf("add page %d", code)
	}
	file := f.ok("POST", "/add/url/list", map[string]any{"url": site.URL + "/rel/r.pdf"})
	if file["kind"] != "file" || file["name"] != "r.pdf" || file["content_type"] != "application/pdf" {
		t.Errorf("file %v", file)
	}
	if z := f.ok("POST", "/add/url/list", map[string]any{"url": site.URL + "/rel/all.zip"}); z["kind"] != "file" || z["name"] != "all.zip" {
		t.Errorf("zip %v", z)
	}
	pg := f.ok("POST", "/add/url/list", map[string]any{"url": site.URL + "/rel/"})
	var got []string
	for _, x := range pg["links"].([]any) {
		l := x.(map[string]any)
		got = append(got, fmt.Sprintf("%s:%s:%v", l["name"], l["type"], l["checked"]))
	}
	if pg["kind"] != "page" || pg["title"] != "Release 4" || strings.Join(got, " ") != "r.pdf:pdf:true notes.txt:text:false all.zip:zip:true v.mov:video:true" ||
		!strings.HasPrefix(pg["default_collection"].(string), "From 127.0.0.1") {
		t.Errorf("page %v %v", pg, got)
	}
	if code, out := f.do("POST", "/add/url/list", map[string]any{"url": site.URL + "/nope"}, true); code != 422 || !strings.Contains(out, "HTTP 404") {
		t.Errorf("404: %d %s", code, out)
	}
	if code, _ := f.do("POST", "/add/url/list", map[string]any{"url": site.URL + "/rel/"}, false); code != 403 {
		t.Errorf("no origin: %d", code)
	}
	if code, _ := f.do("POST", "/add/url/import", map[string]any{"url": site.URL + "/rel/", "kind": "page", "links": []any{}}, true); code != 400 {
		t.Errorf("nothing picked: %d", code)
	}
	// a page: the picked links, a watch
	imp := f.ok("POST", "/add/url/import", map[string]any{"url": site.URL + "/rel/", "kind": "page", "title": "Release 4",
		"links": []any{site.URL + "/rel/r.pdf", site.URL + "/rel/all.zip", "javascript:alert(1)"}, "collection": "Releases", "tags": "#aaro 2026",
		"watch": map[string]any{"on": true, "url": site.URL + "/rel/", "name": "release-4", "every_hours": 6, "types": []any{"pdf", "zip"}}})
	if imp["status"] != "queued" || imp["name"] != "Release 4 (2 files)" || imp["collection"] != "Releases" ||
		imp["watch"].(map[string]any)["name"] != "release-4" {
		t.Errorf("import %v", imp)
	}
	jid := int64(imp["id"].(float64))
	var argv, runner, proc string
	f.pool.QueryRow(ctx, "SELECT args->>'argv', coalesce(args->>'runner', ''), args->'upload'->>'process_job' FROM jobs WHERE id=$1", jid).Scan(&argv, &runner, &proc)
	want := fmt.Sprintf(`["urlimport", "%[1]s/rel/", "--collection", "Releases", "--tag", "aaro", "--tag", "2026", "--pick", "%[1]s/rel/r.pdf", "--pick", "%[1]s/rel/all.zip"]`, site.URL)
	if argv != want || runner != "go" {
		t.Errorf("argv %s\nwant %s (runner %q)", argv, want, runner)
	}
	var pargv string
	f.pool.QueryRow(ctx, "SELECT args->>'argv' FROM jobs WHERE id=$1::bigint", proc).Scan(&pargv)
	if pargv != `["process", "--collection", "Releases"]` {
		t.Errorf("process job %q", pargv)
	}
	var every float32
	var match string
	f.pool.QueryRow(ctx, "SELECT every_hours, match FROM feeds WHERE name='release-4'").Scan(&every, &match)
	if every != 6 || !strings.Contains(match, "zip") || strings.Contains(match, "mov") || !feedpack.BaselinePending(ctx, f.pool)["release-4"] {
		t.Errorf("watch %v %q", every, match)
	}
	if code, out := f.do("POST", "/add/url/import", map[string]any{"url": site.URL + "/rel/", "kind": "page", "links": []any{site.URL + "/rel/r.pdf"},
		"watch": map[string]any{"on": true, "url": site.URL + "/rel/", "name": "release-4"}}, true); code != 409 || !strings.Contains(out, "release-4") {
		t.Errorf("taken watch name %d %s", code, out)
	}
	// a file, no collection: one named after the site
	one := f.ok("POST", "/add/url/import", map[string]any{"url": site.URL + "/rel/r.pdf", "kind": "file", "title": "r.pdf"})
	if !strings.HasPrefix(one["collection"].(string), "From 127.0.0.1") || one["name"] != "r.pdf" {
		t.Errorf("file import %v", one)
	}
	// /add/status: queued, then the finished job's counts and first document, then processing
	st := f.ok("GET", fmt.Sprintf("/add/status?ids=%d", jid), nil)["jobs"].([]any)[0].(map[string]any)
	if st["status"] != "queued" || st["name"] != "Release 4 (2 files)" {
		t.Errorf("status %v", st)
	}
	res := map[string]any{"summary": "x", "result": map[string]any{"url": site.URL + "/rel/", "downloaded": 3, "failed": []any{},
		"imported": []any{map[string]any{"status": "imported", "doc_id": 41}, map[string]any{"status": "imported", "doc_id": 42},
			map[string]any{"status": "duplicate", "doc_id": 3}}}}
	rb, _ := json.Marshal(res)
	f.exec("UPDATE jobs SET status='done', result=$2 WHERE id=$1", jid, rb)
	st = f.ok("GET", fmt.Sprintf("/add/status?ids=%d", jid), nil)["jobs"].([]any)[0].(map[string]any)
	if st["status"] != "waiting to process" || st["doc_id"].(float64) != 41 ||
		st["message"] != "2 imported, 1 already in the library; processing starts when the queue is empty" {
		t.Errorf("done %v", st)
	}
	f.exec("UPDATE jobs SET status='done', result='{\"result\": [\"3 sighting(s)\"]}' WHERE id=$1::bigint", proc)
	st = f.ok("GET", fmt.Sprintf("/add/status?ids=%d", jid), nil)["jobs"].([]any)[0].(map[string]any)
	if st["status"] != "done" || st["message"] != "2 imported, 1 already in the library; processed: 3 sighting(s)" {
		t.Errorf("processed %v", st)
	}
	f.exec("UPDATE jobs SET result='{\"result\": {\"imported\": [], \"failed\": [[\"x\", \"HTTP 404\"]]}}' WHERE id=$1", jid)
	if st := f.ok("GET", fmt.Sprintf("/add/status?ids=%d", jid), nil)["jobs"].([]any)[0].(map[string]any); st["status"] != "failed" {
		t.Errorf("nothing imported %v", st)
	}
}
