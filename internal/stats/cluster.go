package stats

// Dense linear algebra and clustering for the report families (dixie/families.py): truncated SVD of a sparse
// matrix (randomised, as sklearn's TruncatedSVD), k-means (Lloyd's algorithm with greedy k-means++ seeding, the
// full-batch form of sklearn's MiniBatchKMeans), the silhouette score, average-linkage agglomerative clustering
// on cosine distance and the first two principal axes of a small matrix. Work is split over GOMAXPROCS
// goroutines; results don't depend on the split.

import (
	"math"
	"math/rand/v2"
	"runtime"
	"sort"
	"sync"

	"gonum.org/v1/gonum/mat"
)

// Dense is a row-major dense matrix.
type Dense struct {
	R, C int
	D    []float64
}

// NewDense is an r×c matrix of zeros.
func NewDense(r, c int) *Dense { return &Dense{R: r, C: c, D: make([]float64, r*c)} }

// Row is row i (a view).
func (m *Dense) Row(i int) []float64 { return m.D[i*m.C : (i+1)*m.C] }

// SelectRows copies these rows, in this order.
func (m *Dense) SelectRows(idx []int) *Dense {
	out := NewDense(len(idx), m.C)
	for n, i := range idx {
		copy(out.Row(n), m.Row(i))
	}
	return out
}

// NormalizeRows scales every non-zero row to unit length, in place (sklearn.preprocessing.normalize).
func (m *Dense) NormalizeRows() *Dense {
	for i := 0; i < m.R; i++ {
		r := m.Row(i)
		s := math.Sqrt(DotVec(r, r))
		if s == 0 {
			continue
		}
		for j := range r {
			r[j] /= s
		}
	}
	return m
}

// DotVec is the dot product of two equal-length vectors.
func DotVec(a, b []float64) float64 {
	s := 0.0
	for i, x := range a {
		s += x * b[i]
	}
	return s
}

// parallel runs f over [0, n) in contiguous chunks, one per worker.
func parallel(n int, f func(lo, hi int)) {
	w := runtime.GOMAXPROCS(0)
	if w > n {
		w = n
	}
	if w <= 1 {
		f(0, n)
		return
	}
	var wg sync.WaitGroup
	step := (n + w - 1) / w
	for lo := 0; lo < n; lo += step {
		hi := min(n, lo+step)
		wg.Add(1)
		go func() { defer wg.Done(); f(lo, hi) }()
	}
	wg.Wait()
}

// Transpose returns the CSR of mᵀ (column indexes sorted).
func (m *CSR) Transpose() *CSR {
	out := &CSR{Rows: m.Cols, Cols: m.Rows, Ptr: make([]int, m.Cols+1), Ind: make([]int, len(m.Ind)),
		Val: make([]float64, len(m.Val))}
	for _, j := range m.Ind {
		out.Ptr[j+1]++
	}
	for j := 0; j < m.Cols; j++ {
		out.Ptr[j+1] += out.Ptr[j]
	}
	next := append([]int(nil), out.Ptr[:m.Cols]...)
	for i := 0; i < m.Rows; i++ {
		ind, val := m.Row(i)
		for k, j := range ind {
			p := next[j]
			out.Ind[p] = i
			out.Val[p] = val[k]
			next[j]++
		}
	}
	return out
}

// MulDense is m·x (x has m.Cols rows).
func (m *CSR) MulDense(x *Dense) *Dense {
	out := NewDense(m.Rows, x.C)
	parallel(m.Rows, func(lo, hi int) {
		for i := lo; i < hi; i++ {
			o := out.Row(i)
			ind, val := m.Row(i)
			for k, j := range ind {
				v := val[k]
				for c, y := range x.Row(j) {
					o[c] += v * y
				}
			}
		}
	})
	return out
}

// MulDenseT is m·xᵀ (x has m.Cols columns): each row of m against each row of x.
func (m *CSR) MulDenseT(x *Dense) *Dense {
	out := NewDense(m.Rows, x.R)
	parallel(m.Rows, func(lo, hi int) {
		for i := lo; i < hi; i++ {
			o := out.Row(i)
			ind, val := m.Row(i)
			for r := 0; r < x.R; r++ {
				xr := x.Row(r)
				s := 0.0
				for k, j := range ind {
					s += val[k] * xr[j]
				}
				o[r] = s
			}
		}
	})
	return out
}

// orthonormalise replaces the columns of y (n×l) with an orthonormal basis of their span (modified Gram-Schmidt,
// twice). Columns that vanish are left at zero.
func orthonormalise(y *Dense) {
	n, l := y.R, y.C
	cols := make([][]float64, l)
	for c := 0; c < l; c++ {
		col := make([]float64, n)
		for i := 0; i < n; i++ {
			col[i] = y.D[i*l+c]
		}
		cols[c] = col
	}
	for pass := 0; pass < 2; pass++ {
		for c := 0; c < l; c++ {
			for p := 0; p < c; p++ {
				d := DotVec(cols[p], cols[c])
				for i, x := range cols[p] {
					cols[c][i] -= d * x
				}
			}
			s := math.Sqrt(DotVec(cols[c], cols[c]))
			if s < 1e-300 {
				for i := range cols[c] {
					cols[c][i] = 0
				}
				continue
			}
			for i := range cols[c] {
				cols[c][i] /= s
			}
		}
	}
	for c := 0; c < l; c++ {
		for i := 0; i < n; i++ {
			y.D[i*l+c] = cols[c][i]
		}
	}
}

// TruncatedSVD returns the k right singular vectors of a (k×a.Cols, largest singular value first) and the
// singular values, by the randomised range finder sklearn's TruncatedSVD uses (10 extra columns, nIter power
// iterations; the iterates are re-orthonormalised by QR instead of LU, which spans the same subspace). Each
// vector's sign is fixed so its largest-magnitude entry is positive. Project rows with a.MulDenseT(V).
func TruncatedSVD(a *CSR, k, nIter int, seed uint64) (*Dense, []float64) {
	l := min(k+10, a.Cols, a.Rows)
	rng := rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15))
	omega := NewDense(a.Cols, l)
	for i := range omega.D {
		omega.D[i] = rng.NormFloat64()
	}
	at := a.Transpose()
	y := a.MulDense(omega)
	for it := 0; it < nIter; it++ {
		orthonormalise(y)
		z := at.MulDense(y)
		orthonormalise(z)
		y = a.MulDense(z)
	}
	orthonormalise(y)
	bt := at.MulDense(y) // Bᵀ = Aᵀ Q, a.Cols × l
	// B Bᵀ = (Bᵀ)ᵀ Bᵀ, l×l; its eigenvectors are B's left singular vectors
	g := mat.NewSymDense(l, nil)
	gram := make([]float64, l*l)
	parallel(l, func(lo, hi int) {
		for p := lo; p < hi; p++ {
			for q := p; q < l; q++ {
				s := 0.0
				for i := 0; i < bt.R; i++ {
					r := bt.D[i*l:]
					s += r[p] * r[q]
				}
				gram[p*l+q] = s
			}
		}
	})
	for p := 0; p < l; p++ {
		for q := p; q < l; q++ {
			g.SetSym(p, q, gram[p*l+q])
		}
	}
	var eig mat.EigenSym
	if !eig.Factorize(g, true) {
		panic("stats: eigendecomposition failed")
	}
	vals := eig.Values(nil)
	var vecs mat.Dense
	eig.VectorsTo(&vecs)
	order := make([]int, l)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return vals[order[i]] > vals[order[j]] })
	k = min(k, l)
	comps := NewDense(k, a.Cols)
	sv := make([]float64, k)
	for c := 0; c < k; c++ {
		e := order[c]
		s := math.Sqrt(math.Max(vals[e], 0))
		sv[c] = s
		u := make([]float64, l)
		for p := 0; p < l; p++ {
			u[p] = vecs.At(p, e)
		}
		row := comps.Row(c)
		if s == 0 {
			continue
		}
		for j := 0; j < a.Cols; j++ { // v = Bᵀu / s
			row[j] = DotVec(bt.D[j*l:(j+1)*l], u) / s
		}
		big, at := 0.0, 0
		for j, x := range row {
			if math.Abs(x) > big {
				big, at = math.Abs(x), j
			}
		}
		if row[at] < 0 {
			for j := range row {
				row[j] = -row[j]
			}
		}
	}
	return comps, sv
}

// KMeansResult is one k-means fit.
type KMeansResult struct {
	Centres *Dense
	Labels  []int
	Inertia float64
	Iter    int
}

func sqDist(a, b []float64) float64 {
	s := 0.0
	for i, x := range a {
		d := x - b[i]
		s += d * d
	}
	return s
}

// nearest assigns each row of x to its nearest centre; returns the inertia. The products x·cᵀ go through gonum's
// blocked, parallel matrix multiply.
func nearest(x, c *Dense, labels []int, d2 []float64) float64 {
	cn := make([]float64, c.R)
	for j := 0; j < c.R; j++ {
		cn[j] = DotVec(c.Row(j), c.Row(j))
	}
	const block = 8192
	cm := mat.NewDense(c.R, c.C, c.D)
	var p mat.Dense
	for lo := 0; lo < x.R; lo += block {
		hi := min(x.R, lo+block)
		xm := mat.NewDense(hi-lo, x.C, x.D[lo*x.C:hi*x.C])
		p.Reset()
		p.Mul(xm, cm.T())
		raw := p.RawMatrix()
		parallel(hi-lo, func(a, b int) {
			for r := a; r < b; r++ {
				i := lo + r
				xi := x.Row(i)
				xn := DotVec(xi, xi)
				row := raw.Data[r*raw.Stride : r*raw.Stride+c.R]
				best, bj := math.Inf(1), 0
				for j, dot := range row {
					if d := xn - 2*dot + cn[j]; d < best {
						best, bj = d, j
					}
				}
				labels[i] = bj
				d2[i] = math.Max(best, 0)
			}
		})
	}
	return PySum(d2)
}

// kmeansPP is sklearn's greedy k-means++: each new centre is the best of 2+ln(k) candidates drawn by D².
func kmeansPP(x *Dense, k int, rng *rand.Rand) *Dense {
	n := x.R
	c := NewDense(k, x.C)
	first := rng.IntN(n)
	copy(c.Row(0), x.Row(first))
	closest := make([]float64, n)
	parallel(n, func(lo, hi int) {
		for i := lo; i < hi; i++ {
			closest[i] = sqDist(x.Row(i), c.Row(0))
		}
	})
	trials := 2 + int(math.Log(float64(k)))
	cum := make([]float64, n)
	for ci := 1; ci < k; ci++ {
		s := 0.0
		for i, d := range closest {
			s += d
			cum[i] = s
		}
		bestPot, bestCand := math.Inf(1), -1
		var bestClosest []float64
		for t := 0; t < trials; t++ {
			r := rng.Float64() * s
			cand := sort.SearchFloat64s(cum, r)
			if cand >= n {
				cand = n - 1
			}
			nc := make([]float64, n)
			parallel(n, func(lo, hi int) {
				for i := lo; i < hi; i++ {
					nc[i] = math.Min(closest[i], sqDist(x.Row(i), x.Row(cand)))
				}
			})
			if pot := PySum(nc); pot < bestPot {
				bestPot, bestCand, bestClosest = pot, cand, nc
			}
		}
		copy(c.Row(ci), x.Row(bestCand))
		closest = bestClosest
	}
	return c
}

// KMeans is k-means as sklearn's MiniBatchKMeans sets it up: nInit greedy k-means++ seedings, each on a random
// subset of 3·4096 rows and scored by its inertia there, and the best one run once, here by Lloyd's algorithm on
// all rows (full batches instead of mini-batches) for at most maxIter iterations, stopping when no label changes
// or the centres move less than sklearn's tolerance (1e-4 times the mean feature variance, summed squared
// shift). An emptied cluster takes the point furthest from its centre.
func KMeans(x *Dense, k, nInit, maxIter int, seed uint64) KMeansResult {
	rng := rand.New(rand.NewPCG(seed, 0xda942042e4dd58b5))
	tol := 1e-4 * meanVariance(x)
	initSize := min(x.R, max(3*4096, 3*k))
	var c *Dense
	bestInit := math.Inf(1)
	for run := 0; run < max(1, nInit); run++ {
		sub := x
		if initSize < x.R {
			idx := rng.Perm(x.R)[:initSize]
			sort.Ints(idx)
			sub = x.SelectRows(idx)
		}
		ci := kmeansPP(sub, k, rng)
		lab := make([]int, sub.R)
		if in := nearest(sub, ci, lab, make([]float64, sub.R)); in < bestInit {
			bestInit, c = in, ci
		}
	}
	labels := make([]int, x.R)
	for i := range labels {
		labels[i] = -1
	}
	d2 := make([]float64, x.R)
	prev := make([]int, x.R)
	old := NewDense(k, x.C)
	var inertia float64
	it := 0
	for it = 1; it <= maxIter; it++ {
		copy(prev, labels)
		inertia = nearest(x, c, labels, d2)
		changed := false
		for i := range labels {
			if labels[i] != prev[i] {
				changed = true
				break
			}
		}
		if !changed {
			break
		}
		copy(old.D, c.D)
		counts := make([]int, k)
		for i := range c.D {
			c.D[i] = 0
		}
		for i, lab := range labels {
			counts[lab]++
			row := c.Row(lab)
			for j, v := range x.Row(i) {
				row[j] += v
			}
		}
		for j := 0; j < k; j++ {
			if counts[j] == 0 {
				far, fi := -1.0, 0
				for i, d := range d2 {
					if d > far {
						far, fi = d, i
					}
				}
				copy(c.Row(j), x.Row(fi))
				d2[fi] = 0
				continue
			}
			row := c.Row(j)
			for t := range row {
				row[t] /= float64(counts[j])
			}
		}
		shift := 0.0
		for i, v := range c.D {
			d := v - old.D[i]
			shift += d * d
		}
		if shift <= tol {
			inertia = nearest(x, c, labels, d2)
			break
		}
	}
	return KMeansResult{Centres: c, Labels: labels, Inertia: inertia, Iter: it}
}

func meanVariance(x *Dense) float64 {
	if x.R == 0 {
		return 0
	}
	tot := 0.0
	for j := 0; j < x.C; j++ {
		m := 0.0
		for i := 0; i < x.R; i++ {
			m += x.D[i*x.C+j]
		}
		m /= float64(x.R)
		v := 0.0
		for i := 0; i < x.R; i++ {
			d := x.D[i*x.C+j] - m
			v += d * d
		}
		tot += v / float64(x.R)
	}
	return tot / float64(x.C)
}

// Silhouette is the mean silhouette coefficient of labelled rows (Euclidean distance), as sklearn's
// silhouette_score: a point alone in its cluster scores 0.
func Silhouette(x *Dense, labels []int) float64 {
	k := 0
	for _, l := range labels {
		k = max(k, l+1)
	}
	size := make([]int, k)
	for _, l := range labels {
		size[l]++
	}
	s := make([]float64, x.R)
	parallel(x.R, func(lo, hi int) {
		sum := make([]float64, k)
		for i := lo; i < hi; i++ {
			for j := range sum {
				sum[j] = 0
			}
			xi := x.Row(i)
			for o := 0; o < x.R; o++ {
				if o != i {
					sum[labels[o]] += math.Sqrt(sqDist(xi, x.Row(o)))
				}
			}
			own := labels[i]
			if size[own] <= 1 {
				s[i] = 0
				continue
			}
			a := sum[own] / float64(size[own]-1)
			b := math.Inf(1)
			for j := 0; j < k; j++ {
				if j != own && size[j] > 0 {
					b = math.Min(b, sum[j]/float64(size[j]))
				}
			}
			s[i] = (b - a) / math.Max(a, b)
		}
	})
	return PySum(s) / float64(len(s))
}

// AverageLinkage clusters the rows of x into n groups by average linkage on cosine distance (sklearn's
// AgglomerativeClustering(metric="cosine", linkage="average")). Groups are numbered by their first row.
func AverageLinkage(x *Dense, n int) []int {
	m := x.R
	norm := make([]float64, m)
	for i := 0; i < m; i++ {
		norm[i] = math.Sqrt(DotVec(x.Row(i), x.Row(i)))
	}
	dist := make([][]float64, m)
	for i := 0; i < m; i++ {
		dist[i] = make([]float64, m)
		for j := 0; j < m; j++ {
			if norm[i] > 0 && norm[j] > 0 {
				dist[i][j] = 1 - DotVec(x.Row(i), x.Row(j))/(norm[i]*norm[j])
			} else {
				dist[i][j] = 1
			}
		}
	}
	members := make([][]int, m)
	for i := range members {
		members[i] = []int{i}
	}
	alive := m
	for alive > n {
		bi, bj, bd := -1, -1, math.Inf(1)
		for i := 0; i < m; i++ {
			if members[i] == nil {
				continue
			}
			for j := i + 1; j < m; j++ {
				if members[j] == nil {
					continue
				}
				if dist[i][j] < bd {
					bi, bj, bd = i, j, dist[i][j]
				}
			}
		}
		ni, nj := float64(len(members[bi])), float64(len(members[bj]))
		for o := 0; o < m; o++ {
			if members[o] == nil || o == bi || o == bj {
				continue
			}
			d := (ni*dist[bi][o] + nj*dist[bj][o]) / (ni + nj)
			dist[bi][o], dist[o][bi] = d, d
		}
		members[bi] = append(members[bi], members[bj]...)
		members[bj] = nil
		alive--
	}
	labels := make([]int, m)
	for i := range labels {
		labels[i] = -1
	}
	next := 0
	for i := 0; i < m; i++ {
		if labels[i] >= 0 {
			continue
		}
		for c := 0; c < m; c++ {
			if members[c] == nil {
				continue
			}
			for _, r := range members[c] {
				if r == i {
					for _, q := range members[c] {
						labels[q] = next
					}
					next++
				}
			}
		}
	}
	return labels
}

// PCA2 is the projection of x's centred rows on their first two principal axes (numpy's SVD of the centred
// matrix; each axis signed so its largest-magnitude loading is positive).
func PCA2(x *Dense) [][2]float64 {
	out := make([][2]float64, x.R)
	if x.R < 2 {
		return out
	}
	mean := make([]float64, x.C)
	for i := 0; i < x.R; i++ {
		for j, v := range x.Row(i) {
			mean[j] += v
		}
	}
	for j := range mean {
		mean[j] /= float64(x.R)
	}
	c := mat.NewDense(x.R, x.C, nil)
	for i := 0; i < x.R; i++ {
		for j, v := range x.Row(i) {
			c.Set(i, j, v-mean[j])
		}
	}
	var svd mat.SVD
	if !svd.Factorize(c, mat.SVDThin) {
		return out
	}
	var v mat.Dense
	svd.VTo(&v)
	_, cols := v.Dims()
	for a := 0; a < 2 && a < cols; a++ {
		big, sign := 0.0, 1.0
		for j := 0; j < x.C; j++ {
			if w := v.At(j, a); math.Abs(w) > big {
				big = math.Abs(w)
				sign = math.Copysign(1, w)
			}
		}
		for i := 0; i < x.R; i++ {
			s := 0.0
			for j := 0; j < x.C; j++ {
				s += c.At(i, j) * v.At(j, a)
			}
			out[i][a] = sign * s
		}
	}
	return out
}
