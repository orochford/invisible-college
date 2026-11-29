package creatures

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	p, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	c, err := p.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	return p
}

// The starter register is well formed: every category and status is one the table allows, slugs are unique,
// and the ones the brief names are there.
func TestSeedDataIsWellFormed(t *testing.T) {
	v, list := SeedData()
	if v < 1 || len(list) != 15 {
		t.Fatalf("version %d, %d creatures", v, len(list))
	}
	in := func(s string, l []string) bool {
		for _, x := range l {
			if x == s {
				return true
			}
		}
		return false
	}
	slugs := map[string]bool{}
	for _, c := range list {
		if slugs[c.Slug] {
			t.Errorf("duplicate slug %s", c.Slug)
		}
		slugs[c.Slug] = true
		if !in(c.Category, Categories) || !in(c.Status, Statuses) {
			t.Errorf("%s: category %q status %q", c.Slug, c.Category, c.Status)
		}
		if c.Name == "" || c.Summary == "" || c.FirstRecorded == nil || c.FirstSource == nil || len(c.Regions) == 0 {
			t.Errorf("%s: missing name, summary, first record or regions", c.Slug)
		}
		if c.FirstRecordedYear == nil && !c.FirstRecordedUncertain {
			t.Errorf("%s: no year and not marked uncertain", c.Slug)
		}
	}
	for _, s := range []string{"bigfoot", "yeti", "loch-ness-monster", "mokele-mbembe", "chupacabra", "mothman", "thylacine",
		"ogopogo", "jersey-devil", "yowie", "orang-pendek", "almas", "champ", "bunyip", "giant-squid"} {
		if !slugs[s] {
			t.Errorf("missing %s", s)
		}
	}
}

func TestKeyAndMatch(t *testing.T) {
	_, list := SeedData()
	for i := range list {
		list[i].ID = int64(i + 1)
	}
	if Key("Sásq'ets") != "sasqets" || Key("  Loch-Ness  Monster! ") != "loch ness monster" {
		t.Fatalf("%q %q", Key("Sásq'ets"), Key("  Loch-Ness  Monster! "))
	}
	for text, want := range map[string]string{
		"Sasquatch": "bigfoot", "a sasquatch": "bigfoot", "the Loch Ness monster": "loch-ness-monster", "Nessie": "loch-ness-monster",
		"yeti tracks": "yeti", "Tasmanian tiger": "thylacine", "Meh-teh": "yeti", "uhang pandak": "orang-pendek",
		"large black cat": "", "unknown": "", "": "", "Kraken": "giant-squid",
	} {
		got := ""
		if c := Match(list, text); c != nil {
			got = c.Slug
		}
		if got != want {
			t.Errorf("Match(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestSeedRegisterAndLinks(t *testing.T) {
	ctx := context.Background()
	p := newPool(t)
	n, err := Seed(ctx, p)
	if err != nil || n != 15 {
		t.Fatalf("seed: %d %v", n, err)
	}
	if n, err := Seed(ctx, p); err != nil || n != 0 {
		t.Fatalf("second seed: %d %v", n, err)
	}
	// a creature deleted by hand stays deleted for this seed version
	p.Exec(ctx, "DELETE FROM creatures WHERE slug='champ'")
	if n, _ := Seed(ctx, p); n != 0 {
		t.Fatalf("seed put a deleted creature back: %d", n)
	}
	// each has its graph node, of type creature, pointing back at it
	var bad int
	p.QueryRow(ctx, `SELECT count(*) FROM creatures c LEFT JOIN entities e ON e.id = c.entity_id
		WHERE e.type IS DISTINCT FROM 'creature' OR (e.attrs->>'creature_id')::int IS DISTINCT FROM c.id`).Scan(&bad)
	if bad != 0 {
		t.Fatalf("%d creature(s) without a graph node", bad)
	}
	var aliases []string
	p.QueryRow(ctx, "SELECT aliases FROM entities WHERE type='creature' AND name='Bigfoot'").Scan(&aliases)
	if strings.Join(aliases, ",") != "Sasquatch,Sásq'ets" {
		t.Errorf("Bigfoot's entity aliases: %v", aliases)
	}
	c, err := Find(ctx, p, "sásq'ets")
	if err != nil || c == nil || c.Slug != "bigfoot" || c.Category != "hominid" || len(c.RegionalNames) != 1 {
		t.Fatalf("find by regional name: %+v %v", c, err)
	}
	if c2, _ := Find(ctx, p, "#"+itoa(c.ID)); c2 == nil || c2.ID != c.ID {
		t.Fatal("find by id")
	}
	if c3, _ := Find(ctx, p, "no such beast"); c3 != nil {
		t.Fatal("find nonsense")
	}
	hom, _ := List(ctx, p, Filter{Category: "hominid"})
	if len(hom) != 5 { // Bigfoot, Yeti, Yowie, Orang pendek, Almas
		t.Errorf("hominids: %d", len(hom))
	}
	if l, _ := List(ctx, p, Filter{Q: "nessie"}); len(l) != 1 || l[0].Slug != "loch-ness-monster" {
		t.Errorf("q nessie: %v", l)
	}
	if l, _ := List(ctx, p, Filter{Region: "sumatra", Status: "unconfirmed"}); len(l) != 1 || l[0].Slug != "orang-pendek" {
		t.Errorf("region sumatra: %v", l)
	}
	// links
	for _, q := range []string{
		"INSERT INTO collections(name, slug) VALUES('Field reports', 'field-reports')",
		"INSERT INTO documents(title, source, collection_id) VALUES('BC report', 'bc.pdf', 1)",
		`INSERT INTO sightings(document_id, page_idx, date, year, location, country, lat, lon, summary)
			VALUES (1, 0, '1967-10-20', 1967, 'Bluff Creek', 'United States', 41.4, -123.6, 'A tall hairy figure crossed the creek')`,
	} {
		if _, err := p.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	if ok, err := Link(ctx, p, c.ID, 1, "agent", "", "curator"); !ok || err != nil {
		t.Fatalf("link: %v %v", ok, err)
	}
	if ok, _ := Link(ctx, p, c.ID, 1, "agent", "named by the witness", "curator"); ok {
		t.Fatal("second link is not new")
	}
	SaveReport(ctx, p, 1, ReportFields{Size: ptr("over 2 m"), Evidence: ptr("tracks, cast")})
	reps, err := Reports(ctx, p, c.ID, 0)
	if err != nil || len(reps) != 1 || *reps[0].Size != "over 2 m" || reps[0].Note != "named by the witness" || *reps[0].Basis != "agent" {
		t.Fatalf("reports: %+v %v", reps, err)
	}
	srcs, _ := Sources(ctx, p, c)
	if len(srcs) != 1 || srcs[0].Reports != 1 || srcs[0].Collection != "Field reports" {
		t.Errorf("sources: %+v", srcs)
	}
	if got, _ := Get(ctx, p, c.ID); got.Reports != 1 {
		t.Errorf("report count %d", got.Reports)
	}
	if ok, _ := Unlink(ctx, p, c.ID, 1); !ok {
		t.Fatal("unlink")
	}
}

func ptr(s string) *string { return &s }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
