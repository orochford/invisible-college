package web

import (
	"context"
	"strings"
	"testing"
)

func TestFlapsPages(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	if code, body := get("/flaps"); code != 200 || !strings.Contains(body, "Not built yet.") {
		t.Fatalf("empty flaps page: %d", code)
	}
	for _, q := range []string{
		`INSERT INTO flap_runs(created_at, params, n_points, n_flaps, notes) VALUES('2026-11-07 22:50:00+00',
			'{"alpha": 0.00001, "ratio": 4.0, "eps_km": 50.0, "eps_days": 3, "gap_days": 30, "base_years": 3, "min_reports": 5}',
			102268, 2, '{"cell_days": 96221, "sensitivity": {"25 km / 1 d": 238, "50 km / 3 d": 312}}')`,
		`INSERT INTO flaps(run_id, name, description, named_by, start_date, end_date, days, lat, lon, radius_km, place, country,
			n_reports, n_incidents, n_documents, n_sources, kind, expected, ratio, p, source_wide, stats) VALUES
			(1, 'Washington 1952', 'The capital wave', 'model', '1952-07-19', '1952-07-27', 9, 38.9, -77.0, 40, 'Washington', 'United States',
			 2, 1, 1, 1, 'multi-source', 0.25, 8, 0.0000123, 5,
			 '{"sources": [["UFO books", 2]], "typical": [1], "coincidences": [{"kind": "launch", "what": "a rocket", "km": 120.5, "when": "the day before"}, {"kind": "not checked", "what": "x"}]}'),
			(1, 'Paris 1954', '', 'top terms', '1954-10-01', '1954-10-01', 1, 48.8, 2.3, 10, 'Paris', 'France',
			 1, 1, 1, 1, 'one document', 0.1, 10, 0.001, NULL, '{}')`,
		`INSERT INTO flap_reports(flap_id, sighting_id) VALUES (1, 1), (1, 2)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/flaps")
	if code != 200 {
		t.Fatalf("/flaps: %d", code)
	}
	mustContain(t, "index", body, "<title>Flaps · Test</title>", "built 07 Nov 2026", "Washington 1952", "Paris 1954",
		"source-wide ×5.0", "launch: a rocket", "about 50 km across", "below 1e-05", "at least\n4 times the usual number",
		"? of 96221 cell-days with", "25 km / 1 d: 238, 50 km / 3 d: 312", "2 of 2 flaps", `<svg viewBox=`, "Flaps per year, 1952–1954",
		`id="flapmap-cfg"`, `"cat":"multi-source","w":2,"y":1952,"label":"Washington 1952"`, `GeoMap.mount("flapmap")`)
	_, body = get("/flaps?kind=one+document&q=par")
	mustContain(t, "filtered", body, "1 of 2 flaps", `<input type="hidden" name="kind" value="one document">`)
	if strings.Contains(body, "Washington 1952") {
		t.Error("kind filter")
	}
	_, body = get("/flaps?order=oldest")
	if strings.Index(body, "Washington 1952</b>") > strings.Index(body, "Paris 1954</b>") {
		t.Error("oldest first")
	}
	code, body = get("/flaps/1")
	if code != 200 {
		t.Fatalf("/flaps/1: %d", code)
	}
	mustContain(t, "flap", body, "<title>Washington 1952 · Test</title>", "Poisson p 1.2e-05",
		"its usual rate", "120.5 km away · the day before", "2 report(s)", "pill info'>typical", "UFO books 2 (100%)",
		`id="flapone-cfg"`, `"km":40`, "None of these reports has a precise place.", `id="dxdp"`)
	for _, p := range []string{"/flaps/99", "/flaps/x"} {
		if code, body := get(p); code != 404 || body != "no such flap" {
			t.Errorf("%s: %d %q", p, code, body)
		}
	}
}
