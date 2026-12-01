package web

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestAtlasPage(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	for _, q := range []string{
		`UPDATE sightings SET lat = 38.8951234, lon = -77.0364, geo_precision = 'place', source_class = 'D', shape = 'Light' WHERE id = 1`,
		`UPDATE sightings SET lat = 48.85, lon = 2.35, geo_precision = 'place', shape = 'disc' WHERE id = 2`,
		`INSERT INTO sky_checks(sighting_id, time_basis, summary, data) VALUES (1, 'clock', 'Venus low in the west', '{"light": "night"}')`,
		`INSERT INTO flap_runs(created_at, params, n_points, n_flaps, notes) VALUES(now(), '{}', 1, 1, '{}')`,
		`INSERT INTO flaps(run_id, name, description, named_by, start_date, end_date, days, lat, lon, radius_km, place, country,
			n_reports, n_incidents, n_documents, n_sources, kind, expected, ratio, p, source_wide, stats) VALUES
			(1, 'Washington 1952', '', 'model', '1952-07-19', '1952-07-27', 9, 38.9, -77.0, 40, 'Washington', 'United States',
			 2, 1, 1, 1, 'multi-source', 0.25, 8, 0.0000123, 5, '{}')`,
		`INSERT INTO flap_reports(flap_id, sighting_id) VALUES (1, 2), (1, 1)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	// the page: no reports in it, only what the filters need; the map asks /atlas/api for the rest
	code, body := get("/atlas")
	if code != 200 {
		t.Fatalf("/atlas %d", code)
	}
	mustContain(t, "atlas", body, "<title>Test Atlas</title>", atlasTokenSlot, atlasOnlySlot, `"collections":["UFO books"]`,
		`"total":3`, "window.GeoMap", `fetch("/atlas/api/geo?"`)
	if strings.Contains(body, "Orange lights in formation") {
		t.Error("the page should not carry the reports")
	}
	_, body = get("/atlas?d=1950s")
	mustContain(t, "decade filter", body, `<script id="atlas-only" type="application/json">{"n":2,"label":"1950s","back":{},"q":"d=1950s"}</script>`)
	_, body = get("/atlas?flap=1")
	mustContain(t, "flap filter", body, `{"n":2,"label":"flap: Washington 1952","back":{},"q":"flap=1"}`)
	_, body = get("/atlas?c=UFO+books&from=1953&k=evidence&v=x")
	mustContain(t, "rate filter", body, `"label":"collection UFO books · years 1953–… · Sensors: x (with a stated outcome)","back":{"c":"UFO books","from":"1953"}`)
	if strings.Count(body, `id="atlas-only"`) != 1 {
		t.Error("one selection slot")
	}

	type geoOut struct {
		Mode   string          `json:"mode"`
		Points [][]any         `json:"points"`
		Bins   [][]any         `json:"bins"`
		Cats   []gsCatOut      `json:"cats"`
		Hist   [][2]int        `json:"hist"`
		Stats  map[string]int  `json:"stats"`
		Sel    *map[string]any `json:"sel"`
	}
	geo := func(q string) geoOut {
		t.Helper()
		code, body := get("/atlas/api/geo?" + q)
		if code != 200 {
			t.Fatalf("geo %s: %d %s", q, code, body)
		}
		var g geoOut
		if err := json.Unmarshal([]byte(body), &g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := geo("cell=4")
	if g.Mode != "points" || len(g.Points) != 2 || g.Stats["match"] != 3 || g.Stats["placed"] != 2 || g.Stats["unexplained"] != 1 {
		t.Errorf("geo: %+v", g)
	}
	if len(g.Hist) != 2 || g.Hist[0] != [2]int{1952, 1} || g.Cats[0].K != "unexplained" || g.Cats[0].N != 1 {
		t.Errorf("hist, cats: %v %v", g.Hist, g.Cats)
	}
	if g = geo("cell=4&max=1"); g.Mode != "bins" || len(g.Bins) != 2 { // more in view than max: clusters
		t.Errorf("bins: %+v", g)
	}
	for q, want := range map[string]int{"g=explained": 1, "g=-": 0, "y0=1953&y1=1960": 1, "area=r:38.9,-77.0,50": 1,
		"area=p:-80,35%3B-70,35%3B-70,45%3B-80,45": 1, "light=night": 1, "light=none": 2, "q=glowing": 1, "coll=Nope": 0,
		"cb=shape&hide=light": 2, "sel=d%3D1950s": 2, "sel=flap%3D1&g=unexplained": 1} {
		if g := geo(q); g.Stats["match"] != want {
			t.Errorf("%s: match %d, want %d", q, g.Stats["match"], want)
		}
	}
	if g := geo("bbox=0,40,10,50"); g.Stats["inview"] != 1 || len(g.Points) != 1 || g.Points[0][0].(float64) != 2 {
		t.Errorf("bbox: %+v", g)
	}
	if g := geo("bbox=170,-10,-170,10"); g.Stats["inview"] != 0 { // across the antimeridian
		t.Errorf("antimeridian bbox: %+v", g.Stats)
	}
	if g := geo("cb=shape"); len(g.Cats) != 3 || g.Cats[2].K != "_none" || g.Cats[0].N != 1 {
		t.Errorf("shape cats: %+v", g.Cats)
	}
	if g := geo("y0=1953&y1=1960"); len(g.Hist) != 2 { // the histogram keeps every year
		t.Errorf("hist with years: %v", g.Hist)
	}
	// the list, the case card, the CSV
	_, body = get("/atlas/api/list?area=r:48.85,2.35,10")
	mustContain(t, "list", body, `"n":1`, `"id":2`, `"place":"Paris"`, `"group":"explained"`)
	_, body = get("/atlas/api/list")
	mustContain(t, "list all", body, `"n":3`)
	_, body = get("/atlas/api/case/1")
	mustContain(t, "case", body, `"group":"unexplained"`, `"sky":1`, `"light":"night"`, `"page":4`, `"doc":"A book"`, `"coll":"UFO books"`)
	if code, _ := get("/atlas/api/case/99"); code != 404 {
		t.Errorf("case 99: %d", code)
	}
	if code, _ := get("/atlas/api/nothing"); code != 404 {
		t.Errorf("unknown api: %d", code)
	}
	_, body = get("/atlas/api/export.csv")
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "sighting_id,date,year") || !strings.Contains(body, "weather balloon") {
		t.Errorf("csv: %q", body)
	}
	_, body = get("/atlas/api/export.csv?g=unexplained")
	if n := len(strings.Split(strings.TrimSpace(body), "\n")); n != 2 || !strings.Contains(body, "1,1952-07-19,1952") {
		t.Errorf("csv unexplained: %q", body)
	}
}

func TestGeoBase(t *testing.T) {
	_, _, get := anTestServer(t)
	for _, name := range []string{"world-110m", "world-50m", "admin1", "lakes", "rivers", "places"} {
		code, body := get("/geo/base/" + name + ".json")
		var v map[string]any
		if code != 200 || json.Unmarshal([]byte(body), &v) != nil {
			t.Errorf("%s: %d %.80s", name, code, body)
		}
	}
	if code, _ := get("/geo/base/../embed.go"); code != 404 {
		t.Errorf("outside the base maps: %d", code)
	}
	if code, _ := get("/geo/base/nope.json"); code != 404 {
		t.Errorf("unknown base map: %d", code)
	}
	if b, err := worldJSON(); err != nil || !regexp.MustCompile(`"countries"`).Match(b) {
		t.Errorf("world outlines from the binary: %v", err)
	}
}

func TestGeoBaseGzip(t *testing.T) {
	_, s, _ := anTestServer(t)
	req, _ := http.NewRequest("GET", "/geo/base/places.json?t=tok", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip: %d %v", rec.Code, rec.Header())
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(zr)
	if !strings.Contains(string(raw), `"cols":["name","lon","lat","rank","capital"]`) {
		t.Errorf("places: %.100s", raw)
	}
}

func TestGeoArea(t *testing.T) {
	a := parseGeoArea("r:48.85,2.35,50")
	if a == nil || !a.contains(48.9, 2.4) || a.contains(51.5, -0.1) {
		t.Error("radius")
	}
	p := parseGeoArea("p:170,-10;190,-10;190,10;170,10") // a box across the antimeridian
	if p == nil || !p.contains(0, -175) || !p.contains(0, 175) || p.contains(0, 0) {
		t.Error("polygon across the antimeridian")
	}
	for _, bad := range []string{"", "x", "r:1,2", "r:1,2,-3", "p:1,2;3,4", "p:a,b;c,d;e,f"} {
		if parseGeoArea(bad) != nil {
			t.Errorf("%q should not parse", bad)
		}
	}
	if b := parseGeoBBox("170,-10,-170,10"); !b.contains(0, 179) || b.contains(0, 0) {
		t.Error("bbox across the antimeridian")
	}
}
