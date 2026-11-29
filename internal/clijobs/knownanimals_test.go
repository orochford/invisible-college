package clijobs

// knownanimals and habitat on a throwaway database, with GBIF and the tile servers on httptest (canned answers,
// no web), checking the rows, the User-Agent, the cache (a second run asks nothing) and the light context.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dixie/internal/creatures"
	"dixie/internal/gbif"
	"dixie/internal/geo"
	"dixie/internal/geo/geotiff/geotifftest"
)

// fakeGBIF answers species matches, species details, datasets and occurrence facet counts.
type fakeGBIF struct {
	mu     sync.Mutex
	hits   int
	badUA  []string
	months []string
}

var gbifTaxa = map[string]int64{"Ursus americanus": 2433407, "Ursus arctos": 2433433, "Lynx rufus": 2435246, "Puma concolor": 2435099,
	"Felis catus": 2435035, "Cervidae": 5298}

func (f *fakeGBIF) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits++
	if ua := r.Header.Get("User-Agent"); ua != geo.UserAgent {
		f.badUA = append(f.badUA, ua)
	}
	f.mu.Unlock()
	q := r.URL.Query()
	switch {
	case r.URL.Path == "/v1/species/match":
		k, ok := gbifTaxa[q.Get("name")]
		if !ok {
			json.NewEncoder(w).Encode(map[string]any{"matchType": "NONE"})
			return
		}
		rank, mt := "SPECIES", "EXACT"
		if !strings.Contains(q.Get("name"), " ") { // as GBIF answers a genus or family asked for by name
			rank, mt = "FAMILY", "HIGHERRANK"
		}
		json.NewEncoder(w).Encode(map[string]any{"usageKey": k, "canonicalName": q.Get("name"), "rank": rank, "matchType": mt,
			"kingdom": "Animalia"})
	case r.URL.Path == "/v1/species/2440965": // a deer species, in the family Cervidae
		json.NewEncoder(w).Encode(map[string]any{"key": 2440965, "canonicalName": "Odocoileus hemionus", "rank": "SPECIES",
			"vernacularName": "Mule deer", "family": "Cervidae", "genus": "Odocoileus"})
	case strings.HasPrefix(r.URL.Path, "/v1/species/"):
		key := strings.TrimPrefix(r.URL.Path, "/v1/species/")
		for n, k := range gbifTaxa {
			if fmt.Sprint(k) == key {
				json.NewEncoder(w).Encode(map[string]any{"key": k, "canonicalName": n, "rank": "SPECIES"})
				return
			}
		}
		http.NotFound(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/dataset/"):
		k := strings.TrimPrefix(r.URL.Path, "/v1/dataset/")
		lic := map[string]string{"ds-inat": "http://creativecommons.org/licenses/by-nc/4.0/legalcode",
			"ds-museum": "http://creativecommons.org/publicdomain/zero/1.0/legalcode"}[k]
		json.NewEncoder(w).Encode(map[string]any{"key": k, "title": "Dataset " + k, "license": lic})
	case r.URL.Path == "/v1/occurrence/search":
		radius := strings.Split(q.Get("geoDistance"), ",")[2]
		f.mu.Lock()
		f.months = append(f.months, strings.Join(q["month"], ","))
		f.mu.Unlock()
		taxa := map[string]bool{}
		for _, t := range q["taxonKey"] {
			taxa[t] = true
		}
		counts := map[int64]int64{}
		// black bears everywhere within 15 km; brown bears only in the wide ring; deer at 5 km; bobcats at 50 km
		if taxa["2433407"] && radius != "5km" {
			counts[2433407] = 120
		}
		if taxa["2433433"] && radius == "100km" {
			counts[2433433] = 4
		}
		if taxa["5298"] {
			counts[2440965] = 300
		}
		if taxa["2435246"] && radius == "50km" {
			counts[2435246] = 9
		}
		if len(q["month"]) > 0 {
			for k := range counts {
				counts[k] /= 3
			}
		}
		var sp []map[string]any
		var total int64
		for k, n := range counts {
			sp = append(sp, map[string]any{"name": fmt.Sprint(k), "count": n})
			total += n
		}
		json.NewEncoder(w).Encode(map[string]any{"count": total, "facets": []any{
			map[string]any{"field": "SPECIES_KEY", "counts": sp},
			map[string]any{"field": "DATASET_KEY", "counts": []any{map[string]any{"name": "ds-inat", "count": total * 2 / 3},
				map[string]any{"name": "ds-museum", "count": total - total*2/3}}}}})
	default:
		http.NotFound(w, r)
	}
}

func seedCheckReports(t *testing.T, d *tdb) {
	ctx := context.Background()
	if _, err := creatures.Seed(ctx, d.Pool); err != nil {
		t.Fatal(err)
	}
	d.exec(t, `INSERT INTO documents(id, title, source, tags, kind, meta) VALUES (1, 'DEMO field notes', 'demo', '{}', 'pdf', '{}')`)
	d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, date, time_of_day, location, lat, lon, summary, quote, sensors) VALUES
		(1, 1, 0, '1967-10-20', '21:30', 'Bluff Creek', 41.43, -123.70, 'A tall hairy biped crossed the creek bar.', '', '{}'),
		(2, 1, 0, '1999-07', NULL, 'Mount Hood', 45.37, -121.70, 'A large black cat at the edge of a clearing.', '', '{}'),
		(3, 1, 0, '2001', NULL, NULL, NULL, NULL, 'Something big in the woods.', '', '{}'),
		(4, 1, 0, '2005-03-02', NULL, 'Nowhere', 10.0, -150.0, 'An odd thing at sea.', '', '{}')`)
	d.exec(t, `INSERT INTO creature_reports(sighting_id, creature) VALUES (1, 'Bigfoot'), (2, 'large black cat'), (3, 'unknown'), (4, 'thing')`)
	d.exec(t, `INSERT INTO creature_sightings(creature_id, sighting_id, basis) SELECT id, 1, 'extracted' FROM creatures WHERE slug = 'bigfoot'`)
}

func TestKnownAnimals(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	seedCheckReports(t, d)
	fg := &fakeGBIF{}
	srv := httptest.NewServer(fg)
	defer srv.Close()
	old, oldPause := gbif.API, gbifPause
	gbif.API, gbifPause = srv.URL+"/v1", time.Millisecond
	defer func() { gbif.API, gbifPause = old, oldPause }()
	var lines []string
	env := &Env{Pool: d.Pool, Workspace: t.TempDir(), say: func(m string) { lines = append(lines, m) }}
	res, err := Run(ctx, env, []string{"knownanimals"})
	if err != nil {
		t.Fatal(err)
	}
	r := res["result"].(map[string]any)
	if r["checked"] != 2 || r["no_category"] != 1 || r["no_place"] != int64(1) {
		t.Fatalf("result %v\n%s", r, strings.Join(lines, "\n"))
	}
	if len(fg.badUA) > 0 {
		t.Errorf("requests without the honest User-Agent: %v", fg.badUA)
	}
	chk, err := creatures.GetCheck(ctx, d.Pool, 1)
	if err != nil || chk == nil {
		t.Fatal(chk, err)
	}
	if chk.Status != "done" || strings.Join(chk.Categories, ",") != "hominid" || fmt.Sprint(chk.Months) != "[9 10 11]" {
		t.Errorf("check: %+v", chk)
	}
	byName := map[string]creatures.Candidate{}
	for _, c := range chk.Candidates {
		byName[c.Name] = c
	}
	bear := byName["Ursus americanus"]
	if bear.Basis != "gbif" || *bear.Records != 40 || *bear.RecordsAll != 120 || *bear.NearestKM != 15 || bear.Common != "American black bear" {
		t.Errorf("black bear: %+v", bear)
	}
	if b := byName["Ursus arctos"]; b.Basis != "gbif" || *b.NearestKM != 100 || b.RadiusKM != 100 || b.Records != nil || *b.RecordsAll != 4 {
		t.Errorf("brown bear (wide ring only): %+v", b)
	}
	if deer := byName["Odocoileus hemionus"]; deer.Common != "Mule deer" || *deer.NearestKM != 5 || deer.Category != "hominid" {
		t.Errorf("deer under Cervidae: %+v", deer)
	}
	if p := byName["A person: a hunter, hiker or forestry worker, or someone in a costume"]; p.Basis != "table" || p.Kind != "human" {
		t.Errorf("table row: %+v", p)
	}
	if _, ok := byName["Pongo"]; !ok { // GBIF (here) has no exact match: listed from the table, with a note
		t.Error("an unmatched taxon is dropped")
	}
	for i := 1; i < len(chk.Candidates); i++ {
		if chk.Candidates[i].Score > chk.Candidates[i-1].Score {
			t.Error("candidates not best first")
		}
	}
	if chk.Citation == nil || !strings.HasPrefix(*chk.Citation, "GBIF.org (") || !strings.Contains(*chk.Citation, "/occurrence/search?geo_distance=41.43000") {
		t.Errorf("citation %v", chk.Citation)
	}
	if chk.Licences["CC BY-NC 4.0"] == 0 || chk.Licences["CC0 1.0"] == 0 || len(chk.Datasets) != 2 || chk.Datasets[0].Title == "" {
		t.Errorf("licences %v datasets %+v", chk.Licences, chk.Datasets)
	}
	if chk.Light == nil || chk.Light.Summary == "" {
		t.Errorf("light %+v", chk.Light)
	} else if chk.Light.Basis != "no ephemeris" && chk.Light.Light != "night" && chk.Light.Light != "astronomical twilight" {
		t.Errorf("21:30 in October in California: %+v", chk.Light)
	}
	cat, _ := creatures.GetCheck(ctx, d.Pool, 2)
	if cat == nil || strings.Join(cat.Categories, ",") != "feline" || len(cat.Candidates) == 0 || cat.Candidates[0].Basis == "" {
		t.Errorf("black cat check: %+v", cat)
	}
	if strings.Join(cat.Categories, ",") == "feline" && (cat.Light == nil || !strings.Contains(cat.Light.Summary, "no full date")) {
		t.Errorf("a month-only date has no light context: %+v", cat.Light)
	}
	if nc, _ := creatures.GetCheck(ctx, d.Pool, 4); nc == nil || nc.Status != "no category" {
		t.Errorf("no category: %+v", nc)
	}
	// nothing waiting: no request; --redo reads the disk cache only
	n := fg.hits
	if _, err := Run(ctx, env, []string{"knownanimals"}); err != nil || fg.hits != n {
		t.Errorf("a second run asked GBIF %d times (%v)", fg.hits-n, err)
	}
	if _, err := Run(ctx, env, []string{"knownanimals", "--redo"}); err != nil || fg.hits != n {
		t.Errorf("--redo asked GBIF %d times (%v)", fg.hits-n, err)
	}
	// the creature page's sums
	cc, checked, err := creatures.CreatureCandidates(ctx, d.Pool, bigfootID(t, d), 5)
	if err != nil || checked != 1 || len(cc) == 0 || cc[0].Reports != 1 {
		t.Errorf("creature candidates %+v %d %v", cc, checked, err)
	}
}

func bigfootID(t *testing.T, d *tdb) int64 {
	var id int64
	d.Pool.QueryRow(context.Background(), "SELECT id FROM creatures WHERE slug='bigfoot'").Scan(&id)
	return id
}

func TestHabitatCommand(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	seedCheckReports(t, d)
	lat, lon := 45.37, -121.70
	files := map[string][]byte{}
	const sc = 1.0 / 12000
	n := 600
	vals := make([]float64, n*n)
	for i := range vals {
		vals[i] = 30 // grassland
	}
	mPerCol := sc * 111320 * math.Cos(lat*math.Pi/180)
	for y := 295; y <= 305; y++ {
		for x := 300 + int(800/mPerCol); x < 320+int(800/mPerCol); x++ {
			vals[y*n+x] = 80
		}
	}
	files["/wc/"+geo.WorldCoverTile(lat, lon)+".tif"] = geotifftest.Write(geotifftest.Spec{W: n, H: n, Values: vals, TileW: 128, TileH: 128,
		Compression: 8, Origin: [2]float64{lon - 300*sc, lat + 300*sc}, Scale: [2]float64{sc, sc}, EPSG: 4326, NoData: fpp(0)})
	var mu sync.Mutex
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		b, ok := files[r.URL.Path]
		if !ok || r.Header.Get("User-Agent") != geo.UserAgent {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(b))
	}))
	defer srv.Close()
	oW, oE, oG, oP := geo.WorldCoverURL, geo.ETOPOURL, geo.GHSLURL, habitatPause
	geo.WorldCoverURL, geo.ETOPOURL, geo.GHSLURL, habitatPause = srv.URL+"/wc/%s.tif", srv.URL+"/etopo/%s.tif", srv.URL+"/ghsl/R%d_C%d.zip", time.Millisecond
	defer func() { geo.WorldCoverURL, geo.ETOPOURL, geo.GHSLURL, habitatPause = oW, oE, oG, oP }()
	env := &Env{Pool: d.Pool, Workspace: t.TempDir()}
	res, err := Run(ctx, env, []string{"habitat", "--sighting", "2", "--min-free-mb", "100"})
	if err != nil {
		t.Fatal(err)
	}
	if r := res["result"].(map[string]any); r["sampled"] != 1 {
		t.Fatalf("%v", r)
	}
	h, err := creatures.GetHabitat(ctx, d.Pool, 2)
	if err != nil || h == nil {
		t.Fatal(h, err)
	}
	if h.LandCover == nil || *h.LandCover != "grassland" || h.WaterKM == nil || math.Abs(*h.WaterKM-0.8) > 0.03 {
		t.Errorf("habitat %+v", h)
	}
	if h.ElevationM != nil || h.Protected != nil || len(h.Notes) < 2 {
		t.Errorf("no elevation tile or WDPA file: %+v", h)
	}
	if s := h.Sources["land_cover"]; s.Licence != "CC BY 4.0" || !strings.Contains(s.Attribution, "ESA WorldCover") {
		t.Errorf("source %+v", s)
	}
	n0 := hits
	if _, err := Run(ctx, env, []string{"habitat", "--sighting", "2", "--min-free-mb", "100"}); err != nil {
		t.Fatal(err)
	}
	if hits != n0 { // the 404s are remembered and the blocks cached
		t.Errorf("a second run made %d requests", hits-n0)
	}
}

func fpp(v float64) *float64 { return &v }
