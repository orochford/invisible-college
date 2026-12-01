package web

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// Expected orders from CPython 3.12 / networkx 3.7 (list(set(xs)), list(nx.simple_cycles(g, length_bound=6))).
func TestPySetOrder(t *testing.T) {
	for _, c := range []struct{ in, want []int64 }{
		{[]int64{472, 15, 9, 1001, 8}, []int64{8, 9, 1001, 15, 472}},
		{[]int64{16, 8, 24, 32, 1}, []int64{32, 1, 8, 16, 24}},
		{[]int64{100, 103, 106, 109, 112, 115, 118, 121, 124, 127, 130, 133, 136, 139},
			[]int64{130, 100, 133, 103, 136, 106, 139, 109, 112, 115, 118, 121, 124, 127}},
		{[]int64{7, 15, 23, 31, 39, 47}, []int64{39, 7, 15, 47, 23, 31}},
	} {
		if got := newPySet(c.in...).Items(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("set(%v): %v, want %v", c.in, got, c.want)
		}
	}
	for _, c := range []struct {
		nodes []int64
		edges [][2]int64
		want  [][]int64
	}{
		{[]int64{5, 3, 9, 12}, [][2]int64{{5, 3}, {3, 5}, {3, 9}, {9, 12}, {12, 3}}, [][]int64{{9, 12, 3}, {3, 5}}},
		{[]int64{40, 17, 33, 8, 2}, [][2]int64{{40, 17}, {17, 33}, {33, 40}, {33, 8}, {8, 2}, {2, 33}, {17, 40}},
			[][]int64{{33, 40, 17}, {33, 8, 2}, {40, 17}}},
		{[]int64{1, 2, 3}, [][2]int64{{1, 2}, {2, 3}}, nil},
	} {
		if got := nxSimpleCycles(c.nodes, c.edges, 6, 20); !reflect.DeepEqual(got, c.want) {
			t.Errorf("cycles %v: %v, want %v", c.edges, got, c.want)
		}
	}
}

func TestClaimsPages(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	for _, q := range []string{
		`INSERT INTO documents(id, title, source, collection_id, author, published) VALUES
			(2, 'Flying Saucers from Outer Space', 'b2', 1, 'Donald E. Keyhoe', '1953'),
			(3, 'The Later Book', 'b3', 1, 'Ann Other', 'May 1960')`,
		`INSERT INTO doc_pages(document_id, idx, label, text) VALUES (2, 0, '1', 'The saucers are real.'),
			(3, 4, '5', 'As Keyhoe, 1953, wrote, the saucers are real.')`,
		`INSERT INTO entities(id, name, type) VALUES (100, 'the saucers are interplanetary', 'claim'),
			(101, 'Donald E. Keyhoe', 'person'), (102, 'Air Force', 'org'), (103, 'an unthreaded claim', 'claim')`,
		`INSERT INTO relations(id, src_id, dst_id, rel) VALUES (1, 101, 100, 'reported'), (2, 102, 100, 'denied')`,
		`INSERT INTO evidence(relation_id, document_id, page_idx, quote) VALUES (1, 2, 0, 'The saucers are real.'),
			(2, 3, 4, 'the saucers are real')`,
		`INSERT INTO claim_threads(id, title, n_claims, n_sources, n_asserts, n_disputes, earliest_year) VALUES
			(7, 'Saucers are interplanetary', 1, 2, 1, 1, 1953)`,
		`INSERT INTO claim_thread_members(thread_id, entity_id) VALUES (7, 100)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/claims")
	if code != 200 {
		t.Fatalf("/claims: %d", code)
	}
	mustContain(t, "index", body, "<title>Claims · Test</title>", `<a href="/claims/7?t=tok">Saucers are interplanetary</a>`,
		`<span class="pill bad dot">1</span>`, `<span class="val">1953</span>`,
		`<details class="about" data-help="claims">`, "A <b>claim thread</b> groups those wordings", "It does not say whether the claim is true.",
		"Earliest year seen", `data-tip="The documents that assert, dispute or mention the claim."`, "How to read this")
	noJargon(t, "claims intro", body)
	_, body = get("/claims?q=saucers")
	mustContain(t, "search", body, "Threads matching “saucers”", `<a href="/claims/7?t=tok">the saucers are interplanetary</a>`)
	_, body = get("/claims?q=unthreaded")
	mustContain(t, "search", body, `<a href="/claims/e/103?t=tok">an unthreaded claim</a>`)
	code, body = get("/claims/7")
	if code != 200 {
		t.Fatalf("/claims/7: %d", code)
	}
	mustContain(t, "lineage", body, "<title>Saucers are interplanetary · Test</title>", "Claim thread 7 · 1 wording(s) · 2 source(s)",
		"The Later Book → Flying Saucers from Outer Space · a reference on the page (high)",
		`1 <small class="k">of 2</small>`, `<span class="pill ok">asserts</span>`, `<span class="pill bad">disputes</span>`,
		"date: publication year", `<div class="k">cites: Flying Saucers from Outer Space</div>`,
		`href="/doc/3?t=tok&p=4&q=the+saucers+are+real">page 5</a>`, "const N = [", `"first":true`,
		`data-help="claim"`, "Independent sources", "If ten books state a claim and nine of them cite the tenth", "An arrow from A to B means that A cites B",
		"Similar wording alone does not count as a citation")
	noJargon(t, "claim intro", body)
	if strings.Index(body, `<span class="yr">1953</span>`) > strings.Index(body, `<span class="yr">1960</span>`) {
		t.Error("sources oldest first")
	}
	for _, p := range []string{"/claims/999", "/claims/e/101"} {
		if code, body := get(p); code != 404 || body != "no such claim" {
			t.Errorf("%s: %d %q", p, code, body)
		}
	}
	if code, body := get("/claims/e/100"); code != 200 || !strings.Contains(body, "Claim thread 7") {
		t.Errorf("a thread member opens its thread: %d", code)
	}
	// an entity id equal to a thread id: /claims/e/<id> is the entity, /claims/<id> the thread
	for _, q := range []string{
		`INSERT INTO entities(id, name, type) VALUES (104, 'the lights were flares', 'claim')`,
		`INSERT INTO claim_threads(id, title, n_claims, n_sources, n_asserts, n_disputes) VALUES (103, 'Flares over the base', 1, 0, 0, 0)`,
		`INSERT INTO claim_thread_members(thread_id, entity_id) VALUES (103, 104)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	if code, body := get("/claims/e/103"); code != 200 || !strings.Contains(body, "an unthreaded claim") ||
		strings.Contains(body, "Flares over the base") || strings.Contains(body, "the lights were flares") {
		t.Errorf("/claims/e/103 must be entity 103, not thread 103: %d\n%s", code, body)
	}
	if code, body := get("/claims/103"); code != 200 || !strings.Contains(body, "Flares over the base") {
		t.Errorf("/claims/103 is thread 103: %d", code)
	}
	if code, _ := get("/claims/x"); code != 404 {
		t.Errorf("non-numeric ids are 404: %d", code)
	}
}
