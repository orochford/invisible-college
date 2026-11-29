package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/config"
	"dixie/internal/rag"
)

// The agreement tests compare llama.cpp with the worker's fastembed models on the real library, read-only.
// They run only with LOCALMODELS_AGREEMENT=DIR, a directory holding the inputs, and write their outputs there.
// One model server at a time: run the phases in order.
//
//  1. sample.jsonl: ~3,000 stored chunks, {"id", "coll", "content", "emb"} (emb = the stored vector as text)
//  2. fastembed reference: scripts/localmodels_reference.py embed --sample DIR/sample.jsonl \
//     --queries scripts/rag_parity_queries.txt --out DIR/fe_embed.json
//  3. LOCALMODELS_PHASE=embed: llama.cpp vectors for the sample and the queries, cosine against stored and
//     fastembed (needs llama-server and bge-m3; writes llama_embed.json)
//  4. LOCALMODELS_PHASE=search LOCALMODELS_DSN=...: rag.Search's candidates with each side's query vectors
//     (no models run; writes cands_fe.json, cands_llama.json)
//  5. scripts/localmodels_reference.py rerank --cands DIR/cands_fe.json --out DIR/fe_rerank_fe.json, and the
//     same for cands_llama.json -> fe_rerank_llama.json
//  6. LOCALMODELS_PHASE=rerank: llama.cpp reranker scores on both candidate sets, then the comparison of the
//     final rankings (current = fastembed embed + rerank, new = llama.cpp embed + rerank)
func agreementDir(t *testing.T, phase string) string {
	dir := os.Getenv("LOCALMODELS_AGREEMENT")
	if dir == "" || os.Getenv("LOCALMODELS_PHASE") != phase {
		t.Skip("set LOCALMODELS_AGREEMENT=DIR and LOCALMODELS_PHASE=" + phase)
	}
	return dir
}

type sampleRow struct {
	ID      int64  `json:"id"`
	Coll    int    `json:"coll"`
	Content string `json:"content"`
	Emb     string `json:"emb"`
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readSample(t *testing.T, dir string) []sampleRow {
	name := "sample.jsonl"
	if n := os.Getenv("LOCALMODELS_SAMPLE"); n != "" { // a subset: bge-m3 runs at ~60-150 tokens/s on 4 busy cores
		name = n
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	var rows []sampleRow
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var r sampleRow
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
	return rows
}

func parseVec(s string) []float32 {
	s = strings.Trim(s, "[]")
	parts := strings.Split(s, ",")
	v := make([]float32, len(parts))
	for i, p := range parts {
		f, _ := strconv.ParseFloat(strings.TrimSpace(p), 32)
		v[i] = float32(f)
	}
	return v
}

func cosine(a, b []float32) float64 {
	var d, na, nb float64
	for i := range a {
		d += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	return d / math.Sqrt(na*nb)
}

func queries(t *testing.T) []string {
	b, err := os.ReadFile("../../scripts/rag_parity_queries.txt")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// stats is mean, p1, p5, min of xs.
func stats(xs []float64) string {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	var sum float64
	for _, x := range s {
		sum += x
	}
	q := func(p float64) float64 { return s[int(p*float64(len(s)-1))] }
	return fmt.Sprintf("n=%d mean=%.6f p1=%.6f p5=%.6f median=%.6f min=%.6f", len(s), sum/float64(len(s)), q(0.01),
		q(0.05), q(0.5), s[0])
}

func testModels(t *testing.T) *Models {
	idle := 2 * time.Minute
	m := &Models{Configure: func(s *Server) {
		s.Idle = idle
		if n, err := strconv.Atoi(os.Getenv("LOCALMODELS_THREADS")); err == nil {
			s.Threads = n
		}
	}}
	t.Cleanup(m.Close)
	return m
}

type embedOut struct {
	Chunks  map[string][]float32 `json:"chunks"`
	Queries [][]float32          `json:"queries"`
}

func TestAgreementEmbed(t *testing.T) {
	dir := agreementDir(t, "embed")
	rows := readSample(t, dir)
	var fe embedOut
	readJSON(t, filepath.Join(dir, "fe_embed.json"), &fe)
	model := "fastembed/BAAI/bge-m3"
	if m := os.Getenv("LOCALMODELS_EMBED_FILE"); m != "" { // try another GGUF of bge-m3
		Catalog["BAAI/bge-m3"].File = m
	}
	m := testModels(t)
	ctx := context.Background()
	qs := queries(t)
	started := time.Now()
	qv, err := m.Embed(ctx, model, qs)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d queries in %v", len(qs), time.Since(started))
	out := embedOut{Chunks: map[string][]float32{}, Queries: qv}
	texts := make([]string, len(rows))
	for i, r := range rows {
		texts[i] = r.Content
	}
	started = time.Now()
	var vecs [][]float32
	for i := 0; i < len(texts); i += 32 {
		v, err := m.Embed(ctx, model, texts[i:min(i+32, len(texts))])
		if err != nil {
			t.Fatal(err)
		}
		vecs = append(vecs, v...)
		t.Logf("%d/%d chunks, %v", len(vecs), len(texts), time.Since(started).Round(time.Second))
	}
	t.Logf("%d chunks in %v (%.1f/s)", len(texts), time.Since(started), float64(len(texts))/time.Since(started).Seconds())
	var vsStored, vsFE, feStored []float64
	byColl := map[int][]float64{}
	type worst struct {
		id  int64
		cos float64
		n   int
	}
	var worsts []worst
	for i, r := range rows {
		stored := parseVec(r.Emb)
		out.Chunks[strconv.FormatInt(r.ID, 10)] = vecs[i]
		c := cosine(vecs[i], stored)
		vsStored = append(vsStored, c)
		byColl[r.Coll] = append(byColl[r.Coll], c)
		worsts = append(worsts, worst{r.ID, c, len([]rune(r.Content))})
		if f := fe.Chunks[strconv.FormatInt(r.ID, 10)]; f != nil {
			vsFE = append(vsFE, cosine(vecs[i], f))
			feStored = append(feStored, cosine(f, stored))
		}
	}
	var qcos []float64
	for i := range qv {
		qcos = append(qcos, cosine(qv[i], fe.Queries[i]))
	}
	t.Logf("llama.cpp vs stored:    %s", stats(vsStored))
	t.Logf("llama.cpp vs fastembed: %s", stats(vsFE))
	t.Logf("fastembed vs stored:    %s", stats(feStored))
	t.Logf("queries llama.cpp vs fastembed: %s", stats(qcos))
	var colls []int
	for c := range byColl {
		colls = append(colls, c)
	}
	sort.Ints(colls)
	for _, c := range colls {
		t.Logf("  collection %2d: %s", c, stats(byColl[c]))
	}
	sort.Slice(worsts, func(i, j int) bool { return worsts[i].cos < worsts[j].cos })
	for _, w := range worsts[:8] {
		t.Logf("  worst: chunk %d cos %.6f (%d chars)", w.id, w.cos, w.n)
	}
	writeJSON(t, filepath.Join(dir, "llama_embed.json"), out)
}

// recorder embeds with a fixed vector and fails the rerank, so rag.Search returns its fused candidates.
type recorder struct{ vec []float32 }

func (r recorder) Embed(context.Context, string, []string) ([][]float32, error) {
	return [][]float32{r.vec}, nil
}

func (r recorder) Rerank(context.Context, string, string, []string) ([]float64, error) {
	return nil, errors.New("recording")
}

type candSet struct {
	Model   string `json:"model"`
	Queries []struct {
		Query    string   `json:"query"`
		IDs      []int64  `json:"ids"`
		Passages []string `json:"passages"`
		Dense    []int64  `json:"dense"` // the pure vector search's top 10
	} `json:"queries"`
}

func TestAgreementSearch(t *testing.T) {
	dir := agreementDir(t, "search")
	dsn := os.Getenv("LOCALMODELS_DSN")
	if dsn == "" {
		t.Skip("set LOCALMODELS_DSN")
	}
	config.Load()
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pc.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	rag.ForgetConfig()
	cfg := rag.Config(ctx, pool)
	t.Logf("config: %+v", cfg)
	qs := queries(t)
	for _, side := range []string{"fe", "llama"} {
		var e embedOut
		readJSON(t, filepath.Join(dir, side+"_embed.json"), &e)
		cs := candSet{Model: cfg.RerankModel}
		for i, q := range qs {
			res, err := rag.Search(ctx, pool, recorder{e.Queries[i]}, q, rag.Options{TopK: cfg.Candidates})
			if err != nil {
				t.Fatal(err)
			}
			if res.RerankError != "recording" {
				t.Fatalf("%q: rerank not attempted (%q)", q, res.RerankError)
			}
			dense, err := rag.SearchChunks(ctx, pool, e.Queries[i], 10, rag.Filters{})
			if err != nil {
				t.Fatal(err)
			}
			var entry = struct {
				Query    string   `json:"query"`
				IDs      []int64  `json:"ids"`
				Passages []string `json:"passages"`
				Dense    []int64  `json:"dense"`
			}{Query: q}
			for _, c := range res.Chunks {
				entry.IDs = append(entry.IDs, c.ID)
				entry.Passages = append(entry.Passages, c.Content)
			}
			for _, c := range dense {
				entry.Dense = append(entry.Dense, c.ID)
			}
			cs.Queries = append(cs.Queries, entry)
		}
		writeJSON(t, filepath.Join(dir, "cands_"+side+".json"), cs)
	}
	var fe, ll candSet
	readJSON(t, filepath.Join(dir, "cands_fe.json"), &fe)
	readJSON(t, filepath.Join(dir, "cands_llama.json"), &ll)
	var dense10, cand20, ndcg []float64
	for i := range fe.Queries {
		dense10 = append(dense10, overlap(fe.Queries[i].Dense, ll.Queries[i].Dense, 10))
		cand20 = append(cand20, overlap(fe.Queries[i].IDs, ll.Queries[i].IDs, 20))
		ndcg = append(ndcg, nDCG(fe.Queries[i].Dense, ll.Queries[i].Dense, 10))
	}
	t.Logf("dense top-10 overlap: %s", stats(dense10))
	t.Logf("dense nDCG@10:        %s", stats(ndcg))
	t.Logf("fused candidates (20) overlap: %s", stats(cand20))
}

// overlap is |top-k(a) ∩ top-k(b)| / k.
func overlap(a, b []int64, k int) float64 {
	in := map[int64]bool{}
	for _, x := range a[:min(k, len(a))] {
		in[x] = true
	}
	n := 0
	for _, x := range b[:min(k, len(b))] {
		if in[x] {
			n++
		}
	}
	return float64(n) / float64(k)
}

// nDCG scores ranking got against ref: ref's i-th result has gain k-i, everything else 0.
func nDCG(ref, got []int64, k int) float64 {
	gain := map[int64]float64{}
	for i, x := range ref[:min(k, len(ref))] {
		gain[x] = float64(k - i)
	}
	var dcg, ideal float64
	for i := 0; i < k; i++ {
		disc := 1 / math.Log2(float64(i)+2)
		if i < len(got) {
			dcg += gain[got[i]] * disc
		}
		if i < len(ref) {
			ideal += float64(k-i) * disc
		}
	}
	if ideal == 0 {
		return 1
	}
	return dcg / ideal
}

// order sorts candidate ids by score, best first, stable (as rag.Search).
func order(ids []int64, scores []float64) []int64 {
	idx := make([]int, len(ids))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return scores[idx[a]] > scores[idx[b]] })
	out := make([]int64, len(ids))
	for i, j := range idx {
		out[i] = ids[j]
	}
	return out
}

func spearman(a, b []float64) float64 {
	rank := func(x []float64) []float64 {
		idx := make([]int, len(x))
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(p, q int) bool { return x[idx[p]] < x[idx[q]] })
		r := make([]float64, len(x))
		for i, j := range idx {
			r[j] = float64(i)
		}
		return r
	}
	ra, rb := rank(a), rank(b)
	var ma, mb float64
	for i := range ra {
		ma += ra[i]
		mb += rb[i]
	}
	ma /= float64(len(ra))
	mb /= float64(len(rb))
	var num, da, db float64
	for i := range ra {
		num += (ra[i] - ma) * (rb[i] - mb)
		da += (ra[i] - ma) * (ra[i] - ma)
		db += (rb[i] - mb) * (rb[i] - mb)
	}
	if da == 0 || db == 0 {
		return 1
	}
	return num / math.Sqrt(da*db)
}

func TestAgreementRerank(t *testing.T) {
	dir := agreementDir(t, "rerank")
	m := testModels(t)
	ctx := context.Background()
	if f := os.Getenv("LOCALMODELS_RERANK_FILE"); f != "" {
		Catalog[DefaultRerankModel].File = f
	}
	sets := map[string]candSet{}
	llScores := map[string][][]float64{}
	feScores := map[string][][]float64{}
	for _, side := range []string{"fe", "llama"} {
		var cs candSet
		readJSON(t, filepath.Join(dir, "cands_"+side+".json"), &cs)
		sets[side] = cs
		var fr struct {
			Scores [][]float64 `json:"scores"`
		}
		readJSON(t, filepath.Join(dir, "fe_rerank_"+side+".json"), &fr)
		feScores[side] = fr.Scores
		started := time.Now()
		for _, q := range cs.Queries {
			s, err := m.Rerank(ctx, cs.Model, q.Query, q.Passages)
			if err != nil {
				t.Fatal(err)
			}
			llScores[side] = append(llScores[side], s)
		}
		t.Logf("%s candidates: %d queries reranked in %v", side, len(cs.Queries), time.Since(started))
	}
	writeJSON(t, filepath.Join(dir, "llama_rerank.json"), llScores)
	// the reranker alone, on the current candidates
	var diffs, rho, top5, top10, ndcg []float64
	fe := sets["fe"]
	for i, q := range fe.Queries {
		a, b := feScores["fe"][i], llScores["fe"][i]
		for j := range a {
			diffs = append(diffs, math.Abs(a[j]-b[j]))
		}
		rho = append(rho, spearman(a, b))
		oa, ob := order(q.IDs, a), order(q.IDs, b)
		top5 = append(top5, overlap(oa, ob, 5))
		top10 = append(top10, overlap(oa, ob, 10))
		ndcg = append(ndcg, nDCG(oa, ob, 10))
	}
	t.Logf("reranker on current candidates: |score diff| %s", stats(diffs))
	t.Logf("  spearman per query: %s", stats(rho))
	t.Logf("  top-5 overlap: %s", stats(top5))
	t.Logf("  top-10 overlap: %s", stats(top10))
	t.Logf("  nDCG@10: %s", stats(ndcg))
	// the whole search: current (fastembed vectors + reranker) against new (llama.cpp vectors + reranker)
	ll := sets["llama"]
	var e2e10, e2e5, e2eN, first []float64
	for i := range fe.Queries {
		cur := order(fe.Queries[i].IDs, feScores["fe"][i])
		nw := order(ll.Queries[i].IDs, llScores["llama"][i])
		e2e10 = append(e2e10, overlap(cur, nw, 10))
		e2e5 = append(e2e5, overlap(cur, nw, 5))
		e2eN = append(e2eN, nDCG(cur, nw, 10))
		if cur[0] == nw[0] {
			first = append(first, 1)
		} else {
			first = append(first, 0)
		}
	}
	t.Logf("search end to end (current vs llama.cpp): top-10 overlap %s", stats(e2e10))
	t.Logf("  top-5 overlap %s", stats(e2e5))
	t.Logf("  nDCG@10 %s", stats(e2eN))
	t.Logf("  same first hit %s", stats(first))
}
