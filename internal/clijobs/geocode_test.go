package clijobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeNominatim answers by query and records what was asked, by whom.
type fakeNominatim struct {
	mu   sync.Mutex
	asks []string
	ua   string
}

var nominatimAnswers = map[string]string{
	"alice, texas, united states":     `[{"lat": "27.7522", "lon": "-98.0697", "display_name": "Alice, Jim Wells County, Texas, United States", "place_rank": 16, "category": "place"}]`,
	"cascade, idaho, united states":   `[{"lat": "44.5", "lon": "-116.0", "display_name": "Cascade Street, Boise, Idaho, United States", "place_rank": 26, "category": "highway"}]`,
	"idaho, united states":            `[{"lat": "44.2", "lon": "-114.6", "display_name": "Idaho, United States", "place_rank": 8, "class": "boundary"}]`,
	"south of france, france":         `[{"lat": "-35.3", "lon": "149.1", "display_name": "French Embassy, Canberra, Australia", "place_rank": 30, "category": "office"}]`,
	"france":                          `[{"lat": "46.6", "lon": "1.88", "display_name": "France", "place_rank": 4, "category": "boundary"}]`,
	"atlantis, united states":         `[]`,
	"broken, united states":           `oops`,
	"lubbock, texas, united states":   `[{"lat": "33.5846", "lon": "-101.8456", "display_name": "Lubbock, Lubbock County, Texas, United States", "place_rank": 16, "category": "place"}]`,
	"münchen, germany":                `[{"lat": "48.137", "lon": "11.575", "display_name": "München, Bayern, Deutschland", "place_rank": 16, "category": "place"}]`,
	"germany":                         `[{"lat": "51.1", "lon": "10.4", "display_name": "Deutschland", "place_rank": 4, "category": "boundary"}]`,
	"farmington, new mexico, usa":     `[{"lat": "36.7281", "lon": "-108.2187", "display_name": "Farmington, San Juan County, New Mexico, United States", "place_rank": 16, "category": "place"}]`,
}

func (f *fakeNominatim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if st := r.URL.Query().Get("state"); st != "" { // Go's structured lookup of a US state, as Python's free text
		q = st + ", " + r.URL.Query().Get("country")
	}
	f.mu.Lock()
	f.asks = append(f.asks, q)
	f.ua = r.Header.Get("User-Agent")
	f.mu.Unlock()
	if r.URL.Query().Get("format") != "jsonv2" || r.URL.Query().Get("limit") != "1" {
		http.Error(w, "bad params", 400)
		return
	}
	if strings.EqualFold(q, "server down, united states") {
		http.Error(w, "down", 500)
		return
	}
	ans, ok := nominatimAnswers[strings.ToLower(q)]
	if !ok {
		ans = "[]"
	}
	if ans == "oops" { // a 200 that isn't JSON: Python's r.json() raises; keep it out of the main run
		ans = "[]"
	}
	w.Write([]byte(ans))
}

func seedGeocode(t *testing.T, d *tdb) {
	seedLibrary(t, d)
	d.exec(t, `INSERT INTO sightings(id, document_id, date, location, region, country, quote, geo_precision, geo_source, geo_label, lat, lon) VALUES
		(1, 1, '1964-04-24', 'near Alice, Texas (the Smith farm)', 'Texas', 'United States', '', NULL, NULL, NULL, NULL, NULL),
		(2, 1, NULL, 'grid 37SFU 271 345 near the wadi', NULL, 'Syria', '', NULL, NULL, NULL, NULL, NULL),
		(3, 6, NULL, 'at 34°05''N 106°54''W', NULL, NULL, '', NULL, NULL, NULL, NULL, NULL),
		(4, 6, NULL, 'in orbit', 'low earth orbit', 'United States', '', NULL, NULL, NULL, NULL, NULL),
		(5, 2, NULL, 'Cascade', 'Idaho', 'United States', '', NULL, NULL, NULL, NULL, NULL),
		(6, 2, NULL, 'South of France', NULL, 'France', '', NULL, NULL, NULL, NULL, NULL),
		(7, 3, NULL, 'Atlantis', NULL, 'United States', '', NULL, NULL, NULL, NULL, NULL),
		(8, 3, NULL, 'Server down', NULL, 'United States', '', NULL, NULL, NULL, NULL, NULL),
		(9, 4, NULL, '5 miles north of Lubbock, Texas', 'Texas', 'United States', '', NULL, NULL, NULL, NULL, NULL),
		(10, 4, NULL, 'München', NULL, 'Germany', '', NULL, NULL, NULL, NULL, NULL),
		(11, 5, NULL, 'Farmington', 'New Mexico', 'USA', '', NULL, NULL, NULL, NULL, NULL),
		(12, 5, NULL, '3g Kensington Circle, Uniontown', 'Pennsylvania', 'United States', '', NULL, NULL, NULL, NULL, NULL),
		(13, 1, NULL, NULL, NULL, NULL, '', NULL, NULL, NULL, NULL, NULL),
		(14, 1, NULL, 'Washington', NULL, 'United States', '', 'place', 'nominatim', 'Washington, District of Columbia, United States', 38.9, -77.0),
		(15, 1, NULL, 'Main Street', NULL, 'United States', '', 'place', 'nominatim', 'Joe''s Diner, Main Street, Springfield, United States', 39.8, -89.6),
		(16, 1, NULL, 'Ottawa', NULL, 'Canada', '', 'place', 'nominatim', 'Ottawa, Illinois, United States', 41.3, -88.8),
		(17, 6, NULL, '18SUJ2337106519', NULL, 'United States', '', NULL, NULL, NULL, NULL, NULL)`)
	d.exec(t, `INSERT INTO sky_checks(sighting_id, time_basis, summary) VALUES (16, 'noon', 'x'), (14, 'noon', 'y')`)
	// earlier lookups: a hit, a miss, and one a later check rejects (a street found for a place name)
	d.exec(t, `INSERT INTO geocache(query, lat, lon, label, precision, source, category) VALUES
		('uniontown, pennsylvania, united states', 39.9, -79.72, 'Uniontown, Fayette County, Pennsylvania, United States', 'place', 'nominatim', 'place'),
		('3g kensington circle, uniontown, pennsylvania, united states', NULL, NULL, NULL, NULL, 'nominatim', NULL),
		('texas, united states', 31.0, -100.0, 'Texas, United States', 'region', 'nominatim', 'boundary'),
		('old place, x', 10, 10, 'Oak Lodge, Somewhere', 'place', 'nominatim', NULL),
		('main street, united states', 39.8, -89.6, 'Joe''s Diner, Main Street, Springfield, United States', 'place', 'nominatim', NULL)`)
}

// pyGeocode runs the Python command with its Nominatim URL pointed at the fake server.
func pyGeocode(t *testing.T, d *tdb, url string, argv ...string) (string, map[string]any) {
	t.Helper()
	js, _ := json.Marshal(argv)
	cmd := pyCmd(context.Background(), t, d, fmt.Sprintf(`
import dixie.geocode as g
g.NOMINATIM = %q
import asyncio, json
from dixie import cli
async def main():
    a = cli._finish(cli.build_parser().parse_args(%s))
    db, repo, rag, ws = await cli._env(None)
    try:
        res = await cli.JOBS[a.cmd](repo, rag, ws, a)
    finally:
        await db.close()
    print("RESULT " + json.dumps(res, default=str))
asyncio.run(main())
`, url, js))
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python %v: %v\n%s\n%s", argv, err, out.String(), errb.String())
	}
	text, res, _ := strings.Cut(out.String(), "RESULT ")
	var m map[string]any
	json.Unmarshal([]byte(res), &m)
	return text, m
}

func geoRows(t *testing.T, d *tdb) ([]map[string]any, []map[string]any) {
	return rows(t, d, "SELECT id, lat, lon, geo_label, geo_precision, geo_source FROM sightings"),
		rows(t, d, "SELECT query, lat, lon, label, precision, source, category FROM geocache")
}

func TestGeocodeParity(t *testing.T) {
	fake := &fakeNominatim{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	old := nominatimURL
	nominatimURL = srv.URL + "/search"
	defer func() { nominatimURL = old }()

	dp, dg := newDB(t), newDB(t)
	seedGeocode(t, dp)
	seedGeocode(t, dg)
	byID := func(r map[string]any) string { return fmt.Sprint(r["id"]) }
	// Go looks a US state up by name (state:idaho), Python as free text (idaho, united states): same answer.
	byQuery := func(r map[string]any) string {
		q := fmt.Sprint(r["query"])
		if st, ok := strings.CutPrefix(q, "state:"); ok {
			q = st + ", united states"
			r["query"] = q
		}
		return q
	}
	for _, argv := range [][]string{{"geocode"}, {"geocode", "--recheck"}, {"geocode", "-c", "blue book", "--redo"}} {
		fake.asks = nil
		pyOut, pyRes := pyGeocode(t, dp, srv.URL+"/search", argv...)
		pyAsks, pyUA := fake.asks, fake.ua
		fake.asks = nil
		start := time.Now()
		goArgv := argv
		if len(argv) > 1 && argv[1] == "--recheck" {
			goArgv = append(append([]string{}, argv...), "--refresh-kinds", "0") // Python has no such step
		}
		goOut, res := runGo(t, dg, goArgv...)
		goAsks := fake.asks
		ps, pc := geoRows(t, dp)
		gs, gc := geoRows(t, dg)
		sameRows(t, fmt.Sprint(argv, " sightings"), ps, gs, byID)
		for _, r := range gc {
			byQuery(r)
		}
		sameRows(t, fmt.Sprint(argv, " geocache"), pc, gc, byQuery, "at")
		recheck := len(argv) > 1 && argv[1] == "--recheck"
		if recheck {
			// Go no longer resets a sighting placed at its state (Python redid it and found the same state), so the
			// counts differ; the rows above must still match.
			if !strings.Contains(goOut, "2 sightings to redo") {
				t.Errorf("recheck: %s", goOut)
			}
			continue
		}
		sameLines(t, fmt.Sprint(argv), pyOut, goOut)
		if fmt.Sprint(pyAsks) != fmt.Sprint(goAsks) {
			t.Errorf("%v: lookups differ:\n py %v\n go %v", argv, pyAsks, goAsks)
		}
		if fake.ua != pyUA || !strings.HasPrefix(fake.ua, "Dixie-InvisibleCollege/1.0 (research workbench") {
			t.Errorf("User-Agent: py %q, go %q", pyUA, fake.ua)
		}
		if n := len(goAsks); n > 1 && time.Since(start) < time.Duration(n-1)*1100*time.Millisecond {
			t.Errorf("%d lookups in %s: faster than one every 1.1 s", n, time.Since(start))
		}
		if !jsonEqual(pyRes, res["result"]) {
			t.Errorf("%v result:\n py %v\n go %v", argv, pyRes, res["result"])
		}
		t.Logf("%v: %d lookups; %s", argv, len(goAsks), strings.TrimSpace(goOut))
	}
}

func TestGeoQueries(t *testing.T) {
	s := func(v string) *string { return &v }
	got := geoQueries(s("3g Kensington Circle, Uniontown"), s("Pennsylvania"), s("United States"))
	want := []geoQuery{{"3g Kensington Circle, Uniontown, Pennsylvania, United States", "place"},
		{"Uniontown, Pennsylvania, United States", "place"}, {"state:Pennsylvania", "region"}, {"United States", "country"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("queries:\n got  %v\n want %v", got, want)
	}
	if q := geoQueries(s("Mt Rainer"), s("State of Washington"), s("USA")); fmt.Sprint(q) != fmt.Sprint([]geoQuery{
		{"Mt Rainer, State of Washington, USA", "place"}, {"state:Washington", "region"}, {"USA", "country"}}) {
		t.Errorf("state region: %v", q)
	}
	dc := &geoHit{label: "Washington, District of Columbia, United States"}
	if acceptable(dc, "washington, united states", s("United States")) || !acceptable(dc, "washington, d.c., united states", s("United States")) {
		t.Error("Washington DC should be accepted only when the query names DC")
	}
	if q := geoQueries(s("東京都庁"), nil, s("Japan")); len(q) != 2 || q[0].q != "東京都庁, Japan" {
		t.Errorf("non-ASCII place: %v", q)
	}
}

func TestGeocodeRecheckKindsAndStates(t *testing.T) {
	fake := &fakeNominatim{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	old := nominatimURL
	nominatimURL = srv.URL + "/search"
	defer func() { nominatimURL = old }()
	oldSleep := sleep
	sleep = func(time.Duration) {}
	defer func() { sleep = oldSleep }()
	nominatimAnswers["sixty-five miles from rome, italy"] = `[{"lat": "41.88", "lon": "12.52", "display_name": "Sixty Café, Via delle Cave, Rome, Italy", "place_rank": 30, "category": "amenity"}]`
	nominatimAnswers["italy"] = `[{"lat": "42.6", "lon": "12.6", "display_name": "Italy", "place_rank": 4, "category": "boundary"}]`
	nominatimAnswers["montana, united states"] = `[{"lat": "47.0", "lon": "-109.6", "display_name": "Montana, United States", "place_rank": 8, "category": "boundary"}]`
	defer func() {
		for _, k := range []string{"sixty-five miles from rome, italy", "italy", "montana, united states"} {
			delete(nominatimAnswers, k)
		}
	}()
	d := newDB(t)
	seedLibrary(t, d)
	d.exec(t, `INSERT INTO sightings(id, document_id, location, region, country, quote, geo_precision, geo_source, geo_label, lat, lon) VALUES
		(1, 1, 'sixty-five miles from Rome', NULL, 'Italy', '', 'place', 'nominatim', 'Sixty Café, Via delle Cave, Rome, Italy', 41.88, 12.52),
		(2, 1, 'Great Falls, Montana, baseball stadium', 'Montana', 'United States', '', 'place', 'nominatim',
		 'Baseball Stadium, Tampa, Hillsborough County, Florida, 33620, United States', 28.06, -82.41)`)
	d.exec(t, `INSERT INTO geocache(query, lat, lon, label, precision, source, category) VALUES
		('sixty-five miles from rome, italy', 41.88, 12.52, 'Sixty Café, Via delle Cave, Rome, Italy', 'place', 'nominatim', NULL),
		('baseball stadium, montana, united states', 28.06, -82.41, 'Baseball Stadium, Tampa, Hillsborough County, Florida, 33620, United States', 'place', 'nominatim', 'leisure')`)
	out, _ := runGo(t, d, "geocode", "--recheck")
	if !strings.Contains(out, "looked up 1 older matches again") || !strings.Contains(out, "2 sightings to redo") {
		t.Errorf("recheck:\n%s", out)
	}
	got := rows(t, d, "SELECT id, geo_label, geo_precision FROM sightings ORDER BY id")
	if fmt.Sprint(got[0]["geo_label"]) != "Italy" || fmt.Sprint(got[1]["geo_label"]) != "Montana, United States" {
		t.Errorf("after recheck: %v", got)
	}
}
