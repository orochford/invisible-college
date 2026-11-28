package clijobs

import (
	"fmt"
	"strings"
	"testing"
)

func seedClaims(t *testing.T, d *tdb) {
	seedLibrary(t, d)
	d.exec(t, `INSERT INTO entities(id, name, type) VALUES
		(1, 'Radar returns over Washington National Airport were real solid objects', 'claim'),
		(2, 'Radar returns over Washington National Airport were real objects tracked by jets', 'claim'),
		(3, 'Washington National Airport radar returns explained by temperature inversion', 'claim'),
		(4, 'Kenneth Arnold saw nine objects flying near Mount Rainier', 'claim'),
		(5, 'Kenneth Arnold reported nine shiny objects near Mount Rainier in formation', 'claim'),
		(6, 'Arnold objects near Mount Rainier were pelicans', 'claim'),
		(7, 'The Air Force hid the Roswell debris', 'claim'),
		(8, 'Roswell debris was a Mogul balloon train', 'claim'),
		(9, 'Socorro landing marks were measured by police', 'claim'),
		(10, 'Donald Keyhoe', 'person'), (11, 'USAF', 'org'), (12, 'Kenneth Arnold', 'person')`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES
		(1, 10, 'reported', 1), (2, 11, 'denied', 2), (3, 3, 'contradicts', 1), (4, 12, 'claimed', 5),
		(5, 11, 'supports', 6), (6, 10, 'reported', 2)`)
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES
		(1, 0, '1', 'Memo of July 1952 on the radar returns, filed 1953'), (1, 1, '2', 'see the 1952 log'),
		(6, 0, '1', 'Report dated 1966')`)
	d.exec(t, `INSERT INTO evidence(entity_id, relation_id, document_id, page_idx, quote) VALUES
		(NULL, 1, 3, 10, 'Keyhoe wrote the targets were solid'),
		(NULL, 2, 1, 0, 'the Air Force denied it'),
		(NULL, 3, 6, 0, 'an inversion in 1966 terms'),
		(NULL, 4, 4, 2, 'Arnold claimed it in 1947'),
		(NULL, 5, 5, NULL, 'no year here'),
		(NULL, 6, 3, 11, 'again'),
		(4, NULL, 2, 1, 'Arnold, 1947, nine objects'),
		(5, NULL, 4, 3, 'retold')`)
}

func TestClaimsThreadsParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	replies := []canned{{Needle: "pairs of claims extracted", Rule: "both:objects"}}
	for _, d := range []*tdb{py, gd} {
		seedClaims(t, d)
		d.exec(t, `INSERT INTO claim_threads(id, title) VALUES (99, 'stale')`)
	}
	newFakeModel(t, py, replies)
	fm := newFakeModel(t, gd, replies)
	pout := runPythonScript(t, py, replies, pyCLI("claims", "--threads"))
	var lines []string
	res, err := Run(t.Context(), fm.env(gd, &lines), []string{"claims", "--threads"})
	if err != nil {
		t.Fatal(err)
	}
	gout := strings.Join(lines, "\n") + "\n"
	sameLines(t, "claims --threads", pout, gout)
	q := `SELECT t.title AS a, m.entity_id AS b, t.method, t.n_claims, t.n_sources, t.n_asserts, t.n_disputes,
		t.earliest_year FROM claim_threads t JOIN claim_thread_members m ON m.thread_id=t.id`
	key := func(r map[string]any) string { return fmt.Sprint(r["a"], "|", r["b"]) }
	sameRows(t, "claim threads", rows(t, py, q), rows(t, gd, q), key)
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)
	if r := res["result"].(map[string]any); r["threads"].(int) < 1 {
		t.Errorf("no threads: %v", r)
	}
	t.Log(gout)
	t.Log(rows(t, gd, "SELECT title, n_claims, n_sources, n_asserts, n_disputes, earliest_year FROM claim_threads"))
}

func TestClaimTokensAndSame(t *testing.T) {
	got := sortedKeys(claimTokens("The pilots' reported sightings: 'objects' tracked; UFOs it's"))
	if fmt.Sprint(got) != "[it's object pilot report sighting track ufos]" {
		t.Errorf("tokens %v", got)
	}
	for raw, want := range map[string]string{`{"same": [1, "2", 3.0, -1, true]}`: "map[1:true 2:true]",
		`{"same": ["²"]}`: "map[]", `nothing`: "map[]", `{"same": 5}`: "map[]"} {
		if g := fmt.Sprint(claimSame(raw)); g != want {
			t.Errorf("claimSame(%s) = %s, want %s", raw, g, want)
		}
	}
}
