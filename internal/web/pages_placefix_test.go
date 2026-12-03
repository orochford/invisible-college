package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dixie/internal/placefind"
)

func TestPlaceFix(t *testing.T) {
	s, pool, get := homeFixture(t)
	ts := httptest.NewServer(s)
	defer ts.Close()
	post := func(path string, body any) (int, map[string]any) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", ts.URL+path+"?t=tok", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var v map[string]any
		json.Unmarshal(raw, &v)
		if v == nil {
			v = map[string]any{"raw": string(raw)}
		}
		return resp.StatusCode, v
	}
	ctx := context.Background()
	row := func(id int) (lat, lon *float64, label, prec, src *string) {
		if err := pool.QueryRow(ctx, "SELECT lat::float8, lon::float8, geo_label, geo_precision, geo_source FROM sightings WHERE id=$1", id).
			Scan(&lat, &lon, &label, &prec, &src); err != nil {
			t.Fatal(err)
		}
		return
	}
	evLat := func() *float64 {
		var v *float64
		if err := pool.QueryRow(ctx, "SELECT lat FROM events WHERE id=1").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if _, err := pool.Exec(ctx, "INSERT INTO sky_checks(sighting_id, time_basis, summary) VALUES (1, 'noon', 'x')"); err != nil {
		t.Fatal(err)
	}

	code, res := post("/sighting/1/place", map[string]any{"lat": 34.06, "lon": -106.89, "label": "Socorro, New Mexico"})
	if code != 200 || res["by_hand"] != true || res["incident_moved"] != true {
		t.Fatalf("set: %d %v", code, res)
	}
	lat, _, label, prec, src := row(1)
	if lat == nil || math.Abs(*lat-34.06) > 1e-3 || *label != "Socorro, New Mexico" || *prec != "place" || *src != "researcher" {
		t.Errorf("after set: %v %v %v %v", lat, label, prec, src)
	}
	var n int
	pool.QueryRow(ctx, "SELECT count(*) FROM sky_checks WHERE sighting_id=1").Scan(&n)
	if n != 0 {
		t.Error("the sky check should go when the place changes")
	}
	if e := evLat(); e == nil || math.Abs(*e-34.06) > 1e-3 {
		t.Errorf("incident should move to the report: %v", e)
	}

	// typed coordinates far away: the incident stays where the first report is (one report each, first wins)
	if code, res = post("/sighting/2/place", map[string]any{"lat": 34.1, "lon": -106.9}); code != 200 {
		t.Fatalf("coords: %d %v", code, res)
	}
	_, _, label, prec, _ = row(2)
	if *prec != "coordinates" || !strings.HasPrefix(*label, "34.10000, -106.90000") {
		t.Errorf("coords: %v %v", *label, *prec)
	}
	if e := evLat(); e == nil || math.Abs(*e-34.08) > 1e-3 {
		t.Errorf("incident centre of both: %v", *e)
	}

	// undo puts sighting 2 back off the map; a second undo has nothing of ours to undo
	if code, res = post("/sighting/2/place", map[string]any{"undo": true}); code != 200 || res["lat"] != nil {
		t.Fatalf("undo: %d %v", code, res)
	}
	if lat, _, _, _, src := row(2); lat != nil || src != nil {
		t.Errorf("undo: %v %v", lat, src)
	}
	if code, res = post("/sighting/2/place", map[string]any{"undo": true}); code != 400 {
		t.Errorf("second undo: %d %v", code, res)
	}

	// can't be placed
	if code, res = post("/sighting/1/place", map[string]any{"none": true}); code != 200 {
		t.Fatalf("none: %d %v", code, res)
	}
	if lat, _, _, prec, src := row(1); lat != nil || *prec != "none" || *src != "researcher" {
		t.Errorf("none: %v %v %v", lat, *prec, *src)
	}
	if e := evLat(); e != nil {
		t.Errorf("incident with no placed report should have no position: %v", *e)
	}

	for _, bad := range []map[string]any{{"lat": 91.0, "lon": 0.0}, {"lat": 10.0}, {}} {
		if code, _ := post("/sighting/1/place", bad); code != 400 {
			t.Errorf("%v: %d", bad, code)
		}
	}
	if code, _ := post("/sighting/999/place", map[string]any{"lat": 1.0, "lon": 1.0}); code != 400 {
		t.Errorf("missing sighting: %d", code)
	}
	if code, _ := get("/sighting/1/place?t=tok"); code != 405 {
		t.Errorf("GET on the place: %d", code)
	}

	// search goes to Nominatim with the honest User-Agent
	var ua, q string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua, q = r.Header.Get("User-Agent"), r.URL.Query().Get("q")
		w.Write([]byte(`[{"lat": "46.853", "lon": "-121.760", "display_name": "Mount Rainier, Pierce County, Washington, United States", "category": "natural", "type": "volcano"}]`))
	}))
	defer fake.Close()
	old := placefind.URL
	placefind.URL = fake.URL
	defer func() { placefind.URL = old }()
	code, body := get("/sighting/place/search?t=tok&q=Mount+Rainier")
	if code != 200 || !strings.Contains(body, `"label":"Mount Rainier, Pierce County, Washington, United States"`) ||
		!strings.Contains(body, `"kind":"natural/volcano"`) || q != "Mount Rainier" || !strings.HasPrefix(ua, "Dixie-InvisibleCollege/1.0") {
		t.Errorf("search: %d %s (q %q, ua %q)", code, body, q, ua)
	}

	// the incident page offers the dialog and marks a place set by hand
	_, page := get("/incident/1?t=tok")
	wantAll(t, "incident page", page, `data-fix-place="1"`, `place set by hand`, `id="dxpf"`)
}

func TestParseCoords(t *testing.T) {
	for in, want := range map[string][2]float64{"46.85, -121.76": {46.85, -121.76}, "46.85 -121.76": {46.85, -121.76},
		"46.85N 121.76W": {46.85, -121.76}, "33.9S, 18.4E": {-33.9, 18.4}} {
		la, lo, ok := placefind.ParseCoords(in)
		if !ok || math.Abs(la-want[0]) > 1e-9 || math.Abs(lo-want[1]) > 1e-9 {
			t.Errorf("%q: %v %v %v", in, la, lo, ok)
		}
	}
	for _, bad := range []string{"", "91, 0", "abc", "1,2,3"} {
		if _, _, ok := placefind.ParseCoords(bad); ok {
			t.Errorf("%q should fail", bad)
		}
	}
}
