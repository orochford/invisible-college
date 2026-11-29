package stats

import (
	"math"

	"gonum.org/v1/gonum/mathext"
	"gonum.org/v1/gonum/stat/distuv"
)

// PoissonTail is P(X >= k) for X ~ Poisson(mu), as flaps._poisson_sf (scipy.stats.poisson.sf(k-1, mu)).
// It is the regularised lower incomplete gamma P(k, mu), computed directly so tiny tails (1e-100) keep their
// precision instead of vanishing in 1 - CDF.
func PoissonTail(k int, mu float64) float64 {
	if k <= 0 {
		return 1
	}
	if mu <= 0 {
		return 0
	}
	return mathext.GammaIncReg(float64(k), mu)
}

// PoissonTailCDF is the same tail as 1 - distuv's CDF(k-1): only good to about 1e-16, kept for the tests.
func PoissonTailCDF(k int, mu float64) float64 {
	if k <= 0 {
		return 1
	}
	if mu <= 0 {
		return 0
	}
	return distuv.Poisson{Lambda: mu}.Survival(float64(k - 1))
}

// PySum is Python 3.12+'s sum() of floats: Neumaier-compensated, so a mean computed in Go has the same bits.
func PySum(xs []float64) float64 {
	s, c := 0.0, 0.0
	for _, x := range xs {
		t := s + x
		if math.Abs(s) >= math.Abs(x) {
			c += (s - t) + x
		} else {
			c += (x - t) + s
		}
		s = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		s += c
	}
	return s
}
