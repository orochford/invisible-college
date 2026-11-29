package clijobs

// The report-family comparison on the real data (docs/families-comparison.md), read-only. Skipped unless
// DIXIE_FAMILIES_COMPARE names an output directory and DIXIE_FAMILIES_DSN a database; the pool is opened with
// default_transaction_read_only=on and a write is checked to fail first. Steps (DIXIE_FAMILIES_STEPS, comma
// separated): docs (Go documents against Python's, py_docs.jsonl), model (Python's saved model converted to the Go
// file, pymodel-run2.json.gz: every row placed and the reader's neighbours, against py_assign.json), fit:SEED[:K]
// (a Go fit and its marks, dumped as go_fit_SEED.json, with the neighbours of the fixed sample and the placement
// of the newest reports).

import (
	"bufio"
	"context"
	"encoding/json"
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
)

func famComparePool(t *testing.T) *pgxpool.Pool {
	cfg, err := pgxpool.ParseConfig(os.Getenv("DIXIE_FAMILIES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), "CREATE TEMP TABLE _ro_probe(x int)"); err == nil ||
		!strings.Contains(err.Error(), "read-only") {
		pool.Close()
		t.Fatalf("the pool is not read-only (%v)", err)
	}
	return pool
}

func TestFamiliesCompareRealData(t *testing.T) {
	out := os.Getenv("DIXIE_FAMILIES_COMPARE")
	if out == "" || os.Getenv("DIXIE_FAMILIES_DSN") == "" {
		t.Skip("DIXIE_FAMILIES_COMPARE / DIXIE_FAMILIES_DSN not set")
	}
	ctx := context.Background()
	pool := famComparePool(t)
	defer pool.Close()
	t0 := time.Now()
	rows, err := FamLoad(ctx, pool, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d rows loaded in %.1fs", len(rows), time.Since(t0).Seconds())
	for _, step := range strings.Split(os.Getenv("DIXIE_FAMILIES_STEPS"), ",") {
		switch {
		case step == "docs":
			famCompareDocs(t, rows, out)
		case step == "model":
			famCompareModel(t, ctx, pool, rows, out)
		case strings.HasPrefix(step, "fit:"):
			p := strings.Split(step, ":")
			seed, _ := strconv.Atoi(p[1])
			k := 0
			if len(p) > 2 {
				k, _ = strconv.Atoi(p[2])
			}
			famCompareFit(t, rows, uint64(seed), k, out)
		}
	}
}

func famCompareDocs(t *testing.T, rows []*ftRow, out string) {
	f, err := os.Open(filepath.Join(out, "py_docs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	py := map[int64][2]*string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var rec []json.RawMessage
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		var id int64
		var w, fl *string
		json.Unmarshal(rec[0], &id)
		json.Unmarshal(rec[1], &w)
		json.Unmarshal(rec[2], &fl)
		py[id] = [2]*string{w, fl}
	}
	same, diff, missing, describable := 0, 0, 0, 0
	for _, r := range rows {
		p, ok := py[r.ID]
		if !ok {
			missing++
			continue
		}
		w, fl, okg := famDocument(r)
		if okg {
			describable++
		}
		if okg == (p[0] != nil) && (!okg || (w == *p[0] && fl == *p[1])) {
			same++
			continue
		}
		if diff < 5 {
			t.Logf("doc differs for %d: go=%v %q %q py=%v", r.ID, okg, w, fl, p)
		}
		diff++
	}
	t.Logf("documents: %d rows, %d describable (Go), identical %d, different %d, not in the Python dump %d",
		len(rows), describable, same, diff, missing)
	famWriteJSON(t, filepath.Join(out, "cmp_docs.json"), map[string]any{"rows": len(rows), "describable": describable,
		"same": same, "different": diff, "missing": missing})
}

type pyAssign struct {
	IDs        []int64                 `json:"ids"`
	Labels     []int                   `json:"labels"`
	Dist       []float64               `json:"dist"`
	Neighbours map[string][][2]float64 `json:"neighbours"`
	VecSample  map[string][]float64    `json:"vec_sample"`
}

func famCompareModel(t *testing.T, ctx context.Context, pool *pgxpool.Pool, rows []*ftRow, out string) {
	t0 := time.Now()
	m, err := FamLoadModel(filepath.Join(out, "pymodel-run2.json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("model loaded in %.1fs: k=%d, D=%d, %d reports", time.Since(t0).Seconds(), m.K, m.D, len(m.IDs))
	var pa pyAssign
	b, err := os.ReadFile(filepath.Join(out, "py_assign.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &pa); err != nil {
		t.Fatal(err)
	}
	t0 = time.Now()
	keep, z := m.Vectorise(rows)
	t.Logf("vectorised %d in %.1fs", len(keep), time.Since(t0).Seconds())
	pos := map[int64]int{}
	for i, id := range pa.IDs {
		pos[id] = i
	}
	sameLab, n, maxD, maxV := 0, 0, 0.0, 0.0
	var diffs []string
	for i, r := range keep {
		j, ok := pos[r.ID]
		if !ok {
			continue
		}
		n++
		lab, d := m.Nearest(z[i])
		if lab == pa.Labels[j] {
			sameLab++
		} else if len(diffs) < 10 {
			diffs = append(diffs, fmt.Sprintf("%d: go %d py %d", r.ID, lab, pa.Labels[j]))
		}
		maxD = math.Max(maxD, math.Abs(d-pa.Dist[j]))
		if v, ok := pa.VecSample[strconv.FormatInt(r.ID, 10)]; ok {
			for q, x := range v {
				maxV = math.Max(maxV, math.Abs(float64(z[i][q])-x))
			}
		}
	}
	t.Logf("converted model: placed %d (Python %d); same family %d of %d; max |Δdistance| %.2g; max |Δvector| %.2g; %v",
		len(keep), len(pa.IDs), sameLab, n, maxD, maxV, diffs)
	// the reader's neighbours, for the fixed sample, with the model's own family of each row
	famIdx := map[int64]int{}
	mpos := map[int64]int{}
	for p, id := range m.IDs {
		mpos[id] = p
	}
	var sample []*ftRow
	for _, r := range rows {
		if _, ok := pa.Neighbours[strconv.FormatInt(r.ID, 10)]; ok {
			sample = append(sample, r)
			famIdx[r.ID] = m.Labels[mpos[r.ID]]
		}
	}
	got := m.Similar(sample, famIdx, 10)
	ov3, ov10, nn := 0.0, 0.0, 0
	exact3 := 0
	for _, r := range sample {
		py := pa.Neighbours[strconv.FormatInt(r.ID, 10)]
		g := got[r.ID]
		nn++
		ov3 += famOverlap(g, py, 3)
		ov10 += famOverlap(g, py, 10)
		if famOverlap(g, py, 3) == 1 {
			exact3++
		} else if len(py) > 3 {
			t.Logf("neighbours of %d differ: go %v; python %v (3rd and 4th similarity %.6f, %.6f)", r.ID, g[:3], py[:4],
				py[2][1], py[3][1])
		}
	}
	t.Logf("converted model neighbours: %d rows, overlap@3 %.4f (all three the same for %d), overlap@10 %.4f",
		nn, ov3/float64(nn), exact3, ov10/float64(nn))
	// the reports placed later (assigned_later): FamPlace with the converted model against the stored rows
	m.RunID = 2
	later, err := FamLoad(ctx, pool, "s.id IN (SELECT sighting_id FROM sighting_family WHERE assigned_later)")
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := FamPlace(ctx, pool, m, later)
	if err != nil {
		t.Fatal(err)
	}
	type stored struct {
		fam              int64
		dist, typ        float64
		outlier, resembl bool
	}
	st := map[int64]stored{}
	rs, err := pool.Query(ctx, "SELECT sighting_id, family_id, distance, typicality, outlier, resembles_explained "+
		"FROM sighting_family WHERE assigned_later")
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var id int64
		var s stored
		rs.Scan(&id, &s.fam, &s.dist, &s.typ, &s.outlier, &s.resembl)
		st[id] = s
	}
	rs.Close()
	var lines []string
	for _, p := range placed {
		s := st[p.SightingID]
		lines = append(lines, fmt.Sprintf("%d: family %d/%d dist %.6f/%.6f typ %.3f/%.3f outlier %v/%v resembles %v/%v",
			p.SightingID, p.FamilyID, s.fam, p.Distance, s.dist, p.Typicality, s.typ, p.Outlier, s.outlier,
			p.Resembles, s.resembl))
	}
	t.Logf("placed later (go/stored):\n%s", strings.Join(lines, "\n"))
	famWriteJSON(t, filepath.Join(out, "cmp_model.json"), map[string]any{"placed": len(keep), "py_placed": len(pa.IDs),
		"same_family": sameLab, "compared": n, "max_dist": maxD, "max_vec": maxV, "nb_rows": nn,
		"overlap3": ov3 / float64(nn), "overlap10": ov10 / float64(nn), "exact3": exact3, "later": lines})
}

// famOverlap is |top-k of a ∩ top-k of b| / k.
func famOverlap(a []int64, b [][2]float64, k int) float64 {
	set := map[int64]bool{}
	for i := 0; i < k && i < len(b); i++ {
		set[int64(b[i][0])] = true
	}
	n := 0
	for i := 0; i < k && i < len(a); i++ {
		if set[a[i]] {
			n++
		}
	}
	return float64(n) / float64(k)
}

func famCompareFit(t *testing.T, rows []*ftRow, seed uint64, k int, out string) {
	t0 := time.Now()
	res, err := FamFit(rows, k, 0, seed, nil)
	if err != nil {
		t.Fatal(err)
	}
	fitS := time.Since(t0).Seconds()
	t1 := time.Now()
	FamMark(res)
	t.Logf("seed %d: k=%d (fitted %d, merged %d) scores=%v fit %.0fs mark %.1fs", seed, res.K, res.KFitted, res.Merged,
		res.Scores, fitS, time.Since(t1).Seconds())
	ids := make([]int64, len(res.Rows))
	for i, r := range res.Rows {
		ids[i] = r.ID
	}
	var outl, resem []int
	for i, f := range res.Flags {
		if f.Outlier {
			outl = append(outl, i)
		}
		if f.Resembles {
			resem = append(resem, i)
		}
	}
	stats := map[string]any{}
	for lab, st := range res.Stats {
		o := map[string]any{}
		for i, k := range st.Keys {
			switch k {
			case "median_distance", "mad", "mostly_explained", "explained_share", "adjudicated", "n_outliers",
				"n_resembles", "examples":
				o[k] = jsonRound(st.Vals[i])
			}
		}
		stats[strconv.Itoa(lab)] = o
	}
	nbs := map[string]any{}
	for i, l := range res.Neighbors {
		var x [][2]float64
		for _, nb := range l {
			x = append(x, [2]float64{float64(ids[nb.Pos]), nb.Sim})
		}
		nbs[strconv.FormatInt(ids[i], 10)] = x
	}
	// the reader's neighbours (n=10) for Python's fixed sample, each row in its own Go family
	var pa pyAssign
	if b, err := os.ReadFile(filepath.Join(out, "py_assign.json")); err == nil {
		json.Unmarshal(b, &pa)
	}
	famIdx := map[int64]int{}
	pos := map[int64]int{}
	for i, id := range ids {
		pos[id] = i
	}
	var sample []*ftRow
	for _, r := range res.Rows {
		if _, ok := pa.Neighbours[strconv.FormatInt(r.ID, 10)]; ok {
			sample = append(sample, r)
			famIdx[r.ID] = res.Labels[pos[r.ID]]
		}
	}
	got := res.Model.Similar(sample, famIdx, 10)
	reader := map[string][]int64{}
	for id, l := range got {
		reader[strconv.FormatInt(id, 10)] = l
	}
	// placing the newest 2,000 describable reports with a model fitted without them
	var older []*ftRow
	byID := append([]*ftRow(nil), res.Rows...)
	sort.Slice(byID, func(a, b int) bool { return byID[a].ID < byID[b].ID })
	cut := byID[max(0, len(byID)-2000)].ID
	for _, r := range rows {
		if r.ID < cut {
			older = append(older, r)
		}
	}
	var heldout map[string]int
	if os.Getenv("DIXIE_FAMILIES_HOLDOUT") != "" {
		t2 := time.Now()
		res2, err := FamFit(older, res.K, 0, seed, nil)
		if err != nil {
			t.Fatal(err)
		}
		var newest []*ftRow
		for _, r := range rows {
			if r.ID >= cut {
				newest = append(newest, r)
			}
		}
		keep, z := res2.Model.Vectorise(newest)
		heldout = map[string]int{}
		for i, r := range keep {
			l, _ := res2.Model.Nearest(z[i])
			heldout[strconv.FormatInt(r.ID, 10)] = l
		}
		// the held-out fit's labels for everyone else, to map its families onto the full fit's
		hl := map[string]int{}
		for i, r := range res2.Rows {
			hl[strconv.FormatInt(r.ID, 10)] = res2.Labels[i]
		}
		famWriteJSON(t, filepath.Join(out, fmt.Sprintf("go_holdout_%d.json", seed)), map[string]any{"cut": cut,
			"placed": heldout, "labels": hl})
		t.Logf("held-out fit (%d older rows) and placement of %d newest in %.0fs", len(older), len(keep),
			time.Since(t2).Seconds())
	}
	dist := make([]float64, len(res.Dist))
	for i, d := range res.Dist {
		dist[i] = pyRound(d, 6)
	}
	famWriteJSON(t, filepath.Join(out, fmt.Sprintf("go_fit_%d%s.json", seed, map[bool]string{true: fmt.Sprintf("_k%d", k), false: ""}[k > 0])),
		map[string]any{"seed": seed, "ids": ids, "labels": res.Labels, "dist": dist, "k": res.K, "k_fitted": res.KFitted,
			"merged": res.Merged, "scores": res.Scores, "groups": res.Groups, "stability": res.Stability, "top": res.Top,
			"xy": res.XY, "fit_rows": res.FitRows, "n_rows": res.NRows, "n_clustered": res.NClustered,
			"dim": res.Model.Dim, "n_terms": len(res.Model.Words.Vocab), "seconds_fit": fitS, "outlier": outl,
			"resembles": resem, "neighbors": nbs, "stats": stats, "reader": reader})
	if os.Getenv("DIXIE_FAMILIES_SAVE") != "" {
		res.Model.DB, res.Model.RunID = "compare", int64(seed)
		if err := FamSaveModel(filepath.Join(out, fmt.Sprintf("gomodel-seed%d.json.gz", seed)), res.Model); err != nil {
			t.Fatal(err)
		}
	}
}

func famWriteJSON(t *testing.T, path string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
