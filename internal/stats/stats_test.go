package stats

import (
	"math"
	"testing"
)

// Reference values below come from scipy 1.18 / scikit-learn 1.9 (the versions dixie's Python uses).

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol*math.Max(1, math.Abs(want)) {
		t.Errorf("%s = %.17g, want %.17g", what, got, want)
	}
}

func TestPoissonTailMatchesScipy(t *testing.T) {
	for _, c := range []struct {
		k    int
		mu   float64
		want float64
	}{{5, 0.01, 8.264185641806515e-13}, {126, 4.2, 2.2122222329317996e-135}, {60, 0.5, 6.374588457106984e-101},
		{7, 1.3, 0.0004035785868057069}, {10, 2.0, 4.649807501726386e-05}, {300, 120.5, 5.0035952675518785e-43},
		{5, 0.25, 6.611710561034244e-06}} {
		got := PoissonTail(c.k, c.mu)
		if math.Abs(got-c.want) > 1e-12*c.want {
			t.Errorf("PoissonTail(%d, %g) = %g, want %g", c.k, c.mu, got, c.want)
		}
	}
	if PoissonTail(0, 3) != 1 || PoissonTail(3, 0) != 0 {
		t.Error("edge cases")
	}
	// 1 - CDF can't hold a tail this small: the reason PoissonTail doesn't use it
	if PoissonTailCDF(126, 4.2) != 0 {
		t.Log("distuv kept the tail")
	}
}

func TestPySum(t *testing.T) {
	// Python 3.12: sum([0.1] * 10) == 1.0 (compensated), while naive summation gives 0.9999999999999999
	xs := make([]float64, 10)
	for i := range xs {
		xs[i] = 0.1
	}
	if PySum(xs) != 1.0 {
		t.Errorf("PySum = %.17g", PySum(xs))
	}
}

func TestPartitionScoresMatchSklearn(t *testing.T) {
	a := []int{0, 0, 0, 1, 1, 1, 2, 2, 3}
	b := []int{0, 0, 1, 1, 1, 2, 2, 2, 2}
	la, lb := map[int64]int{}, map[int64]int{}
	for i := range a {
		la[int64(i)], lb[int64(i)] = a[i], b[i]
	}
	near(t, "ARI", ARI(la, lb), 0.16101694915254236, 1e-12)
	near(t, "NMI", NMI(la, lb), 0.5367711798457159, 1e-12)
	near(t, "ARI self", ARI(la, la), 1, 1e-12)
}

func TestGroupKFoldMatchesSklearn(t *testing.T) {
	g := []string{"s5", "s1", "e2", "e2", "s3", "e9", "e9", "e9", "s4", "s7"}
	got := GroupKFold(g, 3)
	want := [][]int{{1, 5, 6, 7}, {2, 3, 8}, {0, 4, 9}}
	for f := range want {
		if len(got[f]) != len(want[f]) {
			t.Fatalf("fold %d = %v, want %v", f, got[f], want[f])
		}
		for i := range want[f] {
			if got[f][i] != want[f][i] {
				t.Fatalf("fold %d = %v, want %v", f, got[f], want[f])
			}
		}
	}
}

func dense(rows [][]float64) *CSR {
	m := &CSR{Rows: len(rows), Cols: len(rows[0]), Ptr: []int{0}}
	for _, r := range rows {
		for j, v := range r {
			if v != 0 {
				m.Ind = append(m.Ind, j)
				m.Val = append(m.Val, v)
			}
		}
		m.Ptr = append(m.Ptr, len(m.Ind))
	}
	return m
}

func TestLogRegMatchesSklearn(t *testing.T) {
	X := dense([][]float64{{1, 0, 0.5}, {0.9, 0.1, 0}, {0, 1, 0.2}, {0.1, 0.8, 0}, {0, 0, 1}, {0.2, 0.1, 0.9},
		{1, 1, 0}, {0, 0.5, 0.5}})
	y := []string{"a", "a", "b", "b", "c", "c", "a", "b"}
	m := NewLogReg(1)
	m.Tol = 1e-10
	if err := m.Fit(X, y); err != nil {
		t.Fatal(err)
	}
	// LogisticRegression(C=1, tol=1e-10).fit(X, y)
	wantCoef := [][]float64{{1.0415250004, -0.1212989317, -0.3877618748}, {-0.6882143636, 0.5905452598, -0.3284419259},
		{-0.3533106368, -0.4692463281, 0.7162038008}}
	wantBias := []float64{-0.0764852579, 0.305881161, -0.2293959031}
	for k := range wantCoef {
		for j := range wantCoef[k] {
			near(t, "coef", m.Coef[k][j], wantCoef[k][j], 1e-7)
		}
		near(t, "intercept", m.Bias[k], wantBias[k], 1e-7)
	}
	p := m.Proba(X)
	near(t, "p[0][a]", p[0][0], 0.6108033138, 1e-7)
	near(t, "p[4][c]", p[4][2], 0.5032185788, 1e-7)
}

func TestMetricsMatchSklearn(t *testing.T) {
	near(t, "macro F1", MacroF1([]string{"a", "b", "a", "c"}, []string{"a", "a", "a", "b"}), 0.26666666666666666, 1e-12)
	near(t, "AUC", AUC([]bool{true, false, true, true, false}, []float64{0.9, 0.2, 0.2, 0.7, 0.1}), 0.9166666666666666, 1e-12)
}

func TestTfidfMatchesSklearn(t *testing.T) {
	v := NewTfidf(`[a-z][a-z'-]+`, 1, 1.0, 0, 2)
	Z, err := v.FitTransform([]string{"red light red light hovering", "red orb silent", "silent light hovering low"})
	if err != nil {
		t.Fatal(err)
	}
	wantVocab := []string{"hovering", "hovering low", "light", "light hovering", "light red", "low", "orb",
		"orb silent", "red", "red light", "red orb", "silent", "silent light"}
	if len(v.Vocab) != len(wantVocab) {
		t.Fatalf("vocab %v", v.Vocab)
	}
	for i := range wantVocab {
		if v.Vocab[i] != wantVocab[i] {
			t.Fatalf("vocab %v", v.Vocab)
		}
	}
	want := [][]float64{
		{0.263351750938, 0, 0.445893274596, 0.263351750938, 0.346275904694, 0, 0, 0, 0.445893274596, 0.586296071728, 0, 0, 0},
		{0, 0, 0, 0, 0, 0, 0.490479084206, 0.490479084206, 0.373021985859, 0, 0.490479084206, 0.373021985859, 0},
		{0.329928321457, 0.433816094216, 0.329928321457, 0.329928321457, 0, 0.433816094216, 0, 0, 0, 0, 0, 0.329928321457, 0.433816094216},
	}
	for i := range want {
		row := make([]float64, Z.Cols)
		ind, val := Z.Row(i)
		for p, j := range ind {
			row[j] = val[p]
		}
		for j := range want[i] {
			near(t, "tfidf", row[j], want[i][j], 1e-11)
		}
	}
}

func TestLouvainTwoCliques(t *testing.T) {
	var edges []Edge
	for _, base := range []int64{0, 10} {
		for i := int64(0); i < 5; i++ {
			for j := i + 1; j < 5; j++ {
				edges = append(edges, Edge{base + i, base + j, 1})
			}
		}
	}
	edges = append(edges, Edge{4, 10, 1})
	g := NewGraph(edges)
	for seed := uint64(0); seed < 5; seed++ {
		p := g.Louvain(seed)
		if len(p) != 2 || len(p[0]) != 5 || len(p[1]) != 5 {
			t.Fatalf("seed %d: %v", seed, p)
		}
		near(t, "modularity vs gonum", g.Modularity(p), g.GonumQ(p), 1e-12)
	}
	// networkx: modularity of the two cliques, 2·(20/42 − (21/42)²)
	near(t, "modularity", g.Modularity([][]int64{{0, 1, 2, 3, 4}, {10, 11, 12, 13, 14}}), 2*(20.0/42-0.25), 1e-12)
	// the bridge ends carry all the betweenness between the cliques
	bc := g.Betweenness(100, 0)
	if bc[g.Index[4]] <= bc[g.Index[0]] || bc[g.Index[10]] <= bc[g.Index[11]] {
		t.Errorf("betweenness %v", bc)
	}
}
