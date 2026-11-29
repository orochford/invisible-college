package creatures

import (
	"context"
	"strings"
	"testing"
)

// The reference seeds are well formed: kinds and tiers the tables allow, unique slugs, every case with a source,
// the cases the brief names, and every tradition tied to a creature of the register seed.
func TestReferenceSeedsAreWellFormed(t *testing.T) {
	_, list := RediscoverySeed()
	slugs := map[string]bool{}
	for _, r := range list {
		if slugs[r.Slug] {
			t.Errorf("duplicate slug %s", r.Slug)
		}
		slugs[r.Slug] = true
		if !evIn(r.Kind, RediscoveryKinds) {
			t.Errorf("%s: kind %q", r.Slug, r.Kind)
		}
		for _, c := range r.Categories {
			if !evIn(c, Categories) {
				t.Errorf("%s: category %q", r.Slug, c)
			}
		}
		if r.CommonName == "" || r.Taxon == "" || r.Source == "" || r.Summary == "" || len(r.Regions) == 0 || r.LostText == nil {
			t.Errorf("%s: missing name, taxon, source, summary, regions or when it was lost", r.Slug)
		}
		if r.Kind != "not rediscovered" && (r.FoundText == nil || r.FoundYear == nil) {
			t.Errorf("%s: no rediscovery date", r.Slug)
		}
	}
	for _, s := range []string{"coelacanth", "takahe", "mountain-pygmy-possum", "lord-howe-island-stick-insect",
		"la-palma-giant-lizard", "bermuda-petrel", "javan-rhinoceros-vietnam", "okapi", "giant-panda", "thylacine"} {
		if !slugs[s] {
			t.Errorf("seed lacks %s", s)
		}
	}
	_, creatures := SeedData()
	known := map[string]bool{}
	for _, c := range creatures {
		known[c.Slug] = true
	}
	_, trads := TraditionSeed()
	for _, tr := range trads {
		if !known[tr.Creature] || tr.People == "" || tr.Summary == "" || !evIn(tr.Tier, TraditionTiers) {
			t.Errorf("tradition %s/%s: unknown creature, no people or summary, or tier %q", tr.Creature, tr.People, tr.Tier)
		}
	}
}

func TestEvidenceRegister(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	if _, err := Seed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var bigfoot int64
	pool.QueryRow(ctx, "SELECT id FROM creatures WHERE slug='bigfoot'").Scan(&bigfoot)
	for _, q := range []string{
		"INSERT INTO documents(title, source, author, published) VALUES('Field notes', 'f.pdf', 'A. Ranger', '1958')",
		"INSERT INTO sightings(document_id, page_idx, year, summary) VALUES (1, 0, 1958, 'Tracks by the road')",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	s := func(v string) *string { return &v }
	l := 40.6
	e := EvidenceItem{Kind: "cast", Title: "Bluff Creek cast", CreatureID: &bigfoot, CollectedOn: s("1958-08"),
		Place: s("Bluff Creek"), LengthCM: &l, DermalRidges: s("none reported"), HeldBy: s("a private collection")}
	if err := InsertEvidence(ctx, pool, &e); err != nil {
		t.Fatal(err)
	}
	if e.Status != "unexamined" || e.CollectedYear == nil || *e.CollectedYear != 1958 {
		t.Errorf("defaults: status %q year %v", e.Status, e.CollectedYear)
	}
	// a hoax needs its source, a misidentification what it was
	bad := e
	bad.Status = "hoax"
	if err := UpdateEvidence(ctx, pool, &bad); err == nil || !strings.Contains(err.Error(), "source") {
		t.Errorf("hoax without a source: %v", err)
	}
	bad.Status = "misidentified"
	if err := UpdateEvidence(ctx, pool, &bad); err == nil {
		t.Error("misidentified without identified_as")
	}
	bad.Kind = "ufo"
	if err := InsertEvidence(ctx, pool, &bad); err == nil {
		t.Error("unknown kind accepted")
	}
	doc := int64(1)
	if _, err := AddCustody(ctx, pool, e.ID, Custody{Action: "collected", OnDate: s("1958-08-27"), To: s("road crew")}); err != nil {
		t.Fatal(err)
	}
	if _, err := AddCustody(ctx, pool, e.ID, Custody{Action: "stolen"}); err == nil {
		t.Error("unknown custody action accepted")
	}
	d, _ := GetEvidence(ctx, pool, e.ID)
	if d.Tier() != 0 {
		t.Error("tier 1 without a test")
	}
	if _, err := AddTest(ctx, pool, e.ID, LabTest{}); err == nil {
		t.Error("a test with no lab and no method")
	}
	if _, err := AddTest(ctx, pool, e.ID, LabTest{Lab: "a museum", Method: "morphology", TestedOn: s("1959"),
		Result: "carved", DocumentID: &doc}); err != nil {
		t.Fatal(err)
	}
	if _, err := AddItemSource(ctx, pool, e.ID, 1, nil, "the find", "you"); err != nil {
		t.Fatal(err)
	}
	if ok, err := LinkEvidenceReport(ctx, pool, e.ID, 1); !ok || err != nil {
		t.Fatal(ok, err)
	}
	d, err := GetEvidence(ctx, pool, e.ID)
	if err != nil || d == nil {
		t.Fatal(err)
	}
	if len(d.Chain) != 1 || len(d.Tested) != 1 || len(d.Docs) != 1 || len(d.Linked) != 1 || d.Tier() != 1 ||
		d.CreatureName != "Bigfoot" || *d.Tested[0].Year != 1959 || *d.Tested[0].DocTitle != "Field notes" {
		t.Errorf("detail: %+v", d)
	}
	for _, f := range []EvidenceFilter{{Q: "bluff"}, {Kind: "cast"}, {CreatureID: bigfoot}, {SightingID: 1}, {Status: "unexamined"}} {
		if l, err := ListEvidence(ctx, pool, f); err != nil || len(l) != 1 || l[0].Custody != 1 || l[0].Tests != 1 {
			t.Errorf("filter %+v: %v %d", f, err, len(l))
		}
	}
	if l, _ := ListEvidence(ctx, pool, EvidenceFilter{Kind: "hair"}); len(l) != 0 {
		t.Error("kind filter")
	}
	if ok, _ := DeleteEvidencePart(ctx, pool, e.ID, "test", d.Tested[0].ID); !ok {
		t.Error("remove test")
	}
	if ok, _ := DeleteEvidence(ctx, pool, e.ID); !ok {
		t.Error("delete")
	}
	var n int
	pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM evidence_custody) + (SELECT count(*) FROM evidence_sources)").Scan(&n)
	if n != 0 {
		t.Error("parts outlive the item")
	}
}

func TestReferenceSeedTiersAndComparables(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	if _, err := Seed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	_, rl := RediscoverySeed()
	_, tl := TraditionSeed()
	n, err := SeedReference(ctx, pool)
	if err != nil || n != len(rl)+len(tl) {
		t.Fatalf("seeded %d (%v), want %d", n, err, len(rl)+len(tl))
	}
	pool.Exec(ctx, "DELETE FROM rediscoveries WHERE slug='okapi'")
	if n, _ := SeedReference(ctx, pool); n != 0 {
		t.Errorf("reseeded %d: a deleted row came back", n)
	}
	all, err := Rediscoveries(ctx, pool, "")
	if err != nil || len(all) != len(rl)-1 {
		t.Fatalf("%d cases, %v", len(all), err)
	}
	for i := 1; i < len(all); i++ {
		if a, b := all[i-1].FoundYear, all[i].FoundYear; a == nil && b != nil || a != nil && b != nil && *a > *b {
			t.Errorf("order: %s before %s", all[i-1].Slug, all[i].Slug)
		}
	}
	if l, _ := Rediscoveries(ctx, pool, "not rediscovered"); len(l) != 1 || l[0].Slug != "thylacine" {
		t.Errorf("kind filter: %v", l)
	}
	th, _ := Find(ctx, pool, "thylacine")
	cmp := Comparables(all, th, 0)
	if len(cmp) == 0 || cmp[0].Slug != "thylacine" && cmp[0].Slug != "highland-wild-dog" {
		t.Errorf("thylacine compares first with %v", cmp)
	}
	got := map[string]string{}
	for _, c := range cmp {
		got[c.Slug] = strings.Join(c.Why, "; ")
	}
	if !strings.Contains(got["thylacine"], "same category: canid") || !strings.Contains(got["thylacine"], "Tasmania") {
		t.Errorf("why: %q", got["thylacine"])
	}
	if !strings.Contains(got["mountain-pygmy-possum"], "same region") || strings.Contains(got["mountain-pygmy-possum"], "category") {
		t.Errorf("region-only case: %q", got["mountain-pygmy-possum"])
	}
	if len(Comparables(all, th, 2)) != 2 {
		t.Error("limit")
	}
	// traditions
	bf, _ := Find(ctx, pool, "bigfoot")
	tr, err := ListTraditions(ctx, pool, TraditionFilter{CreatureID: bf.ID})
	if err != nil || len(tr) != 1 || tr[0].Names[0] != "Sásq'ets" || tr[0].IdentificationNote == nil || tr[0].Tier != "historical account" {
		t.Fatalf("bigfoot traditions: %v %+v", err, tr)
	}
	if l, _ := ListTraditions(ctx, pool, TraditionFilter{Q: "N'ha-a-itk"}); len(l) != 1 || l[0].CreatureName != "Ogopogo" {
		t.Errorf("search by name: %v", l)
	}
	if err := InsertTradition(ctx, pool, &Tradition{CreatureID: &bf.ID, People: "x", Tier: "modern sighting"}); err == nil {
		t.Error("a tradition filed as a modern sighting")
	}
	if err := InsertTradition(ctx, pool, &Tradition{CreatureID: &bf.ID}); err == nil {
		t.Error("a tradition with no people")
	}
	// report tiers
	pool.Exec(ctx, "INSERT INTO documents(title, source) VALUES('d', 'd.pdf')")
	pool.Exec(ctx, "INSERT INTO sightings(document_id, summary) VALUES (1, 'x')")
	Link(ctx, pool, bf.ID, 1, "you", "", "you")
	if ok, err := SetTier(ctx, pool, bf.ID, 1, "modern sighting"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := SetTier(ctx, pool, bf.ID, 1, "rumour"); err == nil {
		t.Error("unknown tier")
	}
	if ok, _ := SetTier(ctx, pool, bf.ID, 99, "tradition"); ok {
		t.Error("tier on a missing link")
	}
	reps, _ := Reports(ctx, pool, bf.ID, 0)
	if len(reps) != 1 || reps[0].Tier == nil || *reps[0].Tier != "modern sighting" {
		t.Errorf("Reports tier: %+v", reps)
	}
	SetTier(ctx, pool, bf.ID, 1, "")
	if m, _ := Tiers(ctx, pool, bf.ID); len(m) != 0 {
		t.Error("cleared tier stays")
	}
}

func TestUpgradeAgentTools(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	pool.Exec(ctx, "INSERT INTO agents(name, system_prompt, tools) VALUES ('curator', '', ARRAY['creature_get']), ('folklorist', '', ARRAY['tradition_search'])")
	n, err := UpgradeAgentTools(ctx, pool, map[string][]string{"curator": {"creature_get", "evidence_get", "evidence_add", "web_search"},
		"folklorist": {"tradition_search"}, "nobody": {"evidence_get"}})
	if err != nil || n != 1 {
		t.Fatalf("changed %d, %v", n, err)
	}
	var tools []string
	pool.QueryRow(ctx, "SELECT tools FROM agents WHERE name='curator'").Scan(&tools)
	if strings.Join(tools, ",") != "creature_get,evidence_get,evidence_add" {
		t.Errorf("curator tools %v", tools)
	}
	pool.Exec(ctx, "UPDATE agents SET tools=ARRAY['creature_get'] WHERE name='curator'")
	if n, _ := UpgradeAgentTools(ctx, pool, map[string][]string{"curator": {"evidence_get"}}); n != 0 {
		t.Error("ran twice")
	}
}

func TestYearOf(t *testing.T) {
	for in, want := range map[string]int{"1967-10-20": 1967, "c. 1890": 1890, "late 7th century, c. 700": 700, "500 BCE": -500} {
		if y := YearOf(in); y == nil || *y != want {
			t.Errorf("YearOf(%q) = %v", in, y)
		}
	}
	if YearOf("undated") != nil || YearOf("7th century") != nil {
		t.Error("a year out of nothing")
	}
}
