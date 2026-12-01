package clijobs

import (
	"context"
	"math"
	"math/rand/v2"
	"strings"
	"testing"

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
	const n = 90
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
