package clijobs

import (
	"fmt"
	"strings"
	"testing"
)

func seedTimelineGraph(t *testing.T, d *tdb) {
	seedLibrary(t, d) // collections 1-3, documents 1-6
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES
		(1, 0, 'i', 'Memo of 1952. Sightings in 1952 and 1951; released 2001.'), (1, 1, '2', 'Hynek interviewed the pilots in 1952.'),
		(6, 0, '1', 'Report 1966, Dexter; 1966 1966 1965'), (3, 4, '5', 'Keyhoe wrote in 1953 about Hynek.'),
		(4, 0, '1', 'A later book from 1974.')`)
	d.exec(t, `INSERT INTO entities(id, name, type, aliases, description, attrs) VALUES
		(1, 'J. Allen Hynek', 'person', '{"Dr. Hynek","Josef Allen Hynek"}', 'Astronomer (1910–1986), consultant to Project Blue Book', '{}'),
		(2, 'Project Blue Book', 'program', '{"Blue Book"}', '', '{}'),
		(3, 'Socorro 1964', 'event', '{}', '', '{}'),
		(4, 'Dexter swamp gas case', 'event', '{"Michigan sightings"}', '', '{}'),
		(5, 'Northwestern University', 'org', '{}', '', '{}'),
		(6, 'Evanston', 'place', '{}', '', '{}'),
		(7, 'The Hynek UFO Report', 'document', '{}', '', '{}'),
		(8, 'Swamp gas explanation', 'claim', '{}', '', '{}'),
		(9, 'Donald Keyhoe', 'person', '{"Major Keyhoe"}', 'born in Ottumwa in 1897; Marine aviator', '{"died": "1988-11-29"}'),
		(10, 'Center for UFO Studies', 'org', '{"CUFOS"}', '', '{}'),
		(11, 'Ancient case', 'event', '{}', '', '{}'),
		(12, 'Hynek 2', 'person', '{}', '', '{"born": 1910}')`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id, date_from, date_to) VALUES
		(1, 1, 'works_for', 2, '1952', '1969'),
		(2, 1, 'investigated', 3, NULL, NULL),
		(3, 1, 'investigated', 4, NULL, NULL),
		(4, 1, 'member_of', 5, NULL, '1978'),
		(5, 1, 'located_in', 6, NULL, NULL),
		(6, 1, 'authored', 7, NULL, NULL),
		(7, 1, 'supports', 8, NULL, NULL),
		(8, 1, 'founded', 10, '1973', NULL),
		(9, 9, 'reported', 1, NULL, NULL),
		(10, 1, 'witnessed', 11, '1820', NULL),
		(11, 1, 'testified_to', 3, '2015', NULL),
		(12, 1, 'leads', 10, '1974', '1986'),
		(13, 1, 'affiliated_with', 5, '1960', NULL),
		(14, 1, 'related_to', 9, NULL, NULL),
		(15, 4, 'reported', 6, '1966-03-20', NULL),
		(16, 4, 'part_of', 2, '1966', NULL),
		(17, 1, 'participated_in', 4, NULL, NULL),
		(18, 9, 'works_for', 2, '1950', NULL),
		(19, 1, 'reported', 3, NULL, NULL)`)
	d.exec(t, `INSERT INTO evidence(relation_id, document_id, page_idx, quote) VALUES
		(5, 1, 1, 'Hynek interviewed the pilots in 1952 at   Evanston.'),
		(6, 4, 0, 'A later book'),
		(7, 6, 0, 'swamp gas, he said'),
		(9, 3, 4, 'Keyhoe wrote in 1953 about Hynek.'),
		(14, 5, NULL, 'no date here'),
		(17, 1, 0, 'Memo of 1952 and 1951')`)
	fixSequences(t, d, "entities", "relations")
}

func copyTimelineSample(t *testing.T, d *tdb) []string {
	src := sourceDB(t)
	if src == nil {
		return nil
	}
	// a few well-linked people and programmes
	var names []string
	rs, err := src.Query(t.Context(), `SELECT e.name FROM entities e WHERE e.type IN ('person','program')
		ORDER BY (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) DESC LIMIT 4`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for rs.Next() {
		var n string
		rs.Scan(&n)
		names = append(names, n)
	}
	rs.Close()
	for _, n := range names {
		ids = append(ids, "'"+strings.ReplaceAll(n, "'", "''")+"'")
	}
	main := "(SELECT id FROM entities WHERE name IN (" + strings.Join(ids, ",") + "))"
	rels := "(SELECT id FROM relations WHERE (src_id IN " + main + " OR dst_id IN " + main + ") AND src_id <> dst_id)"
	ents := "(SELECT src_id FROM relations WHERE id IN " + rels + " UNION SELECT dst_id FROM relations WHERE id IN " + rels + ")"
	evid := "(SELECT document_id FROM evidence WHERE relation_id IN " + rels + ")"
	copyRowsFrom(t, src, d, "collections", "SELECT * FROM collections")
	copyRowsFrom(t, src, d, "documents", "SELECT id, title, source, collection_id, published, author, kind FROM documents WHERE id IN "+evid)
	copyRowsFrom(t, src, d, "doc_pages", "SELECT * FROM doc_pages WHERE document_id IN "+evid+" AND (idx < 3 OR (document_id, idx) IN (SELECT document_id, page_idx FROM evidence WHERE relation_id IN "+rels+"))")
	n := copyRowsFrom(t, src, d, "entities", "SELECT id, name, type, aliases, description, attrs FROM entities WHERE id IN "+ents)
	r := copyRowsFrom(t, src, d, "relations", "SELECT id, src_id, rel, dst_id, date_from, date_to, note FROM relations WHERE id IN "+rels)
	// the case entities' own dated links, for their years (only between copied entities)
	copyRowsFrom(t, src, d, "relations", "SELECT id, src_id, rel, dst_id, date_from, date_to FROM relations WHERE src_id IN "+ents+
		" AND dst_id IN "+ents+" AND coalesce(date_from, date_to) IS NOT NULL")
	v := copyRowsFrom(t, src, d, "evidence", "SELECT id, relation_id, document_id, page_idx, quote FROM evidence WHERE relation_id IN "+rels)
	fixSequences(t, d, "entities", "relations", "evidence", "documents", "collections")
	t.Logf("copied %d entities, %d relations, %d quotes for %v", n, r, v, names)
	return names
}

func testTimelineParity(t *testing.T, d *tdb, argvs [][]string) {
	for _, argv := range argvs {
		py := runPython(t, d, argv...)
		gol, res := runGo(t, d, argv...)
		sameLines(t, strings.Join(argv, " "), py, gol)
		t.Logf("%v: %d lines", argv, strings.Count(py, "\n"))
		pyRes := pyJobResult(t, d, argv...)
		if g := goJobResult(t, d, res); fmt.Sprint(pyRes) != fmt.Sprint(g) {
			t.Errorf("%v job result:\n py %v\n go %v", argv, pyRes, g)
		}
	}
}

func TestTimelineParity(t *testing.T) {
	d := newDB(t)
	seedTimelineGraph(t, d)
	testTimelineParity(t, d, [][]string{
		{"timeline", "Hynek", "--with", "Donald Keyhoe, 2, Blue Book,Hynek 2"},
		{"timeline", "1", "--limit", "5"},
		{"timeline", "jallenhynek", "--limit", "3"},
		{"timeline", "  Josef   Allen Hynek "},
	})
	// no match: the Python runner's error text
	_, err := Run(t.Context(), &Env{Pool: d.Pool}, []string{"timeline", "nobody at all"})
	if err == nil || err.Error() != "ValueError: no entity matches 'nobody at all'" {
		t.Errorf("error: %v", err)
	}
}

func TestTimelineParityRealSample(t *testing.T) {
	d := newDB(t)
	names := copyTimelineSample(t, d)
	if names == nil {
		t.Skip("DIXIE_PARITY_SOURCE not set")
	}
	var argvs [][]string
	for _, n := range names {
		argvs = append(argvs, []string{"timeline", n})
	}
	argvs = append(argvs, []string{"timeline", names[0], "--limit", "500"})
	testTimelineParity(t, d, argvs)
}
