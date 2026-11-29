package clijobs

// claims --claim and disputes --rebuild: Python and Go on the same seed (claims asserted and contradicted by
// people, organisations and a document entity, a rival claim, a claim thread, sources that cite each other on
// their pages, an incident whose verdicts disagree between collections, a graph community), canned summaries
// from the fake model; printed lines, results and the dispute tables compared.

import (
	"context"
	"regexp"
	"strings"
	"testing"
)

func seedLineageDisputes(t *testing.T, d *tdb) {
	d.exec(t, `INSERT INTO collections(id, name, slug, kind) VALUES (1, 'UFO books', 'ufo-books', 'books'),
		(2, 'Air Force records', 'air-force-records', 'records'), (3, 'Project Blue Book', 'project-blue-book', 'records')`)
	d.exec(t, `INSERT INTO documents(id, title, source, author, published, collection_id) VALUES
		(1, 'The Roswell Report: Fact vs. Fiction', 'af:roswell', 'Richard Weaver', '1995', 2),
		(2, 'Crash at Corona', 'book:corona', 'Stanton Friedman; Don Berliner', '1992', 1),
		(3, 'UFO Crash at Roswell', 'book:randle', 'Kevin Randle and Donald Schmitt', '1991', 1),
		(4, 'Project Mogul memoir', 'book:moore', 'Charles Moore', '1997', 1),
		(5, 'Blue Book case 123', 'bb:123', NULL, '2010-01-01', 3)`)
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES
		(1, 0, '1', 'Memorandum of 1994. The debris recovered in 1947 came from Project Mogul, a Navy balloon train. Weaver 1994. Compare Friedman 1992.'),
		(2, 0, '12', 'Friedman denies the balloon story. As Weaver (1995) wrote, the Air Force says it was a balloon; Moore, 1997 agrees.'),
		(3, 0, '40', 'Randle and Schmitt reject it. See The Roswell Report: Fact vs. Fiction for the official account.'),
		(4, 0, '3', 'Charles Moore: our balloon train went down near Roswell in June 1947.'),
		(5, 0, '1', 'Case 123 record card. Conclusion: balloon.')`)
	d.exec(t, `INSERT INTO entities(id, name, type) VALUES
		(10, 'The Roswell debris was a Navy balloon', 'claim'), (13, 'Roswell was a Project Mogul balloon', 'claim'),
		(11, 'An alien spacecraft crashed at Roswell', 'claim'), (12, 'The Navy balloon story is a cover-up', 'claim'),
		(20, 'Charles Moore', 'person'), (21, 'Stanton Friedman', 'person'), (22, 'Kevin Randle', 'person'),
		(23, 'US Air Force', 'org'), (24, 'The Roswell Report', 'document'), (25, 'Richard Weaver', 'person')`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES
		(1, 20, 'asserted', 10), (2, 23, 'claimed', 13), (3, 21, 'denied', 10), (4, 22, 'contradicts', 13),
		(5, 21, 'asserted', 11), (6, 11, 'contradicts', 10), (7, 24, 'supports', 10), (8, 21, 'cites', 25),
		(9, 22, 'reported', 12), (10, 12, 'contradicts', 11), (11, 25, 'stated', 13)`)
	d.exec(t, `INSERT INTO evidence(entity_id, relation_id, document_id, page_idx, quote) VALUES
		(NULL, 1, 4, 0, 'our balloon train went down near Roswell in June 1947'),
		(NULL, 2, 1, 0, 'The debris recovered in 1947 came from Project Mogul'),
		(NULL, 3, 2, 0, 'Friedman denies the balloon story'),
		(NULL, 4, 3, 0, 'Randle and Schmitt reject it'),
		(NULL, 5, 2, 0, 'Friedman denies the balloon story'),
		(NULL, 6, 2, 0, 'the Air Force says it was a balloon'),
		(NULL, 7, 1, 0, 'a Navy balloon train'),
		(NULL, 8, 2, 0, 'As Weaver (1995) wrote'),
		(NULL, 9, 3, 0, 'Randle and Schmitt reject it'),
		(NULL, 10, 3, 0, 'See The Roswell Report'),
		(NULL, 11, 1, 0, 'Weaver 1994'),
		(10, NULL, 5, 0, 'Conclusion: balloon')`)
	d.exec(t, `INSERT INTO claim_threads(id, title, method, n_claims) VALUES (1, 'Roswell was a balloon', 'test', 2)`)
	d.exec(t, `INSERT INTO claim_thread_members(thread_id, entity_id) VALUES (1, 10), (1, 13)`)
	d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, date, year, location, outcome, explanation, summary, quote, model) VALUES
		(1, 4, 0, '1947-07-02', 1947, 'Roswell, New Mexico (Foster ranch)', 'resolved', 'balloon', 'Debris found.', 'balloon train went down', 'small'),
		(2, 5, 0, '1947-07-02', 1947, 'Roswell, New Mexico', 'unresolved', NULL, 'Case card.', 'Conclusion: balloon', 'catalog: bluebook'),
		(3, 2, 0, '1947-07-02', 1947, 'Roswell', 'hoax', NULL, 'A hoax.', '', 'small')`)
	d.exec(t, `INSERT INTO events(id, date, year, place, n_reports, n_documents, n_collections) VALUES
		(1, '1947-07-02', 1947, 'Roswell, New Mexico (Foster ranch); Corona', 3, 3, 2)`)
	d.exec(t, `INSERT INTO event_sightings(event_id, sighting_id) VALUES (1, 1), (1, 2), (1, 3)`)
	d.exec(t, `INSERT INTO graph_community_runs(id, method) VALUES (1, 'test')`)
	d.exec(t, `INSERT INTO graph_communities(run_id, cid, name, size) VALUES (1, 5, 'Roswell', 3)`)
	d.exec(t, `INSERT INTO entity_community(run_id, entity_id, cid, role) VALUES (1, 20, 5, 'member'), (1, 21, 5, 'member')`)
	for _, tb := range []string{"collections", "documents", "entities", "relations", "claim_threads", "sightings", "events"} {
		d.exec(t, "SELECT setval(pg_get_serial_sequence('"+tb+"', 'id'), 100)")
	}
}

var disputeReply = `{"title": "Was the Roswell debris a balloon?", "positions": [
 {"n": 1, "summary": ["Charles Moore said a balloon train went down near Roswell in June 1947 [1].", "The Navy confirmed it in 1950 [1]."]},
 {"n": 2, "summary": ["Friedman denies the balloon story [2, 3]."]},
 {"n": "x", "summary": ["ignored"]},
 {"n": 9, "summary": ["out of range"]},
 {"n": 3, "summary": ["", "Randle and Schmitt reject it [5]."]}]}`

var secondsRe = regexp.MustCompile(`\(\d+ s\)| · [\d.]+ s`)

func TestClaimsAndDisputesParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	for _, d := range []*tdb{py, gd} {
		seedLineageDisputes(t, d)
	}
	replies := []canned{{Needle: "Below are the positions in a dispute", Reply: disputeReply}}
	newFakeModel(t, py, replies)
	fm := newFakeModel(t, gd, replies)
	for _, argv := range [][]string{{"claims", "--claim", "10"}, {"claims", "--claim", "1"}, {"claims", "--claim", "alien spacecraft"},
		{"claims", "--claim", "12"}, {"disputes", "--rebuild"}, {"disputes"}, {"disputes", "--show", "1"}, {"disputes", "--show", "2"},
		{"disputes", "--show", "3"}, {"disputes", "--show", "4"}, {"disputes", "--rebuild", "--no-summaries", "--min-sources", "1"},
		{"disputes", "--show", "5"}} {
		pyOut := runPythonScript(t, py, replies, pyCLI(argv...))
		var lines []string
		env := fm.env(gd, &lines)
		res, err := Run(context.Background(), env, argv)
		if err != nil {
			t.Fatalf("go %v: %v", argv, err)
		}
		goOut := strings.Join(lines, "\n") + "\n"
		t.Logf("%v:\n%s", argv, goOut)
		sameLines(t, strings.Join(argv, " "), secondsRe.ReplaceAllString(pyOut, "<s>"), secondsRe.ReplaceAllString(goOut, "<s>"))
		if len(argv) > 1 && argv[1] == "--claim" {
			// the job result is the lineage itself: compare it with Python's
			pr := pyJobResult(t, py, argv...)
			gr := goJobResult(t, gd, res)
			if !jsonEqual(pr["result"], gr["result"]) {
				t.Errorf("lineage %s result differs:\n py %v\n go %v", argv[2], pr["result"], gr["result"])
			}
		}
		for _, q := range []string{"SELECT kind, title, unit_key, thread_id, event_id, community_cid, community, n_positions, n_sources, " +
			"first_year, last_year, live, activity, summarised FROM disputes",
			"SELECT d.unit_key, p.idx, p.stance, p.label, p.claim_ids, p.thread_id, p.n_sources, p.independent, p.first_year, p.last_year, " +
				"p.summary, p.dropped FROM dispute_positions p JOIN disputes d ON d.id = p.dispute_id",
			"SELECT d.unit_key, p.idx, a.n, a.stance, a.rel, a.actor_id, a.actor, a.actor_type, a.document_id, a.page_idx, a.title, a.author, " +
				"a.collection, a.quote, a.year, a.date_basis FROM dispute_assertions a JOIN dispute_positions p ON p.id = a.position_id " +
				"JOIN disputes d ON d.id = a.dispute_id"} {
			key := func(r map[string]any) string {
				return strings.Join([]string{pyStr(r["unit_key"]), pyStr(r["idx"]), pyStr(r["n"])}, "|")
			}
			sameRows(t, strings.Join(argv, " ")+": "+q[:40], rows(t, py, q), rows(t, gd, q), key)
		}
	}
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)
	// an unknown claim fails as Python's ValueError does
	env := fm.env(gd, nil)
	if _, err := Run(context.Background(), env, []string{"claims", "--claim", "no such words"}); err == nil ||
		err.Error() != "ValueError: no claim matches 'no such words'" {
		t.Fatal(err)
	}
	if !Route([]string{"claims", "--claim", "10"}) || !Route([]string{"disputes", "--rebuild"}) || !Route([]string{"dossier", "e:1"}) {
		t.Fatal("not routed to Go")
	}
}
