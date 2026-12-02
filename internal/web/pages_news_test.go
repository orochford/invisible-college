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
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

type nwResp struct {
	Code   int
	Body   string
	Header http.Header
}

// nwFixture is a throwaway database with feeds, items, documents and sightings, and a request helper.
func nwFixture(t *testing.T, extra ...string) (*pgxpool.Pool, *httptest.Server, func(method, path, ctype, body string, hdr ...string) nwResp) {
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
	long := strings.Repeat("é", 700)
	qs := []string{
		"INSERT INTO settings(key, value) VALUES('web_token', 'tok')",
		"INSERT INTO rss_feeds(id, url, title, site, folder) VALUES(1, 'http://a/feed', 'Alpha', 'http://a', 'UAP'), (2, 'http://b/feed', 'beta', NULL, '')",
		`INSERT INTO rss_items(id, feed_id, guid, title, link, summary, content, published, created_at, relevance, sighting_kind,
			sightings_rows, starred, read) VALUES
			(1, 1, 'g1', 'Lights over Lyon', 'http://a/1', 'a 100% sure_thing', 'full text', '2026-11-20 10:00:00.5+00', '2026-11-21 00:00+00', 3, 'new', 0, false, false),
			(2, 1, 'g2', 'Off topic', 'http://a/2', '` + long + `', '', NULL, '2026-11-22 08:00+00', 0, NULL, NULL, true, false),
			(3, 2, 'g3', 'Unscored UFO', NULL, 'radar', '', '2026-11-19 09:00+00', '2026-11-19 09:00+00', NULL, NULL, 2, false, true)`,
		"INSERT INTO collections(id, name, slug) VALUES(1, 'PURSUE release 1', 'pursue-1'), (2, 'Books', 'books')",
		"SELECT setval('collections_id_seq', 10)",
		"INSERT INTO documents(id, title, source, collection_id, kind, meta) VALUES(1, 'Book', 'mem://b', 2, 'pdf', '{}'), (2, 'PURSUE doc', 'mem://p', 1, 'pdf', '{}')",
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES(1, 0, 'i', 'a'), (1, 1, '2', 'b')",
		`INSERT INTO sightings(id, document_id, page_idx, date, location, lat, lon, quote_located, review, review_prev, sensors, created_at) VALUES
			(1, 1, 0, '1952', 'Washington', 38.9, -77.03, false, NULL, NULL, '{radar,visual}', '2026-10-01 12:00:00.25+00'),
			(2, 2, 3, '1980', 'Rendlesham', NULL, NULL, false, NULL, NULL, '{}', '2026-10-01 12:00+00'),
			(3, 1, 1, '1964', 'Socorro', 34.0, -106.9, false, 'fix', '[{"at": "x", "fields": {"date": "1963", "b": 1}}]', '{}', '2026-10-01 12:00+00'),
			(4, 1, 1, '1965', 'Exeter', NULL, NULL, true, NULL, NULL, '{}', '2026-10-01 12:00+00')`,
	}
	for _, q := range append(qs, extra...) {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s := New(pool, "Test College", "test", "")
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	do := func(method, path, ctype, body string, hdr ...string) nwResp {
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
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
	return pool, ts, do
}

func nwJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("not JSON: %v: %s", err, s)
	}
	return m
}

func TestNewsPage(t *testing.T) {
	_, _, do := nwFixture(t)
	if r := do("GET", "/news", "", ""); r.Code != 403 {
		t.Errorf("without token: %d", r.Code)
	}
	r := do("GET", "/news?t=tok&tab=feeds", "", "")
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Body)
	}
	wantAll(t, "page", r.Body, "<title>News · Test College</title>", `const CFG = {"token": "tok", "per": 40}`,
		`href="/news/opml?t=tok"`, `id="p-feeds"`, `id="p-read"`)
	if csp := r.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "img-src 'self' data:;") ||
		!strings.HasPrefix(csp, "default-src 'none'") {
		t.Errorf("CSP %q", csp)
	}
	if strings.Contains(r.Body, "__") && strings.Contains(r.Body, "__CFG__") {
		t.Error("placeholder left")
	}
}

func TestNewsItemsAndItem(t *testing.T) {
	_, _, do := nwFixture(t)
	r := do("GET", "/news/items?t=tok", "", "")
	m := nwJSON(t, r.Body)
	counts := m["counts"].(map[string]any)
	want := map[string]float64{"sightings": 2, "relevant": 2, "all": 3, "starred": 1, "unread": 2}
	for k, v := range want {
		if counts[k] != v {
			t.Errorf("count %s = %v, want %v", k, counts[k], v)
		}
	}
	if m["view"] != "all" || m["more"] != false || len(m["items"].([]any)) != 3 {
		t.Errorf("default view: %v", m)
	}
	// newest first by coalesce(published, created_at): 2 (22 Nov), 1 (20 Nov), 3 (19 Nov)
	items := m["items"].([]any)
	first := items[0].(map[string]any)
	if first["id"] != 2.0 || len([]rune(first["summary"].(string))) != 600 || first["published"] != nil ||
		first["created_at"] != "2026-11-22T08:00:00+00:00" || first["feed_title"] != "Alpha" {
		t.Errorf("first: %v", first)
	}
	if items[1].(map[string]any)["published"] != "2026-11-20T10:00:00.500000+00:00" {
		t.Errorf("microseconds: %v", items[1].(map[string]any)["published"])
	}
	if !strings.HasPrefix(r.Body, `{"view":"all","items":[{"id":2,"title":"Off topic","link":"http://a/2","resolved_link":null`) {
		t.Errorf("key order: %.200s", r.Body)
	}
	m = nwJSON(t, do("GET", "/news/items?t=tok&view=relevant", "", "").Body)
	if len(m["items"].([]any)) != 2 {
		t.Errorf("relevant: %v", m["items"])
	}
	m = nwJSON(t, do("GET", "/news/items?t=tok&view=all&q=100%25&limit=1", "", "").Body)
	if len(m["items"].([]any)) != 1 || m["counts"].(map[string]any)["all"] != 1.0 {
		t.Errorf("q with %%: %v", m)
	}
	m = nwJSON(t, do("GET", "/news/items?t=tok&q=1_0", "", "").Body) // _ is literal, not a wildcard
	if m["counts"].(map[string]any)["all"] != 0.0 {
		t.Errorf("q 1_0 matched: %v", m["counts"])
	}
	m = nwJSON(t, do("GET", "/news/items?t=tok&feed=2&view=all", "", "").Body)
	if m["counts"].(map[string]any)["all"] != 1.0 {
		t.Errorf("feed: %v", m["counts"])
	}
	m = nwJSON(t, do("GET", "/news/items?t=tok&view=all&limit=1&offset=1", "", "").Body)
	if m["more"] != true || m["offset"] != 1.0 || m["items"].([]any)[0].(map[string]any)["id"] != 1.0 {
		t.Errorf("paging: %v", m)
	}
	m = nwJSON(t, do("GET", "/news/items?t=tok&view=nope&limit=x&offset=-1", "", "").Body)
	if m["view"] != "all" || m["offset"] != 0.0 || len(m["items"].([]any)) != 3 {
		t.Errorf("bad params: %v", m)
	}

	r = do("GET", "/news/item/1?t=tok", "", "")
	m = nwJSON(t, r.Body)
	if m["content"] != "full text" || m["guid"] != "g1" || m["summary"] != "a 100% sure_thing" {
		t.Errorf("item: %v", m)
	}
	if r := do("GET", "/news/item/99?t=tok", "", ""); r.Code != 404 || !strings.Contains(r.Body, "no such item") {
		t.Errorf("missing item: %d %s", r.Code, r.Body)
	}
	if r := do("GET", "/news/item/abc?t=tok", "", ""); r.Code != 404 { // not a Go route: no proxy in tests
		t.Errorf("non-numeric id: %d", r.Code)
	}
	r = do("GET", "/news/feeds?t=tok", "", "")
	var feeds []map[string]any
	json.Unmarshal([]byte(r.Body), &feeds)
	if len(feeds) != 2 || feeds[0]["title"] != "beta" || feeds[1]["unread"] != 2.0 || feeds[1]["items"] != 2.0 {
		t.Errorf("feeds: %s", r.Body)
	}
}

func TestNewsFlagPosts(t *testing.T) {
	pool, ts, do := nwFixture(t)
	origin := strings.TrimPrefix(ts.URL, "http://")
	flags := func(id int) (bool, bool) {
		var read, starred bool
		pool.QueryRow(context.Background(), "SELECT read, starred FROM rss_items WHERE id=$1", id).Scan(&read, &starred)
		return read, starred
	}
	js := "application/json"
	for _, c := range []struct {
		name, ctype, body string
		hdr               []string
		code              int
	}{
		{"no origin", js, `{"read": true}`, nil, 403},
		{"other origin", js, `{"read": true}`, []string{"Origin", "http://evil.test"}, 403},
		{"null origin", js, `{"read": true}`, []string{"Origin", "null"}, 403},
		{"form", "application/x-www-form-urlencoded", `read=1`, []string{"Origin", ts.URL}, 403},
		{"not an object", js, `[1]`, []string{"Origin", ts.URL}, 403},
		{"trailing data", js, `{"read": true} x`, []string{"Origin", ts.URL}, 403},
		{"no flags", js, `{"x": 1}`, []string{"Origin", ts.URL}, 400},
	} {
		if r := do("POST", "/news/item/1?t=tok", c.ctype, c.body, c.hdr...); r.Code != c.code {
			t.Errorf("%s: %d %s", c.name, r.Code, r.Body)
		}
	}
	if r := do("POST", "/news/item/1", js, `{"read": true}`, "Origin", ts.URL); r.Code != 403 {
		t.Errorf("no token: %d", r.Code)
	}
	if read, _ := flags(1); read {
		t.Fatal("a refused POST changed the item")
	}
	if r := do("POST", "/news/item/99?t=tok", js, `{"read": true}`, "Origin", ts.URL); r.Code != 404 {
		t.Errorf("missing: %d", r.Code)
	}
	r := do("POST", "/news/item/1?t=tok", "application/json; charset=utf-8", `{"read": 1, "starred": "yes"}`, "Referer", ts.URL+"/news?t=tok")
	if r.Code != 200 || r.Body != `{"ok":true,"id":1,"read":true,"starred":true}` {
		t.Errorf("mark: %d %s", r.Code, r.Body)
	}
	if read, starred := flags(1); !read || !starred {
		t.Error("flags not set")
	}
	do("POST", "/news/item/1?t=tok", js, `{"starred": 0}`, "Origin", "http://"+origin)
	if read, starred := flags(1); !read || starred {
		t.Error("only starred should change")
	}

	if r := do("POST", "/news/read-all?t=tok", js, `{}`); r.Code != 403 {
		t.Errorf("read-all without origin: %d", r.Code)
	}
	if r := do("GET", "/news/read-all?t=tok", "", ""); r.Code != 405 { // as Starlette answers
		t.Errorf("GET read-all: %d", r.Code)
	}
	r = do("POST", "/news/read-all?t=tok", js, `{"view": "relevant", "feed": 1, "q": "off"}`, "Origin", ts.URL)
	if r.Body != `{"ok":true,"marked":0}` { // item 2 is off-topic: not in "relevant"
		t.Errorf("read-all relevant: %s", r.Body)
	}
	r = do("POST", "/news/read-all?t=tok", js, `{"view": "all", "feed": "1"}`, "Origin", ts.URL)
	if r.Body != `{"ok":true,"marked":1}` {
		t.Errorf("read-all feed 1: %s", r.Body)
	}
	var unread int
	pool.QueryRow(context.Background(), "SELECT count(*) FROM rss_items WHERE NOT read").Scan(&unread)
	if unread != 0 {
		t.Errorf("unread left: %d", unread)
	}
}

func TestReviewPages(t *testing.T) {
	dir := t.TempDir()
	pdf := filepath.Join(dir, "book.PDF")
	os.WriteFile(pdf, []byte("%PDF-1.4"), 0o644)
	_, _, do := nwFixture(t, `UPDATE documents SET meta = '{"original_path": "`+pdf+`"}' WHERE id = 1`)
	r := do("GET", "/review?t=tok&scope=both&s=7", "", "")
	wantAll(t, "page", r.Body, "<title>Review · Test College</title>", `const T = "tok";`, `let SCOPE = "both";`, "let START = 7;")
	r = do("GET", "/review?t=tok&scope=x&s=-3", "", "")
	wantAll(t, "bad params", r.Body, `let SCOPE = "unlocated";`, "let START = 0;")

	m := nwJSON(t, do("GET", "/review/queue?t=tok", "", "").Body)
	if ids, _ := json.Marshal(m["ids"]); string(ids) != "[2,1]" { // PURSUE first; 3 is reviewed, 4 located
		t.Errorf("queue ids %s", ids)
	}
	if c := m["counts"].(map[string]any); c["open"] != 2.0 || c["fix"] != 1.0 || len(c) != 2 {
		t.Errorf("counts %v", c)
	}
	m = nwJSON(t, do("GET", "/review/queue?t=tok&scope=unplaced&all=1", "", "").Body)
	if ids, _ := json.Marshal(m["ids"]); string(ids) != "[2,4]" {
		t.Errorf("unplaced ids %s", ids)
	}
	if r := do("GET", "/review/queue?t=tok&scope=bad", "", ""); r.Code != 400 ||
		!strings.Contains(r.Body, "scope must be unlocated, unplaced or both") {
		t.Errorf("bad scope: %d %s", r.Code, r.Body)
	}

	r = do("GET", "/review/s/3?t=tok", "", "")
	m = nwJSON(t, r.Body)
	if m["view"] != "pdf" || m["document"] != "Book" || m["collection"] != "Books" ||
		m["created_at"] != "2026-10-01 12:00:00+00:00" || m["lat"] != 34.0 {
		t.Errorf("one: %v", m)
	}
	if pages, _ := json.Marshal(m["pages"]); string(pages) != `[{"idx":0,"label":"i"},{"idx":1,"label":"2"}]` {
		t.Errorf("pages %s", pages)
	}
	if prev, _ := json.Marshal(m["review_prev"]); !strings.Contains(string(prev), `"date":"1963"`) {
		t.Errorf("review_prev decoded: %s", prev)
	}
	if !strings.HasSuffix(r.Body, `"document":"Book","collection":"Books","view":"pdf","pages":[{"idx":0,"label":"i"},{"idx":1,"label":"2"}]}`) {
		t.Errorf("key order: …%s", r.Body[max(0, len(r.Body)-160):])
	}
	m = nwJSON(t, do("GET", "/review/s/1?t=tok", "", "").Body)
	if s, _ := json.Marshal(m["sensors"]); string(s) != `["radar","visual"]` || m["created_at"] != "2026-10-01 12:00:00.250000+00:00" {
		t.Errorf("sighting 1: %v", m)
	}
	m = nwJSON(t, do("GET", "/review/s/2?t=tok", "", "").Body)
	if m["view"] != "text" || len(m["pages"].([]any)) != 0 || m["lat"] != nil {
		t.Errorf("no file, no pages: %v", m)
	}
	if r := do("GET", "/review/s/99?t=tok", "", ""); r.Code != 404 || !strings.Contains(r.Body, "no sighting 99") {
		t.Errorf("missing: %d %s", r.Code, r.Body)
	}
	if r := do("POST", "/review/s/1/act?t=tok", "application/json", `{"action": "maybe"}`); r.Code != 400 {
		t.Errorf("act is Go's (pages_review_act.go): %d %s", r.Code, r.Body)
	}
}

func TestAddPage(t *testing.T) {
	var names []string
	for i := 0; i < 18; i++ {
		names = append(names, "('C"+string(rune('a'+i))+" & co', 'c"+string(rune('a'+i))+"')")
	}
	t.Setenv("DIXIE_WEB_UPLOAD_MB", "50")
	_, _, do := nwFixture(t, "INSERT INTO collections(name, slug) VALUES "+strings.Join(names, ", "))
	r := do("GET", "/add?t=tok", "", "")
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Body)
	}
	wantAll(t, "add", r.Body, "<title>Add documents · Test College</title>", "up to 50 MB each",
		`const CFG = {"token": "tok", "max": 52428800, "zipmax": 8589934592}`, "and zips of them up to 8 GB", `<option>Books</option>`, `<option>Cr &amp; co</option>`,
		`<button type="button" class="pill cc" title="Put the files into this collection">Books</button>`, `href="/library?t=tok&amp;sort=added"`)
	if n := strings.Count(r.Body, `class="pill cc"`); n != 16 {
		t.Errorf("chips: %d, want 16", n)
	}
	if strings.Count(r.Body, "<option>") != 20 {
		t.Errorf("options: %d", strings.Count(r.Body, "<option>"))
	}
	if r := do("GET", "/add/status?t=tok", "", ""); r.Body != `{"jobs":[],"queued":0}` {
		t.Errorf("/add/status from the jobs table: %s", r.Body)
	}
}

func TestNewsPyHelpers(t *testing.T) {
	for in, want := range map[string]string{"http://h:1/x?y": "h:1", "https://u@h": "u@h", "h/x": "", "//h/x": "h",
		"HTTP://H": "H", "null": ""} {
		if got := nwNetloc(in); got != want {
			t.Errorf("netloc(%q) = %q, want %q", in, got, want)
		}
	}
	tm := time.Date(2026, 1, 2, 3, 4, 5, 7000, time.FixedZone("x", 3600))
	if got := pyDatetime(tm, true, pyISOTime); got != "2026-01-02T02:04:05.000007+00:00" {
		t.Error(got)
	}
	if got := pyDatetime(tm.Truncate(time.Second), false, pyStrTime); got != "2026-01-02 03:04:05" {
		t.Error(got)
	}
	if got := pyDumpsC("a\"\u00e9\U0001F600<", true); got != `"a\"\u00e9\ud83d\ude00<"` {
		t.Error(got)
	}
}
