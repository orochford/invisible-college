package clijobs

// The creature-report variant of the sighting extraction: chosen by the research area's modules (Env.Creatures),
// with canned model replies (no real model). An area without the creatures module still sends the UAP prompt,
// byte for byte.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"dixie/internal/creatures"
)

const crPage = "Field notes, BLUFFCREEK district. On the evening of 20 October 1967 two riders on the creek bar saw " +
	"a tall hairy figure walk upright across the gravel and into the trees; they made plaster casts of the tracks the " +
	"next morning. Later that month a ranger saw a large black cat at the edge of the clearing at dusk."

const uapPage = "Report of the duty officer, TOWERLOG. On the night in question the tower logged a contact that did " +
	"not answer on any frequency. The officer filed this memorandum the next morning with the radar plots attached."

func crSeedDocs(t *testing.T, d *tdb) {
	d.exec(t, `INSERT INTO collections(id, name, slug, kind, description, settings) VALUES
		(1, 'Field reports', 'field-reports', 'records', '', '{}'), (2, 'Case files', 'case-files', 'records', '', '{}')`)
	d.exec(t, `INSERT INTO documents(id, title, source, tags, kind, meta, collection_id) VALUES
		(1, 'Bluff Creek notes', 'bc', '{}', 'pdf', '{}', 1), (2, 'Memo A', 'memo-a', '{}', 'pdf', '{}', 2)`)
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (1, 0, '1', $1), (2, 0, '1', $2)`, crPage, uapPage)
}

func crReply() string {
	b, _ := json.Marshal(map[string]any{"sightings": []any{
		map[string]any{"creature": "Sasquatch", "date": "1967-10-20", "time_of_day": "evening", "location": "Bluff Creek",
			"region": "California", "country": "United States", "habitat": "creek bar by woods", "light": "evening light",
			"distance": "about 30 m", "duration": "under a minute", "animal_count": 1, "size": "over 2 m tall",
			"gait": "walked upright", "colour": "reddish-brown hair", "behaviour": "crossed the gravel into the trees",
			"witnesses": "two riders", "witness_count": 2, "witness_kind": "civilian", "evidence": "tracks, plaster casts",
			"outcome": "unresolved", "summary": "Two riders saw a tall hairy biped cross the creek bar.", "page": "1",
			"quote": "saw a tall hairy figure walk upright across the gravel and into the trees"},
		map[string]any{"creature": "large black cat", "date": "1967-10", "location": "Bluff Creek", "country": "United States",
			"light": "dusk", "witness_kind": "forester or ranger", "outcome": "explained: probably a bobcat",
			"explanation": "bobcat", "summary": "A ranger saw a large black cat at the clearing's edge.", "page": "1",
			"quote": "a ranger saw a large black cat at the edge of the clearing at dusk"},
	}})
	return string(b)
}

func TestSightingsUAPPromptUnchanged(t *testing.T) {
	sum := sha256.Sum256([]byte(sightingsPrompt))
	// changed once since the port, in both: tables, forms and index cards are quoted cell by cell, joined by " … "
	if got := hex.EncodeToString(sum[:]); got != "092b76ac373d24947c1182857c6492e54a55a76b0eb4f18557cdfef2b1b7ba8a" {
		t.Fatalf("the UAP sightings prompt changed (sha256 %s): it must stay Python's, word for word", got)
	}
	if py, err := os.ReadFile("../../dixie/sightings.py"); err == nil {
		i := strings.Index(sightingsPrompt, "- quote:")
		line := sightingsPrompt[i : i+strings.Index(sightingsPrompt[i:], "\n\n")]
		if !strings.Contains(string(py), line) {
			t.Fatalf("dixie/sightings.py's prompt lacks the quote instruction %q", line)
		}
	}
	x := &sgExtractor{}
	want := strings.NewReplacer("{kinds}", strings.Join(sgWitnessKinds, ", "), "{sensors}", strings.Join(sgSensors, ", "),
		"{outcomes}", strings.Join(sgOutcomes, ", ")).Replace(sightingsPrompt)
	want = strings.Replace(want, "{text}", "[page 1]\nA\n\n[page 2]\nB", 1)
	if got := x.prompt([]string{"[page 1]\nA", "[page 2]\nB"}); got != want {
		t.Fatal("the UAP prompt is not built as before")
	}
	if strings.Join(x.order(), ",") != strings.Join(sgRowOrder, ",") {
		t.Fatal("UAP dedupe order")
	}
}

func TestSightingsCreatureVariant(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	crSeedDocs(t, d)
	if _, err := creatures.Seed(ctx, d.Pool); err != nil {
		t.Fatal(err)
	}
	fm := newFakeModel(t, d, []canned{
		{Needle: "BLUFFCREEK", Reply: crReply()},
		{Needle: "TOWERLOG", Reply: sgReply("1", "1957-11-02", "Fort Worth, Texas", "United States", "A contact over the base",
			"the tower logged a contact that did not answer on any frequency")},
	})
	// the area with the creatures module: the creature-report prompt and rows
	env := fm.env(d, nil)
	env.Creatures = true
	c, err := env.getCollection(ctx, "field-reports")
	if err != nil || c == nil {
		t.Fatal(c, err)
	}
	res, err := env.extractSightings(ctx, c, "small", 2, false, "")
	if err != nil || res.g("rows") != 2 {
		t.Fatalf("creature extraction: %v %v", res, err)
	}
	reqs := fm.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d model calls", len(reqs))
	}
	p := reqs[0].Prompt
	for _, w := range []string{"encounters with unknown or unidentified animals", "Bigfoot (Sasquatch)",
		"Loch Ness Monster (Nessie)", "hunter, hiker, farmer", "unresolved, identified, hoax", "BLUFFCREEK"} {
		if !strings.Contains(p, w) {
			t.Errorf("creature prompt lacks %q", w)
		}
	}
	if strings.Contains(p, "UAP") || strings.Contains(p, "{register}") || strings.Contains(p, "{text}") {
		t.Error("creature prompt has UAP wording or an unfilled placeholder")
	}
	type row struct {
		Color, ObjectCount, Shape, Outcome, Explanation, Behavior, Witnesses *string
		Sensors                                                              []string
		Located                                                              bool
		Size, Gait, Distance, Light, Habitat, WCount, Evidence, Creature     *string
		Linked                                                               *string
	}
	get := func(loc string) row {
		var r row
		err := d.Pool.QueryRow(ctx, `SELECT s.color, s.object_count, s.shape, s.outcome, s.explanation, s.behavior, s.witnesses,
			s.sensors, s.quote_located, cr.size, cr.gait, cr.distance, cr.light, cr.habitat, cr.witness_count, cr.evidence,
			cr.creature, (SELECT c.slug || '/' || cs.basis FROM creature_sightings cs JOIN creatures c ON c.id = cs.creature_id
			WHERE cs.sighting_id = s.id)
			FROM sightings s LEFT JOIN creature_reports cr ON cr.sighting_id = s.id WHERE s.summary LIKE $1`, "%"+loc+"%").
			Scan(&r.Color, &r.ObjectCount, &r.Shape, &r.Outcome, &r.Explanation, &r.Behavior, &r.Witnesses, &r.Sensors, &r.Located,
				&r.Size, &r.Gait, &r.Distance, &r.Light, &r.Habitat, &r.WCount, &r.Evidence, &r.Creature, &r.Linked)
		if err != nil {
			t.Fatal(loc, err)
		}
		return r
	}
	s := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	big := get("hairy biped")
	for k, v := range map[string][2]string{
		"color": {s(big.Color), "reddish-brown hair"}, "object_count": {s(big.ObjectCount), "1"}, "shape": {s(big.Shape), "<nil>"},
		"outcome": {s(big.Outcome), "unresolved"}, "behavior": {s(big.Behavior), "crossed the gravel into the trees"},
		"size": {s(big.Size), "over 2 m tall"}, "gait": {s(big.Gait), "walked upright"}, "distance": {s(big.Distance), "about 30 m"},
		"light": {s(big.Light), "evening light"}, "habitat": {s(big.Habitat), "creek bar by woods"}, "witness_count": {s(big.WCount), "2"},
		"evidence": {s(big.Evidence), "tracks, plaster casts"}, "creature": {s(big.Creature), "Sasquatch"},
		"linked": {s(big.Linked), "bigfoot/extracted"},
	} {
		if v[0] != v[1] {
			t.Errorf("Sasquatch report %s = %q, want %q", k, v[0], v[1])
		}
	}
	if !big.Located || len(big.Sensors) != 0 {
		t.Errorf("located %v sensors %v", big.Located, big.Sensors)
	}
	cat := get("black cat")
	if s(cat.Linked) != "<nil>" || s(cat.Creature) != "large black cat" || s(cat.Outcome) != "identified" || s(cat.Explanation) != "bobcat" ||
		s(cat.Light) != "dusk" {
		t.Errorf("black cat report: linked %s creature %s outcome %s light %s", s(cat.Linked), s(cat.Creature), s(cat.Outcome), s(cat.Light))
	}
	// a re-run of the document replaces its rows, links and creature-report rows
	if _, _, _, err := env.extractDocument(ctx, 1, "small", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	var n, nr, nl int
	d.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM sightings), (SELECT count(*) FROM creature_reports),
		(SELECT count(*) FROM creature_sightings)`).Scan(&n, &nr, &nl)
	if n != 2 || nr != 2 || nl != 1 {
		t.Errorf("after a re-run: %d sightings, %d creature reports, %d links", n, nr, nl)
	}

	// the same database without the module: the UAP prompt, untouched, and no creature rows
	uap := fm.env(d, nil)
	c2, _ := uap.getCollection(ctx, "case-files")
	if _, err := uap.extractSightings(ctx, c2, "small", 2, false, ""); err != nil {
		t.Fatal(err)
	}
	reqs = fm.requests()
	up := reqs[len(reqs)-1].Prompt
	want := strings.NewReplacer("{kinds}", strings.Join(sgWitnessKinds, ", "), "{sensors}", strings.Join(sgSensors, ", "),
		"{outcomes}", strings.Join(sgOutcomes, ", ")).Replace(sightingsPrompt)
	want = strings.Replace(want, "{text}", "[page 1]\n"+uapPage, 1)
	if up != want {
		t.Errorf("UAP prompt differs:\n%s", Trunc(up, 400))
	}
	var sensors []string
	var nrep int
	d.Pool.QueryRow(ctx, `SELECT s.sensors, (SELECT count(*) FROM creature_reports WHERE sighting_id = s.id)
		FROM sightings s WHERE document_id = 2`).Scan(&sensors, &nrep)
	if strings.Join(sensors, ",") != "visual,radar" || nrep != 0 {
		t.Errorf("UAP row: sensors %v, %d creature report rows", sensors, nrep)
	}
}
