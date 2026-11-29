package clijobs

// resemblance in Go (dixie/resemblance.py), for comparison only: not registered as a command. Resemblance
// trains, evaluates and scores as build() does, and returns the would-be rows; nothing is written and no model
// file is saved. There is no model call in this job.

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/stats"
)

const (
	rsMinClass      = 25
	rsMislabelP     = 0.15
	rsMislabelOther = 0.5
)

const rsSQL = `
SELECT s.id, s.summary, s.shape, s.color, s.time_of_day, s.duration, s.object_count, s.sensors, s.outcome,
       s.explanation, s.country, s.year, s.date, s.location, s.document_id, s.page_idx,
       coalesce(c.name, '(no collection)') AS coll,
       k.data->>'basis' AS sky_basis, k.data->>'sun_alt' AS sun_alt, k.data->'bodies' AS sky_bodies,
       k.data->'moon' AS sky_moon, k.data->'showers' AS sky_showers, k.data->'launches' AS sky_launches,
       k.data->'fireballs' AS ctx_fb, k.data->'radiosondes' AS ctx_rs, k.data->'weather' AS ctx_wx,
       (SELECT min(es.event_id) FROM event_sightings es WHERE es.sighting_id = s.id) AS event_id
FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
LEFT JOIN sky_checks k ON k.sighting_id = s.id
WHERE s.review IS DISTINCT FROM 'dropped' AND s.outcome IS NOT NULL ORDER BY s.id`

func rsLoad(ctx context.Context, pool *pgxpool.Pool) ([]*ftRow, error) {
	rs, err := pool.Query(ctx, rsSQL)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []*ftRow
	for rs.Next() {
		r := &ftRow{}
		if err := rs.Scan(&r.ID, &r.Summary, &r.Shape, &r.Color, &r.TimeOfDay, &r.Duration, &r.ObjectCount, &r.Sensors,
			&r.Outcome, &r.Explanation, &r.Country, &r.Year, &r.Date, &r.Location, &r.DocumentID, &r.PageIdx, &r.Coll,
			&r.SkyBasis, &r.SunAlt, &r.SkyBodies, &r.SkyMoon, &r.SkyShowers, &r.SkyLaunches, &r.CtxFB, &r.CtxRS,
			&r.CtxWX, &r.EventID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// RsDoc is one report's document: words, field tokens and label ("" = None); OK false = not describable.
type RsDoc struct {
	Words, Fields, Label string
	OK                   bool
}

// RsDocs computes every row's document with the Go features.
func RsDocs(rows []*ftRow) map[int64]RsDoc {
	out := make(map[int64]RsDoc, len(rows))
	for _, r := range rows {
		w, f, ok := rsDocument(r)
		out[r.ID] = RsDoc{w, f, rsLabel(r), ok}
	}
	return out
}

type rsItem struct {
	row   *ftRow
	words string
	field string
	label string
}

// RsModel is the trained model and what score() needs.
type RsModel struct {
	Words, Fields *stats.Vectorizer
	Names         []string
	Classes       []string
	Model         *stats.LogReg
	X             *stats.CSR
	Y             []string
	Train         []rsItem
	Score         []rsItem
	OOF           [][]float64
	Metrics       map[string]any
	Importances   map[string]any
	Merged        []string
	Seconds       float64
	FoldIters     []int
}

func rsVectorise(items []rsItem, words, fields *stats.Vectorizer) (*stats.CSR, *stats.Vectorizer, *stats.Vectorizer, []string, error) {
	wd := make([]string, len(items))
	fd := make([]string, len(items))
	for i, it := range items {
		wd[i], fd[i] = it.words, it.field
	}
	var W, F *stats.CSR
	if words == nil {
		minDF := min(3, max(1, len(items)/100))
		words = stats.NewTfidf(`[a-z][a-z'-]+`, minDF, 0.5, 20000, 2)
		var err error
		if W, err = words.FitTransform(wd); err != nil {
			return nil, nil, nil, nil, err
		}
		fields = stats.NewBinaryCounts(`[a-z0-9_]+`)
		if F, err = fields.FitTransform(fd); err != nil {
			fields, F = nil, nil
		}
	} else {
		W = words.Transform(wd)
		if fields != nil {
			F = fields.Transform(fd)
		}
	}
	X := W
	if F != nil {
		X = stats.HStack(W, F.NormalizeRows())
	}
	names := make([]string, 0, X.Cols)
	for _, t := range words.Vocab {
		names = append(names, "w:"+t)
	}
	if fields != nil {
		for _, t := range fields.Vocab {
			names = append(names, "f:"+t)
		}
	}
	return X, words, fields, names, nil
}

func rsGroups(items []rsItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		if it.row.EventID != nil && *it.row.EventID != 0 {
			out[i] = fmt.Sprintf("e%d", *it.row.EventID)
		} else {
			out[i] = fmt.Sprintf("s%d", it.row.ID)
		}
	}
	return out
}

func r3(x float64) float64 { return pyRound(x, 3) }

func classIdx(classes []string) map[string]int {
	m := map[string]int{}
	for i, c := range classes {
		m[c] = i
	}
	return m
}

// rsFitPredict fits on rows tr and predicts rows te, the columns laid out in classes order (missing classes 0).
func rsFitPredict(X *stats.CSR, y []string, tr, te []int, classes []string) ([][]float64, int, error) {
	ytr := make([]string, len(tr))
	for i, j := range tr {
		ytr[i] = y[j]
	}
	m := stats.NewLogReg(1)
	if err := m.Fit(X.SelectRows(tr), ytr); err != nil {
		return nil, 0, err
	}
	p := m.Proba(X.SelectRows(te))
	ci := classIdx(classes)
	out := make([][]float64, len(te))
	for i := range te {
		row := make([]float64, len(classes))
		for k, c := range m.Classes {
			row[ci[c]] = p[i][k]
		}
		out[i] = row
	}
	return out, m.Iter, nil
}

func rsBlock(mask []bool, y []string, probs [][]float64, classes []string) map[string]any {
	var yt, pred []string
	var pp [][]float64
	for i, m := range mask {
		if m {
			yt = append(yt, y[i])
			pp = append(pp, probs[i])
		}
	}
	n := len(yt)
	if n == 0 {
		return map[string]any{"n": 0}
	}
	correct := 0
	for i, p := range pp {
		best := 0
		for k := range p {
			if p[k] > p[best] {
				best = k
			}
		}
		pred = append(pred, classes[best])
		if pred[i] == yt[i] {
			correct++
		}
	}
	cnt := map[string]int{}
	for _, l := range yt {
		cnt[l]++
	}
	out := map[string]any{"n": n, "accuracy": r3(float64(correct) / float64(n)), "macro_f1": r3(stats.MacroF1(yt, pred)),
		"classes": cnt}
	ui := -1
	for k, c := range classes {
		if c == "unexplained" {
			ui = k
		}
	}
	if ui >= 0 {
		isExpl := make([]bool, n)
		pExpl := make([]float64, n)
		br, pos := 0.0, 0
		for i := range yt {
			isExpl[i] = yt[i] != "unexplained"
			pExpl[i] = 1 - pp[i][ui]
			t := 0.0
			if isExpl[i] {
				t = 1
				pos++
			}
			br += (pExpl[i] - t) * (pExpl[i] - t)
		}
		out["brier_explained"] = r3(br / float64(n))
		if pos > 0 && pos < n {
			out["auc_explained_vs_unexplained"] = r3(stats.AUC(isExpl, pExpl))
		}
	}
	return out
}

// RsTrain is resemblance.train on these rows; docs gives each row's document (Go's or, for the comparison,
// Python's own).
func RsTrain(rows []*ftRow, docs map[int64]RsDoc, say func(string)) (*RsModel, error) {
	t0 := time.Now()
	var train, score []rsItem
	for _, r := range rows {
		d := docs[r.ID]
		if !d.OK {
			continue
		}
		v := fcVerdict(fcOutcomeNorm(r.Outcome))
		if d.Label != "" {
			train = append(train, rsItem{r, d.Words, d.Fields, d.Label})
		}
		if v == "unexplained" || v == "insufficient data" {
			score = append(score, rsItem{r, d.Words, d.Fields, ""})
		}
	}
	counts := map[string]int{}
	for _, it := range train {
		counts[it.label]++
	}
	merged := map[string]bool{}
	for l, n := range counts {
		if n < rsMinClass && l != "unexplained" && l != "other" {
			merged[l] = true
		}
	}
	for i := range train {
		if merged[train[i].label] {
			train[i].label = "other"
		}
	}
	distinct := map[string]bool{}
	for _, it := range train {
		distinct[it.label] = true
	}
	if len(train) < 50 || len(distinct) < 2 {
		return nil, fmt.Errorf("only %d adjudicated report(s) with a description: too few to train on", len(train))
	}
	X, wv, fv, names, err := rsVectorise(train, nil, nil)
	if err != nil {
		return nil, err
	}
	y := make([]string, len(train))
	cs := map[string]bool{}
	for i, it := range train {
		y[i] = it.label
		cs[it.label] = true
	}
	classes := sortedKeys(cs)
	m := &RsModel{Words: wv, Fields: fv, Names: names, Classes: classes, X: X, Y: y, Train: train, Score: score,
		Merged: sortedKeys(merged)}
	if say != nil {
		say(fmt.Sprintf("training on %d reports, %d features, %d classes", len(train), X.Cols, len(classes)))
	}
	// out-of-fold, folds grouped by incident
	groups := rsGroups(train)
	ng := map[string]bool{}
	for _, g := range groups {
		ng[g] = true
	}
	k := max(2, min(5, len(ng)))
	folds := stats.GroupKFold(groups, k)
	oof := make([][]float64, len(y))
	for i := range oof {
		oof[i] = make([]float64, len(classes))
	}
	for f, te := range folds {
		inTe := map[int]bool{}
		for _, i := range te {
			inTe[i] = true
		}
		var tr []int
		for i := range y {
			if !inTe[i] {
				tr = append(tr, i)
			}
		}
		p, it, err := rsFitPredict(X, y, tr, te, classes)
		if err != nil {
			return nil, err
		}
		m.FoldIters = append(m.FoldIters, it)
		for i, j := range te {
			oof[j] = p[i]
		}
		if say != nil {
			say(fmt.Sprintf("  fold %d/%d: %d iterations", f+1, k, it))
		}
	}
	m.OOF = oof
	src := make([]string, len(train))
	srcSet := map[string]bool{}
	for i, it := range train {
		src[i] = fcSourceGroup(it.row.Coll)
		srcSet[src[i]] = true
	}
	all := make([]bool, len(y))
	for i := range all {
		all[i] = true
	}
	bySource := map[string]any{}
	for _, s := range sortedKeys(srcSet) {
		mask := make([]bool, len(y))
		for i := range y {
			mask[i] = src[i] == s
		}
		bySource[s] = rsBlock(mask, y, oof, classes)
	}
	metrics := map[string]any{"grouped_cv": map[string]any{"folds": k, "all": rsBlock(all, y, oof, classes),
		"by_source": bySource}}
	loso := map[string]any{}
	for _, s := range sortedKeys(srcSet) {
		var tr, te []int
		trLabels := map[string]bool{}
		for i := range y {
			if src[i] == s {
				te = append(te, i)
			} else {
				tr = append(tr, i)
				trLabels[y[i]] = true
			}
		}
		if len(te) < 20 || len(trLabels) < 2 {
			continue
		}
		p, _, err := rsFitPredict(X, y, tr, te, classes)
		if err != nil {
			return nil, err
		}
		full := make([][]float64, len(y))
		mask := make([]bool, len(y))
		for i := range full {
			full[i] = make([]float64, len(classes))
		}
		for i, j := range te {
			full[j] = p[i]
			mask[j] = true
		}
		loso[s] = rsBlock(mask, y, full, classes)
	}
	metrics["leave_one_source_out"] = loso
	ui := classIdx(classes)["unexplained"]
	if _, ok := classIdx(classes)["unexplained"]; ok {
		var bins []map[string]any
		for b := 0; b < 10; b++ {
			lo := float64(b) / 10
			hi := lo + 0.1
			if b == 9 {
				hi += 1e-9
			}
			n, sp, so := 0, 0.0, 0.0
			for i := range y {
				pe := 1 - oof[i][ui]
				if pe >= lo && pe < hi {
					n++
					sp += pe
					if y[i] != "unexplained" {
						so++
					}
				}
			}
			if n > 0 {
				bins = append(bins, map[string]any{"from": pyRound(lo, 1), "n": n, "predicted": r3(sp / float64(n)),
					"observed": r3(so / float64(n))})
			}
		}
		metrics["calibration"] = bins
	}
	m.Metrics = metrics
	m.Model = stats.NewLogReg(1)
	if err := m.Model.Fit(X, y); err != nil {
		return nil, err
	}
	imp := map[string]any{}
	for ci, c := range m.Model.Classes {
		coef := m.Model.Coef[ci]
		idx := argsortDesc(coef)
		var l []map[string]any
		for _, j := range idx[:min(10, len(idx))] {
			if coef[j] > 0 {
				l = append(l, map[string]any{"feature": names[j], "weight": r3(coef[j])})
			}
		}
		imp[c] = l
	}
	m.Importances = imp
	m.Seconds = time.Since(t0).Seconds()
	return m, nil
}

func argsortDesc(x []float64) []int {
	idx := make([]int, len(x))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return x[idx[a]] > x[idx[b]] })
	return idx
}

// RsScored is one would-be resemblance_scores row (top features and neighbours by id).
type RsScored struct {
	ID         int64    `json:"id"`
	Kind       string   `json:"kind"`
	Family     string   `json:"family"`
	P          float64  `json:"p"`
	PUnexpl    *float64 `json:"p_unexplained"`
	Stated     string   `json:"stated"`
	Features   []string `json:"features"`
	Neighbours [][2]any `json:"neighbours"`
}

// colIndex is a sparse matrix by column, for row-against-all similarities.
type colIndex struct {
	rows [][]int
	vals [][]float64
	n    int
}

func newColIndex(m *stats.CSR) *colIndex {
	ci := &colIndex{rows: make([][]int, m.Cols), vals: make([][]float64, m.Cols), n: m.Rows}
	for i := 0; i < m.Rows; i++ {
		ind, val := m.Row(i)
		for p, j := range ind {
			ci.rows[j] = append(ci.rows[j], i)
			ci.vals[j] = append(ci.vals[j], val[p])
		}
	}
	return ci
}

func (ci *colIndex) sims(m *stats.CSR, i int, out []float64) {
	for k := range out {
		out[k] = 0
	}
	ind, val := m.Row(i)
	for p, j := range ind {
		for q, r := range ci.rows[j] {
			out[r] += val[p] * ci.vals[j][q]
		}
	}
}

func (m *RsModel) contrib(X *stats.CSR, i int, fam string) []string {
	ci := classIdx(m.Model.Classes)
	w := m.Model.Coef[ci[fam]]
	var wu []float64
	if u, ok := ci["unexplained"]; ok {
		wu = m.Model.Coef[u]
	}
	ind, val := X.Row(i)
	type jc struct {
		j int
		c float64
	}
	var cs []jc
	for p, j := range ind {
		c := w[j]
		if wu != nil {
			c -= wu[j]
		}
		c *= val[p]
		if c > 0 {
			cs = append(cs, jc{j, c})
		}
	}
	sort.SliceStable(cs, func(a, b int) bool { return cs[a].c > cs[b].c || cs[a].c == cs[b].c && cs[a].j < cs[b].j })
	var out []string
	for _, x := range cs[:min(5, len(cs))] {
		out = append(out, m.Names[x.j])
	}
	return out
}

func neighbours(sim []float64, ids []int64, labels []string, fam string, n int, skip int64) [][2]any {
	idx := make([]int, len(sim))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return sim[idx[a]] > sim[idx[b]] })
	var out [][2]any
	for _, j := range idx {
		if fam != "" && labels[j] != fam {
			continue
		}
		if ids[j] == skip {
			continue
		}
		out = append(out, [2]any{ids[j], pyRound(sim[j], 3)})
		if len(out) >= n {
			break
		}
	}
	return out
}

// RsScore is resemblance.score.
func RsScore(m *RsModel) ([]RsScored, error) {
	classes := m.Classes
	ci := classIdx(classes)
	ui, hasU := ci["unexplained"]
	var expl []string
	for _, c := range classes {
		if c != "unexplained" {
			expl = append(expl, c)
		}
	}
	trainIdx := map[int64]int{}
	for i, it := range m.Train {
		trainIdx[it.row.ID] = i
	}
	Xs, _, _, _, err := rsVectorise(m.Score, m.Words, m.Fields)
	if err != nil {
		return nil, err
	}
	pm := m.Model.Proba(Xs)
	mci := classIdx(m.Model.Classes)
	P := make([][]float64, len(m.Score))
	for i := range P {
		P[i] = make([]float64, len(classes))
		if j, ok := trainIdx[m.Score[i].row.ID]; ok {
			copy(P[i], m.OOF[j])
			continue
		}
		for _, c := range classes {
			if k, ok := mci[c]; ok {
				P[i][ci[c]] = pm[i][k]
			}
		}
	}
	// explained training rows, normalised, for the neighbours
	var eIdx []int
	for i, l := range m.Y {
		if l != "unexplained" {
			eIdx = append(eIdx, i)
		}
	}
	E := m.X.SelectRows(eIdx).NormalizeRows()
	eIDs := make([]int64, len(eIdx))
	eLabels := make([]string, len(eIdx))
	for k, i := range eIdx {
		eIDs[k], eLabels[k] = m.Train[i].row.ID, m.Y[i]
	}
	cols := newColIndex(E)
	sim := make([]float64, len(eIdx))
	Sn := Xs.NormalizeRows()
	var out []RsScored
	for i, it := range m.Score {
		p := P[i]
		best := expl[0]
		for _, c := range expl[1:] {
			if p[ci[c]] > p[ci[best]] {
				best = c
			}
		}
		cols.sims(Sn, i, sim)
		stated := rsLabelOf(it.row)
		s := RsScored{ID: it.row.ID, Kind: "resembles", Family: best, P: p[ci[best]], Stated: stated,
			Features: m.contrib(Xs, i, best), Neighbours: neighbours(sim, eIDs, eLabels, best, 3, -1)}
		if hasU {
			v := p[ui]
			s.PUnexpl = &v
		}
		out = append(out, s)
	}
	Xn := m.X.NormalizeRows()
	for j, it := range m.Train {
		stated := m.Y[j]
		if stated == "unexplained" {
			continue
		}
		o := m.OOF[j]
		ps := o[ci[stated]]
		other := ""
		for _, c := range classes {
			if c != stated && (other == "" || o[ci[c]] > o[ci[other]]) {
				other = c
			}
		}
		po := o[ci[other]]
		if ps < rsMislabelP && po > rsMislabelOther {
			cols.sims(Xn, j, sim)
			fam := other
			var feats []string
			if other == "unexplained" {
				fam = ""
			} else {
				feats = m.contrib(m.X, j, other)
			}
			nb := neighbours(sim, eIDs, eLabels, fam, 4, it.row.ID)
			if len(nb) > 3 {
				nb = nb[:3]
			}
			s := RsScored{ID: it.row.ID, Kind: "mislabel", Family: other, P: po, Stated: stated, Features: feats,
				Neighbours: nb}
			if hasU {
				v := o[ui]
				s.PUnexpl = &v
			}
			out = append(out, s)
		}
	}
	return out, nil
}

func rsLabelOf(r *ftRow) string {
	if l := rsLabel(r); l != "" {
		return l
	}
	return "insufficient data"
}

// Resemblance loads, trains and scores (docs: nil = the Go features).
func Resemblance(ctx context.Context, pool *pgxpool.Pool, docs map[int64]RsDoc, say func(string)) (*RsModel, []RsScored, []*ftRow, error) {
	rows, err := rsLoad(ctx, pool)
	if err != nil {
		return nil, nil, nil, err
	}
	if docs == nil {
		docs = RsDocs(rows)
	}
	m, err := RsTrain(rows, docs, say)
	if err != nil {
		return nil, nil, nil, err
	}
	sc, err := RsScore(m)
	return m, sc, rows, err
}
