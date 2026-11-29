package library

import (
	"regexp"
	"strings"
	"testing"
)

func seedGraph(t *testing.T, d *tdb) {
	t.Helper()
	d.exec(t, `INSERT INTO entities(id, name, type, aliases, description, attrs, wikidata_id, created_by) VALUES
		(1, 'J. Allen Hynek', 'person', '{Hynek,"Josef Allen Hynek"}', 'Astronomer, Blue Book consultant', '{"born": "1910-05-01", "website": "x", "positions": ["a", "b"], "n": 3, "ok": true}', 'Q123', 'you'),
		(2, 'Project Blue Book', 'program', '{"Blue Book"}', 'USAF study of UFOs 1952-1969', '{}', NULL, 'dixie'),
		(3, 'Edward Ruppelt', 'person', '{Ruppelt}', '', '{}', NULL, 'you'),
		(4, 'USAF', 'org', '{"US Air Force","United States Air Force"}', '', '{"date": "1947"}', NULL, 'you'),
		(5, 'Budapest', 'place', '{}', 'Capital of Hungary', '{}', NULL, 'you'),
		(6, 'Close encounter scale', 'concept', '{}', '', '{}', NULL, 'you'),
		(7, 'Case #16814', 'event', '{}', '', '{"date": "1962-05-12"}', NULL, 'you'),
		(8, 'Isolated', 'concept', '{}', '', '{}', NULL, 'you')`)
	d.exec(t, `SELECT setval('entities_id_seq', 50)`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id, note, confidence, date_from, date_to, created_by) VALUES
		(1, 1, 'works_for', 2, 'consultant from the start', 0.9, '1952', '1969', 'you'),
		(2, 3, 'leads', 2, '', NULL, '1951', NULL, 'you'),
		(3, 2, 'part_of', 4, '', 0.75, NULL, NULL, 'you'),
		(4, 1, 'authored', 6, 'in The UFO Experience', NULL, '1972', NULL, 'you'),
		(5, 7, 'located_in', 5, '', NULL, NULL, '1962-05', 'you'),
		(6, 2, 'investigated', 7, '', NULL, NULL, NULL, 'you')`)
	d.exec(t, `SELECT setval('relations_id_seq', 50)`)
	d.exec(t, `INSERT INTO evidence(entity_id, relation_id, document_id, page_idx, quote, url, created_by) VALUES
		(1, NULL, 1, 3, 'Hynek named the scale in 1972', NULL, 'you'),
		(NULL, 1, 1, 1, '', NULL, 'you'),
		(NULL, 4, 1, 0, 'The study of UFOs', NULL, 'you'),
		(1, NULL, NULL, NULL, 'Wikidata P31', 'https://www.wikidata.org/wiki/Q123', 'wikidata'),
		(5, NULL, 2, 0, '', NULL, 'you')`)
}

func TestGraphReadParity(t *testing.T) {
	d := newDB(t)
	seedLibrary(t, d)
	seedGraph(t, d)
	calls := []tcall{
		call("graph_entity", `{"entity": "hynek"}`),
		call("graph_entity", `{"entity": "2"}`),
		call("graph_entity", `{"entity": "Case 16814"}`),
		call("graph_entity", `{"entity": "nobody"}`),
		call("graph_entity", `{"entity": " 4 "}`),
		call("graph_search", ""),
		call("graph_search", `{"query": "blue"}`),
		call("graph_search", `{"query": "air force", "type": "org", "limit": 0}`),
		call("graph_search", `{"query": "zzzz"}`),
		call("graph_neighbors", `{"entity": "Hynek"}`),
		call("graph_neighbors", `{"entity": "Hynek", "depth": 2}`),
		call("graph_neighbors", `{"entity": "Budapest", "depth": 9}`),
		call("graph_neighbors", `{"entity": "Isolated"}`),
		call("graph_path", `{"a": "Ruppelt", "b": "Budapest"}`),
		call("graph_path", `{"a": "Ruppelt", "b": "Isolated"}`),
		call("graph_path", `{"a": "USAF", "b": "4"}`),
		call("graph_timeline", ""),
		call("graph_timeline", `{"entity": "Blue Book"}`),
		call("graph_timeline", `{"entity": "Isolated"}`),
		call("graph_crossref", `{"entity": "Hynek"}`),
		call("graph_crossref", `{"entity": "Budapest"}`),
		call("graph_crossref", `{"entity": "Isolated"}`),
		call("graph_crossref", `{"entity": "USAF"}`),
	}
	gol := goTools(t, d, calls)
	py := pyTools(t, d, calls, "")
	same(t, calls, py, gol)
}

func TestGraphWritesParity(t *testing.T) {
	calls := []tcall{
		call("graph_add", `{"name": "  David   Fravor ", "type": "person", "aliases": ["Fravor", "david fravor", " "], "description": "Navy pilot"}`),
		call("graph_add", `{"name": "Fravor", "type": "person", "aliases": ["Commander Fravor"], "description": "ignored"}`),
		call("graph_add", `{"name": "Hynek", "type": "PERSON", "document_id": 1, "quote": "hynek  NAMED the scale"}`),
		call("graph_add", `{"name": "Budapest", "type": "place", "document_id": 99}`),
		call("graph_add", `{"name": "", "type": "concept"}`),
		call("graph_add", `{"name": "Tic Tac", "type": "artifact", "document_id": 3}`),
		call("graph_link", `{"src": "Fravor", "rel": "Witnessed Event", "dst": "Tic Tac", "confidence": 0.8, "date_from": "2004-11"}`),
		call("graph_link", `{"src": "Fravor", "rel": "witnessed-event", "dst": "Tic Tac", "note": "again", "document_id": 3, "quote": "Grusch testified", "page": 1}`),
		call("graph_link", `{"src": "New Person", "src_type": "person", "rel": "member_of", "dst": "Nimitz group", "quote": "just a quote"}`),
		call("graph_link", `{"src": "USAF", "rel": "same", "dst": "4"}`),
		call("graph_link", `{"src": "Hynek", "rel": "cites", "dst": "Ruppelt", "document_id": 1, "quote": "not there", "page": 2}`),
		call("graph_entity", `{"entity": "Fravor"}`),
		call("graph_merge", `{"keep": "Hynek", "merge": "Ruppelt"}`),
		call("graph_merge", `{"keep": "Hynek", "merge": "1"}`),
		call("graph_entity", `{"entity": "1"}`),
		call("graph_unlink", `{"relation_id": 3}`),
		call("graph_unlink", `{"relation_id": 3}`),
		call("graph_delete", `{"entity": "Budapest"}`),
		call("graph_delete", `{"entity": "Budapest"}`),
		call("graph_crossref", `{"entity": "Hynek", "record": true}`),
		call("graph_search", ""),
	}
	dp, dg := newDB(t), newDB(t)
	for _, d := range []*tdb{dp, dg} {
		seedLibrary(t, d)
		seedGraph(t, d)
	}
	py := pyTools(t, dp, calls, "")
	gol := goTools(t, dg, calls)
	same(t, calls, py, gol)
	sameRows(t, "SELECT id, name, type, aliases, description, attrs, wikidata_id, created_by FROM entities ORDER BY id", dp, dg)
	sameRows(t, "SELECT id, src_id, rel, dst_id, note, confidence, date_from, date_to, created_by FROM relations ORDER BY id", dp, dg)
	sameRows(t, "SELECT id, entity_id, relation_id, document_id, page_idx, annotation_id, quote, url, created_by FROM evidence ORDER BY id", dp, dg)
}

func TestGraphAuditSplitParity(t *testing.T) {
	seed := func(d *tdb) {
		seedLibrary(t, d)
		seedGraph(t, d)
		d.exec(t, `INSERT INTO entities(id, name, type, aliases) VALUES
			(20, 'John Smith', 'person', '{"Jane Doe","Mr. Smith","ten-year old boy","J. Smith"}'),
			(21, 'the committee', 'org', '{"House Oversight Committee","Senate Armed Services","NASA panel"}')`)
		d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES (20, 20, 'witnessed', 7), (21, 20, 'member_of', 21), (22, 1, 'cites', 20)`)
		d.exec(t, `INSERT INTO evidence(entity_id, relation_id, document_id, page_idx, quote) VALUES
			(20, NULL, 1, 0, 'Jane Doe saw it'), (NULL, 20, 1, 0, 'Jane Doe witnessed the case'), (NULL, 21, 1, 1, 'John Smith joined'),
			(NULL, 22, 1, 2, 'Hynek cites Jane Doe')`)
	}
	calls := []tcall{
		call("graph_audit", ""),
		call("graph_audit", `{"limit": 1, "type": "org"}`),
		call("graph_audit", `{"type": "place"}`),
		call("graph_split", `{"entity_id": 20, "aliases": ["jane doe", "nope"]}`),
		call("graph_split", `{"entity_id": 20, "aliases": ["nothing"]}`),
		call("graph_split", `{"entity_id": 999, "aliases": ["x"]}`),
		call("graph_split", `{"entity_id": 21, "aliases": ["NASA panel"], "new_name": "USAF", "new_type": "org"}`),
		call("graph_audit", ""),
	}
	dp, dg := newDB(t), newDB(t)
	seed(dp)
	seed(dg)
	py := pyTools(t, dp, calls, "")
	gol := goTools(t, dg, calls)
	same(t, calls, py, gol)
	sameRows(t, "SELECT id, name, type, aliases, description, created_by FROM entities ORDER BY id", dp, dg)
	sameRows(t, "SELECT id, src_id, rel, dst_id FROM relations ORDER BY id", dp, dg)
	sameRows(t, "SELECT id, entity_id, relation_id FROM evidence ORDER BY id", dp, dg)
}

func TestGraphCleanupParity(t *testing.T) {
	seed := func(d *tdb) {
		seedLibrary(t, d)
		seedGraph(t, d)
		d.exec(t, `INSERT INTO entities(id, name, type) VALUES (30, 'TOP SECRET', 'concept'), (31, '(b)(1)', 'concept'),
			(32, 'Project  Blue-Book', 'program'), (33, 'J Allen Hynek', 'person')`)
		d.exec(t, `INSERT INTO relations(src_id, rel, dst_id) VALUES (30, 'mentions', 2), (32, 'part_of', 4)`)
	}
	calls := []tcall{
		call("graph_cleanup", `{"review": false}`),
		call("graph_cleanup", `{"apply": true, "review": false}`),
		call("graph_search", ""),
	}
	dp, dg := newDB(t), newDB(t)
	seed(dp)
	seed(dg)
	py := pyTools(t, dp, calls, "")
	gol := goTools(t, dg, calls)
	norm := func(o []tout, d *tdb) {
		for i := range o {
			o[i].Output = regexp.MustCompile(`\d{8}-\d{6}`).ReplaceAllString(strings.ReplaceAll(o[i].Output, d.WS, "WS"), "STAMP")
		}
	}
	norm(py, dp)
	norm(gol, dg)
	same(t, calls, py, gol)
	sameRows(t, "SELECT id, name, type, aliases FROM entities ORDER BY id", dp, dg)
	sameRows(t, "SELECT id, src_id, rel, dst_id FROM relations ORDER BY id", dp, dg)
}
