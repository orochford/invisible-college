package clijobs

// The creature-report variant of the sighting extraction, for a research area with the creatures module
// (Env.Creatures): the same pages, calls, quote location and dedupe as the UAP extraction (sightingsx.go), with
// a prompt that asks for encounters with unknown animals and their own fields (creature, size, gait, colour,
// distance, light, habitat, witness count, evidence left, outcome). The shared fields go into the sightings row;
// the others into creature_reports; a report whose creature matches the register (name, alias or regional name)
// is linked to it in creature_sightings (basis "extracted"), as the event build ties reports to incidents.
// The UAP prompt and rows are untouched: an area without the module never takes this path.

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/creatures"
)

const creatureSightingsPrompt = `You are building a database of reported encounters with unknown or unidentified animals (cryptids) from source documents (field reports, letters, newspaper articles and books).

List every DISTINCT encounter that the text REPORTS: someone saw, heard, photographed or found traces of an animal
they could not identify, or that they or the text call a cryptid, at a time and place. Skip general discussion,
folklore told as tradition with no witness, theories, and passing references with no details.
If the same encounter appears on several pages here, list it once.

For each encounter return these keys (null when the text does not say; never guess, never use outside knowledge):
- case_ref: report/case number if given
- creature: what the witness or the text calls it; use the register name if it is one of these: {register};
  otherwise as written ("large black cat", "hairy biped", "unknown")
- date: as precise as the text allows, ISO style (YYYY, YYYY-MM or YYYY-MM-DD)
- time_of_day: e.g. "21:30", "dusk", "night"
- location: the place as written (road, lake, park, town, coordinates)
- region: state/province or lake/sea region
- country: modern country name in English ("United States", "Australia")
- habitat: the surroundings as described ("pine forest by a creek", "lake shore", "highway verge", "farmland")
- light: the light conditions ("daylight", "dusk", "full moon", "headlights", "torch")
- distance: how far it was from the witness, as written
- duration: as written
- animal_count: number of animals
- size: as described (height, length, compared with a person or a known animal)
- gait: how it moved ("walked upright", "on all fours", "loped", "swam", "flew")
- colour: of hair, skin or eyes, as described
- behaviour: what it did, briefly, with any sounds or smell
- witnesses: who saw it, briefly ("two hunters", "a farmer and his son")
- witness_count: number of witnesses
- witness_kind: one of {kinds}
- evidence: what was left or collected: tracks, casts, hair, scat, blood, photographs, video, sound recordings,
  carcass (null when nothing)
- outcome: one of {outcomes} (identified = a known animal or object was found to explain it)
- explanation: if identified or explained: the known animal (bear, deer, dog, owl, otter, seal, ...), hoax,
  misidentified object, other (say what)
- summary: one sentence
- page: the [page N] label it is on
- quote: 10-40 words copied EXACTLY from the text that describe it. For a table, form or index card, copy the
  cells of its row in reading order, separated by " … ", and never add words of your own

Return ONLY JSON: {"sightings": [ ... ]}  (an empty list when there are none)

TEXT:
{text}`

var (
	crOutcomes     = []string{"unresolved", "identified", "hoax", "insufficient data", "under investigation", "unknown"}
	crWitnessKinds = []string{"hunter", "hiker", "farmer", "driver", "fisher", "forester or ranger", "police", "scientist",
		"civilian", "child", "unknown"}
	// crExtra are the creature-report fields that go to creature_reports (the row's vals under "cr_" + name).
	crExtra = []string{"creature", "size", "gait", "distance", "light", "habitat", "witness_count", "evidence"}
)

// crVariant is the creature-report variant of one extraction: the register to match names against.
type crVariant struct {
	register []creatures.Creature
}

// creatureVariant loads the register for a creature-report extraction.
func (e *Env) creatureVariant(ctx context.Context) (*crVariant, error) {
	all, err := creatures.List(ctx, e.Pool, creatures.Filter{})
	if err != nil {
		return nil, err
	}
	return &crVariant{register: all}, nil
}

// registerList is the register as the prompt names it: "Bigfoot (Sasquatch), Yeti (Abominable Snowman), ...".
func (v *crVariant) registerList() string {
	if len(v.register) == 0 {
		return "(the register is empty)"
	}
	var parts []string
	for i, c := range v.register {
		if i >= 300 {
			break
		}
		p := c.Name
		if len(c.Aliases) > 0 {
			p += " (" + strings.Join(c.Aliases, ", ") + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

func (v *crVariant) prompt(texts []string) string {
	p := strings.NewReplacer("{kinds}", strings.Join(crWitnessKinds, ", "), "{outcomes}", strings.Join(crOutcomes, ", "),
		"{register}", v.registerList()).Replace(creatureSightingsPrompt)
	return strings.Replace(p, "{text}", strings.Join(texts, "\n\n"), 1)
}

// crOutcome is the creature outcome: one of crOutcomes when the reply names one, "identified" for explained-like
// words, else the reply cut to 40 characters.
func crOutcome(v any) *string {
	c := sgClean(v)
	if c == nil {
		return nil
	}
	s := PyLower(*c)
	for _, o := range crOutcomes {
		if strings.HasPrefix(s, o) || strings.Contains(s, o) {
			return &o
		}
	}
	for _, p := range []string{"explained", "resolved", "misidentif", "known animal", "solved"} {
		if strings.HasPrefix(s, p) {
			r := "identified"
			return &r
		}
	}
	s = Trunc(s, 40)
	return &s
}

// fill puts a creature reply's fields on the row the UAP field loop started: colour, animal count and behaviour
// into the shared columns, the creature-report fields under "cr_", the creature outcome, and no sensors.
func (v *crVariant) fill(r *sgRow, s jdict) {
	first := func(keys ...string) *string {
		for _, k := range keys {
			if c := sgClean(s.g(k)); c != nil {
				return c
			}
		}
		return nil
	}
	r.vals["color"] = first("colour", "color")
	r.vals["object_count"] = first("animal_count", "object_count")
	r.vals["behavior"] = first("behaviour", "behavior")
	r.vals["shape"] = nil
	r.vals["outcome"] = crOutcome(s.g("outcome"))
	for _, k := range crExtra {
		r.vals["cr_"+k] = sgClean(s.g(k))
	}
	r.Sensors = []string{}
}

// order is the dedupe's key order with the creature-report fields after the shared ones.
func (v *crVariant) order() []string {
	out := append([]string{}, sgRowOrder[:len(sgRowOrder)-5]...) // up to "quote"
	for _, k := range crExtra {
		out = append(out, "cr_"+k)
	}
	return append(out, sgRowOrder[len(sgRowOrder)-5:]...)
}

// insert stores one creature report: the sightings row, its creature_reports row, and the link to the register
// creature its name matches.
func (v *crVariant) insert(ctx context.Context, tx pgx.Tx, docID int64, r *sgRow, st sgStored) error {
	sensors := st.Sensors
	if sensors == nil {
		sensors = []string{}
	}
	var id int64
	if err := tx.QueryRow(ctx, "INSERT INTO sightings(document_id,page_idx,case_ref,date,year,time_of_day,location,region,country,"+
		"duration,object_count,shape,color,witnesses,witness_kind,sensors,behavior,outcome,explanation,"+
		"summary,quote,quote_located,model,quote_check) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,"+
		"$20,$21,$22,$23,$24::jsonb) RETURNING id",
		docID, st.PageIdx, st.CaseRef, st.Date, st.Year, st.TimeOfDay, st.Location, st.Region, st.Country, st.Duration,
		st.ObjectCount, st.Shape, st.Color, st.Witnesses, st.WitnessKind, sensors, st.Behavior, st.Outcome, st.Explanation,
		strp(st.Summary), strp(st.Quote), st.QuoteLocated, st.Model, st.QuoteCheck).Scan(&id); err != nil {
		return err
	}
	f := creatures.ReportFields{Creature: r.vals["cr_creature"], Size: r.vals["cr_size"], Gait: r.vals["cr_gait"],
		Distance: r.vals["cr_distance"], Light: r.vals["cr_light"], Habitat: r.vals["cr_habitat"],
		WitnessCount: r.vals["cr_witness_count"], Evidence: r.vals["cr_evidence"]}
	if err := creatures.SaveReport(ctx, tx, id, f); err != nil {
		return err
	}
	if name := strp(f.Creature); name != "" {
		if c := creatures.Match(v.register, name); c != nil {
			if _, err := creatures.Link(ctx, tx, c.ID, id, "extracted", "", strp(st.Model)); err != nil {
				return err
			}
		}
	}
	return nil
}
