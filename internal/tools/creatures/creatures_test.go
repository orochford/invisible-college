package creatures

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	reg "dixie/internal/creatures"
	"dixie/internal/db"
	"dixie/internal/profile"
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
	c, _ := p.Acquire(ctx)
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	return p
}

// The tools are in the catalog of an area with the creatures module only, with their preset; creature_link asks.
func TestCreatureToolsAreGatedByTheModule(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	for _, c := range []struct {
		features []string
		on       bool
	}{{[]string{"sightings", "sky"}, false}, {[]string{"texts"}, false}, {[]string{"sightings", "creatures"}, true}} {
		f, _ := profile.ParseFeatures(c.features)
		toolOK := func(n string) bool { return f.Has(profile.ToolModule(n)) }
		presetOK := func(n string) bool { return f.Has(profile.PresetModule(n)) }
		r := agent.GoCatalog(ctx, &agent.NativeEnv{DB: pool, Has: f.Has}, agent.Overrides{}, toolOK, presetOK)
		for _, n := range []string{"creature_search", "creature_get", "creature_link"} {
			if _, ok := r.Get(n); ok != c.on {
				t.Errorf("%v: %s in the catalog = %v", c.features, n, ok)
			}
		}
		if _, ok := r.Presets["creatures"]; ok != c.on {
			t.Errorf("%v: creatures preset = %v", c.features, ok)
		}
		if c.on {
			if l, _ := r.Get("creature_link"); !l.ApprovalDefault {
				t.Error("creature_link must ask for approval")
			}
			if s, _ := r.Get("creature_search"); s.ApprovalDefault {
				t.Error("creature_search asks")
			}
		}
	}
	// a profile's agents get them by preset
	if got := strings.Join(agent.ExpandToolPresets([]string{"creatures", "creature_get"}), ","); got != "creature_search,creature_get,creature_link,creature_candidates" {
		t.Errorf("preset expands to %s", got)
	}
}

func TestCreatureTools(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	if _, err := reg.Seed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO collections(name, slug) VALUES('Field reports', 'field-reports')",
		"INSERT INTO documents(title, source, collection_id) VALUES('Kerinci notes', 'k.pdf', 1)",
		`INSERT INTO sightings(document_id, page_idx, date, year, location, region, country, summary, outcome)
			VALUES (1, 2, '1994-07', 1994, 'Kerinci', 'Jambi', 'Indonesia', 'A short upright primate crossed the trail', 'unresolved')`,
		"INSERT INTO creature_reports(sighting_id, size, evidence) VALUES (1, 'about 1 m', 'footprint cast')",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	f, _ := profile.ParseFeatures([]string{"sightings", "creatures"})
	r := agent.GoCatalog(ctx, &agent.NativeEnv{DB: pool, Has: f.Has}, agent.Overrides{}, func(n string) bool { return f.Has(profile.ToolModule(n)) },
		func(n string) bool { return f.Has(profile.PresetModule(n)) })
	curator := agent.Agent{Name: "curator", Tools: agent.ExpandToolPresets([]string{"creatures"})}
	asked := 0
	ex := agent.Executing{Registry: r, Approve: func(ctx context.Context, a agent.Agent, tool string, args map[string]any) bool {
		asked++
		return tool == "creature_link" && args["note"] != "no"
	}}
	call := func(name, args string) (bool, string) {
		ok, out, _ := agent.Execute(ctx, ex, curator, name, args)
		return ok, out
	}
	ok, out := call("creature_search", `{"category": "hominid"}`)
	if !ok || !strings.Contains(out, "Orang pendek") || strings.Contains(out, "Loch Ness") || strings.Count(out, "\n#") != 4 {
		t.Fatalf("search hominids: %v\n%s", ok, out)
	}
	if ok, out := call("creature_search", `{"query": "nessie"}`); !ok || !strings.HasPrefix(out, "#") || !strings.Contains(out, "Loch Ness Monster (Nessie) [lake/sea monster; unconfirmed]") {
		t.Errorf("search nessie: %s", out)
	}
	if ok, out := call("creature_search", `{"status": "maybe"}`); ok || !strings.Contains(out, "unknown status 'maybe'") {
		t.Errorf("bad status: %v %s", ok, out)
	}
	if ok, out := call("creature_search", `{"query": "unicorn"}`); !ok || out != "No creature in the register matches." {
		t.Errorf("no match: %s", out)
	}
	if ok, out := call("creature_get", `{"creature": "dragon"}`); ok || !strings.Contains(out, "no creature 'dragon'") {
		t.Errorf("get unknown: %s", out)
	}
	// link: asks first; a denial changes nothing
	if ok, out := call("creature_link", `{"creature": "uhang pandak", "sighting_id": 1, "note": "no"}`); ok || out != agent.DeniedText {
		t.Fatalf("denied link: %v %s", ok, out)
	}
	ok, out = call("creature_link", `{"creature": "uhang pandak", "sighting_id": 1, "note": "the witness calls it orang pendek"}`)
	if !ok || !strings.Contains(out, "Linked sighting 1 (A short upright primate crossed the trail) to Orang pendek") || asked != 2 {
		t.Fatalf("link: %v %s (asked %d)", ok, out, asked)
	}
	if ok, out := call("creature_link", `{"creature": "orang pendek", "sighting_id": 1}`); !ok || !strings.Contains(out, "already linked") {
		t.Errorf("link twice: %s", out)
	}
	if ok, out := call("creature_link", `{"creature": "orang pendek", "sighting_id": 999}`); ok || !strings.Contains(out, "no sighting 999") {
		t.Errorf("link a missing sighting: %s", out)
	}
	var by, basis string
	pool.QueryRow(ctx, "SELECT created_by, basis FROM creature_sightings").Scan(&by, &basis)
	if by != "curator" || basis != "agent" {
		t.Errorf("link row: by %q basis %q", by, basis)
	}
	ok, out = call("creature_get", `{"creature": "Orang Pendek"}`)
	for _, w := range []string{"[hominid; status: unconfirmed]", "Regional name: Uhang pandak (Kerinci, Sumatra; Kerinci)",
		"First recorded: early 20th century (Dutch colonial reports) (date uncertain", "Linked sighting reports: 1",
		"- sighting 1 1994-07 · Kerinci, Jambi, Indonesia: A short upright primate crossed the trail [size about 1 m; evidence footprint cast; outcome unresolved]",
		`(doc 1 "Kerinci notes", page 3; linked: agent)`, "Graph entity:"} {
		if !ok || !strings.Contains(out, w) {
			t.Errorf("get: missing %q in\n%s", w, out)
		}
	}
	if ok, out := call("creature_link", `{"creature": "orang pendek", "sighting_id": 1, "unlink": true}`); !ok || !strings.HasPrefix(out, "Unlinked sighting 1") {
		t.Errorf("unlink: %s", out)
	}
}
