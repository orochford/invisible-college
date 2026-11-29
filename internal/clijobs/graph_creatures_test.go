package clijobs

// The graph in an area with the creatures module: the creature type and rule in the extraction prompt, extracted
// names landing on the register's nodes, and `creature-graph` merging older nodes (dry run first). Canned model
// replies only. An area without the module still sends Python's prompt, byte for byte.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"dixie/internal/creatures"
)

func TestGraphUAPPromptUnchanged(t *testing.T) {
	sum := sha256.Sum256([]byte(extractPrompt))
	if got := hex.EncodeToString(sum[:]); got != "b0c1f530dbcd8db89b806c9cfb27c4f3e595a5bbf7c8d5cdd6644488ab645253" {
		t.Fatalf("the graph extraction prompt changed (sha256 %s): it must stay Python's, word for word", got)
	}
	want := strings.NewReplacer("{types}", strings.Join(entityTypes, ", "), "{rels}", strings.Join(suggestedRelations, ", ")).
		Replace(extractPrompt)
	if got := (&Env{}).graphPrompt(); got != want {
		t.Fatal("the UAP graph prompt is not built as before")
	}
	if strings.Join((&Env{}).graphTypes(), ",") != "person,org,place,event,program,claim,concept,artifact,document,date" {
		t.Fatal("UAP type list")
	}
	cr := (&Env{Creatures: true}).graphPrompt()
	if !strings.Contains(cr, "concept, artifact, document, date, creature") || !strings.Contains(cr, creatureRule+"\n\nTEXT:\n{text}") {
		t.Fatalf("creature prompt: %s", cr)
	}
}

func TestGraphCreatureExtraction(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	if _, err := creatures.Seed(ctx, d.Pool); err != nil {
		t.Fatal(err)
	}
	d.exec(t, `INSERT INTO documents(id, title, source, tags, kind, meta) VALUES (1, 'Highland notes', 'hn', '{}', 'pdf', '{}')`)
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (0+1, 0, '1', 'LOCHNOTES In 1933 the Mackays saw Nessie on Loch Ness. A Sasquatch was reported too, and a Mokele seen in a dream.')`)
	reply, _ := json.Marshal(map[string]any{
		"entities": []any{
			map[string]any{"name": "Nessie", "type": "concept", "aliases": []string{"the monster"}},
			map[string]any{"name": "Sasquatch", "type": "creature", "description": "a hairy biped"},
			map[string]any{"name": "Nessie sighting of 1933", "type": "event"},
			map[string]any{"name": "Loch Ness", "type": "place"},
			map[string]any{"name": "Dream-beast", "type": "creature"},
		},
		"relations": []any{map[string]any{"src": "Nessie", "rel": "located_in", "dst": "Loch Ness",
			"quote": "saw Nessie on Loch Ness"}},
	})
	fm := newFakeModel(t, d, []canned{{Needle: "LOCHNOTES", Reply: string(reply)}})
	env := fm.env(d, nil)
	env.Creatures = true
	out, err := env.graphExtractTool(ctx, 1, "pages", 1, 5, "small", "tester")
	if err != nil {
		t.Fatal(err)
	}
	p := fm.requests()[0].Prompt
	if !strings.Contains(p, ", creature>") && !strings.Contains(p, "date, creature") || !strings.Contains(p, `is type "creature"`) {
		t.Errorf("prompt lacks the creature type or rule: %s", Trunc(p, 600))
	}
	type ent struct {
		Name, Type string
		Aliases    []string
		Creature   string
	}
	get := func(sql string, args ...any) []ent {
		rows, err := d.Pool.Query(ctx, `SELECT name, type, aliases, coalesce(attrs->>'creature_id', '') FROM entities `+sql+` ORDER BY id`, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []ent
		for rows.Next() {
			var e ent
			rows.Scan(&e.Name, &e.Type, &e.Aliases, &e.Creature)
			out = append(out, e)
		}
		return out
	}
	if n := get("WHERE lower(name) IN ('nessie', 'sasquatch')"); len(n) != 0 {
		t.Errorf("register names got nodes of their own: %+v (%s)", n, out)
	}
	ln := get("WHERE name = 'Loch Ness Monster'")
	if len(ln) != 1 || ln[0].Type != "creature" || ln[0].Creature == "" || !strings.Contains(strings.Join(ln[0].Aliases, "|"), "the monster") {
		t.Errorf("Loch Ness Monster node: %+v", ln)
	}
	if bf := get("WHERE name = 'Bigfoot'"); len(bf) != 1 || !strings.Contains(strings.Join(bf[0].Aliases, "|"), "Sasquatch") {
		t.Errorf("Bigfoot node: %+v", bf)
	}
	if ev := get("WHERE name = 'Nessie sighting of 1933'"); len(ev) != 1 || ev[0].Type != "event" {
		t.Errorf("an event naming a creature must stay an event: %+v", ev)
	}
	if db := get("WHERE name = 'Dream-beast'"); len(db) != 1 || db[0].Type != "creature" || db[0].Creature != "" {
		t.Errorf("a creature not in the register: %+v", db)
	}
	var rel int
	d.Pool.QueryRow(ctx, `SELECT count(*) FROM relations r JOIN entities s ON s.id = r.src_id JOIN entities o ON o.id = r.dst_id
		WHERE s.name = 'Loch Ness Monster' AND o.name = 'Loch Ness' AND r.rel = 'located_in'`).Scan(&rel)
	if rel != 1 {
		t.Errorf("the relation is not on the register's node (%d)", rel)
	}
}

func TestCreatureGraphMerge(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	if _, err := creatures.Seed(ctx, d.Pool); err != nil {
		t.Fatal(err)
	}
	d.exec(t, `INSERT INTO entities(id, name, type, aliases) VALUES (9001, 'Nessie', 'concept', '{"Loch Ness beast"}'),
		(9002, 'Abominable Snowman', 'artifact', '{}'), (9003, 'Yeti expedition of 1951', 'event', '{}'),
		(9004, 'Loch Ness', 'place', '{}'), (9005, 'Lake Champlain monster', 'creature', '{}'), (9006, 'Bigfoot film', 'concept', '{}')`)
	d.exec(t, `INSERT INTO relations(src_id, rel, dst_id) VALUES (9001, 'located_in', 9004)`)
	var lines []string
	env := &Env{Pool: d.Pool, say: func(m string) { lines = append(lines, m) }}
	res, err := Run(ctx, env, []string{"creature-graph", "--dry-run"})
	if err != nil {
		t.Fatal(err)
	}
	r := res["result"].(map[string]any)
	if r["merged"] != 3 || r["dry_run"] != true {
		t.Fatalf("dry run: %v\n%s", r, strings.Join(lines, "\n"))
	}
	var n int
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM entities WHERE id IN (9001, 9002, 9005)").Scan(&n)
	if n != 3 || !strings.Contains(res["summary"].(string), "nothing changed") {
		t.Fatalf("the dry run changed the graph (%d left): %v", n, res["summary"])
	}
	lines = nil
	if res, err = Run(ctx, env, []string{"creature-graph"}); err != nil {
		t.Fatal(err)
	}
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM entities WHERE id IN (9001, 9002, 9005)").Scan(&n)
	if n != 0 {
		t.Errorf("%d nodes left after the merge: %s", n, strings.Join(lines, "\n"))
	}
	var aliases []string
	var rel int
	d.Pool.QueryRow(ctx, `SELECT e.aliases, (SELECT count(*) FROM relations WHERE src_id = e.id AND dst_id = 9004)
		FROM entities e JOIN creatures c ON c.entity_id = e.id WHERE c.slug = 'loch-ness-monster'`).Scan(&aliases, &rel)
	if rel != 1 || !strings.Contains(strings.Join(aliases, "|"), "Loch Ness beast") {
		t.Errorf("Loch Ness Monster after the merge: aliases %v, relations %d", aliases, rel)
	}
	for _, kept := range []int{9003, 9004, 9006} {
		var ok bool
		d.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM entities WHERE id=$1)", kept).Scan(&ok)
		if !ok {
			t.Errorf("entity %d should not have been merged", kept)
		}
	}
}
