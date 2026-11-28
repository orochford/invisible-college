package clijobs

import (
	"fmt"
	"testing"
)

// The values are Python's: random.Random(seed).sample(range(n), k) (first `prefix` of them).
func TestPyRandomSampleMatchesPython(t *testing.T) {
	for _, c := range []struct {
		seed         uint64
		n, k, prefix int
		want         string
	}{{7, 100, 10, 10, "[41 19 50 83 6 9 68 12 46 74]"}, {7, 10, 3, 3, "[5 2 6]"}, {7, 5000, 40, 5, "[2652 1235 3234 395 593]"},
		{12345678901, 30, 30, 6, "[19 10 27 12 11 17]"}} {
		if got := fmt.Sprint(newPyRandom(c.seed).sample(c.n, c.k)[:c.prefix]); got != c.want {
			t.Errorf("seed %d sample(%d, %d) = %s, want %s", c.seed, c.n, c.k, got, c.want)
		}
	}
}
