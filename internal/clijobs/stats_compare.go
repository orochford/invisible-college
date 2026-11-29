package clijobs

// CompareStats runs a Go statistics job (graph-communities, flaps, resemblance) on the profile's database,
// read-only, and compares it with a Python reference dump of the same job (made by running the Python job's own
// functions in-process on the same data, see docs/stats-comparison.md). It writes the Go result and the
// comparison as JSON files into outDir and never writes to the database.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/stats"
)

// CompareStats is `dixie debug compare-stats JOB REF.json OUTDIR`.
func CompareStats(ctx context.Context, pool *pgxpool.Pool, job, ref, outDir string, say func(string)) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	var ro string
	if err := pool.QueryRow(ctx, "SHOW default_transaction_read_only").Scan(&ro); err != nil || ro != "on" {
		return fmt.Errorf("compare-stats wants a read-only connection (default_transaction_read_only=%q)", ro)
	}
	raw, err := os.ReadFile(ref)
	if err != nil {
		return err
	}
	var res, cmp any
	switch job {
	case "graph-communities", "graph":
		res, cmp, err = compareGraph(ctx, pool, raw, say)
	case "flaps":
		res, cmp, err = compareFlaps(ctx, pool, raw, say)
	case "resemblance":
		res, cmp, err = compareResemblance(ctx, pool, raw, say)
	default:
		return fmt.Errorf("unknown job %q (graph-communities, flaps, resemblance)", job)
	}
	if err != nil {
		return err
	}
	for name, v := range map[string]any{"go_" + job + ".json": res, "compare_" + job + ".json": cleanNaN(cmp)} {
		b, err := json.MarshalIndent(v, "", " ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(outDir, name), b, 0o644); err != nil {
			return err
		}
		say("wrote " + filepath.Join(outDir, name))
	}
	return nil
}

func summarize(xs []float64) map[string]float64 {
	if len(xs) == 0 {
		return nil
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	sum := 0.0
	for _, x := range s {
		sum += x
	}
	return map[string]float64{"n": float64(len(s)), "mean": sum / float64(len(s)), "min": s[0], "max": s[len(s)-1],
		"median": s[len(s)/2]}
}

// ------------------------------------------------------------------ graph-communities
type pyGraphRef struct {
	Nodes       map[string][]any     `json:"nodes"`
	Edges       [][3]float64         `json:"edges"`
	Excluded    []int64              `json:"excluded"`
	Partitions  map[string][][]int64 `json:"partitions"`
	Modularity  map[string]float64   `json:"modularity"`
	Stability   float64              `json:"stability"`
	Betweenness map[string]float64   `json:"betweenness"`
	Bridges     []int64              `json:"bridges"`
	Brokers     []int64              `json:"brokers"`
	Seconds     map[string]float64   `json:"louvain_seconds"`
	BtwSeconds  float64              `json:"betweenness_seconds"`
}

func sizeProfile(p [][]int64) map[string]any {
	sizes := make([]int, len(p))
	nodes := 0
	for i, c := range p {
		sizes[i] = len(c)
		nodes += len(c)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(sizes)))
	cnt := func(lo, hi int) int {
		n := 0
		for _, s := range sizes {
			if s >= lo && s <= hi {
				n++
			}
		}
		return n
	}
	return map[string]any{"communities": len(p), "nodes": nodes, "top10_sizes": sizes[:min(10, len(sizes))],
		"size_2": cnt(2, 2), "size_3_4": cnt(3, 4), "size_5_49": cnt(5, 49), "size_50_199": cnt(50, 199),
		"size_200plus": cnt(200, 1<<30), "share_in_top20": float64(sum(sizes[:min(20, len(sizes))])) / float64(nodes)}
}

func sum(xs []int) int {
	s := 0
	for _, x := range xs {
		s += x
	}
	return s
}

// components of the graph (node ids), largest first.
func components(g *stats.Graph) [][]int64 {
	seen := make([]bool, len(g.IDs))
	var out [][]int64
	for s := range g.IDs {
		if seen[s] {
			continue
		}
		var comp []int64
		stack := []int{s}
		seen[s] = true
		for len(stack) > 0 {
			v := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			comp = append(comp, g.IDs[v])
			for _, nb := range g.Adj[v] {
				if !seen[nb.To] {
					seen[nb.To] = true
					stack = append(stack, nb.To)
				}
			}
		}
		sort.Slice(comp, func(i, j int) bool { return comp[i] < comp[j] })
		out = append(out, comp)
	}
	stats.SortCommunities(out)
	return out
}

func restrict(l map[int64]int, keep map[int64]bool) map[int64]int {
	out := map[int64]int{}
	for id, c := range l {
		if keep[id] {
			out[id] = c
		}
	}
	return out
}

func pairStats(a, b []map[int64]int, same bool, keep map[int64]bool) map[string]any {
	var ari, nmi []float64
	for i := range a {
		for j := range b {
			if same && j <= i {
				continue
			}
			x, y := a[i], b[j]
			if keep != nil {
				x, y = restrict(x, keep), restrict(y, keep)
			}
			ari = append(ari, stats.ARI(x, y))
			nmi = append(nmi, stats.NMI(x, y))
		}
	}
	return map[string]any{"ari": summarize(ari), "nmi": summarize(nmi)}
}

func compareGraph(ctx context.Context, pool *pgxpool.Pool, raw []byte, say func(string)) (any, any, error) {
	var ref pyGraphRef
	if err := json.Unmarshal(raw, &ref); err != nil {
		return nil, nil, err
	}
	seeds := []uint64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	say("graph-communities: Go run, 10 Louvain seeds…")
	res, err := GraphCommunities(ctx, pool, seeds, gaBetweennessK)
	if err != nil {
		return nil, nil, err
	}
	g := res.Graph
	// same input?
	pyW := map[[2]int64]float64{}
	for _, e := range ref.Edges {
		pyW[[2]int64{int64(e[0]), int64(e[1])}] = e[2]
	}
	missing, extra, wdiff := 0, 0, 0
	for _, e := range g.Edges {
		w, ok := pyW[[2]int64{e.A, e.B}]
		switch {
		case !ok:
			extra++
		case w != e.Weight:
			wdiff++
		}
	}
	goE := map[[2]int64]bool{}
	for _, e := range g.Edges {
		goE[[2]int64{e.A, e.B}] = true
	}
	for k := range pyW {
		if !goE[k] {
			missing++
		}
	}
	pyNodes := map[int64]bool{}
	for k := range ref.Nodes {
		id, _ := strconv.ParseInt(k, 10, 64)
		pyNodes[id] = true
	}
	nodeDiff := 0
	for id := range res.Loaded.Nodes {
		if !pyNodes[id] {
			nodeDiff++
		}
	}
	nodeDiff += len(pyNodes) - (len(res.Loaded.Nodes) - nodeDiff)
	pyExcl := map[int64]bool{}
	for _, id := range ref.Excluded {
		pyExcl[id] = true
	}
	exclDiff := 0
	for _, x := range res.Loaded.Excluded {
		if !pyExcl[x["id"].(int64)] {
			exclDiff++
		}
	}
	exclDiff += len(pyExcl) - (len(res.Loaded.Excluded) - exclDiff)

	var pyParts [][][]int64
	var pyMod, pyModGo, goMod []float64
	for s := 0; s < 10; s++ {
		p := ref.Partitions[strconv.Itoa(s)]
		pyParts = append(pyParts, p)
		pyMod = append(pyMod, ref.Modularity[strconv.Itoa(s)])
		pyModGo = append(pyModGo, g.Modularity(p))
	}
	goMod = res.Modularity
	modCheck := 0.0
	for i := range pyMod {
		modCheck = math.Max(modCheck, math.Abs(pyMod[i]-pyModGo[i]))
	}
	pyL := make([]map[int64]int, len(pyParts))
	goL := make([]map[int64]int, len(res.Partitions))
	for i, p := range pyParts {
		pyL[i] = stats.Labels(p)
	}
	for i, p := range res.Partitions {
		goL[i] = stats.Labels(p)
	}
	comps := components(g)
	giant := map[int64]bool{}
	for _, id := range comps[0] {
		giant[id] = true
	}
	var pyCount, goCount []float64
	for _, p := range pyParts {
		pyCount = append(pyCount, float64(len(p)))
	}
	for _, p := range res.Partitions {
		goCount = append(goCount, float64(len(p)))
	}
	// the 20 largest Python (seed 0) communities: best Go match, and best match in the other Python seeds
	var top20 []map[string]any
	nodeName := func(id int64) string { return res.Loaded.Nodes[id].Name }
	for i := 0; i < 20 && i < len(pyParts[0]); i++ {
		c := pyParts[0][i]
		gm := stats.BestMatch(c, res.Partitions[0], goL[0])
		var goAll, pyAll []float64
		for s := 0; s < 10; s++ {
			goAll = append(goAll, stats.BestMatch(c, res.Partitions[s], goL[s]).Jaccard)
			if s > 0 {
				pyAll = append(pyAll, stats.BestMatch(c, pyParts[s], pyL[s]).Jaccard)
			}
		}
		strength := g.Strength()
		top := append([]int64(nil), c...)
		sort.SliceStable(top, func(a, b int) bool { return strength[g.Index[top[a]]] > strength[g.Index[top[b]]] })
		var names []string
		for _, id := range top[:min(6, len(top))] {
			names = append(names, nodeName(id))
		}
		row := map[string]any{"py_index": i, "size": len(c), "top_members": names, "go_seed0_index": gm.Index,
			"go_seed0_size": 0, "go_seed0_jaccard": gm.Jaccard, "go_10seeds_mean_jaccard": summarize(goAll)["mean"],
			"py_other9seeds_mean_jaccard": summarize(pyAll)["mean"]}
		if gm.Index >= 0 {
			row["go_seed0_size"] = len(res.Partitions[0][gm.Index])
		}
		top20 = append(top20, row)
	}
	// stored names on today's Go communities
	named, reused := 0, 0
	var namedRows []map[string]any
	for _, cm := range res.Communities {
		if nb, ok := cm["named_by"]; ok {
			named++
			if cm["name"] != gaUnnamed {
				reused++
			}
			if len(namedRows) < 15 {
				namedRows = append(namedRows, map[string]any{"cid": cm["cid"], "size": cm["size"], "name": cm["name"],
					"named_by": nb})
			}
		}
	}
	// brokers
	pyBr := map[int64]bool{}
	for _, b := range ref.Bridges {
		pyBr[b] = true
	}
	common := 0
	for _, b := range res.Bridges {
		if pyBr[b] {
			common++
		}
	}
	pyTop10 := map[int64]bool{}
	for _, b := range ref.Brokers {
		pyTop10[b] = true
	}
	var goTop10 []string
	common10 := 0
	for _, b := range res.Brokers {
		id := b["id"].(int64)
		goTop10 = append(goTop10, nodeName(id))
		if pyTop10[id] {
			common10++
		}
	}
	var pyTop10Names []string
	for _, b := range ref.Brokers {
		pyTop10Names = append(pyTop10Names, nodeName(b))
	}
	// betweenness rank agreement (top 1% sets) between Python's sampled values and Go's sampled values
	var pb, gb []float64
	for i, id := range g.IDs {
		pb = append(pb, ref.Betweenness[strconv.FormatInt(id, 10)])
		gb = append(gb, res.Betweenness[g.IDs[i]])
	}
	cmp := map[string]any{
		"input": map[string]any{"py_nodes": len(pyNodes), "go_nodes": len(res.Loaded.Nodes), "node_set_diff": nodeDiff,
			"py_graph_edges": len(pyW), "go_graph_edges": len(g.Edges), "edges_missing_in_go": missing,
			"edges_extra_in_go": extra, "edge_weight_diff": wdiff, "py_excluded": len(pyExcl),
			"go_excluded": len(res.Loaded.Excluded), "excluded_set_diff": exclDiff, "graph_nodes": len(g.IDs),
			"components": len(comps), "giant_component": len(comps[0])},
		"modularity": map[string]any{"python": summarize(pyMod), "go": summarize(goMod),
			"go_formula_on_python_partitions_max_abs_diff": modCheck, "gonum_Q_on_go_seed0": g.GonumQ(res.Partitions[0])},
		"communities": map[string]any{"python": summarize(pyCount), "go": summarize(goCount),
			"python_seed0": sizeProfile(pyParts[0]), "go_seed0": sizeProfile(res.Partitions[0])},
		"agreement_all_nodes": map[string]any{"python_vs_python": pairStats(pyL, pyL, true, nil),
			"go_vs_go": pairStats(goL, goL, true, nil), "python_vs_go": pairStats(pyL, goL, false, nil)},
		"agreement_giant_component": map[string]any{"python_vs_python": pairStats(pyL, pyL, true, giant),
			"go_vs_go": pairStats(goL, goL, true, giant), "python_vs_go": pairStats(pyL, goL, false, giant)},
		"stability": map[string]any{"python": ref.Stability, "go": res.Run["stability"]},
		"top20":     top20,
		"names":     map[string]any{"would_be_named": named, "reused_from_stored": reused, "examples": namedRows},
		"brokers": map[string]any{"python_bridges": len(pyBr), "go_bridges": len(res.Bridges), "common": common,
			"python_top10": pyTop10Names, "go_top10": goTop10, "top10_common": common10,
			"betweenness_spearman": stats.Spearman(pb, gb)},
		"seconds": map[string]any{"python_louvain_each": summarize(mapVals(ref.Seconds))["mean"],
			"python_betweenness": ref.BtwSeconds, "go": res.Seconds},
	}
	return res, cmp, nil
}

func mapVals(m map[string]float64) []float64 {
	var out []float64
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// ------------------------------------------------------------------ flaps
type pyFlapRef struct {
	RowIDs       []int64        `json:"row_ids"`
	NPoints      int            `json:"n_points"`
	NCellDays    int            `json:"n_cell_days"`
	NSignificant int            `json:"n_significant"`
	Sensitivity  map[string]int `json:"sensitivity"`
	Flaps        []struct {
		Members   []int64        `json:"members"`
		Expected  float64        `json:"expected"`
		Ratio     float64        `json:"ratio"`
		P         float64        `json:"p"`
		D0        int            `json:"d0"`
		D1        int            `json:"d1"`
		Described map[string]any `json:"described"`
	} `json:"flaps"`
	Seconds map[string]float64 `json:"seconds"`
}

func relDiff(a, b float64) float64 {
	if a == b {
		return 0
	}
	return math.Abs(a-b) / math.Max(math.Abs(a), math.Abs(b))
}

func jsonEq(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	var u, v any
	json.Unmarshal(x, &u)
	json.Unmarshal(y, &v)
	x, _ = json.Marshal(u)
	y, _ = json.Marshal(v)
	return string(x) == string(y)
}

func compareFlaps(ctx context.Context, pool *pgxpool.Pool, raw []byte, say func(string)) (any, any, error) {
	var ref pyFlapRef
	if err := json.Unmarshal(raw, &ref); err != nil {
		return nil, nil, err
	}
	say("flaps: Go run…")
	res, err := Flaps(ctx, pool)
	if err != nil {
		return nil, nil, err
	}
	pyRows := map[int64]bool{}
	for _, id := range ref.RowIDs {
		pyRows[id] = true
	}
	rowDiff := 0
	for _, r := range res.Rows {
		if !pyRows[r.ID] {
			rowDiff++
		}
	}
	rowDiff += len(pyRows) - (len(res.Rows) - rowDiff)
	goParts := make([][]int64, len(res.Scan.Flaps))
	for i, f := range res.Scan.Flaps {
		for _, r := range f.Members {
			goParts[i] = append(goParts[i], r.ID)
		}
	}
	goL := stats.Memberships(goParts)
	exact, near := 0, 0
	var pRel, expRel, latDiff, jac []float64
	fieldsSame := map[string]int{}
	fieldKeys := []string{"start", "end", "days", "place", "places", "country", "n_reports", "n_incidents",
		"n_documents", "sources", "kind", "source_wide", "shapes", "outcomes", "explanations", "typical", "typicality",
		"examples", "coincidences"}
	var diffs []map[string]any
	var examples []map[string]any
	goUsed := map[int]bool{}
	for i, pf := range ref.Flaps {
		m := stats.BestMatchOverlapping(pf.Members, goParts, goL)
		jac = append(jac, m.Jaccard)
		if m.Index < 0 {
			continue
		}
		goUsed[m.Index] = true
		if m.Jaccard == 1 {
			exact++
		} else if m.Jaccard >= 0.5 {
			near++
		}
		gf := res.Scan.Flaps[m.Index]
		gd := res.Described[m.Index]
		if m.Jaccard == 1 {
			pRel = append(pRel, relDiff(pf.P, gf.P))
			expRel = append(expRel, relDiff(pf.Expected, gf.Expected))
			latDiff = append(latDiff, math.Max(math.Abs(pf.Described["lat"].(float64)-gd["lat"].(float64)),
				math.Abs(pf.Described["lon"].(float64)-gd["lon"].(float64))))
			for _, k := range fieldKeys {
				if jsonEq(pf.Described[k], gd[k]) {
					fieldsSame[k]++
				} else if len(diffs) < 40 {
					diffs = append(diffs, map[string]any{"flap": i, "field": k, "python": pf.Described[k], "go": gd[k]})
				}
			}
		}
		if i < 12 || pf.Described["start"] == "1997-03-13" || pf.Described["country"] == "Belgium" {
			examples = append(examples, map[string]any{"py_rank": i, "go_rank": m.Index, "jaccard": m.Jaccard,
				"start": pf.Described["start"], "end": pf.Described["end"], "place": pf.Described["place"],
				"n_reports_py": len(pf.Members), "n_reports_go": len(gf.Members), "p_py": pf.P, "p_go": gf.P,
				"expected_py": pf.Expected, "expected_go": gf.Expected, "kind": gd["kind"], "name": gd["name"],
				"named_by": gd["named_by"]})
		}
	}
	unmatchedGo := 0
	for i := range goParts {
		if !goUsed[i] {
			unmatchedGo++
		}
	}
	named, reused := 0, 0
	for _, d := range res.Described {
		named++
		if d["name"] != gaUnnamed {
			reused++
		}
	}
	cmp := map[string]any{
		"input": map[string]any{"py_rows": len(pyRows), "go_rows": len(res.Rows), "row_set_diff": rowDiff},
		"scan": map[string]any{"py_cell_days": ref.NCellDays, "go_cell_days": res.Scan.NCellDays,
			"py_significant": ref.NSignificant, "go_significant": res.Scan.NSignificant, "py_flaps": len(ref.Flaps),
			"go_flaps": len(res.Scan.Flaps), "py_sensitivity": ref.Sensitivity, "go_sensitivity": res.Sensitivity},
		"matching": map[string]any{"exact_same_reports": exact, "jaccard_0.5_to_1": near,
			"jaccard": summarize(jac), "go_flaps_unmatched": unmatchedGo},
		"exact_matches": map[string]any{"p_rel_diff": summarize(pRel), "expected_rel_diff": summarize(expRel),
			"centre_deg_diff": summarize(latDiff), "fields_identical": fieldsSame},
		"field_diffs": diffs, "examples": examples,
		"names":   map[string]any{"flaps": named, "reused_from_stored": reused},
		"seconds": map[string]any{"python": ref.Seconds, "go": res.Seconds},
	}
	out := map[string]any{"params": res.Scan.Params, "n_points": res.Scan.NPoints, "n_cell_days": res.Scan.NCellDays,
		"n_significant": res.Scan.NSignificant, "sensitivity": res.Sensitivity, "flaps": res.Described}
	for i, d := range res.Described {
		f := res.Scan.Flaps[i]
		d["expected"], d["ratio"], d["p"] = f.Expected, f.Ratio, f.P
		tp := map[string]float64{}
		for k, v := range d["typicality"].(map[int64]float64) {
			tp[strconv.FormatInt(k, 10)] = v
		}
		d["typicality"] = tp
	}
	return out, cmp, nil
}

// ------------------------------------------------------------------ resemblance
type pyResRef struct {
	Docs           map[string]*[3]*string `json:"docs"`
	TrainIDs       []int64                `json:"train_ids"`
	Y              []string               `json:"y"`
	Classes        []string               `json:"classes"`
	Names          []string               `json:"names"`
	Metrics        map[string]any         `json:"metrics"`
	ScoreIDs       []int64                `json:"score_ids"`
	NIter          []int                  `json:"n_iter"`
	OOF            [][]float64            `json:"oof"`
	TrainP         [][]float64            `json:"train_proba"`
	TrainPT        [][]float64            `json:"train_proba_tight"`
	TightVsDefault float64                `json:"default_vs_tight_max_abs"`
	IDF            []float64              `json:"idf"`
	Scored         []struct {
		ID         int64        `json:"id"`
		Kind       string       `json:"kind"`
		Family     string       `json:"family"`
		P          float64      `json:"p"`
		PUnexpl    *float64     `json:"p_unexplained"`
		Stated     string       `json:"stated"`
		Features   []string     `json:"features"`
		Neighbours [][2]float64 `json:"neighbours"`
	} `json:"scored"`
	Rerun   float64            `json:"rerun_max_abs_proba_diff"`
	Seconds map[string]float64 `json:"seconds"`
}

func compareResemblance(ctx context.Context, pool *pgxpool.Pool, raw []byte, say func(string)) (any, any, error) {
	var ref pyResRef
	if err := json.Unmarshal(raw, &ref); err != nil {
		return nil, nil, err
	}
	rows, err := rsLoad(ctx, pool)
	if err != nil {
		return nil, nil, err
	}
	goDocs := RsDocs(rows)
	pyDocs := map[int64]RsDoc{}
	for k, v := range ref.Docs {
		id, _ := strconv.ParseInt(k, 10, 64)
		if v == nil {
			pyDocs[id] = RsDoc{}
			continue
		}
		d := RsDoc{OK: true}
		if v[0] != nil {
			d.Words = *v[0]
		}
		if v[1] != nil {
			d.Fields = *v[1]
		}
		if v[2] != nil {
			d.Label = *v[2]
		}
		pyDocs[id] = d
	}
	// document parity
	par := map[string]int{"rows_python": len(pyDocs), "rows_go": len(goDocs)}
	var docDiffs []map[string]any
	for id, p := range pyDocs {
		g, ok := goDocs[id]
		switch {
		case !ok:
			par["missing_in_go"]++
			continue
		case p.OK != g.OK:
			par["describable_differs"]++
		case !p.OK:
			par["both_not_describable"]++
		default:
			par["both_describable"]++
			if p.Words == g.Words {
				par["words_identical"]++
			} else if len(docDiffs) < 25 {
				docDiffs = append(docDiffs, map[string]any{"id": id, "what": "words", "python": p.Words, "go": g.Words})
			}
			if p.Fields == g.Fields {
				par["fields_identical"]++
			} else if len(docDiffs) < 25 {
				docDiffs = append(docDiffs, map[string]any{"id": id, "what": "fields", "python": p.Fields, "go": g.Fields})
			}
		}
		if !p.OK || !g.OK {
			continue // the dump keeps a label only for describable rows
		}
		if p.Label == g.Label {
			par["label_identical"]++
		} else if len(docDiffs) < 25 {
			docDiffs = append(docDiffs, map[string]any{"id": id, "what": "label", "python": p.Label, "go": g.Label})
		}
	}
	out := map[string]any{}
	cmp := map[string]any{"documents": par, "document_diffs": docDiffs,
		"python": map[string]any{"n_iter": ref.NIter, "rerun_max_abs_proba_diff": ref.Rerun, "seconds": ref.Seconds,
			"metrics_all": ref.Metrics["grouped_cv"].(map[string]any)["all"]}}
	for _, mode := range []string{"python_documents", "go_documents"} {
		docs := goDocs
		if mode == "python_documents" {
			docs = pyDocs
		}
		say("resemblance: Go model on " + mode + "…")
		t := time.Now()
		m, err := RsTrain(rows, docs, say)
		if err != nil {
			return nil, nil, err
		}
		sc, err := RsScore(m)
		if err != nil {
			return nil, nil, err
		}
		secs := time.Since(t).Seconds()
		c := rsCompare(&ref, m, sc)
		c["seconds"] = map[string]float64{"train": m.Seconds, "train_and_score": secs}
		c["go_iterations"] = map[string]any{"folds": m.FoldIters, "final": m.Model.Iter, "status": m.Model.Status}
		cmp[mode] = c
		if mode == "go_documents" {
			out = map[string]any{"classes": m.Classes, "n_train": len(m.Train), "n_features": len(m.Names),
				"metrics": m.Metrics, "importances": m.Importances, "merged_into_other": m.Merged, "scored": sc}
		}
	}
	return out, cmp, nil
}

func rsCompare(ref *pyResRef, m *RsModel, sc []RsScored) map[string]any {
	c := map[string]any{}
	// vocabulary and classes
	pyNames := map[string]bool{}
	for _, n := range ref.Names {
		pyNames[n] = true
	}
	commonNames := 0
	for _, n := range m.Names {
		if pyNames[n] {
			commonNames++
		}
	}
	c["features"] = map[string]any{"python": len(ref.Names), "go": len(m.Names), "common": commonNames,
		"identical_order": jsonEq(ref.Names, m.Names)}
	c["classes_identical"] = jsonEq(ref.Classes, m.Classes)
	c["train_set_identical"] = len(ref.TrainIDs) == len(m.Train)
	if len(ref.TrainIDs) == len(m.Train) {
		for i, it := range m.Train {
			if it.row.ID != ref.TrainIDs[i] || m.Y[i] != ref.Y[i] {
				c["train_set_identical"] = false
				break
			}
		}
	}
	// probabilities of the final model and out-of-fold, on the training rows (only when the rows line up)
	if c["train_set_identical"] == true && c["classes_identical"] == true && c["features"].(map[string]any)["identical_order"] == true {
		P := m.Model.Proba(m.X)
		var mx, mo float64
		agreeArg := 0
		for i := range P {
			ap, ag := 0, 0
			for k := range P[i] {
				mx = math.Max(mx, math.Abs(P[i][k]-ref.TrainP[i][k]))
				mo = math.Max(mo, math.Abs(m.OOF[i][k]-ref.OOF[i][k]))
				if P[i][k] > P[i][ap] {
					ap = k
				}
				if ref.TrainP[i][k] > ref.TrainP[i][ag] {
					ag = k
				}
			}
			if ap == ag {
				agreeArg++
			}
		}
		if len(ref.TrainPT) == len(P) {
			mt := 0.0
			for i := range P {
				for k := range P[i] {
					mt = math.Max(mt, math.Abs(P[i][k]-ref.TrainPT[i][k]))
				}
			}
			c["final_model_max_abs_proba_diff_vs_sklearn_tol_1e-8"] = mt
			c["sklearn_default_vs_tol_1e-8_max_abs_proba_diff"] = ref.TightVsDefault
		}
		c["final_model_max_abs_proba_diff"] = mx
		c["oof_max_abs_proba_diff"] = mo
		c["final_model_argmax_agreement"] = float64(agreeArg) / float64(len(P))
	}
	c["metrics_all"] = m.Metrics["grouped_cv"].(map[string]any)["all"]
	// scored lists
	type key struct {
		id   int64
		kind string
	}
	goBy := map[key]RsScored{}
	for _, s := range sc {
		goBy[key{s.ID, s.Kind}] = s
	}
	for _, kind := range []string{"resembles", "mislabel"} {
		n, both, famSame := 0, 0, 0
		var pp, gp, pDiff, ov []float64
		famLists := map[string][][2]float64{} // family -> (py p, go p) for items both put there
		for _, s := range ref.Scored {
			if s.Kind != kind {
				continue
			}
			n++
			g, ok := goBy[key{s.ID, kind}]
			if !ok {
				continue
			}
			both++
			if g.Family == s.Family {
				famSame++
				famLists[s.Family] = append(famLists[s.Family], [2]float64{s.P, g.P})
			}
			pp = append(pp, s.P)
			gp = append(gp, g.P)
			pDiff = append(pDiff, math.Abs(s.P-g.P))
			if kind == "resembles" && len(s.Neighbours) > 0 {
				py := map[int64]bool{}
				for _, nb := range s.Neighbours {
					py[int64(nb[0])] = true
				}
				hit := 0
				for _, nb := range g.Neighbours {
					if py[nb[0].(int64)] {
						hit++
					}
				}
				ov = append(ov, float64(hit)/float64(len(s.Neighbours)))
			}
		}
		goN := 0
		for _, s := range sc {
			if s.Kind == kind {
				goN++
			}
		}
		perFam := map[string]any{}
		for fam, l := range famLists {
			a, b := make([]float64, len(l)), make([]float64, len(l))
			for i, x := range l {
				a[i], b[i] = x[0], x[1]
			}
			perFam[fam] = map[string]any{"n": len(l), "spearman_p": stats.Spearman(a, b), "top50_overlap": topOverlap(a, b, 50)}
		}
		k := map[string]any{"python": n, "go": goN, "in_both": both, "same_family": famSame,
			"p_abs_diff": summarize(pDiff), "p_spearman": stats.Spearman(pp, gp), "per_family": perFam}
		if kind == "resembles" {
			k["neighbours_overlap_at_3"] = summarize(ov)
		}
		c[kind] = k
	}
	return c
}

// topOverlap is |top-k by a ∩ top-k by b| / k over the same items.
func topOverlap(a, b []float64, k int) float64 {
	k = min(k, len(a))
	if k == 0 {
		return math.NaN()
	}
	top := func(x []float64) map[int]bool {
		idx := argsortDesc(x)
		m := map[int]bool{}
		for _, i := range idx[:k] {
			m[i] = true
		}
		return m
	}
	ta, tb := top(a), top(b)
	n := 0
	for i := range ta {
		if tb[i] {
			n++
		}
	}
	return float64(n) / float64(k)
}

// cleanNaN replaces NaN (a rank correlation over fewer than two items) by null, which JSON can hold.
func cleanNaN(v any) any {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = cleanNaN(e)
		}
		return out
	case map[string]float64:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = cleanNaN(e)
		}
		return out
	case []map[string]any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cleanNaN(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cleanNaN(e)
		}
		return out
	}
	return v
}
