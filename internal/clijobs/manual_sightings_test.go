package clijobs

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"dixie/internal/dossierchat"
)

// manualBurst enters n sightings by hand in a burst (Peoria, 2014), plus one without coordinates and one dated only
// by decade, as a researcher would.
func manualBurst(t *testing.T, d *tdb, n int) []int64 {
	t.Helper()
	var ids []int64
	for k := 0; k < n; k++ {
		lat, lon := 40.69+float64(k)*0.002, -89.59+float64(k)*0.002
		m := &dossierchat.Manual{Date: fmt.Sprintf("2014-06-%02d", 10+k%3), Place: "Peoria, IL", Country: "USA", Lat: &lat, Lon: &lon,
			Description: fmt.Sprintf("Orange orb %d over the river, seen by the researcher's witness.", k), Shape: "orb",
			Citation: "Interview notes", Confidence: "medium"}
		if err := dossierchat.CreateManual(context.Background(), d.Pool, m, "", "you"); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.SightingID)
	}
	for _, m := range []*dossierchat.Manual{{Date: "2014-06-11", Place: "Somewhere unknown", Description: "No coordinates.", Citation: "x"},
		{Date: "1960s", Place: "Peoria", Description: "An old memory.", Citation: "y"}} {
		if err := dossierchat.CreateManual(context.Background(), d.Pool, m, "", "Curator"); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.SightingID)
	}
	return ids
}

// The analysis jobs take sightings entered by hand like any other report, from the one source "Researcher", and
// don't trip on their missing fields; extraction never touches them.
func TestManualSightingsInAnalysisJobs(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	seedFlaps(t, d)
	ids := manualBurst(t, d, 6)
	// flaps: no crash; the manual burst joins the Peoria burst as a second source
	out, _ := mustGo(t, d, nil, "flaps", "--rebuild", "--no-names")
	var inFlaps int
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM flap_reports WHERE sighting_id = ANY($1::int[])", ids).Scan(&inFlaps)
	if inFlaps < 6 {
		t.Errorf("manual sightings in flaps: %d\n%s", inFlaps, out)
	}
	var kinds string
	d.Pool.QueryRow(ctx, `SELECT string_agg(DISTINCT f.kind, ',') FROM flaps f JOIN flap_reports r ON r.flap_id=f.id
		WHERE r.sighting_id = ANY($1::int[])`, ids).Scan(&kinds)
	if !strings.Contains(kinds, "multi-source") {
		t.Errorf("the Peoria flap has two sources (a letter and the researcher): %q", kinds)
	}
	rows, err := FamLoad(ctx, d.Pool, "")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, r := range rows {
		for _, id := range ids {
			if r.ID == id {
				seen++
				if r.Coll != "Researcher" {
					t.Errorf("family row %d: collection %q", id, r.Coll)
				}
			}
		}
	}
	if seen != len(ids) {
		t.Errorf("families load %d of %d manual rows", seen, len(ids))
	}
	// extraction leaves the researcher's document alone
	doc, err := dossierchat.ResearcherDoc(ctx, d.Pool)
	if err != nil {
		t.Fatal(err)
	}
	env := &Env{Pool: d.Pool, Workspace: d.WS}
	if n, k, errs, err := env.extractDocument(ctx, doc, "none", "", make(chan struct{}, 1), nil); n != 0 || k != 0 || errs != nil || err != nil {
		t.Errorf("extracting the researcher's document: %d %d %v %v", n, k, errs, err)
	}
	var left int
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM sightings WHERE origin='manual'").Scan(&left)
	if left != len(ids) {
		t.Errorf("manual rows left: %d", left)
	}
}

// geocode (even --redo) never moves coordinates the researcher typed in, and looks up the manual rows without any.
func TestManualSightingsGeocode(t *testing.T) {
	fake := &fakeNominatim{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	old := nominatimURL
	nominatimURL = srv.URL + "/search"
	defer func() { nominatimURL = old }()
	d := newDB(t)
	ids := manualBurst(t, d, 1)
	mustGo(t, d, nil, "geocode", "--redo")
	for _, q := range fake.asks {
		if strings.Contains(strings.ToLower(q), "peoria, il") {
			t.Errorf("asked about a place the researcher placed: %q", q)
		}
	}
	if len(fake.asks) == 0 {
		t.Error("the unplaced manual rows are looked up")
	}
	var lat float64
	var src string
	d.Pool.QueryRow(context.Background(), "SELECT lat, geo_source FROM sightings WHERE id=$1", ids[0]).Scan(&lat, &src)
	if src != "researcher" || lat < 40.68 || lat > 40.7 {
		t.Errorf("researcher's coordinates: %v %s", lat, src)
	}
}

func TestManualSightingsInFamilies(t *testing.T) {
	d := newDB(t)
	seedFamilies(t, d, 1, 300, 1)
	ids := manualBurst(t, d, 4)
	f := newFakeModel(t, d, famReplies)
	out, _ := mustGo(t, d, f, "families", "--rebuild", "--k", "6")
	var n int
	d.Pool.QueryRow(context.Background(), "SELECT count(*) FROM sighting_family WHERE sighting_id = ANY($1::int[])", ids).Scan(&n)
	if n == 0 {
		t.Errorf("manual rows in families: %d\n%s", n, out)
	}
}
