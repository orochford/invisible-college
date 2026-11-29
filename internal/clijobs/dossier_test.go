package clijobs

// dixie dossier: Python and Go on the same seed (an incident with a book, a Blue Book record and a NUFORC report,
// a sky check, a person on the pages), a canned summary from the fake model and the fake embedder; the printed
// lines, the files in <workspace>/dossiers, the library document and llm_usage compared.

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const dosPage1 = "On April 24, 1964 police officer Lonnie Zamora saw a shiny object land near Socorro. He reported two small figures " +
	"in white coveralls beside it and a blue flame as it rose. The Air Force investigator Hector Quintanilla called it the best documented case."

func seedDossier(t *testing.T, d *tdb) {
	d.exec(t, `INSERT INTO collections(id, name, slug, kind) VALUES (1, 'UFO books', 'ufo-books', 'books'), (2, 'Project Blue Book', 'project-blue-book', 'records')`)
	d.exec(t, `INSERT INTO documents(id, title, source, author, published, url, collection_id) VALUES
		(1, 'The Socorro Landing', 'book:socorro', 'Ray Stanford', '1976', NULL, 1),
		(2, 'Blue Book case file 8766', 'bb:8766', NULL, '2010-05-01', 'https://example.org/bb/8766', 2),
		(3, 'NUFORC reports April 1964', 'nuforc:1964-04', NULL, NULL, NULL, NULL)`)
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (1, 0, '12', $1), (2, 0, '1',
		'PROJECT 10073 RECORD CARD. Socorro, New Mexico. 24 April 1964. Conclusion: Unidentified. Witness: Patrolman L. Zamora.'),
		(3, 0, '1', 'Albuquerque NM 4/25/1964 a light moved fast across the sky.')`, dosPage1)
	d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, case_ref, date, year, time_of_day, location, country, lat, lon,
		witnesses, object_count, shape, sensors, outcome, explanation, summary, quote, quote_located, model, geo_precision) VALUES
		(1, 1, 0, NULL, '1964-04-24', 1964, '17:45', 'Socorro, New Mexico', 'USA', 34.06, -106.89, 'Lonnie Zamora', '1', 'oval',
		 ARRAY['visual'], 'unexplained', NULL, 'Police officer Lonnie Zamora saw a shiny oval object land and two small figures.',
		 'saw a shiny object land near Socorro', true, 'small', 'city'),
		(2, 2, 0, 'BB-8766', '1964-04-24', 1964, NULL, 'Socorro, New Mexico', 'USA', 34.06, -106.89, 'L. Zamora', NULL, NULL,
		 '{}', NULL, NULL, 'Record card. Air Force verdict: "Unidentified" (record card)', '', false, 'catalog: bluebook', 'city'),
		(3, 3, 0, NULL, '1964-04-25', 1964, '21:00', 'Albuquerque, NM', 'USA', 35.08, -106.65, NULL, '2', 'light', '{}', NULL,
		 NULL, 'A light moved fast across the sky.', 'a light moved fast across the sky', false, 'catalog: nuforc', 'city')`)
	d.exec(t, `INSERT INTO events(id, date, year, place, country, n_reports, n_documents, n_collections, summary) VALUES
		(1, '1964-04-24', 1964, 'Socorro, New Mexico', 'USA', 3, 3, 2, 'Socorro landing')`)
	d.exec(t, `INSERT INTO event_sightings(event_id, sighting_id) VALUES (1, 1), (1, 2), (1, 3)`)
	d.exec(t, `INSERT INTO sky_checks(sighting_id, time_basis, summary, data) VALUES
		(1, 'stated', 'Sun 10° up in the west; Venus bright', '{"basis": "stated time 17:45", "weather": {"status": "no data"}}'),
		(3, 'date only', 'night; Moon down', '{"basis": "date only (21:00 assumed)"}')`)
	d.exec(t, `INSERT INTO entities(id, name, type) VALUES (1, 'Lonnie Zamora', 'person'), (2, 'Hector Quintanilla', 'person')`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES (1, 2, 'investigated', 1)`)
	d.exec(t, `INSERT INTO evidence(entity_id, relation_id, document_id, page_idx, quote) VALUES
		(1, NULL, 1, 0, 'Lonnie Zamora'), (NULL, 1, 1, 0, 'The Air Force investigator Hector Quintanilla')`)
	for _, tb := range []string{"collections", "documents", "sightings", "events", "entities", "relations"} {
		d.exec(t, "SELECT setval(pg_get_serial_sequence('"+tb+"', 'id'), 100)")
	}
}

var dosReply = `{"summary": [
 "On 24 April 1964 police officer Lonnie Zamora reported a shiny object landing near Socorro [1].",
 "The Air Force recorded the case as Unidentified [2].",
 "A light moved fast across the sky over Albuquerque the next day [3].",
 "Investigator Hector Quintanilla called it the best documented case [1].",
 "Project Grudge closed the file in 1965 [2].",
 "Some witnesses disagree [9]."
], "questions": ["Where is the original police report — the Socorro police archive would settle it.", "Were there radar returns?"]}`

var builtRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}`)

func normDossier(s string, d *tdb) string {
	return builtRe.ReplaceAllString(strings.ReplaceAll(s, d.WS, "<ws>"), "<made>")
}

func TestDossierParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	for _, d := range []*tdb{py, gd} {
		seedDossier(t, d)
	}
	replies := []canned{{Needle: "case dossier about one UAP incident", Reply: dosReply}}
	newFakeModel(t, py, replies)
	fm := newFakeModel(t, gd, replies)
	fw := newFakeWorker(t)
	for _, q := range [][]string{{"e:1"}, {"Socorro"}, {"entity:1"}, {"s:999"}} {
		pyOut := runPyImport(t, py, replies, fw.srv.URL, append([]string{"dossier"}, q...)...)
		var lines []string
		env := importEnv(t, gd, fm, fw, &lines)
		if _, err := Run(context.Background(), env, append([]string{"dossier"}, q...)); err != nil {
			t.Fatalf("go %v: %v", q, err)
		}
		goOut := strings.Join(lines, "\n") + "\n"
		sameLines(t, "dossier "+strings.Join(q, " "), normDossier(pyOut, py), normDossier(goOut, gd))
	}
	for _, name := range []string{"socorro-new-mexico-1964-04-24.md", "socorro-new-mexico-1964-04-24.html",
		"socorro-new-mexico-1964-04-24.json", "lonnie-zamora.md", "lonnie-zamora.json"} {
		a, err1 := os.ReadFile(filepath.Join(py.WS, "dossiers", name))
		b, err2 := os.ReadFile(filepath.Join(gd.WS, "dossiers", name))
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: %v %v", name, err1, err2)
		}
		sameLines(t, name, normDossier(string(a), py), normDossier(string(b), gd))
		if strings.HasSuffix(name, "24.md") {
			t.Logf("%s:\n%s", name, b)
		}
	}
	q := `SELECT d.title, d.source, d.tags, d.kind, d.author, d.published, d.url, d.meta, d.created_by, c.name AS coll, c.kind AS ckind,
		c.description AS cdesc, p.label, p.text, (SELECT count(*) FROM chunks ch WHERE ch.document_id = d.id) AS chunks
		FROM documents d JOIN doc_pages p ON p.document_id = d.id LEFT JOIN collections c ON c.id = d.collection_id
		WHERE d.source LIKE 'dossier:%' ORDER BY d.source`
	pr, gr := rows(t, py, q), rows(t, gd, q)
	for _, rs := range [][]map[string]any{pr, gr} {
		for _, r := range rs {
			r["text"] = builtRe.ReplaceAllString(r["text"].(string), "<made>")
			delete(r, "published") // today's date on both sides
		}
	}
	sameRows(t, "dossier documents", pr, gr, func(r map[string]any) string { return r["source"].(string) })
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)

	// the job kind the Dossiers page queues (jobs_runner.run_dossier_build's result)
	h := DossierBuildJob(Setup{Pool: gd.Pool, Workspace: gd.WS, Repo: repoDir(), Worker: fw.srv.URL})
	res, err := h(context.Background(), []byte(`{"query": "e:1", "created_by": "web"}`))
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["summary"] != "dossier Socorro, New Mexico, 1964-04-24: 3 report(s)" || m["slug"] != "socorro-new-mexico-1964-04-24" ||
		m["dropped"] != 2 || m["reports"] != 3 || m["path"] != filepath.Join(gd.WS, "dossiers", "socorro-new-mexico-1964-04-24.md") {
		t.Fatalf("%v", m)
	}
	if _, err := h(context.Background(), []byte(`{"query": "nowhere"}`)); err == nil || err.Error() != "ValueError: nothing in the library matches 'nowhere'" {
		t.Fatal(err)
	}
}
