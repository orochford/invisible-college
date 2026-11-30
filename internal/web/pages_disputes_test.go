package web

import (
	"context"
	"strings"
	"testing"
)

func TestDisputesPages(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	if code, body := get("/disputes"); code != 200 || !strings.Contains(body, "No disputes match.") {
		t.Fatalf("empty disputes: %d", code)
	}
	for _, q := range []string{
		`INSERT INTO disputes(id, kind, title, unit_key, community_cid, community, n_positions, n_sources, first_year, last_year, live, activity)
			VALUES (3, 'contested', 'Was it Venus?', 'k3', 0, 'Lights', 2, 3, 1952, 2020, true, 2.5),
			(4, 'verdicts', 'Verdicts on the farm', 'k4', NULL, NULL, 2, 2, NULL, 1960, false, 1)`,
		`INSERT INTO dispute_positions(id, dispute_id, idx, stance, label, claim_ids, n_sources, independent, first_year, last_year, summary, dropped)
			VALUES (10, 3, 0, 'for', 'It was Venus', '{77}', 2, 1, 1952, 2020, '[{"text": "Two say Venus.", "verdict": "partial"}]',
			        '[{"text": "Everyone agrees.", "why": "not in the quotes"}]'),
			(11, 3, 1, 'against', 'It was not Venus', '{}', 1, NULL, 1960, 1960, '[]', '[]')`,
		`INSERT INTO dispute_assertions(dispute_id, position_id, n, stance, rel, actor, document_id, page_idx, title, quote, year)
			VALUES (3, 10, 1, 'asserts', 'stated', 'Air Force', 1, 3, 'A book', 'It   was the planet
			Venus low in the west', 1952),
			(3, 11, 2, 'disputes', 'denied', NULL, 1, NULL, NULL, '', NULL)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/disputes")
	if code != 200 {
		t.Fatalf("/disputes: %d", code)
	}
	mustContain(t, "index", body, `<a href="/disputes/3?t=tok">Was it Venus?</a>`, `aria-label="sources per side: 2 vs 1"`,
		`<option value="0">Lights (1)</option>`, "2 shown of 2.", "?–1960", `<br><span class="pill ok dot"`,
		`data-help="disputes"`, "A <b>dispute</b> is a place where the sources disagree", "Nothing here says which side is right.",
		"<b>Sources per\nside:</b>", "green is the side that states it", `class="anbar`)
	noJargon(t, "disputes intro", body)
	if strings.Index(body, `class="anbar`) < strings.Index(body, "<table") {
		t.Error("the Rebuild bar goes below the list")
	}
	_, body = get("/disputes?kind=verdicts&c=0")
	mustContain(t, "filter", body, "No disputes match.", `<option value="0" selected>`)
	code, body = get("/disputes/3")
	if code != 200 {
		t.Fatalf("/disputes/3: %d", code)
	}
	mustContain(t, "dispute", body, "<title>Was it Venus? · Test</title>", `<a href="/claims/e/77?t=tok">claim lineage</a>`,
		"Two say Venus. <span class=\"pv\">(partly verified", "<s>Everyone agrees.</s>", "<q>It was the planet Venus low in the west</q>",
		`href="/doc/1?t=tok&amp;p=3&amp;q=It+was+the+planet+Venus+low+in+the+west">A book, page 4</a>`, ">doc 1</a>",
		"2 source(s), 1 independent", "1 source(s), ? independent", `<span class="yr">1952</span>`, `<span class="yr">?</span>`,
		`data-help="dispute"`, "means the words were found on the cited page")
	noJargon(t, "dispute intro", body)
	if code, body := get("/disputes/9"); code != 404 || body != "no such dispute" {
		t.Errorf("unknown dispute: %d %q", code, body)
	}
}
