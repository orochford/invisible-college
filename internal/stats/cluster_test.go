package stats

import (
	"math"
	"math/rand/v2"
	"testing"

	"gonum.org/v1/gonum/mat"
)

func denseOf(rows [][]float64) *Dense {
	d := NewDense(len(rows), len(rows[0]))
	for i, r := range rows {
		copy(d.Row(i), r)
	}
	return d
}

func TestSilhouetteMatchesSklearn(t *testing.T) {
	x := denseOf([][]float64{{0, 0}, {0.1, 0.2}, {0.2, 0.1}, {5, 5}, {5.1, 4.9}, {4.8, 5.2}, {10, 0}, {10.2, 0.1}, {9.9, -0.2}})
	near(t, "silhouette", Silhouette(x, []int{0, 0, 0, 1, 1, 1, 2, 2, 2}), 0.9634779374630654, 1e-12)
	near(t, "silhouette (mixed)", Silhouette(x, []int{0, 1, 0, 1, 1, 1, 2, 2, 0}), 0.2781945549716892, 1e-12)
}

func TestAverageLinkageMatchesSklearn(t *testing.T) {
	// sklearn AgglomerativeClustering(3, metric="cosine", linkage="average"): [0 0 2 2 1 1 0]
	c := denseOf([][]float64{{1, 0, 0}, {0.9, 0.1, 0}, {0, 1, 0}, {0, 0.95, 0.1}, {0, 0, 1}, {0.1, 0, 1}, {0.5, 0.5, 0}})
	got := AverageLinkage(c, 3)
	want := []int{0, 0, 1, 1, 2, 2, 0}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("groups %v, want %v", got, want)
		}
	}
}

func TestTruncatedSVDMatchesExact(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	n, p := 300, 60
	a := &CSR{Rows: n, Cols: p, Ptr: []int{0}}
	full := mat.NewDense(n, p, nil)
	// rank 6 with a decaying spectrum, plus a little noise
	u, v := make([][]float64, n), make([][]float64, p)
	for i := range u {
		u[i] = []float64{rng.NormFloat64(), rng.NormFloat64(), rng.NormFloat64(), rng.NormFloat64(), rng.NormFloat64(), rng.NormFloat64()}
	}
	for j := range v {
		v[j] = []float64{rng.NormFloat64(), rng.NormFloat64(), rng.NormFloat64(), rng.NormFloat64(), rng.NormFloat64(), rng.NormFloat64()}
	}
	s := []float64{50, 30, 20, 10, 5, 2}
	for i := 0; i < n; i++ {
		for j := 0; j < p; j++ {
			x := 0.01 * rng.NormFloat64()
			for r := range s {
				x += s[r] * u[i][r] * v[j][r] / 100
			}
			a.Ind = append(a.Ind, j)
			a.Val = append(a.Val, x)
			full.Set(i, j, x)
		}
		a.Ptr = append(a.Ptr, len(a.Ind))
	}
	var svd mat.SVD
	svd.Factorize(full, mat.SVDThin)
	exact := svd.Values(nil)
	comps, sv := TruncatedSVD(a, 5, 5, 42)
	for c := 0; c < 5; c++ {
		near(t, "singular value", sv[c], exact[c], 1e-6*exact[0])
		if s := math.Sqrt(DotVec(comps.Row(c), comps.Row(c))); math.Abs(s-1) > 1e-9 {
			t.Fatalf("component %d has length %g", c, s)
		}
	}
	// the projection preserves the top singular values: ‖A·vᵢ‖ = σᵢ
	proj := a.MulDenseT(comps)
	for c := 0; c < 5; c++ {
		s := 0.0
		for i := 0; i < n; i++ {
			s += proj.Row(i)[c] * proj.Row(i)[c]
		}
		near(t, "‖Av‖", math.Sqrt(s), exact[c], 1e-6*exact[0])
	}
}

func TestKMeansFindsBlobs(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	centres := [][]float64{{0, 0}, {10, 0}, {0, 10}, {10, 10}}
	var rows [][]float64
	var truth []int
	for i := 0; i < 400; i++ {
		c := i % 4
		rows = append(rows, []float64{centres[c][0] + rng.NormFloat64(), centres[c][1] + rng.NormFloat64()})
		truth = append(truth, c)
	}
	km := KMeans(denseOf(rows), 4, 3, 300, 1)
	a, b := map[int64]int{}, map[int64]int{}
	for i := range truth {
		a[int64(i)], b[int64(i)] = truth[i], km.Labels[i]
	}
	if ari := ARI(a, b); ari < 0.99 {
		t.Fatalf("ARI %g", ari)
	}
	if again := KMeans(denseOf(rows), 4, 3, 300, 1); again.Inertia != km.Inertia {
		t.Fatalf("not deterministic: %g vs %g", again.Inertia, km.Inertia)
	}
}

func TestTransposeAndProducts(t *testing.T) {
	a := &CSR{Rows: 2, Cols: 3, Ptr: []int{0, 2, 3}, Ind: []int{0, 2, 1}, Val: []float64{1, 2, 3}}
	at := a.Transpose()
	if at.Rows != 3 || at.Cols != 2 || len(at.Val) != 3 {
		t.Fatalf("transpose %+v", at)
	}
	x := denseOf([][]float64{{1, 1}, {2, 0}, {0, 3}})
	y := a.MulDense(x) // [[1, 7], [6, 0]]
	if y.Row(0)[0] != 1 || y.Row(0)[1] != 7 || y.Row(1)[0] != 6 || y.Row(1)[1] != 0 {
		t.Fatalf("A·X = %v", y.D)
	}
	z := a.MulDenseT(denseOf([][]float64{{1, 0, 1}})) // [[3], [0]]
	if z.D[0] != 3 || z.D[1] != 0 {
		t.Fatalf("A·Xᵀ = %v", z.D)
	}
}

func BenchmarkKMeans(b *testing.B) {
	rng := rand.New(rand.NewPCG(1, 1))
	x := NewDense(40000, 130)
	for i := range x.D {
		x.D[i] = rng.NormFloat64()
	}
	x.NormalizeRows()
	for i := 0; i < b.N; i++ {
		KMeans(x, 96, 1, 20, 1)
	}
}
