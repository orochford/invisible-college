package clijobs

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

const sharedPassage = "the object hovered silently over the field for nearly ten minutes before it shot straight up into the clouds and vanished"

func seedRetellings(t *testing.T, d *tdb) {
	seedLibrary(t, d)
	d.exec(t, `UPDATE documents SET author = 'Donald E. Keyhoe' WHERE id = 3`)
	d.exec(t, `UPDATE documents SET author = 'Smith; Jones (ed.)' WHERE id = 4`)
	d.exec(t, `UPDATE documents SET author = 'Anon' WHERE id = 5`)
	noisy := strings.ReplaceAll(strings.ReplaceAll(sharedPassage, "field", "fie-\n  ld"), "ten", "TEN")
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES
		(1, 0, 'i', 'Memorandum. Incident of 1952; see also 1952 and 1951 files. Witness: farmer.'),
		(1, 2, '3', $1), (3, 7, '8', $2), (4, 1, '2', $3), (5, 0, '1', $4),
		(6, 0, '1', 'Report 1966 1966 Dexter swamp gas, Michigan 1966.'), (6, 1, '2', $5), (2, 3, '4', $6)`,
		"Report of the witness: "+sharedPassage+". End of statement. l952 hours, 1O men present |.",
		"As the farmer told it, "+noisy+", and nobody believed him. Ça alors!",
		"Keyhoe (Keyhoe, 1953) quotes the farmer: "+sharedPassage[:70]+" ... and later writers repeat it.",
		"Flying Saucers (Keyhoe) is where the story first appears; the memo says the object hovered silently over the field.",
		"Dexter: lights over the swamp, the deputies chased them for an hour across the county roads at night",
		"Dexter: lights over the swamp, the deputies chased them for an hour across the county lines by car at dawn")
	d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, date, year, location, summary, quote, review) VALUES
		(1, 1, 2, '1952-07-04', 1952, 'Farm', 's', 'the object hovered silently over the field for nearly ten minutes', NULL),
		(2, 3, 7, '1952-07-04', 1952, 'Farm', 's', 'nobody believed him', NULL),
		(3, 4, 1, '1952-07-04', 1952, 'Farm', 's', 'quotes the farmer', NULL),
		(4, 5, 0, '1952-07-04', 1952, 'Farm', 's', 'where the story first appears', NULL),
		(5, 5, NULL, '1952-07-04', 1952, 'Farm', 's', 'no page', NULL),
		(6, 6, 1, '1966-03-20', 1966, 'Dexter', 's', 'the deputies chased them for an hour', NULL),
		(7, 2, 3, '1966-03-20', 1966, 'Dexter', 's', 'the deputies chased them', NULL),
		(8, 2, 3, '1966-03-20', 1966, 'Dexter', 's', 'dropped', 'dropped'),
		(9, 1, 0, '1980-01-01', 1980, 'X', 's', 'Witness', NULL),
		(10, 3, NULL, '1980-01-01', 1980, 'X', 's', 'none', NULL),
		(11, 6, 0, '1990-01-01', 1990, 'Y', 's', 'one doc only', NULL)`)
	d.exec(t, `INSERT INTO events(id, date, year, place, n_reports, n_documents, n_collections) VALUES
		(1, '1952-07-04', 1952, 'Farm', 5, 4, 3), (2, '1966-03-20', 1966, 'Dexter', 2, 2, 2),
		(3, '1980-01-01', 1980, 'X', 2, 2, 2), (4, '1990-01-01', 1990, 'Y', 1, 2, 1)`)
	d.exec(t, `INSERT INTO event_sightings(event_id, sighting_id) VALUES (1,1),(1,2),(1,3),(1,4),(1,5),(2,6),(2,7),(2,8),(3,9),(3,10),(4,11)`)
	// a 'cites' link between entities that stand for two of the sources (a document title, an author)
	d.exec(t, `INSERT INTO entities(id, name, type) VALUES (100, 'Later Book (1974 edition)', 'document'),
		(101, 'Donald E. Keyhoe', 'person'), (102, 'Anon', 'person')`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES (100, 100, 'cites', 101), (101, 102, 'cites', 100)`)
	d.exec(t, `INSERT INTO evidence(relation_id, document_id, quote) VALUES (100, 4, 'as Keyhoe showed')`)
	fixSequences(t, d, "events", "entities", "relations", "sightings")
}

func copyRetellSample(t *testing.T, d *tdb) bool {
	src := sourceDB(t)
	if src == nil {
		return false
	}
	evs := `(SELECT id FROM (SELECT id FROM events WHERE n_documents BETWEEN 2 AND 6 ORDER BY md5(id::text) LIMIT 40) a
		UNION SELECT id FROM (SELECT id FROM events WHERE n_documents BETWEEN 3 AND 8 ORDER BY n_documents DESC, id LIMIT 10) b)`
	sids := "(SELECT sighting_id FROM event_sightings WHERE event_id IN " + evs + ")"
	docs := "(SELECT document_id FROM sightings WHERE id IN " + sids + ")"
	copyRowsFrom(t, src, d, "collections", "SELECT * FROM collections")
	copyRowsFrom(t, src, d, "documents", "SELECT id, title, source, collection_id, published, author, kind FROM documents WHERE id IN "+docs)
	copyRowsFrom(t, src, d, "doc_pages", "SELECT * FROM doc_pages WHERE document_id IN "+docs+
		" AND (idx < 3 OR (document_id, idx) IN (SELECT document_id, page_idx FROM sightings WHERE id IN "+sids+"))")
	copyRowsFrom(t, src, d, "sightings", "SELECT id, document_id, page_idx, case_ref, date, year, location, region, country, summary, quote, review FROM sightings WHERE id IN "+sids)
	n := copyRowsFrom(t, src, d, "events", "SELECT * FROM events WHERE id IN "+evs)
	copyRowsFrom(t, src, d, "event_sightings", "SELECT * FROM event_sightings WHERE event_id IN "+evs)
	// entities that could stand for the sources (document titles, authors) and 'cites' links among them
	ents := `(SELECT id FROM entities WHERE type IN ('document', 'person') AND (lower(name) IN (SELECT lower(author) FROM documents
		WHERE id IN ` + docs + `) OR lower(regexp_replace(name,'[^a-zA-Z0-9 ]+',' ','g')) LIKE ANY (SELECT left(lower(regexp_replace(title,'[^a-zA-Z0-9 ]+',' ','g')), 20) || '%'
		FROM documents WHERE id IN ` + docs + `)))`
	e := copyRowsFrom(t, src, d, "entities", "SELECT id, name, type, aliases FROM entities WHERE id IN "+ents)
	copyRowsFrom(t, src, d, "relations", "SELECT id, src_id, rel, dst_id FROM relations WHERE rel='cites' AND src_id IN "+ents+" AND dst_id IN "+ents)
	fixSequences(t, d, "events", "entities", "relations", "sightings", "documents")
	t.Logf("copied %d real incidents, %d entities", n, e)
	return true
}

func retellSnapshot(t *testing.T, d *tdb) ([]map[string]any, []map[string]any) {
	return rows(t, d, "SELECT * FROM retell_edges"), rows(t, d, "SELECT * FROM incident_independence")
}

func edgeKey(r map[string]any) string {
	return fmt.Sprint(r["event_id"], r["from_doc"], r["to_doc"], r["kind"])
}

func sortedLines(s string) string {
	l := strings.Split(s, "\n")
	sort.Strings(l)
	return strings.Join(l, "\n")
}

func testRetellParity(t *testing.T, d *tdb, ties bool) {
	for _, argv := range [][]string{{"retellings"}, {"retellings", "--event", "1", "--event", "2", "--top", "3"},
		{"retellings", "--no-citations", "--rebuild"}} {
		py := runPython(t, d, argv...)
		pe, pi := retellSnapshot(t, d)
		gol, res := runGo(t, d, argv...)
		ge, gi := retellSnapshot(t, d)
		if ties { // the top list orders ties as Postgres sorts them
			py, gol = sortedLines(py), sortedLines(gol)
		}
		sameLines(t, strings.Join(argv, " "), py, gol)
		sameRows(t, "retell_edges", pe, ge, edgeKey, "id", "built_at")
		sameRows(t, "incident_independence", pi, gi, func(r map[string]any) string { return fmt.Sprint(r["event_id"]) }, "built_at")
		t.Logf("%v: %d edges, %d incidents; %s", argv, len(pe), len(pi), strings.SplitN(py, "\n", 2)[0])
		if len(argv) == 1 {
			pyRes := pyJobResult(t, d, argv...)
			if g := goJobResult(t, d, res); fmt.Sprint(pyRes) != fmt.Sprint(g) {
				t.Errorf("job result:\n py %v\n go %v", pyRes, g)
			}
		}
	}
}

func TestRetellingsParity(t *testing.T) {
	d := newDB(t)
	seedRetellings(t, d)
	testRetellParity(t, d, false)
}

func TestRetellingsParityRealSample(t *testing.T) {
	d := newDB(t)
	if !copyRetellSample(t, d) {
		t.Skip("DIXIE_PARITY_SOURCE not set")
	}
	testRetellParity(t, d, true)
}
