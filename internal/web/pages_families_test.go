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

// anTestServer is a Go server over a throwaway database (migrations applied, token "tok", one collection,
// document and three sightings).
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
	s := New(pool, "Test", "test", "")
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
			  "countries": {"United States": 1, "France": 1, "not stated": 0}, "examples": [1, 2],
			  "signatures": [{"label": "on 4 July", "notable": true, "share": 0.5, "baseline": 0.01, "ratio": 50}],
			  "decades": {"1950s": 2}}', 0.1, 0.2, 0, 0.7),
			(1, 1, 'Odd things', 'Odd', 'top terms', 1, '["odd"]', '{"n_outliers": 1}', 0.5, 0.9, 1, 0.2)`,
		`INSERT INTO sighting_family(sighting_id, family_id, distance, typicality, outlier, resembles_explained, assigned_later)
			VALUES (1, 1, 0.1, 0.9, false, true, false), (2, 1, 0.2, 0.8, false, false, false), (3, 2, 0.9, 0.0, true, false, true)`,
		`INSERT INTO sighting_family_neighbors(sighting_id, neighbor_id, rank, sim) VALUES (1, 2, 0, 0.83)`,
		`UPDATE sightings SET lat = 38.9, lon = -77.0, geo_precision = 'place' WHERE id = 1`,
		`UPDATE sightings SET lat = 48.9, lon = 2.3, geo_precision = 'country' WHERE id = 2`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/families")
	if code != 200 {
		t.Fatalf("/families: %d", code)
	}
	mustContain(t, "index", body, "<title>Report families · Test</title>", "2 families in 2 broad kinds",
		"Lights in the sky (2)", `id="kind-0"`, "built 27 Nov 2026", "(silhouette k=8: 0.200, k=64: 0.110)", "seed 42.",
		"regrouping (1 so far", "dates hint at a known cause", "shape: light ball", "loose grouping 20%",
		`width:50.00%;background:#1baf7a`,
		// the plain intro, the summary numbers with their help, the map and the cards
		`<details class="about" data-help="families">`, "What this page shows", "A <b>report family</b> is a group of reports",
		"How families are built.", "How to use this page.", "fewer than 4 descriptive\nwords", `class="q"`, "Reports in a family",
		"of 10; 7 say too little", "Look like explained ones", "Fit no family well",
		`id="fam-map-data"`, `id="mlegend"`, `id="m-all"`, `id="m-clear"`, "grey: all families together", `"bg":[[39,-77,1]]`,
		// every family is one row of the list: filters, sort headers, a heading row per broad kind
		`<tr class="frow" id="fam-row-1" data-id="1" data-kind="kind-0" data-size="2" data-expl="-1" data-verd="few" data-y0="1952" data-y1="1954" data-dec="1950"`,
		`<tbody class="kgroup" id="kind-0"`, `data-kshow="kind-0"`, `id="f-verd"`, `id="f-dec"`, `<option value="1950">1950s</option>`,
		`id="f-group" checked`, `data-sort="size"`, `data-sort="when"`, `aria-label="Show Orange lights on the map"`,
		"50% explained (of 2)", `<div id="fstore" hidden>`,
		`<article class="fcard" id="fam-1"`, "mostly 1952–1954", "(all: 1952–1954)", "France 50% · United States 50%",
		"50% explained, of 2 with a verdict", "Most typical report", "Orange lights in formation over the capital &lt;b&gt;",
		"1952-07-19 · Washington, United States", `data-map="1"`, "How to read this", "1 look explained",
		`<option value="kind-0">`, `id="f-sort"`, `id="fammap"`, "ic-help:")
	if strings.Contains(body, `id="map-fam"`) {
		t.Error("the one-family dropdown is gone")
	}
	if strings.Contains(body, "robust") || strings.Contains(body, `<svg class="map"`) {
		t.Error("the old scatter map and stability words are gone")
	}
	noJargon(t, "families intro", body)
	code, body = get("/families/map/1")
	if code != 200 || body != `{"cells":[[38.5,-76.5,1]],"placed":1}`+"\n" {
		t.Errorf("/families/map/1: %d %q", code, body)
	}
	code, body = get("/families/map?ids=2,1,99,1")
	if code != 200 || body != `{"deg":1,"families":{"1":{"cells":[[38.5,-76.5,1]],"placed":1},"2":{"cells":[],"placed":0}}}`+"\n" {
		t.Errorf("/families/map?ids: %d %q", code, body)
	}
	if code, body = get("/families/map?ids=1&deg=2"); !strings.Contains(body, `"cells":[[39,-77,1]]`) || !strings.Contains(body, `"deg":2`) {
		t.Errorf("/families/map deg=2: %d %q", code, body)
	}
	for _, q := range []string{"/families/map", "/families/map?ids=x", "/families/map?ids=-1"} {
		if code, _ := get(q); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	if code, _ := get("/families/map/x"); code != 404 {
		t.Errorf("/families/map/x: %d", code)
	}
	code, body = get("/families/1")
	if code != 200 {
		t.Fatalf("/families/1: %d", code)
	}
	mustContain(t, "family", body, "<title>Orange lights · Test</title>", "Orange lights in formation over the capital &lt;b&gt;",
		"Most like these explained reports:", "83% alike · explained as <b>balloon / lantern</b>", "explained (weather balloon)",
		"By year", "By month", "Dates that hint at an ordinary cause", "1950s 2 (100%)", "1–2 of\n2.", "firm grouping 70%",
		"How to read this", "falls to 0 for the one furthest away")
	if strings.Contains(body, "Less typical") {
		t.Error("one page only: no pager")
	}
	_, body = get("/families/list/outliers")
	mustContain(t, "outliers", body, "1 reports</span>", "Something odd", "undated", `>Odd things</a>`,
		`data-help="families-outliers"`, "An unusual description is not evidence of anything by itself", "Its family")
	if strings.Contains(body, ">fits no family</span>") || strings.Contains(body, "Typical") {
		t.Error("outliers list: its own flag and the typicality column go without saying")
	}
	noJargon(t, "outliers intro", body)
	_, body = get("/families/list/resembles")
	mustContain(t, "resembles", body, "Washington, United States", "Most like these explained reports:",
		`data-help="families-resembles"`, "It does not explain it.", "Look explained")
	noJargon(t, "resembles intro", body)
	for path, want := range map[string]string{"/families/9": "no such family", "/families/x": "no such family",
		"/families/list/x": "no such list"} {
		if code, body := get(path); code != 404 || body != want {
			t.Errorf("%s: %d %q", path, code, body)
		}
	}
	if code, _ := get("/families/1/more"); code != 404 {
		t.Errorf("unrouted shapes are 404: %d", code)
	}
}

// jargonWords are words a plain intro should not need.
var jargonWords = []string{"k-means", "tf-idf", "svd", "silhouette", "centroid", "cosine", "auc", "p ≥", "out-of-fold",
	"union-find", "jaccard", "embedding", "dag", "attestation", "adjudicated", "macro f1", "brier", "principal"}

// noJargon checks the "What this page shows" panels of a page for statistics and programming words.
func noJargon(t *testing.T, what, body string) {
	t.Helper()
	n := 0
	for rest := body; ; {
		i := strings.Index(rest, `<details class="about"`)
		if i < 0 {
			break
		}
		j := strings.Index(rest[i:], "</details>")
		if j < 0 {
			t.Fatalf("%s: unclosed about panel", what)
		}
		panel := strings.ToLower(rest[i : i+j])
		for _, w := range jargonWords {
			if strings.Contains(panel, w) {
				t.Errorf("%s: jargon %q in the intro", what, w)
			}
		}
		n++
		rest = rest[i+j:]
	}
	if n == 0 {
		t.Errorf("%s: no intro panel", what)
	}
}
