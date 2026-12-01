package embedmap

import (
	"math"
	"math/rand/v2"
	"sort"
	"testing"
)

// clusters is n points in d dimensions around c well-apart centres (unit-normalised, like text embeddings).
func clusters(n, d, c int, seed uint64) ([][]float32, []int) {
	rng := rand.New(rand.NewPCG(seed, 1))
	centres := make([][]float64, c)
	for i := range centres {
		centres[i] = make([]float64, d)
		for j := range centres[i] {
			centres[i][j] = rng.NormFloat64()
		}
	}
	var out [][]float32
	var lab []int
	for i := 0; i < n; i++ {
		l := i % c
		v := make([]float32, d)
		s := 0.0
		for j := range v {
			x := centres[l][j] + 0.25*rng.NormFloat64()
			v[j] = float32(x)
			s += x * x
		}
		for j := range v {
			v[j] /= float32(math.Sqrt(s))
		}
		out = append(out, v)
		lab = append(lab, l)
	}
	return out, lab
}

func TestKNNExact(t *testing.T) {
	vs, _ := clusters(200, 10, 4, 3)
	x := make([]float32, 0, 2000)
	for _, v := range vs {
		x = append(x, v...)
	}
	idx, dist := KNN(x, 200, 10, 5, nil)
	for i := 0; i < 200; i++ {
		type nd struct {
			j int
			d float64
		}
		var all []nd
		for j := 0; j < 200; j++ {
			if j == i {
				continue
			}
			s := 0.0
			for c := 0; c < 10; c++ {
				t := float64(x[i*10+c] - x[j*10+c])
				s += t * t
			}
			all = append(all, nd{j, math.Sqrt(s)})
		}
		sort.Slice(all, func(a, b int) bool { return all[a].d < all[b].d })
		for c := 0; c < 5; c++ {
			if math.Abs(all[c].d-float64(dist[i*5+c])) > 1e-4 {
				t.Fatalf("point %d neighbour %d: %v vs %v", i, c, dist[i*5+c], all[c].d)
			}
		}
		if int(idx[i*5]) == i {
			t.Fatal("a point is its own neighbour")
		}
	}
}

func TestLayoutKeepsClustersApart(t *testing.T) {
	const n, d, c = 600, 64, 3
	vs, lab := clusters(n, d, c, 7)
	p := Params{RPDim: 32, PCADim: 10, K: 10, Epochs: 150, Seed: 1}
	r := NewReducer(d, p)
	for _, v := range vs {
		if err := r.Add(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Add(make([]float32, d+1)); err == nil {
		t.Fatal("a vector of another size was taken")
	}
	y, share := r.PCA(p.PCADim)
	if len(y) != n*p.PCADim || share[0] < share[1] || share[0] <= 0 {
		t.Fatalf("pca: %d values, shares %v", len(y), share)
	}
	idx, dist := KNN(y, n, p.PCADim, p.K, nil)
	// most neighbours share the label
	same := 0
	for i := 0; i < n; i++ {
		for k := 0; k < p.K; k++ {
			if lab[idx[i*p.K+k]] == lab[i] {
				same++
			}
		}
	}
	if float64(same)/float64(n*p.K) < 0.95 {
		t.Fatalf("neighbours share the label only %d/%d times", same, n*p.K)
	}
	pos := Layout3D(y, n, p.PCADim, idx, dist, p, nil)
	if len(pos) != n*3 {
		t.Fatal(len(pos))
	}
	var cen [c][3]float64
	var cnt [c]float64
	for i := 0; i < n; i++ {
		for j := 0; j < 3; j++ {
			if math.IsNaN(float64(pos[i*3+j])) {
				t.Fatal("NaN in layout")
			}
			cen[lab[i]][j] += float64(pos[i*3+j])
		}
		cnt[lab[i]]++
	}
	for l := range cen {
		for j := range cen[l] {
			cen[l][j] /= cnt[l]
		}
	}
	spread := 0.0
	for i := 0; i < n; i++ {
		s := 0.0
		for j := 0; j < 3; j++ {
			t := float64(pos[i*3+j]) - cen[lab[i]][j]
			s += t * t
		}
		spread += math.Sqrt(s) / n
	}
	for a := 0; a < c; a++ {
		for b := a + 1; b < c; b++ {
			s := 0.0
			for j := 0; j < 3; j++ {
				t := cen[a][j] - cen[b][j]
				s += t * t
			}
			if math.Sqrt(s) < 3*spread {
				t.Errorf("clusters %d and %d: centres %.3f apart, points %.3f from their centre", a, b, math.Sqrt(s), spread)
			}
		}
	}
	// the same seed gives the same layout
	again := Layout3D(y, n, p.PCADim, idx, dist, p, nil)
	for i := range pos {
		if pos[i] != again[i] {
			t.Fatal("layout not repeatable")
		}
	}
}

func TestTinyInputs(t *testing.T) {
	for _, n := range []int{0, 1, 2} {
		vs, _ := clusters(n, 4, 1, 1)
		r := NewReducer(4, Params{})
		for _, v := range vs {
			r.Add(v)
		}
		y, _ := r.PCA(50)
		idx, dist := KNN(y, n, min(4, 50), 15, nil)
		pos := Layout3D(y, n, 4, idx, dist, Params{}, nil)
		if len(pos) != n*3 {
			t.Fatalf("n=%d: %d coords", n, len(pos))
		}
	}
}

func BenchmarkKNN10k(b *testing.B) {
	rng := rand.New(rand.NewPCG(1, 2))
	const n, d = 10000, 50
	x := make([]float32, n*d)
	for i := range x {
		x[i] = float32(rng.NormFloat64())
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		KNN(x, n, d, 15, nil)
	}
}
