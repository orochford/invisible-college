package web

import (
	"context"
	"strings"
	"testing"
)

func TestRetellingsPages(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	if code, body := get("/retellings"); code != 200 || !strings.Contains(body, "Not worked out yet.") {
		t.Fatalf("empty retellings: %d", code)
	}
	for _, q := range []string{
		`INSERT INTO documents(id, title, source, collection_id, published) VALUES (2, 'Flying Saucers from Outer Space', 'b2', 1, '1953'),
			(3, 'UFO Encyclopedia', 'b3', 1, '1998')`,
		`INSERT INTO events(id, date, year, place, n_reports, n_documents, n_collections, summary) VALUES
			(5, '1952-07-02', 1952, 'the farm', 3, 3, 1, 'glowing oval over a barn')`,
		`INSERT INTO event_sightings(event_id, sighting_id) VALUES (5, 1)`,
		`INSERT INTO incident_independence(event_id, n_documents, n_independent, echo, earliest_doc, earliest_year, groups) VALUES
			(5, 3, 2, 0.5, 1, 1952, '[{"docs": [2, 3], "earliest_year": 1953}, {"docs": [1], "earliest_year": null}]')`,
		`INSERT INTO retell_edges(event_id, from_doc, to_doc, kind, directed, words, score, passage_from, passage_to, from_page, to_page, how) VALUES
			(5, 2, 3, 'shared wording', true, 30, 0.9, 'the glowing oval', 'The glowing oval <b>', 0, NULL, '30 words in a row'),
			(5, 3, 2, 'cites', true, NULL, NULL, NULL, '(Keyhoe, 1953)', NULL, 4, 'a reference')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/retellings")
	if code != 200 {
		t.Fatalf("/retellings: %d", code)
	}
	mustContain(t, "index", body, `<a href="/retellings/5?t=tok">1952-07-02 · the farm</a>`, `<span class="pill h1">1 shared</span>`,
		`<span class="pill h3">1 cites</span>`, `style="width:67%"`, `<span class="val">3</span>`,
		`data-help="retellings"`, "five documents can be one account\ntold five times", "No language model is used.",
		"They are not proof that the witnesses were independent.", `data-tip="Documents that tell this incident."`)
	noJargon(t, "retellings intro", body)
	code, body = get("/retellings/5")
	if code != 200 {
		t.Fatalf("/retellings/5: %d", code)
	}
	mustContain(t, "incident", body, "<title>1952-07-02 · the farm · Test</title>", "Account 2", `earliest 1953</span>`,
		"1953 (publication year)", "undated · ", `data-help="retelling"`, "arrows run from the earlier document to the later one", "The glowing oval &lt;b&gt;", `<path class="e shared"`,
		`<path class="e cites"`, `href="/doc/2?t=tok&p=0">open the page</a>`, `href="/doc/3?t=tok">open the page</a>`,
		`href="/doc/1?t=tok&p=3"`, "<b>Flying Saucers from Outer Space</b> (1953) → <b>UFO Encyclopedia</b> (1998)")
	if code, body := get("/retellings/6"); code != 404 || !strings.HasPrefix(body, "incident 6 isn't described") {
		t.Errorf("unknown incident: %d %q", code, body)
	}
}
