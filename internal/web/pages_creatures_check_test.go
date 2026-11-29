package web

import (
	"context"
	"testing"

	"dixie/internal/creatures"
)

func TestCreatureReportCheckPage(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	if _, err := creatures.Seed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var bigfoot int64
	pool.QueryRow(ctx, "SELECT id FROM creatures WHERE slug='bigfoot'").Scan(&bigfoot)
	for _, q := range []string{
		"UPDATE sightings SET lat=41.43, lon=-123.7 WHERE id=1",
		"INSERT INTO creature_sightings(creature_id, sighting_id, basis) VALUES (" + itoa64(bigfoot) + ", 1, 'extracted'), (" + itoa64(bigfoot) + ", 2, 'extracted')",
		"INSERT INTO creature_reports(sighting_id, creature, size) VALUES (1, 'Sasquatch', 'over 2 m')",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	// not checked yet
	code, body := get("/creatures/report/1")
	if code != 200 {
		t.Fatalf("/creatures/report/1: %d", code)
	}
	mustContain(t, "unchecked", body, "Report #1", "Possible misidentifications", "never a verdict", "Not checked yet", "Not sampled yet",
		"Sasquatch", "over 2 m", ">Bigfoot</a>")
	n, k, near := int64(40), int64(120), 15.0
	key := int64(2433407)
	cite := "GBIF.org (29 November 2026) GBIF Occurrence Search https://www.gbif.org/occurrence/search?geo_distance=41.43"
	lat, lon := 41.43, -123.7
	if err := creatures.SaveCheck(ctx, pool, &creatures.ReportCheck{SightingID: 1, Status: "done", Categories: []string{"hominid"},
		Lat: &lat, Lon: &lon, Months: []int{9, 10, 11}, Light: &creatures.Light{Summary: "night (sun -25.0°), the moon below the horizon"},
		Licences: map[string]int64{"CC0 1.0": 30, "CC BY-NC 4.0": 10}, Citation: &cite,
		Datasets: nil, Candidates: []creatures.Candidate{
			{TaxonKey: &key, Name: "Ursus americanus", Common: "American black bear", Category: "hominid", Score: 0.5, Basis: "gbif",
				Records: &n, RecordsAll: &k, NearestKM: &near, RadiusKM: 50, Why: "stands upright"},
			{Name: "A person in a costume", Category: "hominid", Score: 0.3, Basis: "table", Kind: "human", Why: "hoaxes"}}}); err != nil {
		t.Fatal(err)
	}
	water, elev, pop, tree, rad := 0.4, 210.0, 3.5, 0.82, 500.0
	lc := "tree cover"
	yes := true
	pname := "Six Rivers National Forest (National Forest)"
	if err := creatures.SaveHabitat(ctx, pool, &creatures.HabitatRow{SightingID: 1, Lat: lat, Lon: lon, WaterKM: &water, ElevationM: &elev,
		PopulationKM2: &pop, TreeShare: &tree, TreeRadiusM: &rad, LandCover: &lc, Protected: &yes, ProtectedName: &pname,
		Sources: map[string]creatures.HabitatSource{"land_cover": {Name: "ESA WorldCover 10 m", Version: "v200 (2021)", Licence: "CC BY 4.0",
			Attribution: "© ESA WorldCover project 2021", DOI: "10.5281/zenodo.7254221", Checked: true},
			"elevation": {Name: "ETOPO 2022", Licence: "US Government work"}}}); err != nil {
		t.Fatal(err)
	}
	_, body = get("/creatures/report/1")
	mustContain(t, "checked", body, "American black bear", "Ursus americanus", "https://www.gbif.org/species/2433407",
		"40 record(s) in season, 120 in any month, within 50 km; nearest within 15 km", "A person in a costume",
		"from the table (human), not checked against records", "CC0 1.0: 30 record(s)", "Cite as: GBIF.org (29 November 2026)",
		"months 9, 10, 11", "night (sun -25.0°)", "0.40 km", "82% within 500 m", "210 m", "3.5", "Six Rivers National Forest",
		"doi:<a href=\"https://doi.org/10.5281/zenodo.7254221\"", "US Government work (licence not verified)")
	// the creature page sums it and links each report's check
	_, body = get("/creatures/" + itoa64(bigfoot))
	mustContain(t, "creature", body, "Across 1 checked report(s)", "American black bear", "Listed for", "1 report(s), 120 GBIF record(s) nearby (any month)", "Habitat of the reports",
		"within 1 km of open water", `/creatures/report/1?t=`, "Each report's check", "not checked")
	if code, _ := get("/creatures/report/999"); code != 404 {
		t.Errorf("missing report: %d", code)
	}
	if code, _ := get("/creatures/report/x"); code != 404 {
		t.Errorf("bad id: %d", code)
	}
}
