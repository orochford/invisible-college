package creatures

import (
	"context"
	"strings"
	"testing"

	"dixie/internal/agent"
	reg "dixie/internal/creatures"
	"dixie/internal/profile"
)

func TestCreatureCandidatesTool(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	if _, err := reg.Seed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO documents(title, source) VALUES('DEMO notes', 'd.pdf')",
		`INSERT INTO sightings(document_id, date, location, lat, lon, summary) VALUES (1, '1967-10-20', 'Bluff Creek', 41.43, -123.7, 'A tall hairy biped')`,
		`INSERT INTO creature_sightings(creature_id, sighting_id, basis) SELECT id, 1, 'extracted' FROM creatures WHERE slug='bigfoot'`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	f, _ := profile.ParseFeatures([]string{"sightings", "creatures"})
	r := agent.GoCatalog(ctx, &agent.NativeEnv{DB: pool, Has: f.Has}, agent.Overrides{}, func(n string) bool { return f.Has(profile.ToolModule(n)) },
		func(n string) bool { return f.Has(profile.PresetModule(n)) })
	if s, ok := r.Get("creature_candidates"); !ok || s.ApprovalDefault {
		t.Fatal("creature_candidates: in the catalog, without approval")
	}
	cur := agent.Agent{Name: "naturalist", Tools: agent.ExpandToolPresets([]string{"creatures"})}
	call := func(args string) (bool, string) {
		ok, out, _ := agent.Execute(ctx, agent.Executing{Registry: r}, cur, "creature_candidates", args)
		return ok, out
	}
	if ok, out := call(`{"sighting_id": 1}`); !ok || !strings.Contains(out, "has not had the known-animal check") || !strings.Contains(out, "Habitat: not sampled") {
		t.Errorf("unchecked: %s", out)
	}
	n, k, near := int64(40), int64(120), 15.0
	key := int64(2433407)
	lat, lon := 41.43, -123.7
	cite := "GBIF.org (29 November 2026) GBIF Occurrence Search https://www.gbif.org/occurrence/search?x"
	if err := reg.SaveCheck(ctx, pool, &reg.ReportCheck{SightingID: 1, Status: "done", Categories: []string{"hominid"}, Lat: &lat, Lon: &lon,
		Light: &reg.Light{Summary: "night (sun -25.0°), the moon below the horizon"}, Licences: map[string]int64{"CC0 1.0": 30},
		Citation: &cite, Candidates: []reg.Candidate{
			{TaxonKey: &key, Name: "Ursus americanus", Common: "American black bear", Category: "hominid", Score: 0.5, Basis: "gbif",
				Records: &n, RecordsAll: &k, NearestKM: &near, RadiusKM: 50, Why: "stands upright"},
			{Name: "A person in a costume", Category: "hominid", Score: 0.3, Basis: "table", Kind: "human", Why: "hoaxes"}}}); err != nil {
		t.Fatal(err)
	}
	water, elev := 0.4, 210.0
	lc := "tree cover"
	if err := reg.SaveHabitat(ctx, pool, &reg.HabitatRow{SightingID: 1, Lat: lat, Lon: lon, WaterKM: &water, ElevationM: &elev, LandCover: &lc,
		Sources: map[string]reg.HabitatSource{"land_cover": {Name: "ESA WorldCover 10 m", Licence: "CC BY 4.0"}}}); err != nil {
		t.Fatal(err)
	}
	ok, out := call(`{"sighting_id": 1}`)
	for _, w := range []string{"never a verdict", "- American black bear (Ursus americanus) [hominid; weight 0.500]: 40 GBIF record(s) in season, 120 in any month within 50 km, nearest within 15 km. stands upright",
		"- A person in a costume [hominid; weight 0.300]: from the look-alike table", "GBIF records by licence: CC0 1.0 30.", "Cite: GBIF.org",
		"Light: night", "Habitat: land cover tree cover; open water 0.40 km; elevation 210 m.", "Habitat sources: ESA WorldCover 10 m (CC BY 4.0)."} {
		if !ok || !strings.Contains(out, w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
	if ok, out := call(`{"creature": "Sasquatch"}`); !ok || !strings.Contains(out, "across 1 checked report(s) of Bigfoot") || !strings.Contains(out, "American black bear (Ursus americanus): listed for 1 report(s)") {
		t.Errorf("by creature: %s", out)
	}
	if ok, out := call(`{}`); ok || !strings.Contains(out, "give a sighting_id or a creature") {
		t.Errorf("no argument: %s", out)
	}
}
