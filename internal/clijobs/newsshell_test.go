package clijobs

// The news commands that fetch or ask a model (add, refresh, save, import-opml, score, sightings) in Go against
// Python's shell, on throwaway databases: a feed site on httptest (an HTML page advertising the feed, articles
// for the auto-collection saves), canned model replies, a fake worker for embeddings. Lines, errors, feeds,
// items, entity links, watchlist hits, saved documents and llm_usage compared after each step.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type nfSite struct {
	srv  *httptest.Server
	mu   sync.Mutex
	more bool
}

func (s *nfSite) feed(w http.ResponseWriter, name string, n int) {
	w.Header().Set("Content-Type", "application/rss+xml")
	titles := []string{"AARO releases a new UAP report", "Bob Lazar speaks again", "Lights over Skinwalker Ranch",
		"Weather for the weekend", "Rendlesham Forest incident revisited"}
	fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>%s</title><link>%s/</link><description>d</description>`, name, s.srv.URL)
	for i := 0; i < n; i++ {
		fmt.Fprintf(w, `<item><title>%s</title><link>%s/art/%d</link><guid>%s-%d</guid><description>&lt;p&gt;Story %d about %s.&lt;/p&gt;</description><pubDate>Mon, 2%d Nov 2026 10:00:00 GMT</pubDate></item>`,
			titles[i%len(titles)], s.srv.URL, i, name, i, i, titles[i%len(titles)], i)
	}
	fmt.Fprint(w, `</channel></rss>`)
}

func newNFSite(t *testing.T) *nfSite {
	s := &nfSite{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		more := s.more
		s.mu.Unlock()
		switch {
		case r.URL.Path == "/page":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<html><head><title>Wire</title><link rel="alternate" type="application/rss+xml" href="/feed.xml"></head><body>hi</body></html>`)
		case r.URL.Path == "/feed.xml":
			n := 3
			if more {
				n = 5
			}
			s.feed(w, "UFO Wire", n)
		case r.URL.Path == "/feed2.xml":
			s.feed(w, "Second Wire", 2)
		case strings.HasPrefix(r.URL.Path, "/art/"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, nsArticle("Article "+r.URL.Path, "ALPHA: The article "+r.URL.Path+" says that residents of Lubbock saw "+
				"three lights over the city for about ten minutes before they faded."))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func nfReplies() []canned {
	var cls []string
	for i := 1; i <= 10; i++ {
		cls = append(cls, fmt.Sprintf(`"%d": {"kind": "none", "why": "not a sighting"}`, i))
	}
	return []canned{
		{Needle: "For each numbered news item", Reply: "{" + strings.Join(cls, ", ") + "}"},
		{Needle: "You triage news items", Reply: `{"scores": [{"n": 1, "score": 3, "why": "AARO"}, {"n": 2, "score": 2, "why": "Lazar"},
			{"n": 3, "score": 3, "why": "Skinwalker"}, {"n": 4, "score": 0, "why": "weather"}, {"n": 5, "score": 2}, {"n": 6, "score": 1}]}`},
	}
}

const nfPyPatch = `
from trafilatura.settings import DEFAULT_CONFIG as _TC
_TC["DEFAULT"]["SSRF_PROTECTION"] = "false"
`

func TestNewsShellParity(t *testing.T) {
	venvPython(t)
	py, gd := newDB(t), newDB(t)
	site := newNFSite(t)
	webFetchPublicOnly = false
	t.Cleanup(func() { webFetchPublicOnly = true })
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	t.Setenv("DIXIE_CHUNK_SIZE", "1200")
	t.Setenv("DIXIE_CHUNK_OVERLAP", "150")
	for _, d := range []*tdb{py, gd} {
		seedNews(t, d)
		d.exec(t, "SELECT setval('rss_items_id_seq', 100), setval('rss_feeds_id_seq', 10)")
		// the seed's feeds: one off, one gone (Go's transport errors are worded differently from httpx's)
		d.exec(t, "UPDATE rss_feeds SET enabled = (id = 2), url = CASE WHEN id = 2 THEN $1 ELSE url END", site.srv.URL+"/gone.xml")
	}
	replies := nfReplies()
	newFakeModel(t, py, replies)
	fm := newFakeModel(t, gd, replies)
	fw := newFakeWorker(t)
	pyEnv := []string{"DIXIE_WORKER_URL=" + fw.srv.URL, "DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3",
		"DIXIE_CHUNK_SIZE=1200", "DIXIE_CHUNK_OVERLAP=150"}
	var lines []string
	env := fm.env(gd, &lines)
	env.WorkerURL = fw.srv.URL
	opml := filepath.Join(t.TempDir(), "feeds.opml")
	os.WriteFile(opml, []byte(fmt.Sprintf(`<?xml version="1.0"?><opml version="2.0"><head/><body>
<outline text="Folder A"><outline text="Second" xmlUrl="%s/feed2.xml"/><outline title="Broken" xmlUrl="%s/gone.xml"/></outline>
<outline text="Top" xmlurl="%s/page"/></body></opml>`, site.srv.URL, site.srv.URL, site.srv.URL)), 0o644)
	step := func(cmd string, wantErr bool) {
		t.Helper()
		argv := strings.Fields(strings.ReplaceAll(strings.ReplaceAll(cmd, "SITE", site.srv.URL), "OPML", opml))
		if !Route(argv) {
			t.Fatalf("%s should run in Go", cmd)
		}
		c := pyCmd(context.Background(), t, py, pyFakeModel(replies)+nfPyPatch+pyCLI(argv...))
		c.Env = append(c.Env, pyEnv...)
		capPython(c)
		var out, errb strings.Builder
		c.Stdout, c.Stderr = &out, &errb
		perr := c.Run()
		lines = nil
		_, gerr := Run(context.Background(), env, argv)
		if wantErr {
			if perr == nil || gerr == nil || !strings.Contains(plainWording(errb.String()), "failed: "+gerr.Error()) {
				t.Errorf("%s: python %v %q; go %v", cmd, perr, errb.String(), gerr)
			}
			return
		}
		if perr != nil || gerr != nil {
			t.Fatalf("%s: python %v %s; go %v", cmd, perr, errb.String(), gerr)
		}
		gout := strings.Join(lines, "\n") + "\n"
		if len(lines) == 0 {
			gout = ""
		}
		sameLines(t, cmd, plainWording(out.String()), gout)
		t.Logf("%s:\n%s", cmd, gout)
	}
	step("news sightings off", false)
	step("news add SITE/page --folder UAP --every 3 --auto=Wire", false)
	step("news add SITE/missing", true)
	step("news save 101 -c Saved", false)
	step("news save 999", true)
	site.mu.Lock()
	site.more = true
	site.mu.Unlock()
	step("news refresh Wire", false)
	step("news refresh --due", false)
	step("news refresh nosuchfeed", true)
	step("news import-opml OPML", false)
	step("news score", false)
	step("news score links", false)
	step("news sightings on", false)
	step("news sightings", false)
	step("news sightings 101 102 --redo", false)
	compareLibrary(t, py, gd)
	pair := func(r map[string]any) string { return fmt.Sprint(r["a"], "|", r["b"]) }
	for _, q := range []string{
		"SELECT url AS a, '' AS b, title, site, folder, every_minutes, enabled, auto_collection, last_new, last_error, etag IS NULL AS noetag FROM rss_feeds",
		"SELECT feed_id AS a, guid AS b, id, title, link, author, published, summary, content, relevance, relevance_why, document_id, read, sighting_kind, sighting_why FROM rss_items",
		"SELECT item_id AS a, entity_id AS b FROM rss_item_entities",
		"SELECT watch_id AS a, item_id AS b FROM news_watch_hits",
		"SELECT name AS a, slug AS b, kind FROM collections"} {
		pyRows := rows(t, py, q)
		for _, r := range pyRows { // the Python app's httpx text, in the Go app's plain words
			if e, ok := r["last_error"].(string); ok {
				r["last_error"] = plainWording(e)
			}
		}
		sameRows(t, q, pyRows, rows(t, gd, q), pair)
	}
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)
}
