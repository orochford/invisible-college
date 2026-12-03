package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

// homeFixture: a test database with two collections, three documents (one old), sightings, two incidents
// (one new, one older with a new account), an entity with an alias, a news item and a job.
func homeFixture(t *testing.T) (*Server, *pgxpool.Pool, func(path string) (int, string)) {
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
	for _, q := range []string{
		"INSERT INTO settings(key, value) VALUES('web_token', 'tok')",
		"INSERT INTO collections(id, name, slug) VALUES(1, 'UFO books', 'ufo-books'), (2, 'GEIPAN', 'geipan')",
		`INSERT INTO documents(id, title, source, collection_id, kind, author, published, tags, meta, created_at) VALUES
			(1, 'Old file', 'mem://old', 1, 'pdf', 'Hynek', '1972', '{book,hynek}', '{"original_path": "/x/old.PDF"}', now() - interval '60 days'),
			(2, 'New file', 'mem://new', 2, 'text', NULL, 'March 1980', '{geipan}', '{}', now()),
			(3, 'Clip & <video>', 'mem://v', NULL, 'video', NULL, NULL, '{}', '{"original_path": "a.mp4"}', now() - interval '1 hour')`,
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES(1, 0, '1', 'a'), (1, 1, '2', 'b')",
		"INSERT INTO chunks(document_id, idx, content) VALUES(1, 0, 'the Socorro landing, a flying saucer'), (2, 0, 'Rendlesham forest')",
		`INSERT INTO sightings(id, document_id, date, location, model, created_at) VALUES
			(1, 1, '1964-04-24', 'Socorro', NULL, now() - interval '60 days'),
			(2, 2, '1964-04-24', 'Socorro', 'haiku→anthropic/claude-haiku', now()),
			(3, 2, '1980-12-26', 'Rendlesham', NULL, now())`,
		`INSERT INTO events(id, date, place, country, summary, n_reports, n_documents, n_collections) VALUES
			(1, '1964-04-24', 'Socorro', 'US', 'egg-shaped craft', 2, 2, 2),
			(2, '1980-12-26', 'Rendlesham', 'UK', 'lights in the forest', 1, 1, 1)`,
		"INSERT INTO event_sightings(event_id, sighting_id) VALUES(1, 1), (1, 2), (2, 3)",
		"INSERT INTO entities(id, name, type, aliases) VALUES(1, 'Lonnie Zamora', 'person', '{Officer Zamora}'), (2, 'Socorro', 'place', '{}')",
		"INSERT INTO relations(src_id, rel, dst_id) VALUES(1, 'witnessed_at', 2)",
		"INSERT INTO rss_feeds(id, url, title) VALUES(1, 'http://feed', 'The Feed')",
		`INSERT INTO rss_items(feed_id, guid, title, link, relevance, sighting_kind, sightings_doc, sightings_rows) VALUES
			(1, 'a', 'Lights over Lyon', 'http://n/a', 3, 'new', 2, 2), (1, 'b', 'Unscored', 'http://n/b', NULL, NULL, NULL, NULL)`,
		"SELECT setval('documents_id_seq', 100), setval('entities_id_seq', 100), setval('sightings_id_seq', 100)",
		"INSERT INTO jobs(kind, status, error) VALUES('news.fetch', 'failed', 'connection    refused by the remote host')",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s := New(pool, "Test College", "test", "")
	s.Handle("/", http.HandlerFunc(s.dashboard)) // no proxy here, so "/" as a prefix is harmless
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	get := func(path string) (int, string) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	return s, pool, get
}

func wantAll(t *testing.T, what, body string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(body, p) {
			t.Errorf("%s: missing %q", what, p)
		}
	}
}

func TestDashboardAndSearch(t *testing.T) {
	s, pool, get := homeFixture(t)
	for _, p := range []string{"/", "/search?q=x"} {
		if code, _ := get(p); code != 403 {
			t.Errorf("%s without token: %d", p, code)
		}
	}
	if !strings.Contains(strings.Join(s.Owned(), " "), "/library") {
		t.Errorf("routes: %v", s.Owned())
	}
	code, body := get("/?t=tok")
	if code != 200 {
		t.Fatalf("/: %d %s", code, body)
	}
	wantAll(t, "/", body, "<title>Test College</title>", `<span class="lab">Documents</span>`,
		"<b>1</b> new incidents and <b>1</b> new accounts of known ones in the last 7 days",
		`<a href="/library?t=tok&sort=added">`, "Last added: <b>GEIPAN</b>", "(1 documents) · 2 documents added this week",
		"<b>1</b> relevant news items this week · <b>1</b> not yet scored",
		`<td class="k">news.fetch</td>`, `<td class="o">connection refused by the remote host</td>`, "Incidents in 2+ documents")
	// counts are cached for a minute, as in Python
	pool.Exec(context.Background(), "INSERT INTO documents(title, source) VALUES('later', 'mem://l')")
	if _, again := get("/?t=tok"); again != body {
		t.Error("dashboard not cached")
	}

	_, body = get("/search?t=tok&q=++zamora+")
	wantAll(t, "search", body, `value="zamora"`, `<a href="/graph/entity/1?t=tok">Lonnie Zamora</a><span>person · 1 links</span>`,
		`/library?t=tok&q=zamora&in=text`, `<li class="none">nothing</li>`)
	_, body = get("/search?t=tok&q=officer")
	wantAll(t, "alias", body, "· alias Officer Zamora")
	_, body = get("/search?t=tok&q=socorro")
	wantAll(t, "incident", body, `<a href="/incident?t=tok&amp;s=1">Socorro, US</a><span>1964-04-24 · 2 documents · egg-shaped craft</span>`,
		`<a href="/graph/entity/2?t=tok">Socorro</a>`)
	_, body = get("/search?t=tok&q=file")
	wantAll(t, "docs", body, `<a href="/doc/1?t=tok">Old file</a><span>Hynek · UFO books</span>`, `<a href="/doc/2?t=tok">New file</a><span>GEIPAN</span>`)
	_, body = get("/search?t=tok")
	if strings.Contains(body, "<h2>Documents</h2>") {
		t.Error("empty query shows result blocks")
	}
	_, body = get("/search?t=tok&q=s")
	wantAll(t, "one letter", body, "<h2>Documents</h2>", `<li class="none">nothing</li>`)
}

func TestSearchEntities(t *testing.T) {
	_, pool, _ := homeFixture(t)
	ctx := context.Background()
	pool.Exec(ctx, "INSERT INTO entities(id, name, type) VALUES(3, 'Socorro County', 'place'), (4, 'socorro', 'concept')")
	hits, err := searchEntities(ctx, pool, " socorro ", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, h := range hits {
		names = append(names, h.Name)
	}
	// exact names first (most connected first), then the rest
	if strings.Join(names, "|") != "Socorro|socorro|Socorro County" {
		t.Errorf("order: %v", names)
	}
	if hits, _ = searchEntities(ctx, pool, "socorro", "concept", 10); len(hits) != 1 || hits[0].ID != 4 {
		t.Errorf("type filter: %+v", hits)
	}
	if hits, _ = searchEntities(ctx, pool, "nothing here", "", 10); hits != nil {
		t.Errorf("no match: %+v", hits)
	}
}

func TestPyHelpers(t *testing.T) {
	if got := homeClip("one two,  three\tfour", 12); got != "one two…" {
		t.Errorf("clip: %q", got)
	}
	if got := homeClip("short", 12); got != "short" {
		t.Errorf("clip: %q", got)
	}
	for in, want := range map[string]int64{" 30 ": 30, "+7": 7, "-2": -2, "1_0": 10} {
		if n, ok := pyInt(in); !ok || n != want {
			t.Errorf("pyInt(%q) = %d %v", in, n, ok)
		}
	}
	for _, in := range []string{"", "abc", "1.5", "_1", "1__0"} {
		if _, ok := pyInt(in); ok {
			t.Errorf("pyInt(%q) accepted", in)
		}
	}
	if cutRunes("Grüße", 3) != "Grü" || libStrip("  x \x1f") != "x" {
		t.Error("runes / strip")
	}
}
