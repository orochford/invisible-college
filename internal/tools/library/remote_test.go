package library

// The tools that reach outside services, Python (tool_bridge.call_tool) against Go (agent.Execute) on the same
// seed: Open Library, Wikidata and the feed site are httptest servers (Python's httpx requests to the real hosts
// are rewritten to them), nothing leaves the machine.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dixie/internal/clijobs"
)

// pyRewrite is Python code (after pyGuard) sending httpx's requests for these URL prefixes elsewhere.
func pyRewrite(rw map[string]string) string {
	js, _ := json.Marshal(rw)
	return fmt.Sprintf(`
import httpx
_RW = json.loads(%q)
_send = httpx.AsyncClient.send
async def _rewrite_send(self, request, *a, **k):
    u = str(request.url)
    for src, dst in _RW.items():
        if u.startswith(src):
            request.url = httpx.URL(dst + u[len(src):])
    return await _send(self, request, *a, **k)
httpx.AsyncClient.send = _rewrite_send
`, string(js))
}

func openLibraryFake(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/isbn/9780306406157.json":
			fmt.Fprint(w, `{"title": "The UFO Experience", "authors": [{"key": "/authors/OL1A"}, {"key": "/authors/OL2A"}],
				"works": [{"key": "/works/OL9W"}], "publish_date": "May 1972", "publishers": ["Henry Regnery"], "number_of_pages": 309,
				"key": "/books/OL7M"}`)
		case "/authors/OL1A.json":
			fmt.Fprint(w, `{"name": "J. Allen Hynek"}`)
		case "/authors/OL2A.json":
			w.WriteHeader(404)
		case "/works/OL9W.json":
			fmt.Fprint(w, `{"subjects": ["Unidentified flying objects", "Science"]}`)
		case "/search.json":
			if r.URL.Query().Get("title") == "nothing" {
				fmt.Fprint(w, `{"docs": []}`)
				return
			}
			fmt.Fprint(w, `{"docs": [{"key": "/works/OL1W", "title": "Flying Saucers", "author_name": ["C. G. Jung", "R. F. C. Hull"],
				"first_publish_year": 1958, "publisher": ["Routledge"], "isbn": ["0691018227", "9780691018225"], "subject": ["Myth"],
				"language": ["eng"], "number_of_pages_median": 200},
				{"key": "/works/OL2W", "title": "Flying Saucers Again", "isbn": ["123"]},
				{"key": "/works/OL3W", "title": "Third"}, {"key": "/works/OL4W", "title": "Fourth"},
				{"key": "/works/OL5W", "title": "Fifth"}, {"key": "/works/OL6W", "title": "Sixth"}]}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBookLookupParity(t *testing.T) {
	ol := openLibraryFake(t)
	t.Cleanup(clijobsSetOL(ol.URL))
	calls := []tcall{
		call("book_lookup", `{}`),
		call("book_lookup", `{"title": "Flying Saucers", "author": "Jung"}`),
		call("book_lookup", `{"title": "nothing"}`),
		call("book_lookup", `{"isbn": "9780306406157"}`),
		call("book_lookup", `{"document_id": 999, "isbn": "9780306406157"}`),
		call("book_lookup", `{"document_id": 1, "isbn": "9780306406157"}`),
		call("book_lookup", `{"document_id": 2, "title": "Flying Saucers"}`),
		call("book_lookup", `{"document_id": 2, "title": "Flying Saucers", "overwrite": true}`),
		call("book_lookup", `{"document_id": 3, "title": "nothing"}`),
		call("book_lookup", `{"document_id": 3}`),
	}
	seed := func(d *tdb) {
		d.exec(t, `INSERT INTO documents(id, title, source, kind, author, published, meta) VALUES
			(1, 'The UFO Experience (scan)', 'a.pdf', 'pdf', NULL, NULL, '{}'),
			(2, 'Flying Saucers', 'b.pdf', 'pdf', 'Carl Jung', '1959', '{"book": {"publisher": "Princeton"}}'),
			(3, 'Flying Saucers_volume [2]', 'c.pdf', 'pdf', 'C. G. Jung, et al', NULL, '{"book": {"isbn": "9780306406157"}}')`)
	}
	dp, dg := newDB(t), newDB(t)
	seed(dp)
	seed(dg)
	py := pyTools(t, dp, calls, pyRewrite(map[string]string{"https://openlibrary.org": ol.URL}))
	gol := goTools(t, dg, calls)
	same(t, calls, py, gol)
	sameRows(t, "SELECT id, title, author, published, meta FROM documents ORDER BY id", dp, dg)
}

// clijobsSetOL points the Go Open Library lookups at the fake; the book's openlibrary link keeps the real host,
// as Python writes it.
func clijobsSetOL(u string) func() { return clijobs.SetOpenLibraryBase(u) }

func wikidataFake(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/w/api.php" && q.Get("action") == "wbsearchentities":
			if q.Get("search") == "Nobody Known" {
				fmt.Fprint(w, `{"search": []}`)
				return
			}
			fmt.Fprint(w, `{"search": [{"id": "Q42"}, {"id": "Q1"}]}`)
		case r.URL.Path == "/w/api.php" && q.Get("action") == "wbgetentities":
			fmt.Fprint(w, `{"entities": {"Q5": {"labels": {"en": {"value": "human"}}}, "Q30": {"labels": {"en": {"value": "United States"}}},
				"Q11208": {"labels": {"en": {"value": "United States Air Force"}}}, "Q49108": {"labels": {}},
				"Q999": {"labels": {"en": {"value": "J. Allen Hynek"}}}}}`)
		case r.URL.Path == "/wiki/Special:EntityData/Q42.json":
			fmt.Fprint(w, `{"entities": {"Q42": {"labels": {"en": {"value": "J. Allen Hynek"}},
				"descriptions": {"en": {"value": "American astronomer"}},
				"aliases": {"en": [{"value": "Josef Allen Hynek"}, {"value": "  Hynek  "}, {"value": "J. Allen Hynek"}]},
				"sitelinks": {"enwiki": {"title": "J. Allen Hynek"}},
				"claims": {"P31": [{"mainsnak": {"datavalue": {"value": {"id": "Q5"}}}}],
					"P569": [{"mainsnak": {"datavalue": {"value": {"time": "+1910-05-01T00:00:00Z"}}}}],
					"P570": [{"mainsnak": {"datavalue": {"value": {"time": "+1986-04-00T00:00:00Z"}}}}],
					"P856": [{"mainsnak": {"datavalue": {"value": "https://example.org/hynek"}}}],
					"P27": [{"mainsnak": {"datavalue": {"value": {"id": "Q30"}}}}],
					"P108": [{"mainsnak": {"datavalue": {"value": {"id": "Q11208"}}}}, {"mainsnak": {"datavalue": {"value": {"id": "Q49108"}}}},
						{"mainsnak": {"datavalue": {"value": {"id": "Q999"}}}}, {"mainsnak": {"snaktype": "novalue"}}]}}}}`)
		case r.URL.Path == "/wiki/Special:EntityData/Q7.json":
			fmt.Fprint(w, `{"entities": {"Q7": {"labels": {}, "claims": {}}}}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `not json`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEnrichEntityParity(t *testing.T) {
	wd := wikidataFake(t)
	oldAPI, oldData := WikidataAPI, WikidataEntityData
	WikidataAPI, WikidataEntityData = wd.URL+"/w/api.php", wd.URL+"/wiki/Special:EntityData/"
	t.Cleanup(func() { WikidataAPI, WikidataEntityData = oldAPI, oldData })
	calls := []tcall{
		call("enrich_entity", `{"entity": "J. Allen Hynek"}`),
		call("enrich_entity", `{"entity": "Hynek", "link": true}`),
		call("enrich_entity", `{"entity": "Nobody Known"}`),
		call("enrich_entity", `{"entity": "Nobody Known", "wikidata_id": "Q404"}`),
		call("enrich_entity", `{"entity": "Blue Book", "wikidata_id": "Q7", "link": false}`),
		call("enrich_entity", `{"entity": "no such entity"}`),
	}
	seed := func(d *tdb) {
		d.exec(t, `INSERT INTO entities(id, name, type, aliases, description) VALUES (1, 'J. Allen Hynek', 'person', '{"Hynek"}', ''),
			(2, 'Nobody Known', 'person', '{}', 'someone'), (3, 'Blue Book', 'program', '{}', 'USAF study'),
			(4, 'United States', 'place', '{}', '')`)
		d.exec(t, "SELECT setval('entities_id_seq', 10)")
	}
	dp, dg := newDB(t), newDB(t)
	t.Setenv("DIXIE_CONTACT", "tests@example.org") // after newDB, which loads the checkout's .env into the environment
	seed(dp)
	seed(dg)
	py := pyTools(t, dp, calls, pyRewrite(map[string]string{"https://www.wikidata.org": wd.URL}))
	gol := goTools(t, dg, calls)
	same(t, calls, py, gol)
	sameRows(t, "SELECT id, name, type, aliases, description, attrs, wikidata_id, created_by FROM entities ORDER BY id", dp, dg)
	sameRows(t, `SELECT s.name AS src, r.rel, d.name AS dst, r.created_by FROM relations r JOIN entities s ON s.id=r.src_id
		JOIN entities d ON d.id=r.dst_id ORDER BY 1, 2, 3`, dp, dg)
	sameRows(t, "SELECT relation_id, url, quote, created_by FROM evidence ORDER BY id", dp, dg)
	if !strings.Contains(gol[0].Output, "new links: ") {
		t.Errorf("no links: %s", gol[0].Output)
	}
}

func TestWikidataNeedsContact(t *testing.T) {
	calls := []tcall{call("enrich_entity", `{"entity": "J. Allen Hynek"}`)}
	dp, dg := newDB(t), newDB(t)
	t.Setenv("DIXIE_CONTACT", "")
	for _, d := range []*tdb{dp, dg} {
		d.exec(t, `INSERT INTO entities(id, name, type) VALUES (1, 'J. Allen Hynek', 'person')`)
	}
	same(t, calls, pyTools(t, dp, calls, ""), goTools(t, dg, calls))
}

func newsFeedFake(t *testing.T) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/site":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><link rel="alternate" type="application/atom+xml" href="/atom.xml"></head></html>`)
		case "/atom.xml":
			w.Header().Set("Content-Type", "application/atom+xml")
			fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Atom &amp; UAP</title>
<link href="%s/"/><id>urn:x</id><updated>2026-11-28T10:00:00Z</updated>
<entry><title>AARO report out</title><link href="%s/a1"/><id>urn:a1</id><updated>2026-11-28T10:00:00Z</updated><summary>The report.</summary></entry>
<entry><title>Weather</title><link href="%s/a2"/><id>urn:a2</id><updated>2026-11-27T10:00:00Z</updated><summary>Rain.</summary></entry>
</feed>`, srv.URL, srv.URL, srv.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestNewsSubscribeRefreshParity(t *testing.T) {
	site := newsFeedFake(t)
	calls := []tcall{
		call("news_subscribe", `{"url": "ftp://x"}`),
		call("news_subscribe", `{"url": "`+site.URL+`/missing"}`),
		call("news_subscribe", `{"url": "`+site.URL+`/site", "folder": " UAP ", "every_minutes": 2}`),
		call("news_subscribe", `{"url": "`+site.URL+`/atom.xml"}`),
		call("news_refresh", `{"feed": "nope"}`),
		call("news_refresh", `{"feed": "Atom"}`),
		call("news_refresh", `{}`),
	}
	seed := func(d *tdb) {
		d.exec(t, "INSERT INTO settings(key, value) VALUES ('news_sightings', 'off')")
	}
	dp, dg := newDB(t), newDB(t)
	seed(dp)
	seed(dg)
	// scoring has no model in this test: both sides fail the call the same way and go on
	py := pyTools(t, dp, calls, "")
	gol := goTools(t, dg, calls)
	same(t, calls, py, gol)
	sameRows(t, "SELECT url, title, site, folder, every_minutes, enabled, last_new, last_error FROM rss_feeds ORDER BY id", dp, dg)
	sameRows(t, "SELECT feed_id, guid, title, link, published, summary, relevance FROM rss_items ORDER BY id", dp, dg)
}

func TestSightingReprocessErrorsParity(t *testing.T) {
	calls := []tcall{
		call("sighting_reprocess", `{"sighting_id": 999}`),
		call("sighting_reprocess", `{"sighting_id": 1}`),
		call("sighting_reprocess", `{}`),
	}
	seed := func(d *tdb) {
		d.exec(t, `INSERT INTO documents(id, title, source, kind) VALUES (1, 'Doc', 'doc', 'pdf')`)
		d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, summary) VALUES (1, 1, NULL, 'no page')`)
	}
	dp, dg := newDB(t), newDB(t)
	seed(dp)
	seed(dg)
	same(t, calls, pyTools(t, dp, calls, ""), goTools(t, dg, calls))
}
