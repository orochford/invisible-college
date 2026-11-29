package clijobs

// Parity of the job kinds news.save and news.sightings (jobs_runner.run_news_save / run_news_sightings) against
// the Python runner's functions, on throwaway databases: news items whose articles are an httptest site (a web
// page, an image file, a 404, a Google News link with a direct-feed twin, one without, a feed-text fallback, an
// item with nothing to read), the fake model and worker, Nominatim faked.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"dixie/internal/llm"
)

func nsArticle(title, body string) string {
	return fmt.Sprintf(`<!DOCTYPE html><html><head><title>%s</title><meta name="author" content="Jane Reporter"></head><body>
<header><nav><a href="/">Home</a></nav></header><main><article><h1>%s</h1>
<p>%s</p>
<p>The witnesses said the object made no sound and left no trail. Local officials said they had no explanation and
that the report had been passed on to the regional air traffic authority for review.</p>
<p>Anyone who saw something that evening is asked to contact the newspaper.</p></article></main>
<footer>Copyright The Outlet</footer></body></html>`, title, title, body)
}

func nsSite(t *testing.T) *httptest.Server {
	var img bytes.Buffer
	m := image.NewRGBA(image.Rect(0, 0, 40, 30))
	for x := 0; x < 40; x++ {
		for y := 0; y < 30; y++ {
			m.Set(x, y, color.RGBA{uint8(x * 6), 30, uint8(y * 8), 255})
		}
	}
	png.Encode(&img, m)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/article1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, nsArticle("Lights over Lubbock", "ALPHA: On a June evening in 2025 several residents of Lubbock, Texas saw three "+
				"bright lights hovering in a line over the city for about ten minutes before they faded one by one."))
		case "/article2":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, nsArticle("Pilots report glowing object over the lake", "BRAVO: Two airline pilots reported a glowing "+
				"object pacing their aircraft over the lake near Lubbock, Texas in June 2025, the airline confirmed."))
		case "/article3":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, nsArticle("Hearing on UAP set for next week", "CHARLIE: Congress will hold another hearing."))
		case "/article4":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, nsArticle("A book on old cases", "DELTA: A new book revisits the cases of the fifties."))
		case "/img/photo.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(img.Bytes())
		case "/news.google.com/rss/articles/nolink":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<html><body><p>Redirecting</p></body></html>")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func nsSeed(t *testing.T, d *tdb, site string) {
	d.exec(t, `INSERT INTO rss_feeds(id, url, title, folder) VALUES (1, 'http://wire/rss', 'UFO Wire', 'UAP News'),
		(2, 'http://gn/rss', 'Google News', ''), (3, 'http://direct/rss', 'The Outlet', 'Direct')`)
	d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, link, published, summary, content, relevance, sighting_kind) VALUES
		(1, 1, 'g1', 'Lights over Lubbock', $1 || '/article1', '2025-06-02 10:00+00', '', '', 3, 'new'),
		(2, 1, 'g2', 'Photo of an orb', $1 || '/img/photo.png', '2025-06-03 10:00+00', '', '', 3, 'retelling'),
		(3, 2, 'g3', 'Pilots report glowing object over the lake - The Outlet', $1 || '/news.google.com/rss/articles/abc', '2025-06-04 10:00+00', '', '', 2, 'new'),
		(4, 3, 'g4', 'Pilots report glowing object over the lake', $1 || '/article2', '2025-06-04 09:00+00', '', '', 1, NULL),
		(5, 2, 'g5', 'Farmer sees FOXTROT disc in field - Local Paper', $1 || '/news.google.com/rss/articles/nolink', '2025-06-05 10:00+00',
		   '<p>A farmer near Lubbock, Texas saw a FOXTROT disc land in his field in June 2025 and take off again.</p>', '', 3, 'new'),
		(6, 1, 'g6', 'Gone article', $1 || '/gone', '2025-06-06 10:00+00', 'Summary of a GOLF report from Lubbock, Texas: a cigar-shaped craft seen in June 2025.', '', 2, 'new'),
		(7, 1, 'g7', 'Nothing to read', NULL, '2025-06-07 10:00+00', '', '', 2, 'new'),
		(8, 1, 'g8', 'Hearing on UAP set for next week', $1 || '/article3', '2025-06-08 10:00+00', '', '', 3, 'none'),
		(9, 3, 'g9', 'A book on old cases', $1 || '/article4', '2025-06-09 10:00+00', '', '', 2, 'none')`, site)
}

func nsSighting(date, loc, country, summary, quote string) string {
	b, _ := json.Marshal(map[string]any{"sightings": []any{map[string]any{"date": date, "location": loc, "country": country,
		"summary": summary, "page": "1", "quote": quote, "sensors": "visual", "outcome": "unresolved"}}})
	return string(b)
}

func nsReplies() []canned {
	return []canned{
		{Needle: "You are cataloguing an image", Reply: "TEXT: none\nDESCRIPTION: A night photo of a bright ORB above a field near " +
			"Lubbock, Texas, with a fence and trees in the foreground and a dark sky."},
		{Needle: "ALPHA", Reply: nsSighting("2025-06", "Lubbock, Texas", "United States", "Three lights in a line over the city",
			"saw three bright lights hovering in a line over the city")},
		{Needle: "BRAVO", Reply: nsSighting("2025-06", "Lubbock, Texas", "United States", "Pilots paced by a glowing object",
			"reported a glowing object pacing their aircraft")},
		{Needle: "ORB", Reply: nsSighting("", "near Lubbock, Texas", "United States", "Orb photographed above a field", "a bright ORB above a field")},
		{Needle: "FOXTROT", Reply: nsSighting("2025-06", "Lubbock, Texas", "United States", "Disc landed in a field", "saw a FOXTROT disc land in his field")},
		{Needle: "GOLF", Reply: `{"sightings": []}`},
	}
}

func TestNewsJobsParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	site := nsSite(t)
	nom := httptest.NewServer(&fakeNominatim{})
	t.Cleanup(nom.Close)
	webFetchPublicOnly = false
	t.Cleanup(func() { webFetchPublicOnly = true })
	old := nominatimURL
	nominatimURL = nom.URL + "/search"
	t.Cleanup(func() { nominatimURL = old })
	for _, d := range []*tdb{py, gd} {
		nsSeed(t, d, site.URL)
	}
	replies := nsReplies()
	newFakeModel(t, py, replies, "small", "vision")
	fm := newFakeModel(t, gd, replies, "small", "vision")
	fw := newFakeWorker(t)
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	t.Setenv("DIXIE_CHUNK_SIZE", "1200")
	t.Setenv("DIXIE_CHUNK_OVERLAP", "150")
	pyEnv := []string{"DIXIE_WORKER_URL=" + fw.srv.URL, "DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3",
		"DIXIE_CHUNK_SIZE=1200", "DIXIE_CHUNK_OVERLAP=150"}
	type step struct {
		kind string
		args map[string]any
	}
	steps := []step{
		{"news.save", map[string]any{"item_id": "9", "collection": " Saved news "}},
		{"news.sightings", map[string]any{"auto": []any{map[string]any{"feed": "UFO Wire", "collection": "Wire saves", "ids": []any{8, 99}}}, "limit": 5}},
		{"news.sightings", map[string]any{"auto": []any{}, "limit": 5}},
		{"news.save", map[string]any{"item_id": 4}},
		{"news.save", map[string]any{"item_id": 7}},
	}
	js, _ := json.Marshal(func() []any {
		var out []any
		for _, s := range steps {
			out = append(out, []any{s.kind, s.args})
		}
		return out
	}())
	pyOut := runPyCapped(t, py, pyFakeModel(replies)+fmt.Sprintf(`
import asyncio, json as _j
from trafilatura.settings import DEFAULT_CONFIG as _TC
_TC["DEFAULT"]["SSRF_PROTECTION"] = "false"   # the articles are on an httptest server
import dixie.geocode as _g
_g.NOMINATIM = %q
from dixie import cli, jobs_runner
async def _main():
    db, repo, rag, ws = await cli._env(None)
    try:
        for kind, args in _j.loads(%q):
            try:
                res = await jobs_runner.KINDS_ALL[kind](repo, rag, ws, args)
            except Exception as exc:
                res = {"error": f"{type(exc).__name__}: {exc}"}
            print(_j.dumps(_j.loads(_j.dumps(res, default=str))))
    finally:
        await db.close()
jobs_runner.KINDS_ALL = {"news.save": jobs_runner.run_news_save, "news.sightings": jobs_runner.run_news_sightings}
asyncio.run(_main())
`, nom.URL+"/search", js), pyEnv...)
	var pyRes []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(pyOut), "\n") {
		if strings.HasPrefix(l, "{") {
			var m map[string]any
			json.Unmarshal([]byte(l), &m)
			pyRes = append(pyRes, m)
		}
	}
	if len(pyRes) != len(steps) {
		t.Fatalf("python: %d results of %d:\n%s", len(pyRes), len(steps), pyOut)
	}
	env := fm.env(gd, nil)
	env.WorkerURL = fw.srv.URL
	env.LLM = llm.New(llm.PGRecorder{DB: gd.Pool})
	for i, s := range steps {
		raw, _ := json.Marshal(s.args)
		var res map[string]any
		var err error
		if s.kind == "news.save" {
			res, err = NewsSave(t.Context(), env, raw)
		} else {
			res, err = NewsSightings(t.Context(), env, raw)
		}
		var got any = map[string]any{"error": ""}
		if err != nil {
			got = map[string]any{"error": pyExc(err)}
		} else {
			got = goJobResult(t, gd, res)
		}
		a, _ := json.Marshal(pyRes[i])
		b, _ := json.Marshal(got)
		t.Logf("%s: %s", s.kind, b)
		if string(a) != string(b) {
			t.Errorf("%s %v: result\n py: %s\n go: %s", s.kind, s.args, a, b)
		}
	}
	compareLibrary(t, py, gd)
	q := `SELECT id, document_id, read, sightings_doc, sightings_rows, sightings_text, sightings_error, resolved_link,
		sightings_at IS NOT NULL AS done FROM rss_items`
	sameRows(t, "rss_items", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["id"]) })
	q = "SELECT name, slug, kind, description, source_url FROM collections"
	sameRows(t, "collections", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["name"]) })
	q = "SELECT d.source, s.source_class, s.lat, s.lon, s.geo_precision FROM sightings s JOIN documents d ON d.id=s.document_id"
	sameRows(t, "placed sightings", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["source"]) })
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)
}

// TestWebPagesOnlyFromPublicAddresses: a feed's link to a local address is refused before any request, as
// trafilatura's SSRF protection does in Python.
func TestWebPagesOnlyFromPublicAddresses(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			hit = true
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, nsArticle("Local", "Should not be read."))
	}))
	defer srv.Close()
	env := &Env{Workspace: t.TempDir()}
	_, _, _, err := env.ingestTarget(t.Context(), srv.URL+"/page", nil, "you", nil)
	if err == nil || pyExc(err) != "ValueError: could not download "+srv.URL+"/page" || hit {
		t.Fatalf("err %v, page fetched: %v", err, hit)
	}
	for ip, want := range map[string]bool{"8.8.8.8": true, "127.0.0.1": false, "10.1.2.3": false, "192.168.1.1": false,
		"100.64.0.1": false, "::1": false, "fe80::1": false, "2606:4700::1": true, "::ffff:127.0.0.1": false} {
		if got := isGlobalIP(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: global %v", ip, got)
		}
	}
}
