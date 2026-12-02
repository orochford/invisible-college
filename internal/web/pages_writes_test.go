package web

// Tests of the write routes moved to Go: news (subscribe, edit, remove, refresh, OPML, save), add documents
// (upload, status) and dossiers (resolve, build, status). Feeds are served by httptest servers only.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func wrFixture(t *testing.T, extra ...string) (*pgxpool.Pool, *Server, func(method, path, ctype, body string, hdr ...string) nwResp) {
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
	for _, q := range append([]string{"INSERT INTO settings(key, value) VALUES('web_token', 'tok')"}, extra...) {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s := New(pool, "Test College", "test", "")
	s.Profile.Workspace = t.TempDir()
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	do := func(method, path, ctype, body string, hdr ...string) nwResp {
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		req.Header.Set("Origin", ts.URL)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return nwResp{resp.StatusCode, string(b), resp.Header}
	}
	return pool, s, do
}

func wrAllowLocal(t *testing.T) {
	old := newsPublicURL
	newsPublicURL = func(context.Context, string) string { return "" }
	t.Cleanup(func() { newsPublicURL = old })
}

const wrRSS = `<?xml version="1.0"?><rss version="2.0"><channel><title>Night &amp; Sky</title><link>http://site.example/</link>
<item><guid>a1</guid><title>Lights over Lyon</title><link>http://site.example/1</link><description>three lights</description></item>
<item><guid>a2</guid><title>Radar case</title><link>http://site.example/2</link><description>radar</description></item>
</channel></rss>`

// wrFeeds serves a feed at /feed.xml, a page advertising it at /page, a page with nothing at /none, and records
// the user agents it saw.
func wrFeeds(t *testing.T) (*httptest.Server, *[]string) {
	var agents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents = append(agents, r.Header.Get("User-Agent"))
		switch r.URL.Path {
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			io.WriteString(w, wrRSS)
		case "/page":
			io.WriteString(w, `<html><head><link rel="stylesheet" href="/s.css"><link rel='alternate' type='application/rss+xml' href='/feed.xml?a=1&amp;b=2'></head><body>hi</body></html>`)
		case "/none":
			io.WriteString(w, `<html><body>no feed</body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &agents
}

func TestNewsPublicURL(t *testing.T) {
	ctx := context.Background()
	for u, want := range map[string]string{"ftp://example.org/feed": "only http", "javascript:alert(1)": "only http",
		"http://127.0.0.1:5433/": "local address", "http://169.254.169.254/latest/meta-data": "local address",
		"http:///x": "only http"} {
		if got := newsPublicURL(ctx, u); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", u, got, want)
		}
	}
}

func TestNewsSubscribeEditRemove(t *testing.T) {
	wrAllowLocal(t)
	pool, _, do := wrFixture(t)
	feeds, agents := wrFeeds(t)
	J := "application/json"
	if r := do("POST", "/news/add?t=tok", J, `{"url": "`+feeds.URL+`/page"}`, "Origin", "http://evil"); r.Code != 403 {
		t.Errorf("foreign origin: %d", r.Code)
	}
	if r := do("POST", "/news/add?t=tok", J, `{"url": ""}`); r.Code != 400 || !strings.Contains(r.Body, "give a feed or page address") {
		t.Errorf("no url: %d %s", r.Code, r.Body)
	}
	if r := do("POST", "/news/add?t=tok", J, `{"url": "`+feeds.URL+`/page", "every_minutes": "x"}`); r.Code != 400 ||
		!strings.Contains(r.Body, "every_minutes must be a number") {
		t.Errorf("bad every: %d %s", r.Code, r.Body)
	}
	r := do("POST", "/news/add?t=tok", J, `{"url": " `+feeds.URL+`/page ", "folder": " UAP ", "every_minutes": 2, "auto_collection": "News"}`)
	if r.Code != 200 {
		t.Fatalf("subscribe: %d %s", r.Code, r.Body)
	}
	m := nwJSON(t, r.Body)
	f := m["feed"].(map[string]any)
	if m["found_at"] != feeds.URL+"/feed.xml?a=1&b=2" || m["asked"] != feeds.URL+"/page" || m["new"] != 2.0 ||
		m["scored"] != nil || f["title"] != "Night & Sky" || f["folder"] != "UAP" || f["every_minutes"] != 5.0 ||
		f["auto_collection"] != "News" || f["site"] != "http://site.example/" || f["new"] != 2.0 || m["process_job"] == nil {
		t.Errorf("subscribe answer: %s", r.Body)
	}
	for _, a := range *agents {
		if a != "dixie-flatline/0.1 (personal research tool; RSS reader)" {
			t.Errorf("user agent %q", a)
		}
	}
	var n int
	pool.QueryRow(context.Background(), "SELECT count(*) FROM rss_items").Scan(&n)
	var kind string
	var args []byte
	pool.QueryRow(context.Background(), "SELECT kind, args FROM jobs WHERE id=$1", int64(m["process_job"].(float64))).Scan(&kind, &args)
	if n != 2 || kind != "news.process" || !strings.Contains(string(args), `"new_ids": [1, 2]`) {
		t.Errorf("items %d, job %s %s", n, kind, args)
	}
	// subscribing again stores nothing new and queues nothing
	r = do("POST", "/news/add?t=tok", J, `{"url": "`+feeds.URL+`/feed.xml?a=1&b=2"}`)
	if m := nwJSON(t, r.Body); m["new"] != 0.0 || m["process_job"] != nil || m["feed"].(map[string]any)["folder"] != "" {
		t.Errorf("again: %s", r.Body)
	}
	if r := do("POST", "/news/add?t=tok", J, `{"url": "`+feeds.URL+`/none"}`); r.Code != 422 ||
		!strings.Contains(r.Body, "Couldn't subscribe. No RSS or Atom feed was found at") {
		t.Errorf("no feed: %d %s", r.Code, r.Body)
	}
	if r := do("POST", "/news/add?t=tok", J, `{"url": "`+feeds.URL+`/gone"}`); r.Code != 422 ||
		!strings.Contains(r.Body, "Couldn't subscribe. Nothing found at this address.") {
		t.Errorf("404: %d %s", r.Code, r.Body)
	}
	// edit
	r = do("POST", "/news/feed/1?t=tok", J, `{"title": "  ", "folder": "Sky", "every_minutes": 99999, "enabled": 0, "auto_collection": ""}`)
	f = nwJSON(t, r.Body)["feed"].(map[string]any)
	if r.Code != 200 || f["title"] != "Night & Sky" || f["folder"] != "Sky" || f["every_minutes"] != 10080.0 ||
		f["enabled"] != false || f["auto_collection"] != nil || f["items"] != 2.0 || f["unread"] != 2.0 {
		t.Errorf("edit: %d %s", r.Code, r.Body)
	}
	if r := do("POST", "/news/feed/9?t=tok", J, `{}`); r.Code != 404 || r.Body != `{"error":"no such feed"}` {
		t.Errorf("edit missing: %d %s", r.Code, r.Body)
	}
	if r := do("POST", "/news/feed/1?t=tok", J, `{"every_minutes": null}`); r.Code != 400 {
		t.Errorf("every null: %d %s", r.Code, r.Body)
	}
	if r := do("GET", "/news/feed/1?t=tok", "", ""); r.Code != 405 {
		t.Errorf("GET edit: %d", r.Code)
	}
	if r := do("POST", "/news/feed/x/remove?t=tok", J, `{}`); r.Code != 404 {
		t.Errorf("bad id: %d", r.Code)
	}
	if r := do("POST", "/news/feed/1/remove?t=tok", J, `{}`); r.Body != `{"removed":true}` {
		t.Errorf("remove: %s", r.Body)
	}
	if r := do("POST", "/news/feed/1/remove?t=tok", J, `{}`); r.Body != `{"removed":false}` {
		t.Errorf("remove again: %s", r.Body)
	}
}

func TestNewsRefreshSaveAndJob(t *testing.T) {
	pool, _, do := wrFixture(t,
		"INSERT INTO rss_feeds(id, url, title) VALUES(1, 'http://a/feed', 'Alpha')",
		`INSERT INTO rss_items(id, feed_id, guid, title, link, document_id) VALUES (1, 1, 'g1', 'One', 'http://a/1', NULL),
			(2, 1, 'g2', 'Two', NULL, NULL), (3, 1, 'g3', 'Three', 'http://a/3', 7)`)
	J := "application/json"
	ctx := context.Background()
	r := do("POST", "/news/refresh?t=tok", J, `{"ids": [1, "2", true, "x"]}`)
	m := nwJSON(t, r.Body)
	var args string
	pool.QueryRow(ctx, "SELECT args::text FROM jobs WHERE id=$1 AND kind='news.fetch'", int64(m["job"].(float64))).Scan(&args)
	if r.Code != 200 || args != `{"feed_ids": [1, 2]}` || !strings.Contains(m["text"].(string), "queued as job") {
		t.Errorf("refresh ids: %d %s %s", r.Code, r.Body, args)
	}
	m = nwJSON(t, do("POST", "/news/refresh?t=tok", J, `{}`).Body)
	pool.QueryRow(ctx, "SELECT args::text FROM jobs WHERE id=$1", int64(m["job"].(float64))).Scan(&args)
	if args != `{"all": true}` {
		t.Errorf("refresh all: %s", args)
	}
	// the page follows the job
	jid := int64(m["job"].(float64))
	pool.Exec(ctx, `UPDATE jobs SET status='done', result='{"summary": "news: 1 feed(s) checked", "process_job": 9}' WHERE id=$1`, jid)
	r = do("GET", fmt.Sprintf("/news/job/%d?t=tok", jid), "", "")
	if r.Body != fmt.Sprintf(`{"id":%d,"kind":"news.fetch","status":"done","summary":"news: 1 feed(s) checked","error":"","progress":"","result":{"summary":"news: 1 feed(s) checked","process_job":9}}`, jid) {
		t.Errorf("job: %s", r.Body)
	}
	if r := do("GET", "/news/job/999?t=tok", "", ""); r.Code != 404 {
		t.Errorf("no job: %d", r.Code)
	}
	// save
	if r := do("POST", "/news/item/3/save?t=tok", J, `{}`); r.Body != `{"ok":true,"document_id":7}` {
		t.Errorf("saved already: %s", r.Body)
	}
	if r := do("POST", "/news/item/2/save?t=tok", J, `{}`); r.Code != 400 || !strings.Contains(r.Body, "no link") {
		t.Errorf("no link: %d %s", r.Code, r.Body)
	}
	if r := do("POST", "/news/item/99/save?t=tok", J, `{}`); r.Code != 404 {
		t.Errorf("no item: %d", r.Code)
	}
	m = nwJSON(t, do("POST", "/news/item/1/save?t=tok", J, `{"collection": " News "}`).Body)
	var kind string
	var maxAtt int
	pool.QueryRow(ctx, "SELECT kind, args::text, max_attempts FROM jobs WHERE id=$1", int64(m["job"].(float64))).Scan(&kind, &args, &maxAtt)
	if kind != "news.save" || args != `{"item_id": 1, "collection": "News"}` || maxAtt != 1 {
		t.Errorf("save job: %s %s %d", kind, args, maxAtt)
	}
	// the other jobs aren't news jobs
	var other int64
	pool.QueryRow(ctx, "INSERT INTO jobs(kind) VALUES('cli') RETURNING id").Scan(&other)
	if r := do("GET", fmt.Sprintf("/news/job/%d?t=tok", other), "", ""); r.Code != 404 {
		t.Errorf("cli job via news: %d", r.Code)
	}
}

func TestNewsOPML(t *testing.T) {
	wrAllowLocal(t)
	pool, _, do := wrFixture(t)
	feeds, _ := wrFeeds(t)
	opml := `<?xml version="1.0" encoding="ISO-8859-1"?><opml version="1.0"><head/><body>
		<outline text="Sky &amp; UAP"><outline type="rss" text="Night" xmlUrl="` + feeds.URL + `/feed.xml"/>
		<outline text="broken" xmlUrl="` + feeds.URL + `/none"/></outline>
		<outline title="loose" xmlurl="` + feeds.URL + `/page"/></body></opml>`
	r := do("POST", "/news/opml?t=tok", "application/octet-stream", opml)
	m := nwJSON(t, r.Body)
	failed := m["failed"].([]any)
	if r.Code != 200 || m["subscribed"] != 2.0 || m["total"] != 3.0 || len(failed) != 1 || m["process_job"] == nil {
		t.Fatalf("import: %d %s", r.Code, r.Body)
	}
	// the page advertises its feed (another URL): subscribed, out of the folder, named by the OPML
	var folder, title string
	pool.QueryRow(context.Background(), "SELECT folder, title FROM rss_feeds WHERE url LIKE '%/feed.xml'").Scan(&folder, &title)
	if folder != "Sky & UAP" || title != "Night" {
		t.Errorf("feed %q %q", folder, title)
	}
	for body, want := range map[string]string{"<opml": "not an OPML file: ParseError", "<opml><body/></opml>": "no feeds found",
		"<a/><b/>": "not an OPML file"} {
		if r := do("POST", "/news/opml?t=tok", "application/octet-stream", body); r.Code != 400 || !strings.Contains(r.Body, want) {
			t.Errorf("%q: %d %s", body, r.Code, r.Body)
		}
	}
	if r := do("POST", "/news/opml?t=tok", "", strings.Repeat("x", newsOPMLMax+1)); r.Code != 413 {
		t.Errorf("too big: %d", r.Code)
	}
	pool.Exec(context.Background(), `INSERT INTO rss_feeds(url, title, site, folder) VALUES('http://b/"x"', 'B <b>', NULL, ''), ('http://c', 'C', 'http://c/', 'A')`)
	r = do("GET", "/news/opml?t=tok", "", "")
	if r.Header.Get("Content-Type") != "text/x-opml; charset=utf-8" || r.Header.Get("Content-Disposition") != `attachment; filename="feeds.opml"` {
		t.Errorf("headers %v", r.Header)
	}
	lines := strings.Split(r.Body, "\n")
	want := []string{`<?xml version="1.0" encoding="UTF-8"?>`, `<opml version="2.0">`, "", "<body>",
		`<outline type="rss" text="B &lt;b&gt;" title="B &lt;b&gt;" xmlUrl="http://b/&quot;x&quot;"/>`,
		"", // loose (the test server's address)
		`<outline text="A" title="A">`, `  <outline type="rss" text="C" title="C" xmlUrl="http://c" htmlUrl="http://c/"/>`, "</outline>",
		`<outline text="Sky &amp; UAP" title="Sky &amp; UAP">`}
	for i, w := range want {
		if w != "" && (i >= len(lines) || lines[i] != w) {
			t.Errorf("line %d: %q, want %q", i, lines[min(i, len(lines)-1)], w)
		}
	}
	if !strings.HasPrefix(lines[2], "<head><title>Dixie news feeds</title><dateCreated>") || !strings.HasSuffix(r.Body, "</body>\n</opml>\n") {
		t.Errorf("head/tail: %q", r.Body)
	}
}

var wrPDF = "%PDF-1.4\n1 0 obj << /Type /Catalog >> endobj\ntrailer << /Root 1 0 R >>\n%%EOF\n" + strings.Repeat("x", 5000)

func TestAddSniffAndNames(t *testing.T) {
	for _, c := range []struct{ head, name, ext, why string }{
		{wrPDF, "report.pdf", ".pdf", ""}, {wrPDF, "no-extension", ".pdf", ""},
		{"PK\x03\x04" + strings.Repeat("\x00", 26) + "mimetypeapplication/epub+zip", "b.epub", ".epub", ""},
		{"PK\x03\x04rest", "x.zip", ".zip", ""}, {"PK\x03\x04rest", "release", ".zip", ""},
		// EPUBs zipped without "mimetype" first (common in the wild): by name, or by their container file
		{"PK\x03\x04" + strings.Repeat("\x00", 26) + "OEBPS/content.opf", "The three magical books.epub", ".epub", ""},
		{"PK\x03\x04" + strings.Repeat("\x00", 26) + "META-INF/container.xml", "book", ".epub", ""}, {"PK\x03\x04rest", "memo.docx", ".docx", ""},
		{"\x89PNG\r\n\x1a\nxxxx", "pic", ".png", ""}, {"\xff\xd8\xffxx", "a.JPEG", ".jpeg", ""}, {"hello world", "notes.txt", ".txt", ""},
		{"MZ\x90\x00 an exe", "evil.pdf", "", "says .pdf but is not a PDF"}, {"bin\x00ary", "x.txt", "", "binary data"},
		{"#!/bin/sh\nrm -rf /", "run.sh", "", "not a supported file (.sh)"}, {"RIFFxxxxWEBPxx", "w", ".webp", ""},
	} {
		ext, why := addSniff([]byte(c.head), c.name)
		if ext != c.ext || !strings.Contains(why, c.why) {
			t.Errorf("%s: %q %q", c.name, ext, why)
		}
	}
	for in, want := range map[string]string{"../../etc/passwd": "passwd.pdf", `C:\Users\me\Report 1.PDF`: "Report 1.PDF",
		"..": "upload.pdf", " .hidden": "hidden.pdf", "a\x01b.pdf": "ab.pdf"} {
		if got := storedName(in, ".pdf"); got != want {
			t.Errorf("stored %q: %q, want %q", in, got, want)
		}
	}
	if pySlugify("PURSUE — Release #1!", 60) != "pursue-release-1" || pySlugify("!!", 60) != "topic" {
		t.Error("slugify")
	}
}

func TestAddUploadAndStatus(t *testing.T) {
	pool, s, do := wrFixture(t,
		"INSERT INTO collections(id, name, slug) VALUES(1, 'Books', 'books')",
		`INSERT INTO documents(id, title, source, meta) VALUES(5, 'Known', 'k.pdf', jsonb_build_object('sha256', encode(sha256('known bytes %PDF-'::bytea), 'hex')))`)
	ctx := context.Background()
	O := "application/octet-stream"
	if r := do("POST", "/add/upload?t=tok&name=a.pdf", O, wrPDF, "Origin", "http://evil"); r.Code != 403 {
		t.Errorf("origin: %d", r.Code)
	}
	if r := do("POST", "/add/upload?t=tok&name=a.pdf", "text/plain", wrPDF); r.Code != 415 {
		t.Errorf("type: %d", r.Code)
	}
	if r := do("POST", "/add/upload?t=tok&name=a.pdf", O, ""); r.Code != 400 || !strings.Contains(r.Body, "empty file") {
		t.Errorf("empty: %d %s", r.Code, r.Body)
	}
	if r := do("POST", "/add/upload?t=tok&name=run.sh", O, "#!/bin/sh"); r.Code != 415 || !strings.Contains(r.Body, "run.sh: not a supported file") {
		t.Errorf("sh: %d %s", r.Code, r.Body)
	}
	if r := do("POST", "/add/upload?t=tok&name=a.pdf&process=1", O, wrPDF); r.Code != 400 || !strings.Contains(r.Body, "needs a collection") {
		t.Errorf("process without collection: %d %s", r.Code, r.Body)
	}
	t.Setenv("DIXIE_WEB_UPLOAD_MB", "0")
	if r := do("POST", "/add/upload?t=tok&name=a.pdf", O, wrPDF); r.Code != 413 || r.Body != `{"error":"too big: 0 MB; the limit is 0 MB per file. A larger file is taken only when it is the missing file of a document in the library, and this one is not"}` {
		t.Errorf("limit: %d %s", r.Code, r.Body)
	}
	os.Unsetenv("DIXIE_WEB_UPLOAD_MB")
	r := do("POST", "/add/upload?t=tok&name=../My%20Report.PDF&collection=%20New%20%20coll%20&tags=%23UAP,%20radar&process=1", O, wrPDF)
	if r.Code != 200 {
		t.Fatalf("upload: %d %s", r.Code, r.Body)
	}
	m := nwJSON(t, r.Body)
	if m["status"] != "queued" || m["collection"] != "New coll" || fmt.Sprint(m["tags"]) != "[uap radar]" || m["process"] != true ||
		m["size"] != float64(len(wrPDF)) || m["doc_id"] != nil || m["path"] != nil {
		t.Errorf("upload answer: %s", r.Body)
	}
	id := int64(m["id"].(float64))
	saved := filepath.Join(s.Profile.Workspace, "uploads", "web", "My Report.PDF")
	if b, err := os.ReadFile(saved); err != nil || string(b) != wrPDF {
		t.Errorf("saved file: %v", err)
	}
	var args []byte
	var prio, maxAtt int
	pool.QueryRow(ctx, "SELECT args, priority, max_attempts FROM jobs WHERE id=$1 AND kind='cli'", id).Scan(&args, &prio, &maxAtt)
	var a struct {
		Argv   []string       `json:"argv"`
		Upload map[string]any `json:"upload"`
	}
	json.Unmarshal(args, &a)
	wantArgv := []string{"import", saved, "--collection", "New coll", "--tag", "uap", "--tag", "radar", "--no-folder-tags", "--created-by", "web upload"}
	if fmt.Sprint(a.Argv) != fmt.Sprint(wantArgv) || prio != 100 || maxAtt != 1 {
		t.Errorf("import job: %v %d %d", a.Argv, prio, maxAtt)
	}
	pid := int64(a.Upload["process_job"].(float64))
	var pargs string
	pool.QueryRow(ctx, "SELECT args->>'argv', priority FROM jobs WHERE id=$1", pid).Scan(&pargs, &prio)
	if pargs != `["process", "--collection", "New coll"]` || prio != 200 {
		t.Errorf("process job: %s %d", pargs, prio)
	}
	// a second file shares the waiting process job; the name is taken, so "(1)"
	r2 := nwJSON(t, do("POST", "/add/upload?t=tok&name=My%20Report.PDF&collection=New%20coll&process=1", O, wrPDF+"y").Body)
	pool.QueryRow(ctx, "SELECT args FROM jobs WHERE id=$1", int64(r2["id"].(float64))).Scan(&args)
	json.Unmarshal(args, &a)
	if int64(a.Upload["process_job"].(float64)) != pid || !strings.HasSuffix(a.Argv[1], "My Report (1).PDF") {
		t.Errorf("second: %v", a)
	}
	// a known file: a duplicate at once, moved into the collection
	r = do("POST", "/add/upload?t=tok&name=k.pdf&collection=Books", O, "known bytes %PDF-")
	m = nwJSON(t, r.Body)
	var coll *int64
	pool.QueryRow(ctx, "SELECT collection_id FROM documents WHERE id=5").Scan(&coll)
	if m["status"] != "duplicate" || m["doc_id"] != 5.0 || m["message"] != "already in the library; moved into Books" ||
		m["title"] != "Known" || coll == nil || *coll != 1 || !strings.Contains(r.Body, `"path":null`) {
		t.Errorf("duplicate: %s", r.Body)
	}
	dupID := int64(m["id"].(float64))

	status := func(q string) []map[string]any {
		var out struct {
			Jobs   []map[string]any `json:"jobs"`
			Queued int              `json:"queued"`
		}
		json.Unmarshal([]byte(do("GET", "/add/status?t=tok"+q, "", "").Body), &out)
		return out.Jobs
	}
	if js := status(""); len(js) != 3 || js[2]["status"] != "duplicate" || js[0]["status"] != "queued" {
		t.Errorf("status all: %v", js)
	}
	// the import runs, then finishes; the process job waits, runs, finishes
	pool.Exec(ctx, `UPDATE jobs SET status='running', progress='{"lines": ["import …", "OCR page 2/9"]}' WHERE id=$1`, id)
	if js := status(fmt.Sprintf("&ids=%d", id)); len(js) != 1 || js[0]["status"] != "importing" || js[0]["message"] != "OCR page 2/9" {
		t.Errorf("importing: %v", js)
	}
	pool.Exec(ctx, `UPDATE jobs SET status='done', result='{"summary": "x", "result": [{"path": "p", "status": "imported", "doc_id": 12, "title": "My Report", "message": "9 pages"}]}' WHERE id=$1`, id)
	js := status(fmt.Sprintf("&ids=%d,%d", id, dupID))
	if len(js) != 2 || js[0]["status"] != "waiting to process" || js[0]["doc_id"] != 12.0 ||
		js[0]["message"] != "9 pages; processing starts when the queue is empty" || js[0]["title"] != "My Report" {
		t.Errorf("imported: %v", js)
	}
	pool.Exec(ctx, `UPDATE jobs SET status='running', progress='{"lines": ["graph: 3 documents"]}' WHERE id=$1`, pid)
	if js := status(fmt.Sprintf("&ids=%d", id)); js[0]["status"] != "processing" || js[0]["message"] != "graph: 3 documents" {
		t.Errorf("processing: %v", js)
	}
	pool.Exec(ctx, `UPDATE jobs SET status='done', result='{"result": ["graph 3", "sightings 2"]}' WHERE id=$1`, pid)
	if js := status(fmt.Sprintf("&ids=%d", id)); js[0]["status"] != "done" || js[0]["message"] != "processed: graph 3; sightings 2" {
		t.Errorf("processed: %v", js)
	}
	pool.Exec(ctx, `UPDATE jobs SET status='failed', error='RuntimeError: OCR died' WHERE id=$1`, int64(r2["id"].(float64)))
	if js := status(fmt.Sprintf("&ids=%v", r2["id"])); js[0]["status"] != "failed" || js[0]["message"] != "RuntimeError: OCR died" {
		t.Errorf("failed: %v", js)
	}
}

func TestDossierResolveBuildStatus(t *testing.T) {
	pool, _, do := wrFixture(t,
		"INSERT INTO documents(id, title, source) VALUES(1, 'Hynek', 's1'), (2, 'Dimensions', 's2')",
		`INSERT INTO sightings(id, document_id, page_idx, date, year, location, summary, quote) VALUES
			(1, 1, 0, '1964-04-24', 1964, 'Socorro', 'An egg-shaped object landed near Socorro.', 'Lonnie Zamora saw it'),
			(2, 2, 0, '1964-04-25', 1964, 'Socorro', 'Two small beings.', 'beings'),
			(3, 1, 0, '1952-07-19', 1952, 'Washington', 'Lights', ''),
			(4, 2, 5, NULL, NULL, NULL, 'x', '')`,
		"INSERT INTO events(id, date, year, place, n_reports, n_documents, n_collections, summary) VALUES(1, '1964-04-24', 1964, 'Socorro', 2, 2, 1, 'landing'), (2, NULL, 1952, 'Washington', 1, 1, 1, '')",
		"INSERT INTO event_sightings(event_id, sighting_id) VALUES(1, 1), (1, 2), (2, 3)",
		"INSERT INTO entities(id, name, type, aliases) VALUES(1, 'Captain Holder', 'person', '{}'), (2, 'Socorro landing', 'event', '{\"Zamora case\"}'), (3, 'Nobody', 'person', '{}')",
		"INSERT INTO relations(id, src_id, dst_id, rel) VALUES(1, 1, 2, 'investigated')",
		"INSERT INTO evidence(relation_id, document_id, page_idx, quote) VALUES(1, 1, 0, 'Captain Holder measured them')")
	J := "application/json; charset=utf-8"
	res := func(q string) string { return do("POST", "/dossier/resolve?t=tok", J, `{"query": `+q+`}`).Body }
	for q, want := range map[string]string{
		`"e:1"`:             `{"subject":{"label":"Socorro, 1964-04-24","kind":"event","reports":2,"events":[1],"note":""}}`,
		`"events 1, 2"`:     `{"subject":{"label":"Socorro, 1964-04-24; Washington, undated","kind":"events","reports":3,"events":[1,2],"note":""}}`,
		`"e:1,9"`:           `{"error":"no event 9"}`,
		`"s:2"`:             `{"subject":{"label":"Socorro, 1964-04-24","kind":"event","reports":2,"events":[1],"note":"the incident that sighting 2 belongs to"}}`,
		`"sighting#4"`:      `{"subject":{"label":"unknown place, undated","kind":"sighting","reports":1,"events":[],"note":""}}`,
		`"s:99"`:            `{"error":"no sighting 99"}`,
		`"entity:2"`:        `{"subject":{"label":"Socorro landing","kind":"entity","reports":1,"events":[1],"note":"reports found through the pages citing 'Socorro landing', held to 1964: 1 of 2 on those pages name it"}}`,
		`"ent:3"`:           `{"error":"no reports found on the pages that cite 'Nobody'"}`,
		`"socorro landing"`: `{"subject":{"label":"Socorro landing","kind":"entity","reports":1,"events":[1],"note":"reports found through the pages citing 'Socorro landing', held to 1964: 1 of 2 on those pages name it"}}`,
		`"Socorro 1964"`:    `{"choices":[{"query":"entity:2","label":"Socorro landing (graph entity, 1 links)"},{"query":"e:1","label":"Socorro, 1964-04-24 (incident 1, 2 report(s))"}]}`,
		`"1952"`:            `{"subject":{"label":"Washington, undated","kind":"event","reports":1,"events":[2],"note":""}}`,
		`"the case"`:        `{"error":"give a place, a name or a year"}`,
		`"Atlantis"`:        `{"error":"nothing in the library matches 'Atlantis'"}`,
		`null`:              `{"error":"say which incident: an event id (e:123), a sighting (s:456), an entity (entity:789) or words such as 'Socorro 1964'"}`,
	} {
		if got := res(q); got != want {
			t.Errorf("resolve %s:\n got %s\nwant %s", q, got, want)
		}
	}
	if r := do("POST", "/dossier/resolve?t=tok", "text/plain", `{"query": "e:1"}`); r.Code != 403 {
		t.Errorf("not JSON: %d", r.Code)
	}
	if r := do("POST", "/dossier/build?t=tok", J, `{"query": "  "}`); r.Code != 400 || r.Body != `{"error":"say which incident"}` {
		t.Errorf("empty build: %d %s", r.Code, r.Body)
	}
	m := nwJSON(t, do("POST", "/dossier/build?t=tok", J, `{"query": " Socorro 1964 "}`).Body)
	id := int64(m["job"].(float64))
	if r := do("POST", "/dossier/build?t=tok", J, `{"query": "e:2"}`); r.Code != 409 {
		t.Errorf("second build: %d", r.Code)
	}
	ctx := context.Background()
	st := func() map[string]any {
		var out struct{ Jobs []map[string]any }
		json.Unmarshal([]byte(do("GET", "/dossier/status?t=tok", "", "").Body), &out)
		return out.Jobs[len(out.Jobs)-1]
	}
	if j := st(); j["query"] != "Socorro 1964" || j["status"] != "queued" || j["id"] != float64(id) {
		t.Errorf("queued: %v", j)
	}
	pool.Exec(ctx, `UPDATE jobs SET status='running', progress='{"lines": ["gathering the reports for Socorro…"]}' WHERE id=$1`, id)
	if j := st(); j["status"] != "building" || j["message"] != "gathering the reports for Socorro…" {
		t.Errorf("building: %v", j)
	}
	pool.Exec(ctx, `UPDATE jobs SET status='done', result='{"slug": "socorro", "label": "Socorro", "check": {"verified": 2}, "dropped": 1, "reports": 2}' WHERE id=$1`, id)
	if j := st(); j["status"] != "done" || j["slug"] != "socorro" || j["message"] != "2 report(s)" || j["dropped"] != 1.0 ||
		j["check"].(map[string]any)["verified"] != 2.0 {
		t.Errorf("done: %v", j)
	}
	m = nwJSON(t, do("POST", "/dossier/build?t=tok", J, `{"query": "Atlantis"}`).Body)
	pool.Exec(ctx, `UPDATE jobs SET status='failed', error='ValueError: nothing in the library matches ''Atlantis''' WHERE id=$1`, int64(m["job"].(float64)))
	if j := st(); j["status"] != "failed" || j["message"] != "nothing in the library matches 'Atlantis'" {
		t.Errorf("failed: %v", j)
	}
}
