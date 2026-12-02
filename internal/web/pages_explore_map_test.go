package web

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/rag"
	"dixie/internal/testdb"
	"dixie/migrations"
)

type emTestEnv struct {
	t    *testing.T
	pool *pgxpool.Pool
	ts   *httptest.Server
	srv  *Server
}

func newEmTestEnv(t *testing.T) *emTestEnv {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	if _, err := pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tok')"); err != nil {
		t.Fatal(err)
	}
	s := New(pool, "Test", "test", "")
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return &emTestEnv{t, pool, ts, s}
}

func (e *emTestEnv) id(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (e *emTestEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *emTestEnv) get(path string) (int, []byte) {
	e.t.Helper()
	resp, err := http.Get(e.ts.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (e *emTestEnv) getJSON(path string) map[string]any {
	e.t.Helper()
	code, b := e.get(path)
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil || code != 200 {
		e.t.Fatalf("%s: %d %s", path, code, b)
	}
	return v
}

func TestGraphExplorer(t *testing.T) {
	e := newEmTestEnv(t)
	doc := e.id("INSERT INTO documents(title, source) VALUES('Blue Book memo', 'x') RETURNING id")
	hynek := e.id("INSERT INTO entities(name, type) VALUES('J. Allen Hynek', 'person') RETURNING id")
	bb := e.id("INSERT INTO entities(name, type) VALUES('Project Blue Book', 'program') RETURNING id")
	vallee := e.id("INSERT INTO entities(name, type) VALUES('Jacques Vallee', 'person') RETURNING id")
	nicap := e.id("INSERT INTO entities(name, type) VALUES('NICAP', 'org') RETURNING id")
	r1 := e.id("INSERT INTO relations(src_id, rel, dst_id, date_from, date_to) VALUES($1, 'works_for', $2, '1952', '1969') RETURNING id", hynek, bb)
	e.exec("INSERT INTO evidence(relation_id, document_id, page_idx, quote) VALUES($1, $2, 0, 'Hynek consulted for Blue Book'), ($1, $2, 0, 'again')", r1, doc)
	e.exec("INSERT INTO relations(src_id, rel, dst_id, date_from) VALUES($1, 'colleague_of', $2, '1965')", hynek, vallee)
	e.exec("INSERT INTO relations(src_id, rel, dst_id) VALUES($1, 'criticised', $2)", nicap, bb)
	e.exec("INSERT INTO relations(src_id, rel, dst_id) VALUES($1, 'knew', $2)", vallee, bb)
	for i := 0; i < 70; i++ { // a big neighbourhood: more than one page
		c := e.id("INSERT INTO entities(name, type) VALUES($1, 'event') RETURNING id", fmt.Sprintf("Case %02d", i))
		e.exec("INSERT INTO relations(src_id, rel, dst_id) VALUES($1, 'investigated', $2)", hynek, c)
	}
	run := e.id("INSERT INTO graph_community_runs(method) VALUES('louvain') RETURNING id")
	e.exec("INSERT INTO graph_communities(run_id, cid, name, size) VALUES($1, 7, 'Blue Book people', 2)", run)
	e.exec("INSERT INTO entity_community(run_id, entity_id, cid, role, strength) VALUES($1, $2, 7, 'core', 0.9), ($1, $3, 7, 'core', 0.5)", run, hynek, bb)

	for _, p := range []string{"/graph/explore", "/graph/explore/seed.json?entity=1", "/graph/explore/facets.json"} {
		if code, _ := e.get(p); code != 403 {
			t.Errorf("%s without token: %d", p, code)
		}
	}
	code, page := e.get(fmt.Sprintf("/graph/explore?t=tok&entity=%d", hynek))
	if code != 200 || !bytes.Contains(page, []byte("gx-canvas")) || !bytes.Contains(page, []byte(fmt.Sprintf(`"entity":"%d"`, hynek))) ||
		!bytes.Contains(page, []byte("cdnjs.cloudflare.com/ajax/libs/d3/7.8.5/d3.min.js")) {
		t.Fatalf("page: %d", code)
	}
	// the start: the entity and its most quoted neighbours, the count of all
	seed := e.getJSON(fmt.Sprintf("/graph/explore/seed.json?t=tok&entity=%d&limit=10", hynek))
	nodes := seed["nodes"].([]any)
	if len(nodes) != 11 || seed["total"].(float64) != 72 || nodes[0].(map[string]any)["id"].(float64) != float64(hynek) {
		t.Fatalf("seed: %d nodes, total %v", len(nodes), seed["total"])
	}
	first := seed["edges"].([]any)[0].(map[string]any)
	if first["t"].(float64) != float64(bb) || first["w"].(float64) != 2 {
		t.Errorf("most quoted neighbour first: %v", first)
	}
	if nodes[0].(map[string]any)["cid"].(float64) != 7 || nodes[0].(map[string]any)["degree"].(float64) != 72 {
		t.Errorf("centre node: %v", nodes[0])
	}
	// filters: entity type, relation type, quotes, years
	if got := e.getJSON(fmt.Sprintf("/graph/explore/expand.json?t=tok&id=%d&types=person", hynek)); got["total"].(float64) != 1 {
		t.Errorf("types filter: %v", got["total"])
	}
	if got := e.getJSON(fmt.Sprintf("/graph/explore/expand.json?t=tok&id=%d&rels=works_for,colleague_of", hynek)); got["total"].(float64) != 2 {
		t.Errorf("rels filter: %v", got["total"])
	}
	if got := e.getJSON(fmt.Sprintf("/graph/explore/expand.json?t=tok&id=%d&minw=1", hynek)); got["total"].(float64) != 1 {
		t.Errorf("minw filter: %v", got["total"])
	}
	if got := e.getJSON(fmt.Sprintf("/graph/explore/expand.json?t=tok&id=%d&from=1970&to=1990&undated=0", hynek)); got["total"].(float64) != 0 {
		t.Errorf("years: works_for ends 1969, colleague_of is 1965: %v", got["total"])
	}
	if got := e.getJSON(fmt.Sprintf("/graph/explore/expand.json?t=tok&id=%d&from=1960&to=1990&undated=0", hynek)); got["total"].(float64) != 2 {
		t.Errorf("years overlap: %v", got["total"])
	}
	page2 := e.getJSON(fmt.Sprintf("/graph/explore/expand.json?t=tok&id=%d&offset=60&limit=60", hynek))
	if len(page2["nodes"].([]any)) != 12 {
		t.Errorf("second page: %d", len(page2["nodes"].([]any)))
	}
	// community, search and document starts
	if got := e.getJSON("/graph/explore/seed.json?t=tok&community=7"); got["title"] != "Blue Book people" || len(got["nodes"].([]any)) != 2 {
		t.Errorf("community seed: %v", got)
	}
	if got := e.getJSON("/graph/explore/seed.json?t=tok&q=vallee"); len(got["nodes"].([]any)) != 1 {
		t.Errorf("search seed: %v", got)
	}
	if got := e.getJSON(fmt.Sprintf("/graph/explore/seed.json?t=tok&doc=%d", doc)); len(got["nodes"].([]any)) != 2 {
		t.Errorf("document seed: %v", got)
	}
	if code, _ := e.get("/graph/explore/seed.json?t=tok"); code != 400 {
		t.Errorf("no start: %d", code)
	}
	// the links among a set: only from this page
	body := fmt.Sprintf(`{"ids": [%d, %d, %d, %d], "filters": {}}`, hynek, bb, vallee, nicap)
	resp, _ := http.Post(e.ts.URL+"/graph/explore/links?t=tok", "application/json", strings.NewReader(body))
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("links without origin: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("POST", e.ts.URL+"/graph/explore/links?t=tok", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", e.ts.URL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var links struct{ Edges []grxEdge }
	json.NewDecoder(resp.Body).Decode(&links)
	resp.Body.Close()
	if len(links.Edges) != 4 {
		t.Errorf("links among four: %+v", links.Edges)
	}
	req, _ = http.NewRequest("POST", e.ts.URL+"/graph/explore/links?t=tok", strings.NewReader(fmt.Sprintf(`{"ids": [%d, %d, %d, %d], "new": [%d], "filters": {"minw": "1"}}`, hynek, bb, vallee, nicap, bb)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", e.ts.URL)
	resp, _ = http.DefaultClient.Do(req)
	json.NewDecoder(resp.Body).Decode(&links)
	resp.Body.Close()
	if len(links.Edges) != 1 || links.Edges[0].W != 2 {
		t.Errorf("links touching new, quoted: %+v", links.Edges)
	}
	// details
	node := e.getJSON(fmt.Sprintf("/graph/explore/node.json?t=tok&id=%d", hynek))
	if node["evidence_total"].(float64) != 2 || !strings.Contains(node["evidence_html"].(string), "Hynek consulted") ||
		node["community"].(map[string]any)["name"] != "Blue Book people" || !strings.Contains(node["url"].(string), "/graph/entity/") {
		t.Errorf("node: %v", node)
	}
	edge := e.getJSON(fmt.Sprintf("/graph/explore/edge.json?t=tok&a=%d&b=%d", bb, hynek))
	if len(edge["relations"].([]any)) != 1 || edge["evidence_total"].(float64) != 2 || !strings.Contains(edge["evidence_html"].(string), "/doc/") {
		t.Errorf("edge: %v", edge)
	}
	facets := e.getJSON("/graph/explore/facets.json?t=tok")
	if len(facets["types"].([]any)) != 4 || len(facets["communities"].([]any)) != 1 {
		t.Errorf("facets: %v", facets)
	}
	// links carry their earliest year (for the timeline layout)
	for _, x := range seed["edges"].([]any) {
		if ed := x.(map[string]any); ed["t"].(float64) == float64(bb) && ed["y"] != float64(1952) {
			t.Errorf("edge year: %v", ed)
		}
	}
	// find: the search boxes
	if hits := e.getJSON("/graph/explore/find.json?t=tok&q=vall")["hits"].([]any); len(hits) != 1 || hits[0].(map[string]any)["name"] != "Jacques Vallee" {
		t.Errorf("find: %v", hits)
	}
	// a saved view: these ids, in this order, centre kept
	saved := e.getJSON(fmt.Sprintf("/graph/explore/seed.json?t=tok&ids=%d,%d,%d,999999&center=%d", nicap, vallee, nicap, vallee))
	if sn := saved["nodes"].([]any); len(sn) != 2 || sn[0].(map[string]any)["id"].(float64) != float64(nicap) || saved["center"].(float64) != float64(vallee) {
		t.Errorf("saved view: %v", saved)
	}
	// paths: NICAP — Blue Book — Hynek (two links); Vallee — Blue Book or Vallee — Hynek
	path := e.getJSON(fmt.Sprintf("/graph/explore/path.json?t=tok&a=%d&b=%d", nicap, hynek))
	if path["hops"].(float64) != 2 || fmt.Sprint(path["paths"]) != fmt.Sprintf("[[%d %d %d]]", nicap, bb, hynek) || len(path["nodes"].([]any)) != 3 ||
		len(path["edges"].([]any)) != 2 {
		t.Errorf("path NICAP-Hynek: %v", path)
	}
	// two shortest paths of two links from NICAP to Vallee? no: NICAP–BB–Vallee only (BB–Vallee is direct)
	if p := e.getJSON(fmt.Sprintf("/graph/explore/path.json?t=tok&a=%d&b=%d", nicap, vallee)); fmt.Sprint(p["paths"]) != fmt.Sprintf("[[%d %d %d]]", nicap, bb, vallee) {
		t.Errorf("path NICAP-Vallee: %v", p["paths"])
	}
	// leaving out hubs: Blue Book has 3 links, Hynek 72; with maxdeg 2 no path goes through Blue Book
	if p := e.getJSON(fmt.Sprintf("/graph/explore/path.json?t=tok&a=%d&b=%d&maxdeg=2", nicap, hynek)); len(p["paths"].([]any)) != 0 || p["stopped"] == "" {
		t.Errorf("hubs left out: %v", p)
	}
	// the relation filter applies: without "criticised" NICAP is cut off
	if p := e.getJSON(fmt.Sprintf("/graph/explore/path.json?t=tok&a=%d&b=%d&rels=works_for,knew,colleague_of", nicap, hynek)); len(p["paths"].([]any)) != 0 {
		t.Errorf("rels filter on paths: %v", p)
	}
	// a hop limit
	if p := e.getJSON(fmt.Sprintf("/graph/explore/path.json?t=tok&a=%d&b=%d&hops=1", nicap, hynek)); len(p["paths"].([]any)) != 0 {
		t.Errorf("hops=1: %v", p)
	}
	if code, _ := e.get(fmt.Sprintf("/graph/explore/path.json?t=tok&a=%d&b=999999", nicap)); code != 404 {
		t.Errorf("path to nothing: %d", code)
	}
	if top := facets["top"].([]any); len(top) == 0 || top[0].(map[string]any)["name"] != "J. Allen Hynek" {
		t.Errorf("starting points: %v", top)
	}
	// the page keeps a shared view's state
	_, vp := e.get(fmt.Sprintf("/graph/explore?t=tok&ids=%d,%d&pin=%d:10:-20&layout=radial&sel=%d", hynek, bb, hynek, bb))
	if !bytes.Contains(vp, []byte(`"layout":"radial"`)) || !bytes.Contains(vp, []byte(fmt.Sprintf(`"pin":"%d:10:-20"`, hynek))) {
		t.Error("page: the saved view's state is not passed on")
	}
	// the entity page and the graph pages link here
	_, ep := e.get(fmt.Sprintf("/graph/entity/%d?t=tok", hynek))
	if !bytes.Contains(ep, []byte(fmt.Sprintf("/graph/explore?t=tok&amp;entity=%d", hynek))) {
		t.Error("entity page: no link to the explorer")
	}
}

// fake embedder: the query "near A" lands on topic A's vector; "broken" fails
type emFakeModels struct{ a []float32 }

func (m emFakeModels) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	if texts[0] == "broken" {
		return nil, errors.New("worker down")
	}
	return [][]float32{m.a}, nil
}
func (emFakeModels) Rerank(context.Context, string, string, []string) ([]float64, error) {
	return nil, nil
}

func TestEmbedMapPage(t *testing.T) {
	e := newEmTestEnv(t)
	if code, _ := e.get("/map"); code != 403 {
		t.Errorf("/map without token: %d", code)
	}
	if code, page := e.get("/map?t=tok"); code != 200 || !bytes.Contains(page, []byte("The map has not been built yet")) {
		t.Fatalf("empty map: %d", code)
	}
	if v := e.getJSON("/map/meta.json?t=tok"); v["run"] != nil {
		t.Errorf("meta before a run: %v", v)
	}
	coll := e.id("INSERT INTO collections(name, slug) VALUES('Records', 'records') RETURNING id")
	docA := e.id("INSERT INTO documents(title, source, kind, published, collection_id) VALUES('Memo A', 'x', 'pdf', 'March 1967', $1) RETURNING id", coll)
	docB := e.id("INSERT INTO documents(title, source) VALUES('Note B', 'y') RETURNING id")
	vec := func(hot int) []float32 {
		v := make([]float32, 1024)
		v[hot] = 1
		return v
	}
	var chunks []int64
	for i := 0; i < 4; i++ {
		d, hot := docA, 0
		if i >= 2 {
			d, hot = docB, 1
		}
		chunks = append(chunks, e.id("INSERT INTO chunks(document_id, idx, content, page_idx, embedding) VALUES($1, $2, $3, 0, $4::text::vector) RETURNING id",
			d, i, fmt.Sprintf("passage %d about lights over the lake", i), rag.VectorLiteral(vec(hot))))
	}
	e.exec("INSERT INTO settings(key, value) VALUES('embedding_model', 'test/m')")
	run := e.id("INSERT INTO embed_map_runs(model, dims, method, n_points, n_total) VALUES('test/m', 1024, '{\"name\": \"test\"}', 4, 4) RETURNING id")
	for i, c := range chunks {
		doc := docA
		if i >= 2 {
			doc = docB
		}
		e.exec("INSERT INTO embed_map_points(run_id, chunk_id, document_id, x, y, z) VALUES($1, $2, $3, $4, $5, $6)", run, c, doc, float32(i), -float32(i), 0.5)
	}
	code, page := e.get(fmt.Sprintf("/map?t=tok&doc=%d", docA))
	if code != 200 || !bytes.Contains(page, []byte("three.js/r128/three.min.js")) || !bytes.Contains(page, []byte(fmt.Sprintf(`"doc":%d`, docA))) {
		i := bytes.Index(page, []byte("START ="))
		t.Fatalf("map page: %d %q", code, page[i:min(len(page), i+80)])
	}
	if !bytes.Contains(page, []byte("A language model can name and describe each region. To use one, choose a model")) { // no model here
		t.Error("map page: no word on naming the regions without a model")
	}
	// a report family: its name, id and description, for the family labels
	frun := e.id("INSERT INTO report_family_runs(k, n_rows, n_clustered) VALUES(1, 1, 1) RETURNING id")
	fam := e.id("INSERT INTO report_families(run_id, idx, name, description, size) VALUES($1, 0, 'orange lights', 'Reports of orange lights.', 1) RETURNING id", frun)
	sid := e.id("INSERT INTO sightings(document_id) VALUES($1) RETURNING id", docA)
	e.exec("INSERT INTO sighting_family(sighting_id, family_id, distance, typicality) VALUES($1, $2, 0, 1)", sid, fam)
	emMetaCache.Lock()
	emMetaCache.key, emMetaCache.val = nil, nil
	emMetaCache.Unlock()
	meta := e.getJSON("/map/meta.json?t=tok")
	if meta["model_ok"] != true || len(meta["docs"].([]any)) != 2 {
		t.Fatalf("meta: %v", meta)
	}
	if fmt.Sprint(meta["families"], meta["family_ids"], meta["family_desc"]) != fmt.Sprintf("[orange lights] [%d] [Reports of orange lights.]", fam) {
		t.Errorf("families in meta: %v %v %v", meta["families"], meta["family_ids"], meta["family_desc"])
	}
	a := meta["docs"].([]any)[0].([]any)
	if a[1] != "Memo A" || meta["kinds"].([]any)[int(a[2].(float64))] != "pdf" || meta["collections"].([]any)[int(a[3].(float64))] != "Records" ||
		a[5].(float64) != 1967 {
		t.Errorf("document row: %v", a)
	}
	// points: 20 bytes each, chunk order; a deleted passage drops out
	e.exec("DELETE FROM chunks WHERE id=$1", chunks[3])
	_, bin := e.get(fmt.Sprintf("/map/points.bin?t=tok&run=%d", run))
	if len(bin) != 60 {
		t.Fatalf("points.bin: %d bytes", len(bin))
	}
	if c := int64(binary.LittleEndian.Uint32(bin[20:])); c != chunks[1] ||
		math.Float32frombits(binary.LittleEndian.Uint32(bin[20+12:])) != -1 {
		t.Errorf("second point: chunk %d", c)
	}
	items := e.getJSON(fmt.Sprintf("/map/items.json?t=tok&ids=%d,%d", chunks[2], chunks[0]))["items"].([]any)
	it := items[1].(map[string]any)
	if len(items) != 2 || it["title"] != "Memo A" || !strings.Contains(it["url"].(string), fmt.Sprintf("/doc/%d?t=tok&p=0&q=passage", docA)) {
		t.Errorf("items: %v", items)
	}
	// a query: embedded with the library's model, placed by its nearest passages
	e.srv.SetChat(ChatOptions{Models: emFakeModels{a: vec(1)}})
	q := e.getJSON("/map/query.json?t=tok&q=lights&k=1")
	hits, _ := q["items"].([]any)
	if len(hits) != 1 || int64(hits[0].(map[string]any)["chunk"].(float64)) != chunks[2] { // chunk 3 was deleted
		t.Errorf("query: %v", q)
	}
	if q := e.getJSON("/map/query.json?t=tok&q=broken"); !strings.Contains(fmt.Sprint(q["error"]), "is not available") {
		t.Errorf("embedder down: %v", q)
	}
	e.exec("UPDATE settings SET value='other/model' WHERE key='embedding_model'")
	if q := e.getJSON("/map/query.json?t=tok&q=lights"); !strings.Contains(fmt.Sprint(q["error"]), "Rebuild the map") {
		t.Errorf("model changed: %v", q)
	}
	if meta := e.getJSON("/map/meta.json?t=tok"); meta["model_ok"] != false {
		t.Errorf("meta after the model changed: %v", meta["model_ok"])
	}
	// regions: an older run has none stored, so the page works them out (and keeps them)
	cl := e.getJSON("/map/clusters.json?t=tok")
	if cl["from"] != "page" || len(cl["clusters"].([]any)) == 0 {
		t.Errorf("clusters worked out: %v", cl)
	}
	n := 0.0
	for _, c := range cl["clusters"].([]any) {
		n += c.(map[string]any)["n"].(float64)
	}
	if n != 3 && n != 4 { // the deleted passage's point may remain (its text is gone)
		t.Errorf("clusters cover %v points", n)
	}
	// a run made by the job carries its regions
	e.exec(`UPDATE embed_map_runs SET method = '{"name": "test", "clusters": [{"id": 0, "x": 1, "y": 2, "z": 3, "n": 4, "label": "lights · lake", "terms": ["lights", "lake"], "r": 0.5}]}'`)
	if cl := e.getJSON("/map/clusters.json?t=tok"); cl["from"] != "run" || cl["clusters"].([]any)[0].(map[string]any)["label"] != "lights · lake" {
		t.Errorf("stored clusters: %v", cl)
	}
	// named by a model (embed-map-describe): the names, descriptions and samples, and who wrote them
	e.exec(`UPDATE embed_map_runs SET method = '{"name": "test", "described": {"model": "hf/GLM-Flash", "at": "2026-12-01T12:00:00Z", "regions": 1, "named": 1},
		"clusters": [{"id": 0, "x": 1, "y": 2, "z": 3, "n": 4, "label": "lights · lake", "terms": ["lights", "lake"], "r": 0.5,
		"name": "Lights over the lake", "desc": "Passages about lights over a lake.", "kind": "topic", "samples": [1, 2]}]}'`)
	cl = e.getJSON("/map/clusters.json?t=tok")
	c0 := cl["clusters"].([]any)[0].(map[string]any)
	if c0["name"] != "Lights over the lake" || c0["desc"] == nil || len(c0["samples"].([]any)) != 2 ||
		cl["described"].(map[string]any)["model"] != "hf/GLM-Flash" {
		t.Errorf("named clusters: %v", cl)
	}
	if _, pg := e.get("/map?t=tok"); !bytes.Contains(pg, []byte("A language model (GLM-Flash) wrote the region names and descriptions from sample passages on 1 December 2026")) {
		t.Error("map page: no word on who named the regions")
	}
	// distinctive words of a selection: only from this page
	post := func(body string, origin bool) (int, map[string]any) {
		req, _ := http.NewRequest("POST", e.ts.URL+"/map/terms?t=tok", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if origin {
			req.Header.Set("Origin", e.ts.URL)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v map[string]any
		json.NewDecoder(resp.Body).Decode(&v)
		return resp.StatusCode, v
	}
	e.exec("UPDATE chunks SET content='the glowing orb hovered over the lake' WHERE id=$1", chunks[0])
	e.exec("UPDATE chunks SET content='the glowing orb rose from the lake' WHERE id=$1", chunks[1])
	e.exec("UPDATE chunks SET content='a triangular craft crossed the radar screen' WHERE id=$1", chunks[2])
	if code, _ := post(fmt.Sprintf(`{"a": [%d]}`, chunks[0]), false); code != 403 {
		t.Errorf("terms without origin: %d", code)
	}
	code, tv := post(fmt.Sprintf(`{"a": [%d, %d], "b": [%d]}`, chunks[0], chunks[1], chunks[2]), true)
	if code != 200 || !strings.Contains(fmt.Sprint(tv["a"]), "orb") || !strings.Contains(fmt.Sprint(tv["b"]), "triangular") || tv["against"] != "the other selection" {
		t.Errorf("terms A/B: %d %v", code, tv)
	}
	if code, tv := post(fmt.Sprintf(`{"a": [%d, %d]}`, chunks[0], chunks[1]), true); code != 200 || tv["against"] != "the whole map" {
		t.Errorf("terms against the map: %d %v", code, tv)
	}
	if code, _ := post(`{"a": []}`, true); code != 400 {
		t.Errorf("terms of nothing: %d", code)
	}
	// an unnamed region whose passages are mostly scanning debris is marked so (and said so above the map)
	for _, c := range chunks[:3] {
		e.exec("UPDATE chunks SET content=$2 WHERE id=$1", c, "l,U.L JiR.-& 1l ,._/U ,&o-ic ,;I w~ :er .v.> lr.u:.u ~ (J lv~ ((XrlL")
	}
	e.exec(`UPDATE embed_map_runs SET method = '{"name": "test", "described": {"model": "hf/GLM-Flash", "at": "2026-12-01T12:00:00Z", "regions": 2, "named": 1},
		"clusters": [{"id": 0, "x": 50, "y": 50, "z": 50, "n": 1, "label": "lights · lake", "terms": ["lights"], "r": 0.5, "name": "Lights", "kind": "topic"},
		{"id": 1, "x": 1, "y": -1, "z": 0.5, "n": 3, "label": "obj · ill", "terms": ["obj", "ill"], "r": 0.5}]}'`)
	cl = e.getJSON("/map/clusters.json?t=tok")
	if c1 := cl["clusters"].([]any)[1].(map[string]any); c1["kind"] != "ocr_noise" || cl["clusters"].([]any)[0].(map[string]any)["kind"] != "topic" {
		t.Errorf("debris region: %v", cl["clusters"])
	}
	if _, pg := e.get("/map?t=tok"); !bytes.Contains(pg, []byte("One region has no name because its text is mostly scanning debris.")) {
		t.Error("map page: no word on the debris region")
	}
	e.exec("UPDATE chunks SET content='a triangular craft crossed the radar screen' WHERE id = ANY($1)", chunks[:3])
	e.exec(`UPDATE embed_map_runs SET method = jsonb_set(method, '{clusters,1,label}', '"craft · radar"')`) // other regions: a new key
	if c1 := e.getJSON("/map/clusters.json?t=tok")["clusters"].([]any)[1].(map[string]any); c1["kind"] != nil {
		t.Errorf("readable unnamed region marked: %v", c1)
	}
	if !bytes.Contains(page, []byte(`id="dxdp"`)) {
		t.Error("map page: no dossier picker")
	}
	// the reader links here
	_, rd := e.get(fmt.Sprintf("/doc/%d?t=tok", docA))
	if !bytes.Contains(rd, []byte(fmt.Sprintf("/map?t=tok&amp;doc=%d", docA))) {
		t.Error("reader: no link to the map")
	}
}
