package stats

import (
	"math"
	"sort"
)

// Labels turns a partition into a label per id (the community's index).
func Labels(parts [][]int64) map[int64]int {
	out := map[int64]int{}
	for c, ids := range parts {
		for _, id := range ids {
			out[id] = c
		}
	}
	return out
}

// contingency counts, over the ids both partitions label, how many fall in (community of a, community of b).
func contingency(a, b map[int64]int) (map[[2]int]float64, map[int]float64, map[int]float64, float64) {
	nij := map[[2]int]float64{}
	ai, bj := map[int]float64{}, map[int]float64{}
	n := 0.0
	for id, ca := range a {
		cb, ok := b[id]
		if !ok {
			continue
		}
		nij[[2]int{ca, cb}]++
		ai[ca]++
		bj[cb]++
		n++
	}
	return nij, ai, bj, n
}

func comb2(x float64) float64 { return x * (x - 1) / 2 }

// ARI is the adjusted Rand index between two partitions (over the ids both label), as
// sklearn.metrics.adjusted_rand_score.
func ARI(a, b map[int64]int) float64 {
	nij, ai, bj, n := contingency(a, b)
	var sij, sa, sb float64
	for _, v := range nij {
		sij += comb2(v)
	}
	for _, v := range ai {
		sa += comb2(v)
	}
	for _, v := range bj {
		sb += comb2(v)
	}
	expected := sa * sb / comb2(n)
	max := (sa + sb) / 2
	if max == expected {
		return 1
	}
	return (sij - expected) / (max - expected)
}

// NMI is normalised mutual information with the arithmetic-mean normaliser (sklearn's default).
func NMI(a, b map[int64]int) float64 {
	nij, ai, bj, n := contingency(a, b)
	if n == 0 {
		return 0
	}
	mi := 0.0
	for k, v := range nij {
		mi += v / n * math.Log(v*n/(ai[k[0]]*bj[k[1]]))
	}
	h := func(m map[int]float64) float64 {
		s := 0.0
		for _, v := range m {
			s -= v / n * math.Log(v/n)
		}
		return s
	}
	ha, hb := h(ai), h(bj)
	if ha == 0 && hb == 0 {
		return 1
	}
	return mi / ((ha + hb) / 2)
}

// Match is the best-matching community of another partition for one community.
type Match struct {
	Index   int     // index in the other partition (-1 when none overlaps)
	Jaccard float64 // |A∩B| / |A∪B|
	Common  int
}

// BestMatch finds, for community c, the community of other with the highest Jaccard overlap.
func BestMatch(c []int64, other [][]int64, otherLabels map[int64]int) Match {
	counts := map[int]int{}
	for _, id := range c {
		if k, ok := otherLabels[id]; ok {
			counts[k]++
		}
	}
	best := Match{Index: -1}
	keys := make([]int, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		inter := counts[k]
		j := float64(inter) / float64(len(c)+len(other[k])-inter)
		if j > best.Jaccard {
			best = Match{k, j, inter}
		}
	}
	return best
}

// Stability is graph_analysis.stability: for each base community, the mean over the other partitions of its best
// Jaccard overlap there; overall = the size-weighted mean.
func Stability(base [][]int64, others [][][]int64) (float64, []float64) {
	per := make([]float64, len(base))
	labels := make([]map[int64]int, len(others))
	for i, o := range others {
		labels[i] = Labels(o)
	}
	total, sum := 0, 0.0
	for i, c := range base {
		if len(others) == 0 {
			per[i] = 1
		} else {
			s := 0.0
			for k, o := range others {
				s += BestMatch(c, o, labels[k]).Jaccard
			}
			per[i] = s / float64(len(others))
		}
		total += len(c)
		sum += per[i] * float64(len(c))
	}
	if total == 0 {
		return 0, per
	}
	return sum / float64(total), per
}

// Memberships maps each id to every set holding it (for sets that may overlap, such as flaps).
func Memberships(sets [][]int64) map[int64][]int {
	out := map[int64][]int{}
	for i, s := range sets {
		for _, id := range s {
			out[id] = append(out[id], i)
		}
	}
	return out
}

// BestMatchOverlapping is BestMatch for sets that may overlap: the set of others with the highest Jaccard
// overlap with c (ties: the lowest index).
func BestMatchOverlapping(c []int64, others [][]int64, mem map[int64][]int) Match {
	counts := map[int]int{}
	for _, id := range c {
		for _, k := range mem[id] {
			counts[k]++
		}
	}
	best := Match{Index: -1}
	keys := make([]int, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		inter := counts[k]
		j := float64(inter) / float64(len(c)+len(others[k])-inter)
		if j > best.Jaccard {
			best = Match{k, j, inter}
		}
	}
	return best
}
