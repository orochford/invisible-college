package clijobs

import "testing"

func seedDisputes(t *testing.T, d *tdb) {
	seedGraph(t, d)
	d.exec(t, `INSERT INTO claim_threads(id, title, method, n_claims, n_sources, n_asserts, n_disputes, earliest_year, created_at) VALUES
		(1, 'The craft was recovered at Roswell', 'lexical+model', 3, 12, 9, 2, 1947, '2025-01-01 00:00:00+00'),
		(2, 'Blue Book hid cases', '', 1, 3, 2, 0, NULL, '2025-01-01 00:00:00.25+00'),
		(3, 'A very long claim title that goes on and on about the radar returns over Washington in July of 1952, with “quotes”', '', 2, 12, 5, 7, 1952, '2025-01-01 00:00:00+00')`)
	d.exec(t, `INSERT INTO disputes(id, kind, title, unit_key, thread_id, event_id, community_cid, community, n_positions,
		n_sources, first_year, last_year, live, activity, summarised, created_at) VALUES
		(1, 'contradicted', 'Was the Roswell debris a balloon?', 'u1', 1, NULL, 4, 'Roswell research', 2, 7, 1947, 1997, true, 3.25, true, '2025-02-01 00:00:00+00'),
		(2, 'verdicts', 'Socorro 1964: verdicts disagree', 'u2', NULL, 12, NULL, NULL, 2, 2, NULL, 1969, false, 0.1, false, '2025-02-01 00:00:00+00'),
		(3, 'rival', 'Radar returns: weather or craft', 'u3', 3, NULL, NULL, '', 3, 5, 1952, NULL, false, 1, false, '2025-02-01 00:00:00+00')`)
	d.exec(t, `INSERT INTO dispute_positions(id, dispute_id, idx, stance, label, claim_ids, thread_id, n_sources, independent,
		first_year, last_year, summary, dropped) VALUES
		(1, 1, 0, 'asserts', 'A craft crashed', '{1,2}', 1, 4, 3, 1978, 1997, '[{"text": "Witnesses describe debris.", "verdict": "verified"}, {"text": "Later books add bodies.", "verdict": "partial"}]', '[]'),
		(2, 1, 1, 'disputes', 'Project Mogul balloon', '{}', NULL, 3, NULL, 1947, 1994, '[]', '[{"text": "x", "score": 0.5}]'),
		(3, 2, 0, 'outcome', 'unidentified', '{}', NULL, 1, 1, NULL, NULL, '[]', '[]'),
		(4, 2, 1, 'outcome', 'hoax', '{}', NULL, 1, 1, 1969, 1969, '[]', '[]')`)
	d.exec(t, `INSERT INTO dispute_assertions(id, dispute_id, position_id, n, stance, rel, actor_id, actor, actor_type, document_id,
		page_idx, title, author, collection, quote, year, date_basis) VALUES
		(1, 1, 1, 1, 'asserts', 'claimed', 1, 'J. Allen Hynek', 'person', 3, 0, 'Flying Saucers', 'Keyhoe', 'Shelf', E'the  craft\n was   recovered', 1953, 'published'),
		(2, 1, 1, 2, 'asserts', 'reported', NULL, NULL, NULL, 4, NULL, NULL, 'Someone', NULL, '', NULL, NULL),
		(3, 1, 2, 3, 'disputes', 'contradicts', 2, 'Project Blue Book', 'program', NULL, 5, 'Report', NULL, 'Blue Book', 'a balloon', 1994, 'record')`)
}

func TestClaimsDisputesParity(t *testing.T) {
	d := newDB(t)
	seedDisputes(t, d)
	for _, argv := range [][]string{{"claims"}, {"claims", "--list", "oldest"}, {"claims", "--list", "disputed"},
		{"disputes"}, {"disputes", "--q", "radar"}, {"disputes", "--q", "balloon"}, {"disputes", "--show", "1"},
		{"disputes", "--show", "2"}, {"disputes", "--show", "99"}} {
		py := runPython(t, d, argv...)
		gol, res := runGo(t, d, argv...)
		sameLines(t, argv[0], py, gol)
		if argv[0] == "claims" && len(argv) > 1 || argv[0] == "disputes" && len(argv) > 1 && argv[1] == "--q" {
			continue // same shapes as the plain listings: keep the test short
		}
		pyRes := pyJobResult(t, d, argv...)
		if g := goJobResult(t, d, res); !jsonEqual(pyRes, g) {
			t.Errorf("%v job result differs:\n py %v\n go %v", argv, pyRes, g)
		}
	}
	d.exec(t, "DELETE FROM claim_threads")
	d.exec(t, "DELETE FROM disputes")
	sameLines(t, "claims empty", runPython(t, d, "claims"), first(runGo(t, d, "claims")))
	sameLines(t, "disputes empty", runPython(t, d, "disputes"), first(runGo(t, d, "disputes")))
	for argv, goes := range map[string]bool{"claims --threads": false, "claims --claim 3": false, "claims --list sources": true,
		"disputes --rebuild": false, "disputes --show 3": true} {
		if Route(splitWords(argv)) != goes {
			t.Errorf("Route(%s) != %v", argv, goes)
		}
	}
}

func first(s string, _ map[string]any) string { return s }

func splitWords(s string) []string { return PyFields(s) }
