package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestGrHelpers(t *testing.T) {
	// reference values from Python (difflib, repr, check_entity)
	for _, c := range []struct {
		a, b string
		want float64
	}{{"vallee", "valle", 0.9090909090909091}, {"keyhoe", "kehoe", 0.9090909090909091}, {"abcd", "bcda", 0.75},
		{"j. allen hynek", "allen hynek", 0.88}, {"", "", 1.0},
		{strings.Repeat("a", 250) + "b", strings.Repeat("a", 240) + "bb", 0.9776876267748479}} {
		if got := grRatio(c.a, c.b); got != c.want {
			t.Errorf("ratio(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
	for f, want := range map[float64]string{1.0: "1.0", 0.1: "0.1", 1e16: "1e+16", 1e-5: "1e-05", 0.0001: "0.0001",
		123456789012345.6: "123456789012345.6", 2.5e-7: "2.5e-07", -3.0: "-3.0"} {
		if got := grFloat(f); got != want {
			t.Errorf("grFloat(%v) = %s, want %s", f, got, want)
		}
	}
	probs := func(name, typ string, aliases ...string) string {
		var out []string
		for _, p := range grCheckEntity(name, typ, aliases) {
			out = append(out, p.Kind+": "+p.Detail)
		}
		return strings.Join(out, "; ")
	}
	for _, c := range []struct{ got, want string }{
		{probs("J. Allen Hynek", "person", "Allen Hynek", "Mike Levine", "the witness"),
			"different surnames: J. Allen Hynek, Allen Hynek | Mike Levine; descriptions as aliases: the witness"},
		{probs("Neil Armstrong", "person", "Mary Lou Armstrong", "N. Armstrong"),
			"different first names (armstrong): Neil Armstrong, N. Armstrong | Mary Lou Armstrong"},
		{probs("the committee", "org", "Condon Committee", "Robertson Panel", "Project Sign"),
			"catch-all: generic name holding 3 different names: Condon Committee, Robertson Panel, Project Sign"},
		{probs("Project Blue Book", "program", "Blue Book"), ""},
	} {
		if c.got != c.want {
			t.Errorf("check_entity:\n got %q\nwant %q", c.got, c.want)
		}
	}
	// JSON keeps jsonb's key order and Python's number and separator style
	if got := grDumps(grDecode([]byte(`{"b": 1.50, "a": [1, "x\n", null, true], "c": {"d": 2}}`))); got !=
		`{"b": 1.5, "a": [1, "x\n", null, true], "c": {"d": 2}}` {
		t.Errorf("grDumps: %s", got)
	}
	if got := grYears("in 1952, x1953 and 2031; é1954 1955a 18000", tlYearOK); fmt.Sprint(got) != "[1952 2031]" {
		t.Errorf("grYears: %v", got)
	}
}

func TestGraphPages(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	id := func(sql string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	exec("INSERT INTO settings(key, value) VALUES('web_token', 'tok')")
	coll := id("INSERT INTO collections(name, slug, kind) VALUES('Records', 'records', 'records') RETURNING id")
	doc := id(`INSERT INTO documents(title, source, published, collection_id) VALUES('Blue Book memo', 'memo://bb', '1970', $1) RETURNING id`, coll)
	exec("INSERT INTO doc_pages(document_id, idx, label, text) VALUES($1, 0, '1', 'Memo of 1953 about 1953 events and 1952')", doc)
	hynek := id(`INSERT INTO entities(name, type, aliases, description, attrs, wikidata_id)
		VALUES('J. Allen Hynek', 'person', '{"Allen Hynek","Mike Levine"}', 'Astronomer (1910–1986)', '{"born": "1910", "x": [1, 2]}', 'Q123') RETURNING id`)
	bb := id("INSERT INTO entities(name, type) VALUES('Project Blue Book', 'program') RETURNING id")
	rid := id("INSERT INTO relations(src_id, rel, dst_id, date_from, date_to) VALUES($1, 'works_for', $2, '1952', '1969') RETURNING id", hynek, bb)
	exec("INSERT INTO evidence(relation_id, document_id, page_idx, quote) VALUES($1, $2, 0, $3)", rid, doc,
		"J. Allen Hynek consulted for Project Blue Book from 1952 until the project closed.")
	for i := 0; i < 30; i++ { // a big group: 30 cases investigated
		cs := id("INSERT INTO entities(name, type) VALUES($1, 'event') RETURNING id", fmt.Sprintf("Case %02d of %d", i, 1960+i))
		exec("INSERT INTO relations(src_id, rel, dst_id) VALUES($1, 'investigated', $2)", hynek, cs)
	}
	late := id("INSERT INTO entities(name, type) VALUES('Some Society', 'org') RETURNING id")
	exec("INSERT INTO relations(src_id, rel, dst_id, date_from) VALUES($1, 'member_of', $2, '1995')", hynek, late)
	feed := id("INSERT INTO rss_feeds(url, title) VALUES('https://x/feed', 'Feed X') RETURNING id")
	item := id(`INSERT INTO rss_items(feed_id, guid, title, link, published) VALUES($1, 'g1', 'Hynek in the news', 'https://x/1',
		'2026-03-04 23:30:00+00') RETURNING id`, feed)
	exec("INSERT INTO rss_item_entities(item_id, entity_id) VALUES($1, $2)", item, hynek)
	run := id(`INSERT INTO graph_community_runs(method, params, modularity, stability, n_nodes, n_edges)
		VALUES('louvain', '{"types": ["person", "program"], "louvain_seed": 0, "stability_seeds": [1, 2], "betweenness_k": 500}',
		0.5, 0.9, 2, 1) RETURNING id`)
	exec(`INSERT INTO graph_communities(run_id, cid, name, size, top_members, key_docs, links, stability) VALUES
		($1, 1, 'Blue Book people', 2, $2, $3, '[{"cid": 2, "weight": 3}]', 0.4), ($1, 2, NULL, 1, '[]', '[]', '[]', NULL)`,
		run, fmt.Sprintf(`[{"id": %d, "name": "J. Allen Hynek"}]`, hynek), fmt.Sprintf(`[{"id": %d, "title": "Blue Book memo", "links": 4}]`, doc))
	exec(`INSERT INTO entity_community(run_id, entity_id, cid, role, participation, betweenness, bridges) VALUES
		($1, $2, 1, 'bridge', 0.5, 0.25, $3)`, run, hynek,
		fmt.Sprintf(`[{"to_cid": 2, "via": %d, "via_name": "Project Blue Book", "evidence": {"quote": "consulted", "document_id": %d, "page_idx": 0, "title": "Blue Book memo", "src": "J. Allen Hynek", "rel": "works_for", "dst": "Project Blue Book"}}]`, bb, doc))

	py := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("python " + r.Method + " " + r.URL.Path))
	}))
	defer py.Close()
	up, _ := url.Parse(py.URL)
	s := New(pool, "Test", up, "test", "")
	ts := httptest.NewServer(s)
	defer ts.Close()
	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	tq := func(p string) string {
		if strings.Contains(p, "?") {
			return p + "&t=tok"
		}
		return p + "?t=tok"
	}
	e := fmt.Sprintf("/graph/entity/%d", hynek)
	for _, p := range []string{"/graph", e, e + "/rel.json", e + "/evidence.json", "/graph/communities", "/timelines"} {
		if code, _ := get(p); code != 403 {
			t.Errorf("%s without token: %d", p, code)
		}
	}
	code, top := get(tq("/graph"))
	if code != 200 || !strings.Contains(top, e+"?t=tok") || !strings.Contains(top, "dx-side") {
		t.Errorf("/graph: %d", code)
	}
	if _, found := get(tq("/graph?q=levine")); !strings.Contains(found, e+"?t=tok") || !strings.Contains(found, "as “Mike Levine”") {
		t.Error("search by alias")
	}
	if _, none := get(tq("/graph?q=levine&type=program")); !strings.Contains(none, "nothing matches") {
		t.Error("search with type filter")
	}
	if _, bytype := get(tq("/graph?type=event")); !strings.Contains(bytype, `<td class="rank">30</td>`) {
		t.Error("most connected of one type")
	}
	code, page := get(tq(e))
	if code != 200 || !strings.Contains(page, "Possible bad merge") || !strings.Contains(page, "different surnames") {
		t.Fatalf("entity page: %d", code)
	}
	link := regexp.MustCompile(`href="(/doc/\d+\?[^"]+q=J[^"]+)"`).FindStringSubmatch(page)
	if link == nil || !strings.Contains(link[1], "p=0") || !strings.Contains(link[1], "q=J.+Allen+Hynek") {
		t.Errorf("quote link: %v", link)
	}
	for _, want := range []string{fmt.Sprintf("/graph/entity/%d?t=tok", bb), `data-rel="investigated" data-dir="out" data-off="12" data-n="30"`,
		"born: 1910", "x: [1, 2]", "wikidata Q123", "Blue Book people", "participation across communities 0.50 · betweenness 0.2500",
		"Hynek in the news", "Feed X · 2026-03-04", `id="split" open`, `const T = "tok", EID = ` + fmt.Sprint(hynek)} {
		if !strings.Contains(page, want) {
			t.Errorf("entity page lacks %q", want)
		}
	}
	_, more := get(tq(e + "/rel.json?rel=investigated&dir=out&offset=12"))
	var rows []map[string]any
	if json.Unmarshal([]byte(more), &rows); len(rows) != 18 || rows[0]["other_type"] != "event" {
		t.Errorf("rel.json: %d rows", len(rows))
	}
	_, evj := get(tq(fmt.Sprintf("%s/evidence.json?relation=%d", e, rid)))
	var ev map[string]any
	json.Unmarshal([]byte(evj), &ev)
	if ev["total"] != 1.0 || !strings.Contains(fmt.Sprint(ev["html"]), "works_for") {
		t.Errorf("evidence.json: %s", evj)
	}
	if code, body := get(tq("/graph/entity/999999")); code != 404 || body != "no entity 999999" {
		t.Errorf("missing entity: %d %q", code, body)
	}
	// the split POSTs are Go's (pages_fix_test.go): without this page's origin they are refused
	resp, err := http.Post(ts.URL+e+"/split/preview?t=tok", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 403 || string(b) != `{"error":"needs the token and this page's origin"}` {
		t.Errorf("split POST: %d %q", resp.StatusCode, b)
	}
	// outliers: computed in the background, shown once ready
	deadline := time.Now().Add(20 * time.Second)
	var outl string
	for {
		_, outl = get(tq("/graph?view=outliers"))
		if !strings.Contains(outl, "Working out the outliers") || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !strings.Contains(outl, "Computed at") || !strings.Contains(outl, `id="o-merge"`) || !strings.Contains(outl, e+"?t=tok#warnings") {
		t.Errorf("outliers page: %.300s", outl)
	}
	if _, comm := get(tq("/graph/communities")); !strings.Contains(comm, `id="c1"`) || !strings.Contains(comm, "stability 0.40 (unstable)") ||
		!strings.Contains(comm, "Louvain communities (seed 0)") || !strings.Contains(comm, `"weight": 3`) {
		t.Error("communities page")
	}
	// timelines
	code, tl := get(tq(fmt.Sprintf("/timelines?e=%d", hynek)))
	if code != 200 {
		t.Fatalf("timelines: %d", code)
	}
	for _, want := range []string{"J. Allen Hynek works_for Project Blue Book", `"basis": "explicit"`, `"basis": "case"`, "Some Society",
		"Firmly dated facts", `"active": [`} {
		if !strings.Contains(tl, want) {
			t.Errorf("timeline lacks %q", want)
		}
	}
	if _, sug := get(tq("/timelines")); !strings.Contains(sug, "Start with someone") || !strings.Contains(sug, "J. Allen Hynek") {
		t.Error("timelines suggestions")
	}
	if _, pick := get(tq("/timelines?q=hynek")); !strings.Contains(pick, `"name": "J. Allen Hynek"`) {
		t.Error("timelines search picks the one match")
	}
	if _, nm := get(tq("/timelines?q=zzzz&e=999999")); !strings.Contains(nm, "no entity matches 999999") {
		t.Error("timelines missing entity")
	}
}
