package clijobs

import (
	"context"
	"encoding/json"
	"math"
	"math/rand/v2"
	"strings"
	"testing"

	"dixie/internal/embedmap"
	"dixie/internal/rag"
)

// embed-map on a small synthetic library: three topics of passages, 1024-d vectors. The run records the model,
// places every passage, keeps only the newest run, and refuses vectors whose model is not recorded.
func TestEmbedMapCommand(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	s := Setup{Pool: d.Pool, Workspace: d.WS, DSN: d.DSN}
	if err := RunInline(ctx, s, []string{"embed-map"}); err != nil { // nothing embedded: nothing to do
		t.Fatalf("empty library: %v", err)
	}
	const n = 90
	emSeed(t, d, n)
	err := RunInline(ctx, s, []string{"embed-map"})
	if err == nil || !strings.Contains(err.Error(), "embedding model is not recorded") {
		t.Fatalf("no model tag: %v", err)
	}
	d.exec(t, "INSERT INTO settings(key, value) VALUES('embedding_model', 'test/model')")
	if err := RunInline(ctx, s, []string{"embed-map", "--epochs", "100"}); err != nil {
		t.Fatal(err)
	}
	if err := RunInline(ctx, s, []string{"embed-map", "--epochs", "100", "--max", "45"}); err != nil {
		t.Fatal(err)
	}
	var runs, pts, total int
	var model string
	var dims int
	if err := d.Pool.QueryRow(ctx, `SELECT count(*), max(model), max(dims), max(n_points), max(n_total) FROM embed_map_runs`).
		Scan(&runs, &model, &dims, &pts, &total); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || model != "test/model" || dims != 1024 || pts != 45 || total != n {
		t.Fatalf("runs %d model %q dims %d points %d of %d", runs, model, dims, pts, total)
	}
	// the regions are labelled from their passages' words
	var labels string
	if err := d.Pool.QueryRow(ctx, `SELECT coalesce(string_agg((c->>'label') || ': ' || (c->'terms')::text, ' | '), '') FROM embed_map_runs, jsonb_array_elements(method->'clusters') c`).
		Scan(&labels); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"orb", "triangular", "bigfoot", "glowing · hovered"} {
		if !strings.Contains(labels, w) {
			t.Errorf("region labels %q: no %q", labels, w)
		}
	}
	// passages of the same topic lie closer together than to the other topics
	rows, err := d.Pool.Query(ctx, "SELECT document_id, x, y, z FROM embed_map_points")
	if err != nil {
		t.Fatal(err)
	}
	type p3 struct{ x, y, z float64 }
	by := map[int64][]p3{}
	for rows.Next() {
		var doc int64
		var p p3
		rows.Scan(&doc, &p.x, &p.y, &p.z)
		by[doc] = append(by[doc], p)
	}
	rows.Close()
	cen := map[int64]p3{}
	spread := 0.0
	for doc, ps := range by {
		var c p3
		for _, p := range ps {
			c.x, c.y, c.z = c.x+p.x/float64(len(ps)), c.y+p.y/float64(len(ps)), c.z+p.z/float64(len(ps))
		}
		cen[doc] = c
		for _, p := range ps {
			spread += math.Hypot(math.Hypot(p.x-c.x, p.y-c.y), p.z-c.z) / 45
		}
	}
	for a, ca := range cen {
		for b, cb := range cen {
			if a < b && math.Hypot(math.Hypot(ca.x-cb.x, ca.y-cb.y), ca.z-cb.z) < 2*spread {
				t.Errorf("topics %d and %d overlap on the map", a, b)
			}
		}
	}
}

// emSeed fills the library with n passages on three topics (1024-d vectors around three centres).
func emSeed(t *testing.T, d *tdb, n int) {
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(5, 5))
	centres := make([][]float64, 3)
	for i := range centres {
		centres[i] = make([]float64, 1024)
		for j := range centres[i] {
			centres[i][j] = rng.NormFloat64()
		}
	}
	var docs [3]int64
	for i := range docs {
		d.Pool.QueryRow(ctx, "INSERT INTO documents(title, source) VALUES($1, 'x') RETURNING id", "topic "+string(rune('A'+i))).Scan(&docs[i])
	}
	for i := 0; i < n; i++ {
		l := i % 3
		v := make([]float32, 1024)
		norm := 0.0
		for j := range v {
			x := centres[l][j] + 0.3*rng.NormFloat64()
			v[j], norm = float32(x), norm+x*x
		}
		for j := range v {
			v[j] /= float32(math.Sqrt(norm))
		}
		text := []string{"a glowing orb hovered over the lake", "the triangular craft crossed the airbase radar", "bigfoot tracks found near the creek"}[l]
		d.exec(t, "INSERT INTO chunks(document_id, idx, content, embedding) VALUES($1, $2, $3, $4::text::vector)", docs[l], i, text, rag.VectorLiteral(v))
	}
}

func TestEmVector(t *testing.T) {
	v, err := emVector([]byte("[1,-2.5,3e-2]"))
	if err != nil || len(v) != 3 || v[1] != -2.5 {
		t.Fatal(v, err)
	}
	b := []byte{0, 2, 0, 0, 0x3f, 0x80, 0, 0, 0xc0, 0, 0, 0} // 1.0, -2.0
	if v, err = emVector(b); err != nil || v[0] != 1 || v[1] != -2 {
		t.Fatal(v, err)
	}
	if _, err = emVector(b[:7]); err == nil {
		t.Fatal("short vector read")
	}
}

// 0019: the run and point tables; deleting a run deletes its points; deleting a passage leaves its point (the
// page skips it), so deleting documents never waits on the map.
func TestEmbedMapMigration(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	var v int
	if err := d.Pool.QueryRow(ctx, "SELECT version FROM schema_migrations WHERE name='embed_map'").Scan(&v); err != nil || v != 19 {
		t.Fatalf("0019_embed_map not applied: %d %v", v, err)
	}
	var doc, chunk, run int64
	d.Pool.QueryRow(ctx, "INSERT INTO documents(title, source) VALUES('d', 'x') RETURNING id").Scan(&doc)
	d.Pool.QueryRow(ctx, "INSERT INTO chunks(document_id, idx, content) VALUES($1, 0, 'x') RETURNING id", doc).Scan(&chunk)
	if err := d.Pool.QueryRow(ctx, "INSERT INTO embed_map_runs(model, dims) VALUES('m', 1024) RETURNING id").Scan(&run); err != nil {
		t.Fatal(err)
	}
	d.exec(t, "INSERT INTO embed_map_points(run_id, chunk_id, document_id, x, y, z) VALUES($1, $2, $3, 0.1, 0.2, 0.3)", run, chunk, doc)
	d.exec(t, "DELETE FROM documents WHERE id=$1", doc)
	var n int
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM embed_map_points").Scan(&n)
	if n != 1 {
		t.Fatalf("points after deleting the document: %d", n)
	}
	d.exec(t, "DELETE FROM embed_map_runs WHERE id=$1", run)
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM embed_map_points").Scan(&n)
	if n != 0 {
		t.Fatalf("points after deleting the run: %d", n)
	}
}

// embed-map-describe on a map made before regions were stored: it works the regions out as the page does, asks
// the fake model once per region, asks again when an answer names something the samples do not show, drops an
// answer that still does (that region keeps its word label), and stores the names, the samples and the model in
// the run's method, with llm_usage rows of kind embedmap_describe. Without a model it refuses plainly.
func TestEmbedMapDescribe(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	s := Setup{Pool: d.Pool, Workspace: d.WS, DSN: d.DSN}
	if err := RunInline(ctx, s, []string{"embed-map-describe"}); err == nil || !strings.Contains(err.Error(), "not built yet") {
		t.Fatalf("no map: %v", err)
	}
	emSeed(t, d, 90)
	d.exec(t, "INSERT INTO settings(key, value) VALUES('embedding_model', 'test/model')")
	if err := RunInline(ctx, s, []string{"embed-map", "--epochs", "100"}); err != nil { // no model: word labels only
		t.Fatal(err)
	}
	if err := RunInline(ctx, s, []string{"embed-map-describe"}); err == nil || !strings.Contains(err.Error(), "needs a language model") {
		t.Fatalf("no model: %v", err)
	}
	d.exec(t, "UPDATE embed_map_runs SET method = method - 'clusters'") // as run 1 on a real install
	old := emDescPause
	emDescPause = 0
	t.Cleanup(func() { emDescPause = old })
	f := newFakeModel(t, d, []canned{
		{Needle: "“Roswell”", Reply: `{"name": "Triangular craft over an airbase", "description": "Reports of a triangular craft crossing the airbase radar.", "kind": "topic"}`},
		{Needle: "triangular craft crossed", Reply: `{"name": "Roswell triangle sightings, 1947", "description": "Triangular craft seen near Roswell.", "kind": "topic"}`},
		{Needle: "bigfoot tracks found", Reply: `{"name": "Patterson film analysis", "description": "Discussion of the Patterson film.", "kind": "topic"}`},
		{Needle: "glowing orb hovered", Reply: `<think>short</think>{"name": "Glowing orb over the lake", "description": "Accounts of a glowing orb that hovered over the lake.", "kind": "topic"}`},
	})
	var lines []string
	env := f.env(d, &lines)
	c := commands["embed-map-describe"]
	a, err := parse(c.Name, c.Opts, c.Pos, []string{"--estimate"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run(ctx, env, a); err != nil || len(f.requests()) != 0 || !strings.Contains(lines[len(lines)-1], "about 6 model calls") {
		t.Fatalf("estimate: %v %q", err, lines)
	}
	a, _ = parse(c.Name, c.Opts, c.Pos, nil)
	res, err := c.Run(ctx, env, a)
	if err != nil {
		t.Fatal(err)
	}
	out := res.(map[string]any)
	var named []string
	var raw []byte
	d.Pool.QueryRow(ctx, "SELECT method FROM embed_map_runs").Scan(&raw)
	var m struct {
		Clusters  []embedmap.Cluster `json:"clusters"`
		Described map[string]any     `json:"described"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	// the orb's regions take one call each, the triangle's two (asked again), bigfoot's two (dropped)
	orb, tri, big := 0, 0, 0
	for _, cl := range m.Clusters {
		terms := strings.Join(cl.Terms, " ")
		switch {
		case strings.Contains(terms, "orb"):
			orb++
		case strings.Contains(terms, "triangular"):
			tri++
		case strings.Contains(terms, "bigfoot"):
			big++
		}
	}
	if len(m.Clusters) != 6 || orb+tri+big != 6 || out["regions"] != 6 || out["named"] != orb+tri || out["dropped"] != big ||
		out["calls"] != orb+2*tri+2*big {
		t.Fatalf("result %v (regions: %d orb, %d triangle, %d bigfoot)\n%q", out, orb, tri, big, lines)
	}
	for _, cl := range m.Clusters {
		if cl.Name != "" {
			named = append(named, cl.Name)
			if len(cl.Samples) == 0 || cl.Desc == "" || cl.Kind != "topic" {
				t.Errorf("region %q: samples %v desc %q kind %q", cl.Name, cl.Samples, cl.Desc, cl.Kind)
			}
		} else if cl.Label == "" || len(cl.Samples) != 0 {
			t.Errorf("an unnamed region lost its word label or kept samples: %+v", cl)
		}
	}
	got := strings.Join(named, " | ")
	if strings.Contains(got, "Roswell") || strings.Contains(got, "Patterson") || strings.Count(got, "Glowing orb") != orb ||
		strings.Count(got, "Triangular craft over an airbase") != tri {
		t.Errorf("names: %s", got)
	}
	if m.Described["model"] != "openai/fake-small" || m.Described["named"] != float64(orb+tri) {
		t.Errorf("described: %v", m.Described)
	}
	var usage int
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM llm_usage WHERE kind='embedmap_describe'").Scan(&usage)
	if usage != out["calls"] {
		t.Errorf("usage rows: %d", usage)
	}
	for _, r := range f.requests() {
		if !strings.Contains(r.Prompt, "Samples:") || r.Temperature == nil || *r.Temperature != 0.2 {
			t.Fatalf("request: %+v", r)
		}
	}
	// a new map is named as part of the build when a model can run
	if err := RunInline(ctx, s, []string{"embed-map", "--epochs", "50"}); err != nil {
		t.Fatal(err)
	}
	var n int
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM embed_map_runs r, jsonb_array_elements(r.method->'clusters') c WHERE c->>'name' <> ''").Scan(&n)
	if n == 0 {
		t.Error("the rebuilt map's regions were not named")
	}
}
