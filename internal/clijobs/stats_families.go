package clijobs

// Report families (dixie/families.py) in Go: the documents, the fit (TF-IDF → truncated SVD → field block →
// k-means on unit vectors, near-duplicate merge, broad kinds, stability, top terms, map), the marks (typicality,
// outliers, "resembles explained", per-family statistics, signatures, explained neighbours), placing new reports
// in the stored families (assign_new) and the reader's neighbours (similar_reports / the worker's
// /family-neighbours). The model file is gzipped JSON (famModelPath), written by a Go fit or converted from a
// saved scikit-learn model by scripts/families_model_to_go.py.
//
// Not registered as a command: `families` still runs in Python until the comparison
// (docs/families-comparison.md) is approved. The naming (a model call) and the store step are not ported.

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/stats"
)

const famSQL = `
SELECT s.id, s.summary, s.shape, s.color, s.time_of_day, s.duration, s.object_count, s.sensors, s.outcome,
       s.explanation, s.country, s.year, s.date, s.location, s.document_id, s.page_idx,
       coalesce(c.name, '(no collection)') AS coll
FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
WHERE s.review IS DISTINCT FROM 'dropped' ORDER BY s.id`

const (
	famMinTokens       = 4
	famMostlyExplained = 0.6
	famNuforcFitSample = 25_000
	famMergeSim        = 0.90
	famNGroups         = 14
	famStabilitySeeds  = 2
	famSVDDim          = 100
	famSeed            = 42
	famFieldWeight     = 0.3
	famNeighbours      = 5
	famSVDIter         = 5
	famKMeansIter      = 300
)

var famKCandidates = []int{32, 48, 64, 80, 96}

// FamLoad is families.load (where: an extra condition replacing the review filter, "" = none).
func FamLoad(ctx context.Context, pool *pgxpool.Pool, where string, args ...any) ([]*ftRow, error) {
	q := famSQL
	if where != "" {
		q = strings.Replace(q, "WHERE s.review IS DISTINCT FROM 'dropped'", "WHERE "+where, 1)
	}
	rs, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []*ftRow
	for rs.Next() {
		r := &ftRow{}
		if err := rs.Scan(&r.ID, &r.Summary, &r.Shape, &r.Color, &r.TimeOfDay, &r.Duration, &r.ObjectCount, &r.Sensors,
			&r.Outcome, &r.Explanation, &r.Country, &r.Year, &r.Date, &r.Location, &r.DocumentID, &r.PageIdx,
			&r.Coll); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// famDocument is families.document: (words, field tokens), ok=false when the report describes too little.
func famDocument(r *ftRow) (string, string, bool) {
	if !famDescribable(r) {
		return "", "", false
	}
	w := famTextTokens(r)
	if len(w) < famMinTokens {
		return "", "", false
	}
	return strings.Join(w, " "), strings.Join(famFeatureTokens(r), " "), true
}

// FamDocument is famDocument for the comparison.
func FamDocument(r *ftRow) (string, string, bool) { return famDocument(r) }

// FamRowID is a loaded row's id.
func FamRowID(r *ftRow) int64 { return r.ID }

// ── the model ──────────────────────────────────────────────────────────────────────────────────────────────

// FamModel is what placing a report and finding its neighbours need: the vectorisers, the SVD components, the
// family centres and every clustered report's vector, label and verdict.
type FamModel struct {
	DB, Source  string
	RunID       int64
	Words       *stats.Vectorizer
	Fields      *stats.Vectorizer // nil: no report stated a field
	FieldWeight float64
	Dim         int
	Comps       *stats.Dense // Dim × words
	K, D        int
	C           []float32 // K × D, unit rows
	FamilyIDs   []int64   // report_families.id per label (nil until stored)
	IDs         []int64
	Labels      []int
	Explained   []bool
	Z           []float32 // len(IDs) × D, unit rows
	byLabel     [][]int   // positions of each label's reports
}

func (m *FamModel) index() {
	m.byLabel = make([][]int, m.K)
	for p, l := range m.Labels {
		if l >= 0 && l < m.K {
			m.byLabel[l] = append(m.byLabel[l], p)
		}
	}
}

// Vectorise is families.vectorise: the describable rows and their unit vectors (float32, as Python keeps them).
func (m *FamModel) Vectorise(rows []*ftRow) ([]*ftRow, [][]float32) {
	var keep []*ftRow
	var words, fields []string
	for _, r := range rows {
		if w, f, ok := famDocument(r); ok {
			keep = append(keep, r)
			words = append(words, w)
			fields = append(fields, f)
		}
	}
	if len(keep) == 0 {
		return nil, nil
	}
	z := famVectors(m.Words.Transform(words), m.Comps, m.Fields, fields, m.FieldWeight)
	out := make([][]float32, len(keep))
	for i := range keep {
		row := z.Row(i)
		v := make([]float32, len(row))
		for j, x := range row {
			v[j] = float32(x)
		}
		out[i] = v
	}
	return keep, out
}

// famVectors is normalize(hstack([normalize(W·Vᵀ), weight·F])), F the L2-normalised binary field block.
func famVectors(w *stats.CSR, comps *stats.Dense, fv *stats.Vectorizer, fields []string, weight float64) *stats.Dense {
	zw := w.MulDenseT(comps).NormalizeRows()
	if fv == nil {
		return zw
	}
	fm := fv.Transform(fields).NormalizeRows()
	d := zw.C + fm.Cols
	z := stats.NewDense(zw.R, d)
	for i := 0; i < zw.R; i++ {
		row := z.Row(i)
		copy(row, zw.Row(i))
		ind, val := fm.Row(i)
		for k, j := range ind {
			row[zw.C+j] = weight * val[k]
		}
	}
	return z.NormalizeRows()
}

func dot32(a, b []float32) float64 {
	s := 0.0
	for i, x := range a {
		s += float64(x) * float64(b[i])
	}
	return s
}

// Nearest is the family label nearest a vector and the distance to its centre (sqrt(2 − 2·cos)).
func (m *FamModel) Nearest(z []float32) (int, float64) {
	best, bl := math.Inf(-1), 0
	for l := 0; l < m.K; l++ {
		if s := dot32(z, m.C[l*m.D:(l+1)*m.D]); s > best {
			best, bl = s, l
		}
	}
	return bl, math.Sqrt(math.Max(0, 2-2*best))
}

// FamSim is one neighbour: its sighting id and cosine similarity.
type FamSim struct {
	ID  int64
	Sim float64
}

// top returns the n reports at these positions most similar to z (ties: model order).
func (m *FamModel) top(z []float32, pool []int, n int) []FamSim {
	out := make([]FamSim, 0, len(pool))
	for _, p := range pool {
		out = append(out, FamSim{m.IDs[p], dot32(z, m.Z[p*m.D:(p+1)*m.D])})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Sim > out[j].Sim })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// Similar is the worker's neighbours(): for each describable row whose family index is given, the n most similar
// other reports of that family (best first).
func (m *FamModel) Similar(rows []*ftRow, famIdx map[int64]int, n int) map[int64][]int64 {
	keep, z := m.Vectorise(rows)
	out := map[int64][]int64{}
	for i, r := range keep {
		f, ok := famIdx[r.ID]
		if !ok {
			continue
		}
		var pool []int
		if f >= 0 && f < m.K {
			for _, p := range m.byLabel[f] {
				if m.IDs[p] != r.ID {
					pool = append(pool, p)
				}
			}
		}
		ids := []int64{}
		for _, s := range m.top(z[i], pool, n) {
			ids = append(ids, s.ID)
		}
		out[r.ID] = ids
	}
	return out
}

// ── the model file ─────────────────────────────────────────────────────────────────────────────────────────

const famFormat = "dixie-families-go/1"

type famMatrix struct {
	Rows int    `json:"rows"`
	Cols int    `json:"cols"`
	Data string `json:"data"` // base64, little endian (float64 for components, float32 otherwise)
}

type famSaved struct {
	Format      string                 `json:"format"`
	DB          string                 `json:"db"`
	RunID       int64                  `json:"run_id"`
	CreatedAt   string                 `json:"created_at"`
	Source      string                 `json:"source"`
	Words       stats.VectorizerState  `json:"words"`
	Fields      *stats.VectorizerState `json:"fields"`
	FieldWeight float64                `json:"field_weight"`
	Dim         int                    `json:"dim"`
	Components  famMatrix              `json:"components"`
	Centres     famMatrix              `json:"centres"`
	FamilyIDs   []int64                `json:"family_ids"`
	IDs         []int64                `json:"ids"`
	Labels      []int                  `json:"labels"`
	Explained   []bool                 `json:"explained"`
	Vectors     famMatrix              `json:"vectors"`
}

// FamModelPath is <workspace>/models/families-<db>-run<N>.json.gz (Python keeps its joblib in
// ~/.cache/dixie/families/<db>-run<N>.joblib).
func FamModelPath(ws, db string, run int64) string {
	return filepath.Join(ws, "models", fmt.Sprintf("families-%s-run%d.json.gz", db, run))
}

func f32Matrix(rows, cols int, x []float32) famMatrix {
	b := make([]byte, 4*len(x))
	for i, v := range x {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(v))
	}
	return famMatrix{rows, cols, base64.StdEncoding.EncodeToString(b)}
}

func (f famMatrix) f32() ([]float32, error) {
	b, err := base64.StdEncoding.DecodeString(f.Data)
	if err != nil || len(b) != 4*f.Rows*f.Cols {
		return nil, fmt.Errorf("bad float32 matrix %d×%d", f.Rows, f.Cols)
	}
	out := make([]float32, f.Rows*f.Cols)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return out, nil
}

func (f famMatrix) f64() (*stats.Dense, error) {
	b, err := base64.StdEncoding.DecodeString(f.Data)
	if err != nil || len(b) != 8*f.Rows*f.Cols {
		return nil, fmt.Errorf("bad float64 matrix %d×%d", f.Rows, f.Cols)
	}
	out := stats.NewDense(f.Rows, f.Cols)
	for i := range out.D {
		out.D[i] = math.Float64frombits(binary.LittleEndian.Uint64(b[8*i:]))
	}
	return out, nil
}

// FamSaveModel writes the model file (atomically).
func FamSaveModel(path string, m *FamModel) error {
	b := make([]byte, 8*len(m.Comps.D))
	for i, v := range m.Comps.D {
		binary.LittleEndian.PutUint64(b[8*i:], math.Float64bits(v))
	}
	s := famSaved{Format: famFormat, DB: m.DB, RunID: m.RunID, CreatedAt: time.Now().Format("2006-01-02T15:04:05"),
		Source: m.Source, Words: m.Words.State(), FieldWeight: m.FieldWeight, Dim: m.Dim,
		Components: famMatrix{m.Comps.R, m.Comps.C, base64.StdEncoding.EncodeToString(b)},
		Centres:    f32Matrix(m.K, m.D, m.C), FamilyIDs: m.FamilyIDs, IDs: m.IDs, Labels: m.Labels,
		Explained: m.Explained, Vectors: f32Matrix(len(m.IDs), m.D, m.Z)}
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

// FamLoadModel reads a model file.
func FamLoadModel(path string) (*FamModel, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var s famSaved
	if err := json.NewDecoder(zr).Decode(&s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if s.Format != famFormat {
		return nil, fmt.Errorf("%s: not a Go family model (format %q)", path, s.Format)
	}
	m := &FamModel{DB: s.DB, RunID: s.RunID, Source: s.Source, FieldWeight: s.FieldWeight, Dim: s.Dim,
		FamilyIDs: s.FamilyIDs, IDs: s.IDs, Labels: s.Labels, Explained: s.Explained, K: s.Centres.Rows,
		D: s.Centres.Cols}
	if m.Words, err = stats.FromState(s.Words); err != nil {
		return nil, err
	}
	if s.Fields != nil {
		if m.Fields, err = stats.FromState(*s.Fields); err != nil {
			return nil, err
		}
	}
	if m.Comps, err = s.Components.f64(); err != nil {
		return nil, fmt.Errorf("%s: components: %w", path, err)
	}
	if m.C, err = s.Centres.f32(); err != nil {
		return nil, fmt.Errorf("%s: centres: %w", path, err)
	}
	if m.Z, err = s.Vectors.f32(); err != nil {
		return nil, fmt.Errorf("%s: vectors: %w", path, err)
	}
	nf := 0
	if m.Fields != nil {
		nf = len(m.Fields.Vocab)
	}
	if m.Comps.R != m.Dim || m.Comps.C != len(m.Words.Vocab) || m.D != m.Dim+nf || s.Vectors.Cols != m.D ||
		len(m.IDs) != s.Vectors.Rows || len(m.Labels) != len(m.IDs) || len(m.Explained) != len(m.IDs) ||
		(len(m.FamilyIDs) != 0 && len(m.FamilyIDs) != m.K) {
		return nil, fmt.Errorf("%s: inconsistent model file", path)
	}
	m.index()
	return m, nil
}

// famCache keeps the newest loaded model per path (one database's latest run is what the reader asks for).
var famCache struct {
	sync.Mutex
	path  string
	mtime time.Time
	m     *FamModel
}

// FamCachedModel loads a model file once (again when the file changes); os.ErrNotExist when there is none.
func FamCachedModel(path string) (*FamModel, error) {
	famCache.Lock()
	defer famCache.Unlock()
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if famCache.m != nil && famCache.path == path && famCache.mtime.Equal(st.ModTime()) {
		return famCache.m, nil
	}
	m, err := FamLoadModel(path)
	if err != nil {
		return nil, err
	}
	famCache.path, famCache.mtime, famCache.m = path, st.ModTime(), m
	return m, nil
}

// ── the fit ────────────────────────────────────────────────────────────────────────────────────────────────

// FamResult is families.fit's result (and mark's, once FamMark has run).
type FamResult struct {
	Rows       []*ftRow
	Labels     []int
	Dist       []float64
	K, KFitted int
	Merged     int
	Scores     map[int]float64
	Groups     []int
	Stability  []float64
	Top        [][]string
	XY         [][2]float64
	NRows      int
	NClustered int
	FitRows    int
	NuforcFit  int
	Seconds    float64
	Model      *FamModel
	Params     pyObj
	Fm         *stats.CSR // the field block (normalised), for the top fields
	// FamMark:
	Flags     []FamFlag
	Stats     map[int]pyObj
	Neighbors map[int][]famNb
}

// FamFlag is one report's marks.
type FamFlag struct {
	Typicality         float64
	Outlier, Resembles bool
}

type famNb struct {
	Pos int
	Sim float64
}

func famIsNuforc(r *ftRow) bool { return strings.Contains(PyLower(r.Coll), "nuforc") }

// FamFit is families.fit(rows, k, sample, seed). k ≤ 0: chosen by silhouette from the candidates.
func FamFit(rows []*ftRow, k, sample int, seed uint64, candidates []int) (*FamResult, error) {
	t0 := time.Now()
	if candidates == nil {
		candidates = famKCandidates
	}
	var keep []*ftRow
	var words, fields []string
	for _, r := range rows {
		if w, f, ok := famDocument(r); ok {
			keep = append(keep, r)
			words = append(words, w)
			fields = append(fields, f)
		}
	}
	if len(keep) < 10 {
		return nil, fmt.Errorf("only %d report(s) describe enough to cluster", len(keep))
	}
	minDF := min(5, max(1, len(keep)/50))
	vec := stats.NewTfidf(`[a-z][a-z'-]+`, minDF, 0.4, 30_000, 2)
	w, err := vec.FitTransform(words)
	if err != nil {
		return nil, err
	}
	dim := max(2, min(famSVDDim, w.Cols-1, len(keep)-1))
	comps, _ := stats.TruncatedSVD(w, dim, famSVDIter, seed)
	fvec := stats.NewBinaryCounts(`[a-z0-9_]+`)
	fm, ferr := fvec.FitTransform(fields)
	if ferr != nil {
		var empty stats.ErrEmptyVocabulary
		if !errors.As(ferr, &empty) {
			return nil, ferr
		}
		fvec, fm = nil, nil
	} else {
		fm = fm.NormalizeRows()
	}
	z := famVectors(w, comps, fvec, fields, famFieldWeight)
	// fit on everything except NUFORC plus a sample of NUFORC (Python's random.Random(seed), same picks)
	rng := newPyRandom(seed)
	var nuf, other []int
	for i, r := range keep {
		if famIsNuforc(r) {
			nuf = append(nuf, i)
		} else {
			other = append(other, i)
		}
	}
	fitIdx := append([]int(nil), other...)
	if len(nuf) > famNuforcFitSample {
		for _, j := range rng.sample(len(nuf), famNuforcFitSample) {
			fitIdx = append(fitIdx, nuf[j])
		}
	} else {
		fitIdx = append(fitIdx, nuf...)
	}
	if sample > 0 && sample < len(fitIdx) {
		pick := rng.sample(len(fitIdx), sample)
		sub := make([]int, len(pick))
		for n, j := range pick {
			sub[n] = fitIdx[j]
		}
		fitIdx = sub
	}
	sorted := append([]int(nil), fitIdx...)
	sort.Ints(sorted)
	F := z.SelectRows(sorted)
	scores := map[int]float64{}
	if k <= 0 {
		k, scores = famChooseK(F, seed, 8000, candidates)
	}
	k = max(2, min(k, F.R-1))
	km := stats.KMeans(F, k, 5, famKMeansIter, seed)
	c0 := km.Centres.NormalizeRows()
	// near-duplicate families (centres at cosine ≥ famMergeSim) become one: union-find over the pairs
	parent := make([]int, c0.R)
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	merged := 0
	for i := 0; i < c0.R; i++ {
		for j := i + 1; j < c0.R; j++ {
			if stats.DotVec(c0.Row(i), c0.Row(j)) >= famMergeSim && find(i) != find(j) {
				parent[find(j)] = find(i)
				merged++
			}
		}
	}
	raw := famArgmax(z, c0)
	rootSet := map[int]bool{}
	for i := 0; i < c0.R; i++ {
		rootSet[find(i)] = true
	}
	var roots []int
	for r := range rootSet {
		roots = append(roots, r)
	}
	sort.Ints(roots)
	C := stats.NewDense(len(roots), z.C)
	for n, r := range roots {
		row := C.Row(n)
		cnt := 0
		for i, l := range raw {
			if find(l) == r {
				cnt++
				for j, v := range z.Row(i) {
					row[j] += v
				}
			}
		}
		if cnt == 0 {
			copy(row, c0.Row(r))
		} else {
			for j := range row {
				row[j] /= float64(cnt)
			}
		}
	}
	C.NormalizeRows()
	k = C.R
	labels := make([]int, z.R)
	dist := make([]float64, z.R)
	for i := 0; i < z.R; i++ {
		best, bl := math.Inf(-1), 0
		for l := 0; l < k; l++ {
			if s := stats.DotVec(z.Row(i), C.Row(l)); s > best {
				best, bl = s, l
			}
		}
		labels[i] = bl
		dist[i] = math.Sqrt(math.Max(0, 2-2*best))
	}
	groups := make([]int, k)
	if k > famNGroups {
		groups = stats.AverageLinkage(C, famNGroups)
	} else {
		for i := range groups {
			groups[i] = i
		}
	}
	// stability: refit with other seeds; for each family, its best Jaccard match in each refit, averaged
	stab := make([]float64, k)
	for extra := uint64(1); extra <= famStabilitySeeds; extra++ {
		km2 := stats.KMeans(F, c0.R, 3, famKMeansIter, seed+extra)
		alt := famArgmax(z, km2.Centres.NormalizeRows())
		both := make([][]float64, k)
		for i := range both {
			both[i] = make([]float64, c0.R)
		}
		sa, sb := make([]float64, k), make([]float64, c0.R)
		for i, l := range labels {
			both[l][alt[i]]++
			sa[l]++
			sb[alt[i]]++
		}
		for a := 0; a < k; a++ {
			best := 0.0
			for b := 0; b < c0.R; b++ {
				best = math.Max(best, both[a][b]/math.Max(1, sa[a]+sb[b]-both[a][b]))
			}
			stab[a] += best
		}
	}
	for a := range stab {
		stab[a] = pyRound(stab[a]/famStabilitySeeds, 3)
	}
	// top terms: the centroid back in TF-IDF space, plus the fields a quarter of the family states
	top := make([][]string, k)
	for j := 0; j < k; j++ {
		back := make([]float64, comps.C)
		for d := 0; d < dim; d++ {
			cv := C.Row(j)[d]
			for t, x := range comps.Row(d) {
				back[t] += cv * x
			}
		}
		for _, t := range argsortDesc(back)[:min(16, len(back))] {
			top[j] = append(top[j], vec.Vocab[t])
		}
		if fm != nil {
			share := make([]float64, fm.Cols)
			n := 0
			for i, l := range labels {
				if l != j {
					continue
				}
				n++
				ind, val := fm.Row(i)
				for q, c := range ind {
					share[c] += val[q]
				}
			}
			if n > 0 {
				for c := range share {
					share[c] /= float64(n)
				}
			}
			for _, c := range argsortDesc(share)[:min(6, len(share))] {
				if share[c] >= 0.25 {
					top[j] = append(top[j], fvec.Vocab[c])
				}
			}
		}
	}
	xy := stats.PCA2(C)
	model := &FamModel{Words: vec, Fields: fvec, FieldWeight: famFieldWeight, Dim: dim, Comps: comps, K: k, D: z.C,
		C: toF32(C.D), Z: toF32(z.D), Labels: labels, Source: "go fit"}
	for i, r := range keep {
		model.IDs = append(model.IDs, r.ID)
		model.Explained = append(model.Explained, fcVerdict(fcOutcomeNorm(keep[i].Outcome)) == "explained")
	}
	model.index()
	res := &FamResult{Rows: keep, Labels: labels, Dist: dist, K: k, KFitted: c0.R, Merged: merged, Scores: scores,
		Groups: groups, Stability: stab, Top: top, XY: xy, NRows: len(rows), NClustered: len(keep),
		FitRows: len(fitIdx), NuforcFit: min(len(nuf), famNuforcFitSample), Model: model, Fm: fm}
	res.Seconds = pyRound(time.Since(t0).Seconds(), 1)
	res.Params = famParams(dim, merged, c0.R, k, seed, len(scores) > 0, candidates)
	return res, nil
}

func toF32(x []float64) []float32 {
	out := make([]float32, len(x))
	for i, v := range x {
		out[i] = float32(v)
	}
	return out
}

// famArgmax is (Z · Cᵀ).argmax(axis=1).
func famArgmax(z, c *stats.Dense) []int {
	out := make([]int, z.R)
	for i := 0; i < z.R; i++ {
		best, bl := math.Inf(-1), 0
		for l := 0; l < c.R; l++ {
			if s := stats.DotVec(z.Row(i), c.Row(l)); s > best {
				best, bl = s, l
			}
		}
		out[i] = bl
	}
	return out
}

// famChooseK is families._choose_k: k-means (3 seedings) on a sample for each candidate, silhouette on a
// 5,000-report subsample of it, the best kept.
func famChooseK(x *stats.Dense, seed uint64, sample int, candidates []int) (int, map[int]float64) {
	rng := newPyRandom(seed + 1000)
	idx := rng.sample(x.R, min(sample, x.R))
	sort.Ints(idx)
	s := x.SelectRows(idx)
	sub := rng.sample(s.R, min(5000, s.R))
	scores := map[int]float64{}
	for _, k := range candidates {
		if k >= s.R {
			continue
		}
		km := stats.KMeans(s, k, 3, famKMeansIter, seed)
		lab := make([]int, len(sub))
		for n, i := range sub {
			lab[n] = km.Labels[i]
		}
		scores[k] = stats.Silhouette(s.SelectRows(sub), lab)
	}
	if len(scores) == 0 {
		return min(candidates[0], max(2, x.R/2)), scores
	}
	best, bs := 0, math.Inf(-1)
	for _, k := range candidates { // max(scores, key=scores.get): the first of equal scores
		if v, ok := scores[k]; ok && v > bs {
			best, bs = k, v
		}
	}
	return best, scores
}

func famParams(dim, merged, kFitted, k int, seed uint64, chosen bool, candidates []int) pyObj {
	method := fmt.Sprintf("tf-idf of the words (1–2 grams, min_df 5, max_df 0.4, 30k features; places, "+
		"institutions and directions removed) -> truncated SVD (%d dims), then one-hot fields (shape, part of day, "+
		"duration, objects, sensors) added at weight %s -> k-means on unit vectors; families whose centres are at "+
		"cosine >= %s merged (%d merges, %d -> %d); grouped into %d kinds by average linkage",
		dim, PyFloatRepr(famFieldWeight), PyFloatRepr(famMergeSim), merged, kFitted, k, min(k, famNGroups))
	by := any("given")
	var cands any
	if chosen {
		by = "silhouette on an 8,000-report sample"
		l := make([]any, len(candidates))
		for i, c := range candidates {
			l[i] = int64(c)
		}
		cands = l
	}
	return pyObj{Keys: []string{"method", "k", "seed", "k_chosen_by", "candidates", "min_tokens", "nuforc_fit_sample",
		"french", "kept_out", "implementation"},
		Vals: []any{method, int64(k), int64(seed), by, cands, int64(famMinTokens), int64(famNuforcFitSample),
			"GEIPAN mapped to English by lexicon", "outcome, explanation, verdict sentences; Blue Book index lines",
			"go (Lloyd k-means, randomised SVD)"}}
}

// ── the marks ──────────────────────────────────────────────────────────────────────────────────────────────

func famMedian(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	n := len(s)
	switch {
	case n == 0:
		return 0
	case n%2 == 1:
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

func famVerdictOf(r *ftRow) string { return fcVerdict(fcOutcomeNorm(r.Outcome)) }

// FamMark is families.mark: typicality, outliers, "resembles explained", per-family statistics, signatures and
// the explained neighbours of the flagged reports.
func FamMark(res *FamResult) {
	rows, labels, dist := res.Rows, res.Labels, res.Dist
	by := map[int][]int{}
	var order []int // label order of first appearance (Python's defaultdict)
	for i, l := range labels {
		if _, ok := by[l]; !ok {
			order = append(order, l)
		}
		by[l] = append(by[l], i)
	}
	res.Flags = make([]FamFlag, len(rows))
	res.Stats = map[int]pyObj{}
	for _, lab := range order {
		members := by[lab]
		ds := make([]float64, len(members))
		for n, i := range members {
			ds[n] = dist[i]
		}
		med := famMedian(ds)
		dev := make([]float64, len(ds))
		for n, d := range ds {
			dev[n] = math.Abs(d - med)
		}
		mad := famMedian(dev)
		if mad == 0 {
			mad = 1e-9
		}
		ord := append([]int(nil), members...)
		sort.SliceStable(ord, func(a, b int) bool { return dist[ord[a]] < dist[ord[b]] })
		rank := map[int]int{}
		for r, i := range ord {
			rank[i] = r
		}
		verdicts := newPyCounter()
		for _, i := range members {
			verdicts.add(famVerdictOf(rows[i]))
		}
		adjudicated := verdicts.n["explained"] + verdicts.n["insufficient data"] + verdicts.n["unexplained"]
		share := 0.0
		if adjudicated > 0 {
			share = float64(verdicts.n["explained"]) / float64(adjudicated)
		}
		mostly := adjudicated >= 30 && share >= famMostlyExplained
		nOut, nRes := 0, 0
		for _, i := range members {
			t := 1.0
			if len(members) > 1 {
				t = 1 - float64(rank[i])/float64(max(1, len(members)-1))
			}
			f := FamFlag{Typicality: t, Outlier: dist[i] > med+3*mad,
				Resembles: mostly && dist[i] <= med && famVerdictOf(rows[i]) == "unexplained"}
			res.Flags[i] = f
			if f.Outlier {
				nOut++
			}
			if f.Resembles {
				nRes++
			}
		}
		expl := newPyCounter()
		srcs, colls, decs, ctry := newPyCounter(), newPyCounter(), newPyCounter(), newPyCounter()
		for _, i := range members {
			r := rows[i]
			if famVerdictOf(r) == "explained" {
				if f := fcExplanationFamily(r.Explanation); f != "" {
					expl.add(f)
				}
			}
			srcs.add(fcSourceGroup(r.Coll))
			colls.add(r.Coll)
			decs.add(famDecade(r.Year))
			c := fcCountryNorm(r.Country)
			if c == "" {
				c = "not stated"
			}
			ctry.add(c)
		}
		sd := append([]float64(nil), ds...)
		sort.Float64s(sd)
		qs := make([]any, 21)
		for q := 0; q <= 20; q++ {
			qs[q] = pyRound(sd[min(len(sd)-1, q*(len(sd)-1)/20)], 4)
		}
		examples := make([]any, 0, 10)
		for _, i := range ord[:min(10, len(ord))] {
			examples = append(examples, rows[i].ID)
		}
		tl := famTimeline(rows, members)
		st := pyObj{}
		st.Keys = append(st.Keys, tl.Keys...)
		st.Vals = append(st.Vals, tl.Vals...)
		decObj := famCounterSorted(decs)
		st.Keys = append(st.Keys, "mad", "quantiles", "sources", "collections", "decades", "countries", "verdicts",
			"adjudicated", "explained_share", "mostly_explained", "explanations", "median_distance", "examples",
			"n_outliers", "n_resembles")
		st.Vals = append(st.Vals, pyRound(mad, 4), qs, famCounterObj(srcs, -1), famCounterObj(colls, 8), decObj,
			famCounterObj(ctry, 6), famCounterInsertion(verdicts), int64(adjudicated), pyRound(share, 3), mostly,
			famCounterObj(expl, 6), pyRound(med, 4), examples, int64(nOut), int64(nRes))
		res.Stats[lab] = st
	}
	famSignatures(res)
	res.Neighbors = famExplainedNeighbours(res)
}

func famDecade(y *int64) string {
	if y == nil {
		return "undated"
	}
	if *y < fcDecadesFrom {
		return fmt.Sprintf("before %d", fcDecadesFrom)
	}
	return fmt.Sprintf("%ds", pyFloorDiv(*y, 10)*10)
}

// fcDecadesFrom is facets.DECADES_FROM.
const fcDecadesFrom = 1940

// famCounterObj is dict(Counter.most_common(n)) (n < 0: all).
func famCounterObj(c *pyCounter, n int) pyObj {
	if n < 0 {
		n = len(c.n)
	}
	o := pyObj{}
	for _, kv := range c.mostCommon(n) {
		o.Keys = append(o.Keys, kv[0].(string))
		o.Vals = append(o.Vals, int64(kv[1].(int)))
	}
	return o
}

// famCounterInsertion is dict(Counter) in insertion order.
func famCounterInsertion(c *pyCounter) pyObj {
	o := pyObj{}
	for _, k := range c.keys {
		o.Keys = append(o.Keys, k)
		o.Vals = append(o.Vals, int64(c.n[k]))
	}
	return o
}

// famCounterSorted is dict(sorted(Counter.items())).
func famCounterSorted(c *pyCounter) pyObj {
	keys := append([]string(nil), c.keys...)
	sort.Strings(keys)
	o := pyObj{}
	for _, k := range keys {
		o.Keys = append(o.Keys, k)
		o.Vals = append(o.Vals, int64(c.n[k]))
	}
	return o
}

var (
	famHourRe  = regexp.MustCompile(`^[ \t\n\r\f\v]*(\d{1,2})[:h.](\d{2})`)
	famMonthRe = regexp.MustCompile(`^\d{4}-\d{2}`)
	famDateRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

func famHour(t *string) int {
	m := famHourRe.FindStringSubmatch(sv(t))
	if m == nil {
		return -1
	}
	h := atoiPy(m[1])
	if h >= 24 {
		return -1
	}
	return h
}

func intKeyObj(m map[int]int) pyObj {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	o := pyObj{}
	for _, k := range keys {
		o.Keys = append(o.Keys, fmt.Sprint(k))
		o.Vals = append(o.Vals, int64(m[k]))
	}
	return o
}

// famTimeline is families.timeline.
func famTimeline(rows []*ftRow, members []int) pyObj {
	years, months, hours := map[int]int{}, map[int]int{}, map[int]int{}
	dates := newPyCounter()
	for _, i := range members {
		r := rows[i]
		if r.Year != nil && *r.Year != 0 {
			years[int(*r.Year)]++
		}
		d := sv(r.Date)
		if famMonthRe.MatchString(d) {
			months[atoiPy(d[5:7])]++
		}
		if famDateRe.MatchString(d) {
			dates.add(d)
		}
		if h := famHour(r.TimeOfDay); h >= 0 {
			hours[h]++
		}
	}
	top := []any{}
	for _, kv := range dates.mostCommon(5) {
		top = append(top, []any{kv[0].(string), int64(kv[1].(int))})
	}
	nd := 0
	for _, v := range dates.n {
		nd += v
	}
	return pyObj{Keys: []string{"years", "months", "hours", "top_dates", "n_dated"},
		Vals: []any{intKeyObj(years), intKeyObj(months), intKeyObj(hours), top, int64(nd)}}
}

var famSignatureDefs = []struct {
	key, label string
	f          func(string) bool
}{
	{"after_2019", "since mid-2019 (Starlink satellite trains, launched from May 2019)", func(d string) bool { return d >= "2019-06-01" }},
	{"lantern_nights", "on New Year's Eve/Day or the 4th of July (sky lanterns, fireworks)", func(d string) bool {
		md := d[5:10]
		return md == "12-31" || md == "01-01" || md == "07-04" || md == "07-05"
	}},
	{"since_2010", "since 2010 (consumer drones, lanterns, satellite constellations)", func(d string) bool { return d >= "2010-01-01" }},
}

func famSignatures(res *FamResult) {
	type dd struct {
		i int
		d string
	}
	var dated []dd
	for i, r := range res.Rows {
		if d := sv(r.Date); famDateRe.MatchString(d) {
			dated = append(dated, dd{i, d})
		}
	}
	base := make([]float64, len(famSignatureDefs))
	for s, def := range famSignatureDefs {
		n := 0
		for _, x := range dated {
			if def.f(x.d) {
				n++
			}
		}
		if len(dated) > 0 {
			base[s] = float64(n) / float64(len(dated))
		}
	}
	by := map[int][]string{}
	for _, x := range dated {
		by[res.Labels[x.i]] = append(by[res.Labels[x.i]], x.d)
	}
	for lab, st := range res.Stats {
		ds := by[lab]
		var out []any
		for s, def := range famSignatureDefs {
			share := 0.0
			if len(ds) > 0 {
				n := 0
				for _, d := range ds {
					if def.f(d) {
						n++
					}
				}
				share = float64(n) / float64(len(ds))
			}
			ratio := 0.0
			if base[s] != 0 {
				ratio = share / base[s]
			}
			out = append(out, pyObj{Keys: []string{"key", "label", "share", "baseline", "ratio", "notable"},
				Vals: []any{def.key, def.label, pyRound(share, 3), pyRound(base[s], 3), pyRound(ratio, 2),
					len(ds) >= 30 && ratio >= 1.5}})
		}
		st.Keys = append(st.Keys, "signatures")
		st.Vals = append(st.Vals, out)
		res.Stats[lab] = st
	}
}

// famExplainedNeighbours is families.explained_neighbors: for each flagged report, its 5 most similar explained
// reports of the same family.
func famExplainedNeighbours(res *FamResult) map[int][]famNb {
	m := res.Model
	out := map[int][]famNb{}
	pools := map[int][]int{}
	for i, f := range res.Flags {
		if !f.Resembles {
			continue
		}
		lab := res.Labels[i]
		pool, ok := pools[lab]
		if !ok {
			for p, l := range res.Labels {
				if l == lab && m.Explained[p] {
					pool = append(pool, p)
				}
			}
			pools[lab] = pool
		}
		if len(pool) == 0 {
			continue
		}
		z := m.Z[i*m.D : (i+1)*m.D]
		var nb []famNb
		for _, p := range pool {
			nb = append(nb, famNb{p, dot32(z, m.Z[p*m.D:(p+1)*m.D])})
		}
		sort.SliceStable(nb, func(a, b int) bool { return nb[a].Sim > nb[b].Sim })
		if len(nb) > famNeighbours {
			nb = nb[:famNeighbours]
		}
		for n := range nb {
			nb[n].Sim = pyRound(nb[n].Sim, 3)
		}
		out[i] = nb
	}
	return out
}

// ── placing new reports (families.assign_new) ──────────────────────────────────────────────────────────────

// FamPlaced is one report placed into a stored family.
type FamPlaced struct {
	SightingID, FamilyID int64
	Label                int
	Distance, Typicality float64
	Outlier, Resembles   bool
	Neighbours           []FamSim
}

func famTypicality(d float64, qs []float64) float64 {
	if len(qs) == 0 {
		return 0
	}
	below := 0
	for _, q := range qs {
		if q < d {
			below++
		}
	}
	return pyRound(1-float64(below)/float64(max(1, len(qs)-1)), 3)
}

// famFamStats is the part of report_families.stats that placing needs.
type famFamStats struct {
	Median    float64   `json:"median_distance"`
	MAD       float64   `json:"mad"`
	Quantiles []float64 `json:"quantiles"`
	Mostly    bool      `json:"mostly_explained"`
}

// FamPlace computes what assign_new would write for these rows (reports not yet in a family), without writing.
func FamPlace(ctx context.Context, pool *pgxpool.Pool, m *FamModel, rows []*ftRow) ([]FamPlaced, int, error) {
	if len(m.FamilyIDs) != m.K {
		return nil, 0, fmt.Errorf("the family model has no family ids")
	}
	fams := map[int64]famFamStats{}
	rs, err := pool.Query(ctx, "SELECT id, stats FROM report_families WHERE run_id=$1", m.RunID)
	if err != nil {
		return nil, 0, err
	}
	for rs.Next() {
		var id int64
		var raw []byte
		if err := rs.Scan(&id, &raw); err != nil {
			rs.Close()
			return nil, 0, err
		}
		var st famFamStats
		if len(raw) > 0 {
			var s string
			if json.Unmarshal(raw, &s) == nil { // a jsonb string holding JSON (Python's json.dumps of a str)
				raw = []byte(s)
			}
			_ = json.Unmarshal(raw, &st)
		}
		fams[id] = st
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, 0, err
	}
	keep, z := m.Vectorise(rows)
	var out []FamPlaced
	for i, r := range keep {
		lab, d := m.Nearest(z[i])
		fid := m.FamilyIDs[lab]
		st := fams[fid]
		mad := st.MAD
		if mad == 0 {
			mad = 1e-9
		}
		resE := st.Mostly && d <= st.Median && famVerdictOf(r) == "unexplained"
		p := FamPlaced{SightingID: r.ID, FamilyID: fid, Label: lab, Distance: d,
			Typicality: famTypicality(d, st.Quantiles), Outlier: d > st.Median+3*mad, Resembles: resE}
		if resE {
			var pool []int
			for _, q := range m.byLabel[lab] {
				if m.Explained[q] {
					pool = append(pool, q)
				}
			}
			p.Neighbours = m.top(z[i], pool, famNeighbours)
		}
		out = append(out, p)
	}
	return out, len(rows) - len(keep), nil
}

// famAssignNew is families.assign_new: the reports not yet in a family placed into the latest run's families
// from the Go model file, written as Python writes them (assigned_later).
func famAssignNew(ctx context.Context, env *Env) (map[string]any, error) {
	var run *int64
	var db string
	if err := env.Pool.QueryRow(ctx, "SELECT CASE WHEN to_regclass('report_family_runs') IS NULL THEN NULL "+
		"ELSE (SELECT max(id) FROM report_family_runs) END, current_database()").Scan(&run, &db); err != nil {
		return nil, err
	}
	note := map[string]any{"assigned": 0, "note": "no saved family model: rebuild the families first"}
	if run == nil {
		return note, nil
	}
	m, err := FamCachedModel(FamModelPath(env.Workspace, db, *run))
	if errors.Is(err, os.ErrNotExist) {
		return note, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := FamLoad(ctx, env.Pool, "s.review IS DISTINCT FROM 'dropped' AND NOT EXISTS "+
		"(SELECT 1 FROM sighting_family f WHERE f.sighting_id = s.id)")
	if err != nil {
		return nil, err
	}
	placed, _, err := FamPlace(ctx, env.Pool, m, rows)
	if err != nil {
		return nil, err
	}
	if len(placed) == 0 {
		return map[string]any{"assigned": 0, "considered": len(rows)}, nil
	}
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	nOut, nRes := 0, 0
	for _, p := range placed {
		if _, err := tx.Exec(ctx, "INSERT INTO sighting_family(sighting_id, family_id, distance, typicality, outlier, "+
			"resembles_explained, assigned_later) VALUES($1,$2,$3,$4,$5,$6,true)", p.SightingID, p.FamilyID,
			float64(float32(p.Distance)), p.Typicality, p.Outlier, p.Resembles); err != nil {
			return nil, err
		}
		for k, nb := range p.Neighbours {
			if _, err := tx.Exec(ctx, "INSERT INTO sighting_family_neighbors(sighting_id, neighbor_id, rank, sim) "+
				"VALUES($1,$2,$3,$4)", p.SightingID, nb.ID, k+1, float64(float32(nb.Sim))); err != nil {
				return nil, err
			}
		}
		if p.Outlier {
			nOut++
		}
		if p.Resembles {
			nRes++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	env.Sayf("families: %s new report(s) placed into run %d's families (%s describe too little to place)",
		Commas(len(placed)), *run, Commas(len(rows)-len(placed)))
	return map[string]any{"assigned": len(placed), "considered": len(rows), "outliers": nOut, "resembles_explained": nRes}, nil
}

// FamNeighbours is the reader's "Report family" neighbours from the Go model file of this database's run: the
// rows (as the reader sends them to the worker), their family indexes, n per row. os.ErrNotExist: no model file.
func FamNeighbours(ws, db string, run int64, rows []map[string]any, famIdx map[int64]int, n int) (map[int64][]int64, error) {
	m, err := FamCachedModel(FamModelPath(ws, db, run))
	if err != nil {
		return nil, err
	}
	rs := make([]*ftRow, 0, len(rows))
	for _, o := range rows {
		rs = append(rs, famRowFromJSON(o))
	}
	return m.Similar(rs, famIdx, n), nil
}

// famRowFromJSON reads one row as the reader posts it (families.SQL's columns, JSON-encoded).
func famRowFromJSON(o map[string]any) *ftRow {
	str := func(k string) *string {
		switch v := o[k].(type) {
		case string:
			return &v
		case nil:
			return nil
		default:
			s := fmt.Sprint(v)
			return &s
		}
	}
	num := func(k string) *int64 {
		switch v := o[k].(type) {
		case float64:
			n := int64(v)
			return &n
		case int64:
			return &v
		case int:
			n := int64(v)
			return &n
		case json.Number:
			n, _ := v.Int64()
			return &n
		}
		return nil
	}
	r := &ftRow{Summary: str("summary"), Shape: str("shape"), Color: str("color"), TimeOfDay: str("time_of_day"),
		Duration: str("duration"), ObjectCount: str("object_count"), Outcome: str("outcome"),
		Explanation: str("explanation"), Country: str("country"), Year: num("year"), Date: str("date"),
		Location: str("location"), PageIdx: num("page_idx")}
	if id := num("id"); id != nil {
		r.ID = *id
	}
	if d := num("document_id"); d != nil {
		r.DocumentID = *d
	}
	if c := str("coll"); c != nil {
		r.Coll = *c
	}
	if l, ok := o["sensors"].([]any); ok {
		for _, s := range l {
			if t, ok := s.(string); ok {
				r.Sensors = append(r.Sensors, t)
			}
		}
	}
	return r
}
