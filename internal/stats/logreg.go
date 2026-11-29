package stats

import (
	"fmt"
	"math"
	"sort"

	"gonum.org/v1/gonum/optimize"
)

// LogReg is a multinomial logistic regression with an L2 penalty on the coefficients (not the intercepts), as
// sklearn's LogisticRegression(C, solver="lbfgs") with more than two classes: it minimises
//
//	mean_i [ logsumexp(z_i) - z_i[y_i] ] + ||W||² / (2·C·n),   z_i = W x_i + b.
//
// The objective is strictly convex in W, so any solver that converges lands on the same coefficients; this one
// uses gonum's L-BFGS and a tighter gradient tolerance than sklearn's default (tol=1e-4).
type LogReg struct {
	C       float64
	Tol     float64 // stop when the largest gradient component of the mean objective is below this
	MaxIter int

	Classes []string    // sorted, as sklearn's classes_
	Coef    [][]float64 // [class][feature]
	Bias    []float64
	Iter    int
	Status  string
}

// NewLogReg is LogisticRegression(C=c, max_iter=3000) with a 1e-6 gradient tolerance.
func NewLogReg(c float64) *LogReg { return &LogReg{C: c, Tol: 1e-6, MaxIter: 3000} }

// Fit learns from X (rows) and the labels y.
func (m *LogReg) Fit(X *CSR, y []string) error {
	set := map[string]bool{}
	for _, l := range y {
		set[l] = true
	}
	m.Classes = m.Classes[:0]
	for l := range set {
		m.Classes = append(m.Classes, l)
	}
	sort.Strings(m.Classes)
	K, D, n := len(m.Classes), X.Cols, X.Rows
	if K < 2 {
		return fmt.Errorf("logreg: need two classes, got %d", K)
	}
	ci := map[string]int{}
	for i, c := range m.Classes {
		ci[c] = i
	}
	yi := make([]int, n)
	for i, l := range y {
		yi[i] = ci[l]
	}
	// parameters: K×D coefficients, then K intercepts
	np := K*D + K
	z := make([]float64, K)
	reg := 1 / (m.C * float64(n))
	fg := func(grad, x []float64) float64 {
		if grad != nil {
			for i := range grad {
				grad[i] = 0
			}
		}
		loss := 0.0
		for i := 0; i < n; i++ {
			ind, val := X.Row(i)
			for k := 0; k < K; k++ {
				s := x[K*D+k]
				w := x[k*D : (k+1)*D]
				for p, j := range ind {
					s += w[j] * val[p]
				}
				z[k] = s
			}
			mx := z[0]
			for _, v := range z[1:] {
				mx = math.Max(mx, v)
			}
			se := 0.0
			for k := range z {
				z[k] = math.Exp(z[k] - mx)
				se += z[k]
			}
			// z now holds exp(z - max); p_k = z_k / se
			loss += math.Log(se) + mx - (math.Log(z[yi[i]]) + mx)
			if grad != nil {
				for k := 0; k < K; k++ {
					r := z[k] / se
					if k == yi[i] {
						r--
					}
					if r == 0 {
						continue
					}
					g := grad[k*D : (k+1)*D]
					for p, j := range ind {
						g[j] += r * val[p]
					}
					grad[K*D+k] += r
				}
			}
		}
		invN := 1 / float64(n)
		loss *= invN
		sq := 0.0
		for _, v := range x[:K*D] {
			sq += v * v
		}
		loss += 0.5 * reg * sq
		if grad != nil {
			for i := range grad {
				grad[i] *= invN
			}
			for i := 0; i < K*D; i++ {
				grad[i] += reg * x[i]
			}
		}
		return loss
	}
	p := optimize.Problem{
		Func: func(x []float64) float64 { return fg(nil, x) },
		Grad: func(grad, x []float64) { fg(grad, x) },
	}
	settings := &optimize.Settings{GradientThreshold: m.Tol, MajorIterations: m.MaxIter,
		Converger: optimize.NeverTerminate{}}
	res, err := optimize.Minimize(p, make([]float64, np), settings, &optimize.LBFGS{Store: 10})
	if res == nil {
		return err
	}
	m.Iter, m.Status = res.MajorIterations, res.Status.String()
	x := res.X
	m.Coef = make([][]float64, K)
	for k := 0; k < K; k++ {
		m.Coef[k] = append([]float64(nil), x[k*D:(k+1)*D]...)
	}
	m.Bias = append([]float64(nil), x[K*D:]...)
	return nil
}

// Proba returns the class probabilities for each row, columns in m.Classes order.
func (m *LogReg) Proba(X *CSR) [][]float64 {
	K := len(m.Classes)
	out := make([][]float64, X.Rows)
	for i := 0; i < X.Rows; i++ {
		ind, val := X.Row(i)
		z := make([]float64, K)
		mx := math.Inf(-1)
		for k := 0; k < K; k++ {
			s := m.Bias[k]
			for p, j := range ind {
				s += m.Coef[k][j] * val[p]
			}
			z[k] = s
			mx = math.Max(mx, s)
		}
		se := 0.0
		for k := range z {
			z[k] = math.Exp(z[k] - mx)
			se += z[k]
		}
		for k := range z {
			z[k] /= se
		}
		out[i] = z
	}
	return out
}

// GroupKFold is sklearn's GroupKFold(n_splits=k) without shuffling: groups (sorted as np.unique does) go,
// largest first, to the fold with the fewest samples so far. It returns the test indexes of each fold.
func GroupKFold(groups []string, k int) [][]int {
	uniq := map[string]bool{}
	for _, g := range groups {
		uniq[g] = true
	}
	names := make([]string, 0, len(uniq))
	for g := range uniq {
		names = append(names, g)
	}
	sort.Strings(names)
	gi := make(map[string]int, len(names))
	for i, g := range names {
		gi[g] = i
	}
	size := make([]int, len(names))
	for _, g := range groups {
		size[gi[g]]++
	}
	// np.argsort(size, kind="stable")[::-1]
	order := make([]int, len(names))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return size[order[a]] < size[order[b]] })
	for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
		order[i], order[j] = order[j], order[i]
	}
	perFold := make([]int, k)
	fold := make([]int, len(names))
	for _, g := range order {
		light := 0
		for f := 1; f < k; f++ {
			if perFold[f] < perFold[light] {
				light = f
			}
		}
		perFold[light] += size[g]
		fold[g] = light
	}
	out := make([][]int, k)
	for i, g := range groups {
		f := fold[gi[g]]
		out[f] = append(out[f], i)
	}
	return out
}

// MacroF1 is sklearn's f1_score(average="macro", zero_division=0) over the labels seen in either list.
func MacroF1(yt, yp []string) float64 {
	labels := map[string]bool{}
	for i := range yt {
		labels[yt[i]], labels[yp[i]] = true, true
	}
	s := 0.0
	for l := range labels {
		var tp, fp, fn float64
		for i := range yt {
			switch {
			case yt[i] == l && yp[i] == l:
				tp++
			case yp[i] == l:
				fp++
			case yt[i] == l:
				fn++
			}
		}
		if tp > 0 {
			s += 2 * tp / (2*tp + fp + fn)
		}
	}
	return s / float64(len(labels))
}

// AUC is the area under the ROC curve (Mann–Whitney, ties counted half), as roc_auc_score for 0/1 labels.
func AUC(y []bool, score []float64) float64 {
	idx := make([]int, len(y))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return score[idx[a]] < score[idx[b]] })
	ranks := make([]float64, len(y))
	for i := 0; i < len(idx); {
		j := i
		for j+1 < len(idx) && score[idx[j+1]] == score[idx[i]] {
			j++
		}
		r := float64(i+j)/2 + 1
		for k := i; k <= j; k++ {
			ranks[idx[k]] = r
		}
		i = j + 1
	}
	var np_, nn, sum float64
	for i, pos := range y {
		if pos {
			np_++
			sum += ranks[i]
		} else {
			nn++
		}
	}
	if np_ == 0 || nn == 0 {
		return math.NaN()
	}
	return (sum - np_*(np_+1)/2) / (np_ * nn)
}

// Spearman is the rank correlation of two equally long lists (average ranks for ties).
func Spearman(a, b []float64) float64 {
	return pearson(rank(a), rank(b))
}

func rank(x []float64) []float64 {
	idx := make([]int, len(x))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return x[idx[a]] < x[idx[b]] })
	r := make([]float64, len(x))
	for i := 0; i < len(idx); {
		j := i
		for j+1 < len(idx) && x[idx[j+1]] == x[idx[i]] {
			j++
		}
		for k := i; k <= j; k++ {
			r[idx[k]] = float64(i+j)/2 + 1
		}
		i = j + 1
	}
	return r
}

func pearson(a, b []float64) float64 {
	n := float64(len(a))
	if n < 2 {
		return math.NaN()
	}
	var ma, mb float64
	for i := range a {
		ma += a[i]
		mb += b[i]
	}
	ma /= n
	mb /= n
	var sab, saa, sbb float64
	for i := range a {
		sab += (a[i] - ma) * (b[i] - mb)
		saa += (a[i] - ma) * (a[i] - ma)
		sbb += (b[i] - mb) * (b[i] - mb)
	}
	return sab / math.Sqrt(saa*sbb)
}
