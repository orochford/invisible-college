package extract

// Ratio is difflib.SequenceMatcher(None, a, b).ratio() (autojunk on) over token sequences, used to report how
// close two extractions are.
func Ratio(a, b []string) float64 {
	if len(a)+len(b) == 0 {
		return 1
	}
	ids := map[string]int{}
	intern := func(xs []string) []int {
		out := make([]int, len(xs))
		for i, x := range xs {
			id, ok := ids[x]
			if !ok {
				id = len(ids)
				ids[x] = id
			}
			out[i] = id
		}
		return out
	}
	sm := newMatcher(intern(a), intern(b))
	return 2 * float64(sm.matches()) / float64(len(a)+len(b))
}

type matcher struct {
	a, b []int
	b2j  map[int][]int
}

func newMatcher(a, b []int) *matcher {
	m := &matcher{a: a, b: b, b2j: map[int][]int{}}
	for j, x := range b {
		m.b2j[x] = append(m.b2j[x], j)
	}
	if n := len(b); n >= 200 { // autojunk: drop elements in more than 1% of b
		ntest := n/100 + 1
		for x, js := range m.b2j {
			if len(js) > ntest {
				delete(m.b2j, x)
			}
		}
	}
	return m
}

func (m *matcher) longest(alo, ahi, blo, bhi int) (int, int, int) {
	besti, bestj, best := alo, blo, 0
	j2len := map[int]int{}
	for i := alo; i < ahi; i++ {
		next := map[int]int{}
		for _, j := range m.b2j[m.a[i]] {
			if j < blo {
				continue
			}
			if j >= bhi {
				break
			}
			k := j2len[j-1] + 1
			next[j] = k
			if k > best {
				besti, bestj, best = i-k+1, j-k+1, k
			}
		}
		j2len = next
	}
	// no junk function, so popular elements extend matches like any other
	for besti > alo && bestj > blo && m.a[besti-1] == m.b[bestj-1] {
		besti, bestj, best = besti-1, bestj-1, best+1
	}
	for besti+best < ahi && bestj+best < bhi && m.a[besti+best] == m.b[bestj+best] {
		best++
	}
	return besti, bestj, best
}

func (m *matcher) matches() int {
	total := 0
	type span struct{ alo, ahi, blo, bhi int }
	queue := []span{{0, len(m.a), 0, len(m.b)}}
	for len(queue) > 0 {
		s := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		i, j, k := m.longest(s.alo, s.ahi, s.blo, s.bhi)
		if k == 0 {
			continue
		}
		total += k
		if s.alo < i && s.blo < j {
			queue = append(queue, span{s.alo, i, s.blo, j})
		}
		if i+k < s.ahi && j+k < s.bhi {
			queue = append(queue, span{i + k, s.ahi, j + k, s.bhi})
		}
	}
	return total
}
