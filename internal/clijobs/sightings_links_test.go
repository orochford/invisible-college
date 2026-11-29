package clijobs

// A re-extraction keeps the creature links an agent or a person made (sightings_links.go); the extraction's own
// links come back with the new rows. Canned model replies.

import (
	"context"
	"testing"

	"dixie/internal/creatures"
)

func TestReprocessKeepsHandAndAgentLinks(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	crSeedDocs(t, d)
	if _, err := creatures.Seed(ctx, d.Pool); err != nil {
		t.Fatal(err)
	}
	fm := newFakeModel(t, d, []canned{{Needle: "BLUFFCREEK", Reply: crReply()}})
	env := fm.env(d, nil)
	env.Creatures = true
	if _, _, _, err := env.extractDocument(ctx, 1, "small", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	// a person links the black cat report to the thylacine (say); an agent adds a report by hand and links it
	d.exec(t, `INSERT INTO creature_sightings(creature_id, sighting_id, basis, note, created_by)
		SELECT c.id, s.id, 'you', 'tracks like a thylacine''s', 'you' FROM creatures c, sightings s
		WHERE c.slug = 'thylacine' AND s.summary LIKE '%black cat%'`)
	d.exec(t, `INSERT INTO sightings(document_id, page_idx, date, location, summary, quote, quote_located, sensors)
		VALUES (1, 0, '1967-10-21', 'Orleans road', 'A driver saw a hairy biped by the Orleans road at night.', '', false, '{}')`)
	d.exec(t, `INSERT INTO creature_reports(sighting_id, creature, size) SELECT id, 'Bigfoot', '7 ft' FROM sightings WHERE location = 'Orleans road'`)
	d.exec(t, `INSERT INTO creature_sightings(creature_id, sighting_id, basis, note, created_by)
		SELECT c.id, s.id, 'agent', 'named in the margin', 'curator' FROM creatures c, sightings s
		WHERE c.slug = 'bigfoot' AND s.location = 'Orleans road'`)

	for _, run := range []string{"whole document", "page window"} {
		var err error
		if run == "whole document" {
			_, _, _, err = env.extractDocument(ctx, 1, "small", "", nil, nil)
		} else {
			_, err = env.reprocessPages(ctx, 1, map[int]bool{0: true}, false, "small", "")
		}
		if err != nil {
			t.Fatal(run, err)
		}
		type link struct{ Slug, Basis, Note, By, Where string }
		rows, err := d.Pool.Query(ctx, `SELECT c.slug, cs.basis, cs.note, cs.created_by, coalesce(s.location, '') || '/' || coalesce(cr.size, '')
			FROM creature_sightings cs JOIN creatures c ON c.id = cs.creature_id JOIN sightings s ON s.id = cs.sighting_id
			LEFT JOIN creature_reports cr ON cr.sighting_id = s.id ORDER BY c.slug, cs.basis`)
		if err != nil {
			t.Fatal(err)
		}
		var got []link
		for rows.Next() {
			var l link
			rows.Scan(&l.Slug, &l.Basis, &l.Note, &l.By, &l.Where)
			got = append(got, l)
		}
		rows.Close()
		want := []link{
			{"bigfoot", "agent", "named in the margin", "curator", "Orleans road/7 ft"},
			{"bigfoot", "extracted", "", "small→openai/fake-small", "Bluff Creek/over 2 m tall"},
			{"thylacine", "you", "tracks like a thylacine's", "you", "Bluff Creek/"},
		}
		if len(got) != len(want) {
			t.Fatalf("%s: links %+v", run, got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: link %d = %+v, want %+v", run, i, got[i], want[i])
			}
		}
		var n int
		d.Pool.QueryRow(ctx, "SELECT count(*) FROM sightings WHERE document_id = 1").Scan(&n)
		if n != 3 {
			t.Errorf("%s: %d rows (want the two extracted and the one put back)", run, n)
		}
	}
}
