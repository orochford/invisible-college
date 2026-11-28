package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

// anTestServer is a Go server over a throwaway database (migrations applied, token "tok", one collection,
// document and three sightings), with a stand-in Python UI that answers "from python" to anything proxied.
func anTestServer(t *testing.T) (*pgxpool.Pool, *Server, func(path string) (int, string)) {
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
		"INSERT INTO collections(name, slug) VALUES('UFO books', 'ufo-books')",
		"INSERT INTO documents(title, source, collection_id) VALUES('A book', 'book.pdf', 1)",
		`INSERT INTO sightings(document_id, page_idx, date, year, location, country, summary, outcome, explanation) VALUES
			(1, 3, '1952-07-19', 1952, 'Washington', 'United States', 'Orange lights in formation over the capital <b>', 'unresolved', NULL),
			(1, 4, NULL, 1954, 'Paris', 'France', 'A glowing ball', 'resolved', 'weather balloon'),
			(1, NULL, NULL, NULL, NULL, NULL, 'Something odd', NULL, NULL)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	py := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("from python " + r.Method + " " + r.URL.Path))
	}))
	t.Cleanup(py.Close)
	up, _ := url.Parse(py.URL)
	s := New(pool, "Test", up, "test", "")
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	get := func(path string) (int, string) {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		resp, err := http.Get(ts.URL + path + sep + "t=tok")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	return pool, s, get
}

func mustContain(t *testing.T, what, body string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("%s: missing %q", what, w)
		}
	}
}

func TestFamiliesPages(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)

	if code, body := get("/families"); code != 200 || !strings.Contains(body, "Not built yet") {
		t.Fatalf("empty families page: %d %s", code, body)
	}
	for _, q := range []string{
		`INSERT INTO report_family_runs(created_at, params, k, n_rows, n_clustered, notes) VALUES('2026-11-27 23:30:00+00',
			'{"seed": 42, "method": "k-means", "min_tokens": 4, "k_chosen_by": "silhouette"}', 2, 10, 3,
			'{"fit_rows": 3, "nuforc_in_fit": 0, "silhouettes": {"64": 0.11, "8": 0.2}}')`,
		`INSERT INTO report_family_groups(run_id, idx, name, description, size) VALUES (1, 0, 'lights in the sky', 'lights', 2),
			(1, 1, 'Lights in the sky', '', 1)`,
		`INSERT INTO report_families(run_id, idx, name, description, named_by, size, top_terms, stats, x, y, group_idx, stability)
			VALUES (1, 0, 'Orange lights', 'Lights in formation', 'model', 2, '["orange", "shape_light_ball", "part_night"]',
			'{"sources": {"Documents and books": 2}, "verdicts": {"unexplained": 1, "explained": 1}, "adjudicated": 2,
			  "explained_share": 0.5, "n_outliers": 0, "n_resembles": 1, "years": {"1952": 1, "1954": 1}, "months": {"7": 1},
			  "signatures": [{"label": "on 4 July", "notable": true, "share": 0.5, "baseline": 0.01, "ratio": 50}],
			  "decades": {"1950s": 2}}', 0.1, 0.2, 0, 0.7),
			(1, 1, 'Odd things', 'Odd', 'top terms', 1, '["odd"]', '{"n_outliers": 1}', 0.5, 0.9, 1, 0.2)`,
		`INSERT INTO sighting_family(sighting_id, family_id, distance, typicality, outlier, resembles_explained, assigned_later)
			VALUES (1, 1, 0.1, 0.9, false, true, false), (2, 1, 0.2, 0.8, false, false, false), (3, 2, 0.9, 0.0, true, false, true)`,
		`INSERT INTO sighting_family_neighbors(sighting_id, neighbor_id, rank, sim) VALUES (1, 2, 0, 0.83)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/families")
	if code != 200 {
		t.Fatalf("/families: %d", code)
	}
	mustContain(t, "index", body, "<title>Report families · Test</title>", "2 report families, grouped under 2 broad kinds of report",
		"Lights in the sky (2)", `id="kind-0"`, "built 27 Nov 2026", "(silhouette k=8: 0.200, k=64: 0.110)", "seed 42.",
		"refitting (1 so far", "dates point to a known cause", "<code>shape: light ball</code>", "robust 70%", "unstable 20%",
		`<svg class="map"`, `width:50.00%;background:#1baf7a`)
	code, body = get("/families/1")
	if code != 200 {
		t.Fatalf("/families/1: %d", code)
	}
	mustContain(t, "family", body, "<title>Orange lights · Test</title>", "Orange lights in formation over the capital &lt;b&gt;",
		"Most like these explained reports:", "83% alike · explained as <b>balloon / lantern</b>", "explained (weather balloon)",
		"By year", "By month", "Prosaic signatures", "1950s 2 (100%)", "1–2 of\n2.")
	if strings.Contains(body, "Less typical") {
		t.Error("one page only: no pager")
	}
	_, body = get("/families/list/outliers")
	mustContain(t, "outliers", body, "1 reports</span>", "Something odd", "undated", `>Odd things</a>`)
	_, body = get("/families/list/resembles")
	mustContain(t, "resembles", body, "Washington, United States", "Most like these explained reports:")
	for path, want := range map[string]string{"/families/9": "no such family", "/families/x": "no such family",
		"/families/list/x": "no such list"} {
		if code, body := get(path); code != 404 || body != want {
			t.Errorf("%s: %d %q", path, code, body)
		}
	}
	if _, body := get("/families/1/more"); !strings.HasPrefix(body, "from python") {
		t.Errorf("unrouted shapes go to Python: %q", body)
	}
}
