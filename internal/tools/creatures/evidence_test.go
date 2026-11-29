package creatures

import (
	"context"
	"strings"
	"testing"

	"dixie/internal/agent"
	reg "dixie/internal/creatures"
	"dixie/internal/profile"
)

var phase3 = []string{"evidence_search", "evidence_get", "evidence_add", "tradition_search", "tradition_add"}

// The evidence and folklore tools are in the catalog of an area with the creatures module only (the UAP area and
// Scriptorium don't get them, nor their presets); the adding tools ask for approval.
func TestPhase3ToolsAreGatedByTheModule(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	for _, c := range []struct {
		features []string
		on       bool
	}{{[]string{"sightings", "sky"}, false}, {[]string{"texts"}, false}, {[]string{"sightings", "creatures"}, true}} {
		f, _ := profile.ParseFeatures(c.features)
		r := agent.GoCatalog(ctx, &agent.NativeEnv{DB: pool, Has: f.Has}, agent.Overrides{},
			func(n string) bool { return f.Has(profile.ToolModule(n)) }, func(n string) bool { return f.Has(profile.PresetModule(n)) })
		for _, n := range phase3 {
			if profile.ToolModule(n) != profile.Creatures {
				t.Errorf("%s is not a creatures tool", n)
			}
			tool, ok := r.Get(n)
			if ok != c.on {
				t.Errorf("%v: %s in the catalog = %v", c.features, n, ok)
			}
			if ok && tool.ApprovalDefault != strings.HasSuffix(n, "_add") {
				t.Errorf("%s: approval %v", n, tool.ApprovalDefault)
			}
		}
		for _, p := range []string{"evidence", "folklore"} {
			if _, ok := r.Presets[p]; ok != c.on {
				t.Errorf("%v: preset %s = %v", c.features, p, ok)
			}
		}
	}
	if got := strings.Join(agent.ExpandToolPresets([]string{"evidence", "folklore"}), ","); got != strings.Join(phase3, ",") {
		t.Errorf("presets expand to %s", got)
	}
}

func TestEvidenceAndFolkloreTools(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	if _, err := reg.Seed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.SeedReference(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO documents(title, source, author, published) VALUES('Hairy giants', 'b.pdf', 'J. W. Burns', '1929')",
		"INSERT INTO documents(title, source, author, published) VALUES('Later book', 'c.pdf', 'A. Writer', '1961')",
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES (2, 0, '1', 'As Burns (1929) told it, the giants live in the hills.')",
		"INSERT INTO sightings(document_id, page_idx, year, summary) VALUES (2, 0, 1958, 'Tracks seen by a road crew')",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	bf, _ := reg.Find(ctx, pool, "bigfoot")
	reg.Link(ctx, pool, bf.ID, 1, "you", "", "you")
	reg.SetTier(ctx, pool, bf.ID, 1, "modern sighting")
	f, _ := profile.ParseFeatures([]string{"sightings", "creatures"})
	r := agent.GoCatalog(ctx, &agent.NativeEnv{DB: pool, Has: f.Has}, agent.Overrides{}, func(n string) bool { return f.Has(profile.ToolModule(n)) },
		func(n string) bool { return f.Has(profile.PresetModule(n)) })
	folklorist := agent.Agent{Name: "folklorist", Tools: agent.ExpandToolPresets([]string{"creatures", "evidence", "folklore"})}
	asked := 0
	ex := agent.Executing{Registry: r, Approve: func(ctx context.Context, a agent.Agent, tool string, args map[string]any) bool {
		asked++
		return args["note"] != "deny"
	}}
	call := func(name, args string) (bool, string) {
		ok, out, _ := agent.Execute(ctx, ex, folklorist, name, args)
		return ok, out
	}
	if ok, out := call("evidence_search", `{}`); !ok || out != "No item in the evidence register matches." {
		t.Fatalf("empty register: %s", out)
	}
	// adding asks; a denial adds nothing
	if ok, out := call("evidence_add", `{"title": "Cast", "note": "deny"}`); ok || out != agent.DeniedText {
		t.Fatalf("denied: %s", out)
	}
	ok, out := call("evidence_add", `{"title": "Bluff Creek cast", "kind": "cast", "creature": "sasquatch", "collected_on": "1958-08",
		"place": "Bluff Creek", "length_cm": 40.6, "dermal_ridges": "none reported", "document_id": 2, "page": 1, "sighting_id": 1}`)
	if !ok || !strings.Contains(out, "Added evidence item #1 Bluff Creek cast [cast; unexamined]. Also attached doc 2, linked sighting 1.") {
		t.Fatalf("add: %v %s", ok, out)
	}
	if ok, out := call("evidence_add", `{"step": "custody", "item_id": 1, "custody_action": "transferred", "date": "1959",
		"from": "road crew", "to": "a museum", "note": "as the field notes say", "document_id": 1, "page": 1}`); !ok || !strings.Contains(out, "1959 transferred") {
		t.Fatalf("custody: %s", out)
	}
	if ok, out := call("evidence_add", `{"step": "test", "item_id": 1, "lab": "a museum", "method": "morphology",
		"result": "carved wooden foot", "published_ref": "A. Writer (1961)"}`); !ok || !strings.Contains(out, "still unexamined") {
		t.Fatalf("test: %s", out)
	}
	if ok, out := call("evidence_add", `{"item_id": 1, "status": "hoax"}`); ok || !strings.Contains(out, "a hoax needs its source") {
		t.Errorf("hoax without source: %v %s", ok, out)
	}
	if ok, out := call("evidence_add", `{"item_id": 1, "status": "hoax", "hoax_source": "A. Writer (1961)"}`); !ok || !strings.HasPrefix(out, "Updated evidence item #1") {
		t.Fatalf("update: %s", out)
	}
	if ok, out := call("evidence_add", `{"step": "custody", "custody_action": "lost"}`); ok || !strings.Contains(out, "needs the item_id") {
		t.Errorf("step without item: %s", out)
	}
	if ok, out := call("evidence_add", `{"step": "document", "item_id": 1, "document_id": 99}`); ok || !strings.Contains(out, "no document 99") {
		t.Errorf("missing doc: %s", out)
	}
	ok, out = call("evidence_get", `{"item_id": 1}`)
	for _, w := range []string{"#1 Bluff Creek cast [Cast; status: hoax]", "Creature: Bigfoot", "Held by now: a museum",
		"Size: length 40.6 cm", "Dermal ridges: none reported", "Hoax source: A. Writer (1961)", "Evidence tier: 1",
		`- 1959 transferred from road crew to a museum: as the field notes say [doc 1 "Hairy giants", page 1]`,
		"- a museum morphology: carved wooden foot; published: A. Writer (1961)", `Document: doc 2 "Later book", page 1`,
		"Report: sighting 1"} {
		if !ok || !strings.Contains(out, w) {
			t.Errorf("get: missing %q in\n%s", w, out)
		}
	}
	if ok, out := call("evidence_search", `{"creature": "bigfoot", "status": "hoax"}`); !ok || !strings.Contains(out, "#1 Bluff Creek cast [cast; hoax] creature: Bigfoot") ||
		!strings.Contains(out, "1 custody step(s), 1 test(s), 1 document(s), 1 report(s)") {
		t.Errorf("search: %s", out)
	}
	// folklore
	if ok, out := call("tradition_search", `{"creature": "ogopogo"}`); !ok || !strings.Contains(out, "Syilx (Okanagan Nation) tradition of Ogopogo [tradition] names: N'ha-a-itk") ||
		!strings.Contains(out, "Identification: How the spirit relates") {
		t.Errorf("tradition search: %s", out)
	}
	if ok, out := call("tradition_add", `{"creature": "bigfoot", "people": "Sts'ailes", "summary": "x", "tier": "modern sighting"}`); ok || !strings.Contains(out, "not a sighting") && !strings.Contains(out, "sightings table") {
		t.Errorf("a tradition as a sighting: %v %s", ok, out)
	}
	ok, out = call("tradition_add", `{"creature": "bigfoot", "people": "Sts'ailes", "language": "Halq'eméylem", "names": ["Sasq'ets"],
		"summary": "A being of the mountains.", "document_id": 1, "page": 1, "recorded": "1929", "tier": "historical account"}`)
	if !ok || !strings.Contains(out, "Sts'ailes tradition of Bigfoot") {
		t.Fatalf("tradition add: %s", out)
	}
	ok, out = call("tradition_search", `{"creature": "bigfoot", "timeline": true}`)
	for _, w := range []string{"How the story of Bigfoot travelled", "2 library document(s), 1 citation link(s) found",
		"Earliest attestation: first recorded 1929", "[modern sighting] report: Tracks seen by a road crew (doc 2 \"Later book\"; cites doc 1)",
		"cited by doc 2"} {
		if !ok || !strings.Contains(out, w) {
			t.Errorf("timeline: missing %q in\n%s", w, out)
		}
	}
	if ok, out := call("tradition_search", `{"timeline": true}`); ok || !strings.Contains(out, "needs a creature") {
		t.Errorf("timeline without creature: %s", out)
	}
}
