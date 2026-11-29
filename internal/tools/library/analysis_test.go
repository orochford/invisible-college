package library

import "testing"

func seedDisputes(t *testing.T, d *tdb) {
	t.Helper()
	d.exec(t, `INSERT INTO disputes(id, kind, title, unit_key, community, n_positions, n_sources, first_year, last_year, live, activity) VALUES
		(1, 'contested', 'The Budapest disc was a balloon', 'c1', 'Hungary cases', 2, 5, 1962, 2001, true, 3.5),
		(2, 'outcome', 'Verdicts on the Dexter lights disagree', 'e2', NULL, 2, 3, NULL, 1966, false, 1.0),
		(3, 'rival', 'Ruppelt coined UFO', 'r3', NULL, 1, 1, 1956, 1956, false, 0.2)`)
	d.exec(t, `INSERT INTO dispute_positions(id, dispute_id, idx, stance, label, n_sources, independent, first_year, last_year, summary) VALUES
		(1, 1, 0, 'asserts', 'It was a balloon', 3, 2, 1962, 1990, '[{"text": "Two reports call it a balloon.", "verdict": "ok"}, {"text": "One cites a weather service.", "verdict": "partial"}]'),
		(2, 1, 1, 'denies', 'It was not a balloon', 2, NULL, NULL, 2001, '[]'),
		(3, 2, 0, 'outcome', 'swamp gas', 2, 1, 1966, 1966, '[]'),
		(4, 2, 1, 'outcome', 'unidentified', 1, 1, NULL, NULL, '[]'),
		(5, 3, 0, 'asserts', 'He did', 1, 1, 1956, 1956, '[]')`)
	d.exec(t, `INSERT INTO dispute_assertions(dispute_id, position_id, n, stance, actor, author, document_id, page_idx, title, quote, year) VALUES
		(1, 1, 1, 'asserts', 'J. Allen Hynek', NULL, 1, 2, 'The UFO Experience', 'it was   a balloon,
		 surely', 1972),
		(1, 1, 2, 'asserts', NULL, 'Edward Ruppelt', 4, NULL, NULL, '', NULL),
		(1, 2, 1, 'denies', NULL, NULL, NULL, 0, 'Memo', 'not a balloon', 2001)`)
}

func TestAnalysisParity(t *testing.T) {
	d := newDB(t)
	seedLibrary(t, d)
	seedGraph(t, d)
	seedDisputes(t, d)
	d.exec(t, `INSERT INTO evidence(relation_id, document_id, page_idx, quote, created_by) VALUES (2, 4, 0, 'In 1951 Ruppelt took over the project', 'you'),
		(6, 2, 0, 'the project looked at the case in 1962', 'you')`)
	calls := []tcall{
		call("entity_timeline", `{"entity": "Hynek"}`),
		call("entity_timeline", `{"entity": "2", "with": "Ruppelt, , USAF", "limit": 1}`),
		call("entity_timeline", `{"entity": "blue"}`),
		call("entity_timeline", `{"entity": "nobody at all"}`),
		call("entity_timeline", `{"entity": "Hynek", "with": "nobody"}`),
		call("disputes", ""),
		call("disputes", `{"query": " balloon "}`),
		call("disputes", `{"query": "zzz"}`),
		call("disputes", `{"limit": 1}`),
		call("disputes", `{"id": 1}`),
		call("disputes", `{"id": 2}`),
		call("disputes", `{"id": 3}`),
		call("disputes", `{"id": 9}`),
		call("disputes", `{"idx": 9}`),
	}
	gol := goTools(t, d, calls)
	py := pyTools(t, d, calls, "")
	same(t, calls, py, gol)
}
