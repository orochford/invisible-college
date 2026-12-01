// Package embedmap lays out embedding vectors in three dimensions, so that nearby points mean similar text (the
// embedding map, /map). Pure Go, sized for a small machine:
//
//  1. Reducer: each vector is cut down as it is read (a fixed random projection to RPDim dimensions, about 1 KB a
//     vector instead of 4 KB), so the full 1024-d vectors are never all in memory. Then PCA (the covariance of the
//     projected vectors, gonum's EigenSym) keeps the top PCADim components.
//  2. KNN: the exact K nearest neighbours of every point in PCA space, by brute force over blocks of rows on every
//     core. O(n²·PCADim): about half a minute for 65,000 points on four cores.
//  3. Layout: a UMAP-style layout (McInnes et al. 2018): a fuzzy neighbour graph (each point's distances scaled
//     by its own nearest-neighbour distance), then stochastic gradient steps that pull neighbours together and
//     push random pairs apart, started from the top three PCA components. Single-threaded with a fixed seed, so a
//     run is repeatable.
//
// The method is recorded with each run (Params), and a run never mixes embedding models: the caller checks that.
package embedmap

import (
	"errors"
	"math"
	"math/rand/v2"
	"runtime"
	"sort"
	"sync"

	"gonum.org/v1/gonum/mat"
)

// Params is how a layout is made. Zero values take the defaults (Defaults).
type Params struct {
	RPDim   int     `json:"rp_dim"`   // random projection size (0 = none when the input is no larger)
	PCADim  int     `json:"pca_dim"`  // PCA components the neighbours are found in
	K       int     `json:"k"`        // neighbours per point
	Epochs  int     `json:"epochs"`   // layout passes (0 = 200 for big sets, 500 for small)
	NegRate int     `json:"neg_rate"` // random pairs pushed apart per neighbour pair pulled together
	MinDist float64 `json:"min_dist"` // how tightly neighbours may pack (UMAP's min_dist)
	Seed    uint64  `json:"seed"`
}

// Defaults fills the zero fields.
func (p Params) Defaults() Params {
	if p.RPDim == 0 {
		p.RPDim = 256
	}
	if p.PCADim == 0 {
		p.PCADim = 50
	}
	if p.K == 0 {
		p.K = 15
	}
	if p.NegRate == 0 {
		p.NegRate = 5
	}
	if p.MinDist == 0 {
		p.MinDist = 0.1
	}
	return p
}

// ── 1. reduce ──────────────────────────────────────────────────────────────────────────────────────────────

// Reducer takes vectors one at a time and keeps their random projections.
type Reducer struct {
	in, out int
	proj    []float32 // in×out, nil = no projection
	rows    []float32 // n×out
	n       int
}

// NewReducer is a reducer for in-dimensional vectors.
func NewReducer(in int, p Params) *Reducer {
	p = p.Defaults()
	r := &Reducer{in: in, out: in}
	if p.RPDim > 0 && p.RPDim < in {
		r.out = p.RPDim
		rng := rand.New(rand.NewPCG(p.Seed, 0x9e3779b97f4a7c15))
		r.proj = make([]float32, in*r.out)
		sc := 1 / math.Sqrt(float64(r.out))
		for i := range r.proj {
			r.proj[i] = float32(rng.NormFloat64() * sc)
		}
	}
	return r
}

// Reserve makes room for n vectors (one allocation instead of repeated growth).
func (r *Reducer) Reserve(n int) {
	if cap(r.rows)-len(r.rows) < n*r.out {
		rows := make([]float32, len(r.rows), len(r.rows)+n*r.out)
		copy(rows, r.rows)
		r.rows = rows
	}
}

// Len is the number of vectors added.
func (r *Reducer) Len() int { return r.n }

// Add keeps one vector (its projection); a vector of the wrong size is an error.
func (r *Reducer) Add(v []float32) error {
	if len(v) != r.in {
		return errors.New("embedmap: vector size differs from the first one")
	}
	if r.proj == nil {
		r.rows = append(r.rows, v...)
	} else {
		start := len(r.rows)
		r.rows = append(r.rows, make([]float32, r.out)...)
		o := r.rows[start:]
		for i, x := range v {
			if x == 0 {
				continue
			}
			row := r.proj[i*r.out : (i+1)*r.out]
			for j, w := range row {
				o[j] += x * w
			}
		}
	}
	r.n++
	return nil
}

// PCA centres the kept vectors and returns their top k principal components (n×k, row-major; k is cut to the
// kept size) and the variance share each explains. The reducer's memory is released.
func (r *Reducer) PCA(k int) ([]float32, []float64) {
	d, n := r.out, r.n
	if k > d {
		k = d
	}
	if n == 0 {
		return nil, nil
	}
	mean := make([]float64, d)
	for i := 0; i < n; i++ {
		for j, x := range r.rows[i*d : (i+1)*d] {
			mean[j] += float64(x)
		}
	}
	for j := range mean {
		mean[j] /= float64(n)
	}
	// covariance, accumulated over blocks of rows on every core
	cov := make([]float64, d*d)
	var mu sync.Mutex
	parallel(n, 512, func(lo, hi int) {
		c := make([]float64, d*d)
		x := make([]float64, d)
		for i := lo; i < hi; i++ {
			for j, v := range r.rows[i*d : (i+1)*d] {
				x[j] = float64(v) - mean[j]
			}
			for a := 0; a < d; a++ {
				xa := x[a]
				if xa == 0 {
					continue
				}
				row := c[a*d : a*d+d]
				for b := a; b < d; b++ {
					row[b] += xa * x[b]
				}
			}
		}
		mu.Lock()
		for i := range c {
			cov[i] += c[i]
		}
		mu.Unlock()
	})
	sym := mat.NewSymDense(d, nil)
	for a := 0; a < d; a++ {
		for b := a; b < d; b++ {
			sym.SetSym(a, b, cov[a*d+b]/float64(max(n-1, 1)))
		}
	}
	var eig mat.EigenSym
	if !eig.Factorize(sym, true) {
		return nil, nil
	}
	vals := eig.Values(nil) // ascending
	var vecs mat.Dense
	eig.VectorsTo(&vecs)
	total := 0.0
	for _, v := range vals {
		total += math.Max(v, 0)
	}
	comps := make([][]float64, k)
	share := make([]float64, k)
	for c := 0; c < k; c++ {
		col := d - 1 - c
		comps[c] = make([]float64, d)
		for a := 0; a < d; a++ {
			comps[c][a] = vecs.At(a, col)
		}
		if total > 0 {
			share[c] = math.Max(vals[col], 0) / total
		}
	}
	out := make([]float32, n*k)
	parallel(n, 1024, func(lo, hi int) {
		for i := lo; i < hi; i++ {
			row := r.rows[i*d : (i+1)*d]
			for c := 0; c < k; c++ {
				s := 0.0
				for a, v := range row {
					s += (float64(v) - mean[a]) * comps[c][a]
				}
				out[i*k+c] = float32(s)
			}
		}
	})
	r.rows = nil
	return out, share
}

// parallel runs f over [0,n) in blocks of size bs on every core.
func parallel(n, bs int, f func(lo, hi int)) {
	var wg sync.WaitGroup
	next := make(chan int)
	for w := 0; w < runtime.GOMAXPROCS(0); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for lo := range next {
				f(lo, min(lo+bs, n))
			}
		}()
	}
	for lo := 0; lo < n; lo += bs {
		next <- lo
	}
	close(next)
	wg.Wait()
}

// ── 2. neighbours ──────────────────────────────────────────────────────────────────────────────────────────

// KNN is the k nearest other points of each of the n d-dimensional rows of x (n×k indices and Euclidean
// distances, nearest first). stop, when it returns true, ends the search early (nil result).
func KNN(x []float32, n, d, k int, stop func() bool) ([]int32, []float32) {
	if k >= n {
		k = n - 1
	}
	if k <= 0 {
		return nil, nil
	}
	norm := make([]float32, n)
	for i := 0; i < n; i++ {
		s := float32(0)
		for _, v := range x[i*d : (i+1)*d] {
			s += v * v
		}
		norm[i] = s
	}
	idx := make([]int32, n*k)
	dist := make([]float32, n*k)
	const bs = 64
	stopped := false
	var smu sync.Mutex
	parallel(n, bs, func(lo, hi int) {
		smu.Lock()
		if stopped || (stop != nil && stop()) {
			stopped = true
			smu.Unlock()
			return
		}
		smu.Unlock()
		m := hi - lo
		best := make([]float32, m*k) // squared distances, ascending
		bi := make([]int32, m*k)
		for i := range best {
			best[i] = float32(math.Inf(1))
			bi[i] = -1
		}
		var dots [4]float32
		keep := func(a, j int, dot float32) {
			i := lo + a
			if i == j {
				return
			}
			dd := norm[i] + norm[j] - 2*dot
			if dd < 0 {
				dd = 0
			}
			b := best[a*k : (a+1)*k]
			if dd >= b[k-1] {
				return
			}
			bb := bi[a*k : (a+1)*k]
			p := k - 1
			for p > 0 && b[p-1] > dd {
				b[p], bb[p] = b[p-1], bb[p-1]
				p--
			}
			b[p], bb[p] = dd, int32(j)
		}
		for j := 0; j < n; j++ {
			xj := x[j*d : (j+1)*d : (j+1)*d]
			a := 0
			// four rows against one: each value of xj is loaded once for four products
			for ; a+4 <= m; a += 4 {
				x0 := x[(lo+a)*d : (lo+a+1)*d]
				x1 := x[(lo+a+1)*d : (lo+a+2)*d]
				x2 := x[(lo+a+2)*d : (lo+a+3)*d]
				x3 := x[(lo+a+3)*d : (lo+a+4)*d]
				x0, x1, x2, x3 = x0[:len(xj)], x1[:len(xj)], x2[:len(xj)], x3[:len(xj)]
				var s0, s1, s2, s3 float32
				for t, v := range xj {
					s0 += x0[t] * v
					s1 += x1[t] * v
					s2 += x2[t] * v
					s3 += x3[t] * v
				}
				dots = [4]float32{s0, s1, s2, s3}
				for q := 0; q < 4; q++ {
					keep(a+q, j, dots[q])
				}
			}
			for ; a < m; a++ {
				xi := x[(lo+a)*d : (lo+a+1)*d]
				xi = xi[:len(xj)]
				var s float32
				for t, v := range xj {
					s += xi[t] * v
				}
				keep(a, j, s)
			}
		}
		for a := 0; a < m; a++ {
			for c := 0; c < k; c++ {
				idx[(lo+a)*k+c] = bi[a*k+c]
				dist[(lo+a)*k+c] = float32(math.Sqrt(float64(best[a*k+c])))
			}
		}
	})
	if stopped {
		return nil, nil
	}
	return idx, dist
}

// ── 3. layout ──────────────────────────────────────────────────────────────────────────────────────────────

type edge struct {
	a, b int32
	w    float32
}

// fuzzyGraph is UMAP's fuzzy_simplicial_set: per point, a scale σ so the neighbour weights sum to log2(k), then
// the union a+b−ab of the two directions.
func fuzzyGraph(idx []int32, dist []float32, n, k int) []edge {
	type half struct {
		key uint64
		w   float32
	}
	halves := make([]half, 0, n*k)
	target := math.Log2(float64(k))
	for i := 0; i < n; i++ {
		ds := dist[i*k : (i+1)*k]
		rho := 0.0
		for _, d := range ds {
			if d > 0 {
				rho = float64(d)
				break
			}
		}
		lo, hi, sigma := 0.0, math.Inf(1), 1.0
		for it := 0; it < 64; it++ {
			s := 0.0
			for _, d := range ds {
				if x := float64(d) - rho; x > 0 {
					s += math.Exp(-x / sigma)
				} else {
					s++
				}
			}
			if math.Abs(s-target) < 1e-5 {
				break
			}
			if s > target {
				hi = sigma
				sigma = (lo + hi) / 2
			} else {
				lo = sigma
				if math.IsInf(hi, 1) {
					sigma *= 2
				} else {
					sigma = (lo + hi) / 2
				}
			}
		}
		sigma = math.Max(sigma, 1e-3*meanOf(ds))
		for c, d := range ds {
			j := idx[i*k+c]
			if j < 0 || int(j) == i {
				continue
			}
			w := 1.0
			if x := float64(d) - rho; x > 0 {
				w = math.Exp(-x / sigma)
			}
			a, b := uint64(i), uint64(j)
			if a > b {
				a, b = b, a
			}
			halves = append(halves, half{a<<32 | b, float32(w)})
		}
	}
	sort.Slice(halves, func(i, j int) bool { return halves[i].key < halves[j].key })
	var out []edge
	for i := 0; i < len(halves); {
		j := i + 1
		w := halves[i].w
		if j < len(halves) && halves[j].key == halves[i].key {
			w = w + halves[j].w - w*halves[j].w
			j++
		}
		for j < len(halves) && halves[j].key == halves[i].key { // (a duplicate neighbour)
			j++
		}
		out = append(out, edge{int32(halves[i].key >> 32), int32(halves[i].key & 0xffffffff), w})
		i = j
	}
	return out
}

func meanOf(ds []float32) float64 {
	s := 0.0
	for _, d := range ds {
		s += float64(d)
	}
	return s / float64(max(len(ds), 1))
}

// curve is UMAP's find_ab_params: a and b of 1/(1+a·d^2b) fitted to the min_dist curve (spread 1), by a coarse
// least-squares search (precise enough for a picture).
func curve(minDist float64) (float64, float64) {
	bestA, bestB, bestE := 1.577, 0.895, math.Inf(1)
	for b := 0.5; b <= 1.5; b += 0.005 {
		for a := 0.5; a <= 3.0; a += 0.01 {
			e := 0.0
			for x := 0.01; x < 3; x += 0.03 {
				y := 1.0
				if x > minDist {
					y = math.Exp(-(x - minDist))
				}
				f := 1 / (1 + a*math.Pow(x, 2*b))
				e += (f - y) * (f - y)
			}
			if e < bestE {
				bestA, bestB, bestE = a, b, e
			}
		}
	}
	return bestA, bestB
}

// Layout3D places the n points of the n×d PCA rows x (components in order) in three dimensions from their
// neighbours. The result is n×3, centred, scaled so 98% of the points lie within ±1. stop ends it early with
// the layout so far.
func Layout3D(x []float32, n, d int, idx []int32, dist []float32, p Params, stop func() bool) []float32 {
	p = p.Defaults()
	out := make([]float32, n*3)
	if n == 0 {
		return out
	}
	k := 0
	if n > 0 {
		k = len(idx) / n
	}
	rng := rand.New(rand.NewPCG(p.Seed, 0x5851f42d4c957f2d))
	// start from the top three components, scaled to ±10 (UMAP's initial scale), with a little noise
	y := make([]float64, n*3)
	for c := 0; c < 3; c++ {
		m := 0.0
		for i := 0; i < n; i++ {
			v := 0.0
			if c < d {
				v = float64(x[i*d+c])
			}
			y[i*3+c] = v
			m = math.Max(m, math.Abs(v))
		}
		for i := 0; i < n; i++ {
			if m > 0 {
				y[i*3+c] = y[i*3+c] / m * 10
			}
			y[i*3+c] += rng.NormFloat64() * 1e-4 * 10
		}
	}
	if k > 0 && n > 2 {
		optimize(y, n, fuzzyGraph(idx, dist, n, k), p, rng, stop)
	}
	normalise(y, n)
	for i, v := range y {
		out[i] = float32(v)
	}
	return out
}

func optimize(y []float64, n int, edges []edge, p Params, rng *rand.Rand, stop func() bool) {
	epochs := p.Epochs
	if epochs <= 0 {
		epochs = 500
		if n > 10000 {
			epochs = 200
		}
	}
	var wmax float32
	for _, e := range edges {
		wmax = max(wmax, e.w)
	}
	// edges too weak to be sampled once in the run are dropped (as UMAP does)
	kept := edges[:0]
	for _, e := range edges {
		if e.w >= wmax/float32(epochs) {
			kept = append(kept, e)
		}
	}
	edges = kept
	every := make([]float64, len(edges)) // epochs between samples of each edge
	next := make([]float64, len(edges))
	everyNeg := make([]float64, len(edges))
	nextNeg := make([]float64, len(edges))
	for i, e := range edges {
		every[i] = float64(wmax / e.w)
		next[i] = every[i]
		everyNeg[i] = every[i] / float64(p.NegRate)
		nextNeg[i] = everyNeg[i]
	}
	a, b := curve(p.MinDist)
	clip := func(v float64) float64 { return math.Max(-4, math.Min(4, v)) }
	for ep := 1; ep <= epochs; ep++ {
		if stop != nil && ep%10 == 0 && stop() {
			return
		}
		alpha := 1 - float64(ep-1)/float64(epochs)
		fe := float64(ep)
		for i, e := range edges {
			if next[i] > fe {
				continue
			}
			ya, yb := y[int(e.a)*3:int(e.a)*3+3], y[int(e.b)*3:int(e.b)*3+3]
			d2 := 0.0
			for c := 0; c < 3; c++ {
				t := ya[c] - yb[c]
				d2 += t * t
			}
			g := 0.0
			if d2 > 0 {
				pw := math.Pow(d2, b)
				g = -2 * a * b * pw / d2 / (a*pw + 1)
			}
			for c := 0; c < 3; c++ {
				step := clip(g*(ya[c]-yb[c])) * alpha
				ya[c] += step
				yb[c] -= step
			}
			next[i] += every[i]
			nneg := int((fe - nextNeg[i]) / everyNeg[i])
			for s := 0; s < nneg; s++ {
				o := rng.IntN(n)
				if o == int(e.a) {
					continue
				}
				yo := y[o*3 : o*3+3]
				d2 := 0.0
				for c := 0; c < 3; c++ {
					t := ya[c] - yo[c]
					d2 += t * t
				}
				g := 0.0
				if d2 > 0 {
					g = 2 * b / ((0.001 + d2) * (a*math.Pow(d2, b) + 1))
				}
				for c := 0; c < 3; c++ {
					st := 4.0
					if g > 0 {
						st = clip(g * (ya[c] - yo[c]))
					}
					ya[c] += st * alpha
				}
			}
			nextNeg[i] += float64(nneg) * everyNeg[i]
		}
	}
}

// normalise centres y and scales it so the 98th percentile of the distances from the centre is 1.
func normalise(y []float64, n int) {
	var c [3]float64
	for i := 0; i < n; i++ {
		for j := 0; j < 3; j++ {
			c[j] += y[i*3+j]
		}
	}
	for j := range c {
		c[j] /= float64(n)
	}
	r := make([]float64, n)
	for i := 0; i < n; i++ {
		s := 0.0
		for j := 0; j < 3; j++ {
			y[i*3+j] -= c[j]
			s += y[i*3+j] * y[i*3+j]
		}
		r[i] = math.Sqrt(s)
	}
	sort.Float64s(r)
	sc := r[min(n-1, int(float64(n)*0.98))]
	if sc <= 0 {
		return
	}
	for i := range y {
		y[i] /= sc
	}
}
