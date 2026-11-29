package sourcecheck

import "sort"

// seqMatcher is Python's difflib.SequenceMatcher(None, a, b, autojunk) without isjunk: find_longest_match,
// get_matching_blocks and ratio give the same answers (same tie-breaking) as CPython 3.12.
type seqMatcher[T comparable] struct {
	a, b []T
	b2j  map[T][]int
}

func newSeqMatcher[T comparable](a, b []T, autojunk bool) *seqMatcher[T] {
	m := &seqMatcher[T]{a: a, b: b, b2j: map[T][]int{}}
	for i, e := range b {
		m.b2j[e] = append(m.b2j[e], i)
	}
	if n := len(b); autojunk && n >= 200 {
		ntest := n/100 + 1
		for e, idx := range m.b2j {
			if len(idx) > ntest {
				delete(m.b2j, e) // "popular": not junk, but never starts a match
			}
		}
	}
	return m
}

type match struct{ a, b, size int }

func (m *seqMatcher[T]) findLongestMatch(alo, ahi, blo, bhi int) match {
	besti, bestj, bestsize := alo, blo, 0
	j2len := map[int]int{}
	for i := alo; i < ahi; i++ {
		newj2len := map[int]int{}
		for _, j := range m.b2j[m.a[i]] {
			if j < blo {
				continue
			}
			if j >= bhi {
				break
			}
			k := j2len[j-1] + 1
			newj2len[j] = k
			if k > bestsize {
				besti, bestj, bestsize = i-k+1, j-k+1, k
			}
		}
		j2len = newj2len
	}
	// no junk: extend over equal (possibly popular) elements on both sides
	for besti > alo && bestj > blo && m.a[besti-1] == m.b[bestj-1] {
		besti, bestj, bestsize = besti-1, bestj-1, bestsize+1
	}
	for besti+bestsize < ahi && bestj+bestsize < bhi && m.a[besti+bestsize] == m.b[bestj+bestsize] {
		bestsize++
	}
	return match{besti, bestj, bestsize}
}

func (m *seqMatcher[T]) matchingBlocks() []match {
	la, lb := len(m.a), len(m.b)
	queue := [][4]int{{0, la, 0, lb}}
	var blocks []match
	for len(queue) > 0 {
		q := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		alo, ahi, blo, bhi := q[0], q[1], q[2], q[3]
		x := m.findLongestMatch(alo, ahi, blo, bhi)
		if x.size > 0 {
			blocks = append(blocks, x)
			if alo < x.a && blo < x.b {
				queue = append(queue, [4]int{alo, x.a, blo, x.b})
			}
			if x.a+x.size < ahi && x.b+x.size < bhi {
				queue = append(queue, [4]int{x.a + x.size, ahi, x.b + x.size, bhi})
			}
		}
	}
	sort.Slice(blocks, func(i, j int) bool {
		if blocks[i].a != blocks[j].a {
			return blocks[i].a < blocks[j].a
		}
		if blocks[i].b != blocks[j].b {
			return blocks[i].b < blocks[j].b
		}
		return blocks[i].size < blocks[j].size
	})
	var out []match
	i1, j1, k1 := 0, 0, 0
	for _, x := range blocks {
		if i1+k1 == x.a && j1+k1 == x.b {
			k1 += x.size
		} else {
			if k1 > 0 {
				out = append(out, match{i1, j1, k1})
			}
			i1, j1, k1 = x.a, x.b, x.size
		}
	}
	if k1 > 0 {
		out = append(out, match{i1, j1, k1})
	}
	return append(out, match{la, lb, 0})
}

func (m *seqMatcher[T]) ratio() float64 {
	n := 0
	for _, x := range m.matchingBlocks() {
		n += x.size
	}
	if l := len(m.a) + len(m.b); l > 0 {
		return 2.0 * float64(n) / float64(l)
	}
	return 1.0
}

// strRatio is SequenceMatcher(None, a, b).ratio() on two strings (code points, autojunk on).
func strRatio(a, b string) float64 {
	return newSeqMatcher([]rune(a), []rune(b), true).ratio()
}
