package clijobs

// resemblance (dixie/resemblance.py, cli.job_resemblance): which unexplained reports resemble explained ones, a
// ranked review list. The features, labels and folds are Python's exactly; the multinomial logistic regression
// converges tighter than sklearn's default, so probabilities agree within sklearn's own tolerance
// (docs/stats-comparison.md). --train stores the run and its scores as build() does (resemblance_runs,
// resemblance_scores) and saves the fitted model as JSON (rsModelPath, next to Python's pickle); --score
// rescores new reports from that file as rescore() does from the pickle. No model is called.

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/stats"
)

const (
	rsModelVersion  = "lr-1"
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
	Sizes         map[string]map[string]int // source group -> label -> training reports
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

// rsPrepare is resemblance.prepare: the training rows (adjudicated, with a usable label and a document; classes
// under 25 merged into "other"), the rows to score (unexplained or insufficient data), and the merged classes.
func rsPrepare(rows []*ftRow, docs map[int64]RsDoc) (train, score []rsItem, merged map[string]bool) {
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
	merged = map[string]bool{}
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
	return train, score, merged
}

// RsTrain is resemblance.train on these rows; docs gives each row's document.
func RsTrain(rows []*ftRow, docs map[int64]RsDoc) (*RsModel, error) {
	t0 := time.Now()
	train, score, merged := rsPrepare(rows, docs)
	distinct := map[string]bool{}
	for _, it := range train {
		distinct[it.label] = true
	}
	if len(train) < 50 || len(distinct) < 2 {
		return nil, valueError("only %d adjudicated report(s) with a description: too few to train on", len(train))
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
	for _, te := range folds {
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
			lo := float64(b) * 0.1 // np.arange(0, 1, 0.1)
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
		l := []map[string]any{}
		for _, j := range idx[:min(10, len(idx))] {
			if coef[j] > 0 {
				l = append(l, map[string]any{"feature": names[j], "label": rsReadable(names[j]), "weight": r3(coef[j])})
			}
		}
		imp[c] = l
	}
	m.Importances = imp
	m.Sizes = map[string]map[string]int{}
	for _, it := range train {
		g := fcSourceGroup(it.row.Coll)
		if m.Sizes[g] == nil {
			m.Sizes[g] = map[string]int{}
		}
		m.Sizes[g][it.label]++
	}
	m.Seconds = pyRound(time.Since(t0).Seconds(), 1)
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

// RsScored is one resemblance_scores row.
type RsScored struct {
	ID         int64
	Kind       string
	Family     string
	P          float64
	PUnexpl    *float64
	Stated     string
	Features   []map[string]any // {"feature", "label", "push"}
	Neighbours []map[string]any // {"id", "family", "similarity", "date", "place", ...}
	nbIDs      []int64
}

var rsReadablePrefixes = [][2]string{{"shape_", "shape: "}, {"part_", "part of day: "}, {"dur_", "duration: "},
	{"obj_", "objects: "}, {"sensor_", "sensor: "}, {"sky_", "sky: "}, {"ctx_", "context: "}, {"country_", "country: "},
	{"dec_", "decade: "}, {"src_", "source: "}}

// rsReadable is resemblance.readable: a feature name as the page shows it.
func rsReadable(feature string) string {
	if w, ok := strings.CutPrefix(feature, "w:"); ok {
		return `word "` + w + `"`
	}
	f := strings.TrimPrefix(feature, "f:")
	for _, p := range rsReadablePrefixes {
		if rest, ok := strings.CutPrefix(f, p[0]); ok {
			return p[1] + strings.ReplaceAll(rest, "_", " ")
		}
	}
	return f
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

// rsContrib is resemblance._contrib: the features that push row i of X toward fam rather than toward
// "unexplained", strongest first (at most 5).
func rsContrib(model *stats.LogReg, names []string, X *stats.CSR, i int, fam string) []map[string]any {
	ci := classIdx(model.Classes)
	w := model.Coef[ci[fam]]
	var wu []float64
	if u, ok := ci["unexplained"]; ok {
		wu = model.Coef[u]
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
	out := []map[string]any{}
	for _, x := range cs[:min(5, len(cs))] {
		out = append(out, map[string]any{"feature": names[x.j], "label": rsReadable(names[x.j]), "push": PyFloat(r3(x.c))})
	}
	return out
}

// rsNeighbour is one entry of resemblance._neighbours.
func rsNeighbour(r *ftRow, fam string, sim float64) map[string]any {
	var date, place, expl, page any
	switch {
	case sv(r.Date) != "":
		date = *r.Date
	case r.Year != nil && *r.Year != 0:
		date = strconv.FormatInt(*r.Year, 10)
	}
	var ps []string
	for _, x := range []*string{r.Location, r.Country} {
		if sv(x) != "" {
			ps = append(ps, *x)
		}
	}
	if len(ps) > 0 {
		place = strings.Join(ps, ", ")
	}
	if r.Explanation != nil {
		expl = *r.Explanation
	}
	if r.PageIdx != nil {
		page = *r.PageIdx
	}
	return map[string]any{"id": r.ID, "family": fam, "similarity": PyFloat(r3(sim)), "date": date, "place": place,
		"coll": r.Coll, "explanation": expl, "summary": Trunc(sv(r.Summary), 240), "document_id": r.DocumentID,
		"page_idx": page}
}

// rsNeighbours is resemblance._neighbours: the n most similar explained training reports (of family fam, unless
// fam is ""), leaving out the report itself (skip; Python takes n+1 and drops it). Equal similarities keep their
// training order (numpy's argsort leaves them in no particular order).
func rsNeighbours(sim []float64, rows []*ftRow, labels []string, fam string, n int, skip int64) ([]map[string]any, []int64) {
	idx := make([]int, len(sim))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return sim[idx[a]] > sim[idx[b]] })
	out, ids := []map[string]any{}, []int64{}
	for _, j := range idx {
		if fam != "" && labels[j] != fam {
			continue
		}
		if rows[j].ID == skip {
			continue
		}
		out = append(out, rsNeighbour(rows[j], labels[j], sim[j]))
		ids = append(ids, rows[j].ID)
		if len(out) >= n {
			break
		}
	}
	return out, ids
}

// RsScore is resemblance.score: the unexplained / insufficient-data reports (out-of-fold for those in training),
// then the explained reports that look unlike their stated family (possible mislabels).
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
	P := rsProba(m.Model, Xs, classes)
	for i := range P { // in the training set: the out-of-fold answer instead
		if j, ok := trainIdx[m.Score[i].row.ID]; ok {
			copy(P[i], m.OOF[j])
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
	eRows := make([]*ftRow, len(eIdx))
	eLabels := make([]string, len(eIdx))
	for k, i := range eIdx {
		eRows[k], eLabels[k] = m.Train[i].row, m.Y[i]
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
		s := RsScored{ID: it.row.ID, Kind: "resembles", Family: best, P: p[ci[best]], Stated: rsLabelOf(it.row),
			Features: rsContrib(m.Model, m.Names, Xs, i, best)}
		s.Neighbours, s.nbIDs = rsNeighbours(sim, eRows, eLabels, best, 3, -1)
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
			feats := []map[string]any{}
			if other == "unexplained" {
				fam = ""
			} else {
				feats = rsContrib(m.Model, m.Names, m.X, j, other)
			}
			s := RsScored{ID: it.row.ID, Kind: "mislabel", Family: other, P: po, Stated: stated, Features: feats}
			s.Neighbours, s.nbIDs = rsNeighbours(sim, eRows, eLabels, fam, 3, it.row.ID)
			if hasU {
				v := o[ui]
				s.PUnexpl = &v
			}
			out = append(out, s)
		}
	}
	return out, nil
}

// rsProba is model.predict_proba laid out in classes' order (a class the model lacks gets 0).
func rsProba(model *stats.LogReg, X *stats.CSR, classes []string) [][]float64 {
	pm := model.Proba(X)
	ci, mci := classIdx(classes), classIdx(model.Classes)
	P := make([][]float64, X.Rows)
	for i := range P {
		P[i] = make([]float64, len(classes))
		for c, k := range mci {
			if j, ok := ci[c]; ok {
				P[i][j] = pm[i][k]
			}
		}
	}
	return P
}

func rsLabelOf(r *ftRow) string {
	if l := rsLabel(r); l != "" {
		return l
	}
	return "insufficient data"
}

// ── the saved model ─────────────────────────────────────────────────────────────────────────────────────────

// rsSaved is the Go model file: what rescore() takes from Python's pickle (the vectorizers, the feature names,
// the classes and the fitted coefficients), as gzipped JSON. Floats are written with Go's shortest round-trip
// formatting, so a reload predicts exactly what the fitted model did.
type rsSaved struct {
	Format       string                 `json:"format"`
	ModelVersion string                 `json:"model_version"`
	RunID        int64                  `json:"run_id"`
	CreatedAt    string                 `json:"created_at"`
	Classes      []string               `json:"classes"`
	Names        []string               `json:"names"`
	Words        stats.VectorizerState  `json:"words"`
	Fields       *stats.VectorizerState `json:"fields"`
	ModelClasses []string               `json:"model_classes"`
	Coef         [][]float64            `json:"coef"`
	Intercept    []float64              `json:"intercept"`
	C            float64                `json:"C"`
}

const rsFormat = "dixie-resemblance-go/1"

// rsModelPath is <workspace>/models/resemblance-lr-1-run<N>.json.gz, beside Python's .pkl for the same run.
func rsModelPath(ws string, run int64) string {
	return filepath.Join(ws, "models", fmt.Sprintf("resemblance-%s-run%d.json.gz", rsModelVersion, run))
}

func rsSaveModel(path string, m *RsModel, run int64) error {
	s := rsSaved{Format: rsFormat, ModelVersion: rsModelVersion, RunID: run, CreatedAt: time.Now().Format("2006-01-02T15:04:05.000000"),
		Classes: m.Classes, Names: m.Names, Words: m.Words.State(), ModelClasses: m.Model.Classes, Coef: m.Model.Coef,
		Intercept: m.Model.Bias, C: m.Model.C}
	if m.Fields != nil {
		st := m.Fields.State()
		s.Fields = &st
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	err = json.NewEncoder(zw).Encode(s)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// rsLoadModel reads a model file back: the vectorizers, the classes and the model.
func rsLoadModel(path string) (*RsModel, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	var s rsSaved
	if err := json.NewDecoder(zr).Decode(&s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if s.Format != rsFormat {
		return nil, fmt.Errorf("%s: not a Go resemblance model (format %q)", path, s.Format)
	}
	m := &RsModel{Names: s.Names, Classes: s.Classes,
		Model: &stats.LogReg{C: s.C, Classes: s.ModelClasses, Coef: s.Coef, Bias: s.Intercept}}
	if m.Words, err = stats.FromState(s.Words); err != nil {
		return nil, err
	}
	if s.Fields != nil {
		if m.Fields, err = stats.FromState(*s.Fields); err != nil {
			return nil, err
		}
	}
	if len(m.Names) != len(m.Words.Vocab)+func() int {
		if m.Fields == nil {
			return 0
		}
		return len(m.Fields.Vocab)
	}() || len(s.Coef) != len(s.ModelClasses) {
		return nil, fmt.Errorf("%s: inconsistent model file", path)
	}
	return m, nil
}

// ── the command: resemblance [--train | --score] (cli.job_resemblance) ──────────────────────────────────────

func init() {
	register(&Command{
		Name: "resemblance",
		Opts: []Opt{Bool("--train"), Bool("--score")},
		Run:  runResemblance,
	})
}

func runResemblance(ctx context.Context, env *Env, a Args) (any, error) {
	if a.Bool("train") {
		r, err := rsBuild(ctx, env)
		if err != nil {
			return nil, err
		}
		cv := r["metrics"].(map[string]any)["grouped_cv"].(map[string]any)["all"].(map[string]any)
		env.Sayf("run %d: trained on %s adjudicated report(s); grouped-CV accuracy %s, AUC explained/unexplained %s; "+
			"%s report(s) scored, %s possible mislabel(s); %.0f s. See /resemblance.", r["run_id"], Commas(r["n_train"].(int)),
			rsPyVal(cv["accuracy"]), rsPyVal(cv["auc_explained_vs_unexplained"]), Commas(r["n_scored"].(int)),
			Commas(r["n_mislabel"].(int)), float64(r["seconds"].(PyFloat)))
		return r, nil
	}
	if a.Bool("score") {
		n, err := rsRescore(ctx, env)
		if err != nil {
			return nil, err
		}
		env.Sayf("%s report(s) scored with the saved model", Commas(n))
		return map[string]any{"rescored": n}, nil
	}
	runs, err := queryDicts(ctx, env.Pool, "SELECT * FROM resemblance_runs ORDER BY id DESC LIMIT 1")
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		env.Say("not built yet: resemblance --train")
		return nil, nil
	}
	run := runs[0]
	for _, k := range []string{"params", "metrics", "importances"} {
		if s, ok := run[k].(string); ok {
			run[k] = jsonDecodePy(s)
		}
	}
	rs, err := env.Pool.Query(ctx, "SELECT family, count(*) AS n, count(*) FILTER (WHERE p >= $2) AS strong FROM resemblance_scores "+
		"WHERE kind=$1 GROUP BY family ORDER BY strong DESC, n DESC", "resembles", 0.5)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	for rs.Next() {
		var fam string
		var n, strong int
		if err := rs.Scan(&fam, &n, &strong); err != nil {
			return nil, err
		}
		env.Sayf("  %s resemble %s (%s with p ≥ 0.5)", Rjust(Commas(n), 6), fam, Commas(strong))
	}
	return run, rs.Err()
}

// rsPyVal is str(v) for a metric (None when missing).
func rsPyVal(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case float64:
		return PyFloatRepr(x)
	}
	return fmt.Sprint(v)
}

// rsBuild is resemblance.build: train, evaluate, score, store (the scores replace the old ones; the newest three
// runs are kept) and save the model.
func rsBuild(ctx context.Context, env *Env) (map[string]any, error) {
	rows, err := rsLoad(ctx, env.Pool)
	if err != nil {
		return nil, err
	}
	env.Sayf("%s report(s) with an outcome; training…", Commas(len(rows)))
	m, err := RsTrain(rows, RsDocs(rows))
	if err != nil {
		return nil, err
	}
	env.Sayf("trained on %s report(s) in %s s; scoring %s…", Commas(len(m.Train)), PyFloatRepr(m.Seconds), Commas(len(m.Score)))
	t0 := time.Now()
	scored, err := RsScore(m)
	if err != nil {
		return nil, err
	}
	merged := m.Merged
	if merged == nil {
		merged = []string{}
	}
	scoreSec := pyRound(time.Since(t0).Seconds(), 1)
	params := map[string]any{"model": "multinomial logistic regression, C=1, no class weighting",
		"features": "tf-idf of description words (1–2 grams, ≤20k, families.py lexicon and judgement-word " +
			"filter, words that name a cause left out) + binary fields: shape, part of day, duration, " +
			"objects, sensors, sky and context facts, country, decade, source",
		"cv":      "5-fold grouped by incident (events), plus leave-one-source-out",
		"min_class": rsMinClass, "merged_into_other": merged,
		"mislabel_rule": "out-of-fold p(stated) < 0.15 and another class > 0.5",
		"sizes":         m.Sizes, "classes": m.Classes, "n_scored": len(m.Score), "score_seconds": PyFloat(scoreSec),
		"implementation": "Go: gonum L-BFGS to gradient 1e-6 (sklearn stops at 1e-4)"}
	pj, _ := json.Marshal(params)
	mj, err := json.Marshal(m.Metrics)
	if err != nil {
		return nil, err
	}
	ij, _ := json.Marshal(m.Importances)
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var run int64
	if err := tx.QueryRow(ctx, "INSERT INTO resemblance_runs(model_version, params, metrics, importances, n_train, seconds) "+
		"VALUES($1,$2::jsonb,$3::jsonb,$4::jsonb,$5,$6) RETURNING id", rsModelVersion, string(pj), string(mj), string(ij),
		len(m.Train), float32(m.Seconds)).Scan(&run); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM resemblance_scores"); err != nil {
		return nil, err
	}
	// reports can disappear while this runs (an import replacing its rows): store only those still there
	idSet := map[int64]bool{}
	for _, s := range scored {
		idSet[s.ID] = true
	}
	ids := make([]int64, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	alive := map[int64]bool{}
	ars, err := tx.Query(ctx, "SELECT id FROM sightings WHERE id = ANY($1::int[])", ids)
	if err != nil {
		return nil, err
	}
	for ars.Next() {
		var id int64
		ars.Scan(&id)
		alive[id] = true
	}
	ars.Close()
	if err := ars.Err(); err != nil {
		return nil, err
	}
	gone, nRes := 0, 0
	recs := make([][]any, 0, len(scored))
	for _, s := range scored {
		if !alive[s.ID] {
			gone++
			continue
		}
		if s.Kind == "resembles" {
			nRes++
		}
		fj, _ := json.Marshal(s.Features)
		nj, _ := json.Marshal(s.Neighbours)
		var pu any
		if s.PUnexpl != nil {
			pu = float32(*s.PUnexpl)
		}
		recs = append(recs, []any{s.ID, s.Kind, run, s.Family, float32(s.P), pu, s.Stated, rsModelVersion, string(fj), string(nj)})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"resemblance_scores"}, []string{"sighting_id", "kind", "run_id", "family", "p",
		"p_unexplained", "stated", "model_version", "top_features", "neighbours"}, pgx.CopyFromRows(recs)); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM resemblance_runs WHERE id NOT IN (SELECT id FROM resemblance_runs "+
		"ORDER BY id DESC LIMIT 3) AND id <> $1", run); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if err := rsSaveModel(rsModelPath(env.Workspace, run), m, run); err != nil {
		return nil, err
	}
	if gone > 0 {
		env.Sayf("%d scored report(s) were removed while this ran (an import replacing rows); skipped", gone)
	}
	return map[string]any{"run_id": run, "n_train": len(m.Train), "n_scored": nRes, "skipped_gone": gone,
		"n_mislabel": len(recs) - nRes, "seconds": PyFloat(m.Seconds + scoreSec), "metrics": m.Metrics, "sizes": m.Sizes,
		"importances": m.Importances}, nil
}

// rsRescore is resemblance.rescore: score the reports that weren't in the training set with the newest run's
// saved model (no retraining, no neighbours: the stored rows of trained reports are kept).
func rsRescore(ctx context.Context, env *Env) (int, error) {
	noModel := valueError("no saved model: run `resemblance --train` first")
	var run int64
	if err := env.Pool.QueryRow(ctx, "SELECT id FROM resemblance_runs ORDER BY id DESC LIMIT 1").Scan(&run); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, noModel
		}
		return 0, err
	}
	saved, err := rsLoadModel(rsModelPath(env.Workspace, run))
	if errors.Is(err, os.ErrNotExist) {
		return 0, noModel
	} else if err != nil {
		return 0, err
	}
	rows, err := rsLoad(ctx, env.Pool)
	if err != nil {
		return 0, err
	}
	train, score, _ := rsPrepare(rows, RsDocs(rows))
	trained := map[int64]bool{}
	for _, it := range train {
		trained[it.row.ID] = true
	}
	var todo []rsItem
	for _, it := range score {
		if !trained[it.row.ID] {
			todo = append(todo, it)
		}
	}
	if len(todo) == 0 {
		return 0, nil
	}
	Xs, _, _, _, err := rsVectorise(todo, saved.Words, saved.Fields)
	if err != nil {
		return 0, err
	}
	classes := saved.Classes
	ci := classIdx(classes)
	ui, hasU := ci["unexplained"]
	var expl []string
	for _, c := range classes {
		if c != "unexplained" {
			expl = append(expl, c)
		}
	}
	P := rsProba(saved.Model, Xs, classes)
	b := &pgx.Batch{}
	for i, it := range todo {
		best := expl[0]
		for _, c := range expl[1:] {
			if P[i][ci[c]] > P[i][ci[best]] {
				best = c
			}
		}
		var pu any
		if hasU {
			pu = float32(P[i][ui])
		}
		fj, _ := json.Marshal(rsContrib(saved.Model, saved.Names, Xs, i, best))
		b.Queue("INSERT INTO resemblance_scores(sighting_id,kind,run_id,family,p,p_unexplained,stated,model_version,"+
			"top_features,neighbours) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10::jsonb) ON CONFLICT "+
			"(sighting_id, kind) DO UPDATE SET run_id=EXCLUDED.run_id, family=EXCLUDED.family, p=EXCLUDED.p, "+
			"p_unexplained=EXCLUDED.p_unexplained, top_features=EXCLUDED.top_features", it.row.ID, "resembles", run, best,
			float32(P[i][ci[best]]), pu, rsLabelOf(it.row), rsModelVersion, string(fj), "[]")
	}
	if err := env.Pool.SendBatch(ctx, b).Close(); err != nil {
		return 0, err
	}
	return len(todo), nil
}
