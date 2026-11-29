package clijobs

// The networkx pieces claims.lineage uses (simple_cycles with a length bound, over CPython set order), a copy of
// internal/web's port (pages_claims.go).

// linSet is a CPython set of positive ints: same table, probing and resizing, so iteration order matches.
type linSet struct {
	table      []int64
	fill, used int
}

func newLinSet(xs ...int64) *linSet {
	s := &linSet{table: make([]int64, 8)}
	for _, x := range xs {
		s.Add(x)
	}
	return s
}

func (s *linSet) Has(x int64) bool {
	for _, v := range s.table {
		if v == x {
			return true
		}
	}
	return false
}

func (s *linSet) Len() int { return s.used }

func (s *linSet) Items() []int64 {
	var out []int64
	for _, v := range s.table {
		if v != 0 {
			out = append(out, v)
		}
	}
	return out
}

const linProbes = 9

func linSetSlot(table []int64, x int64, stopAtEqual bool) int {
	mask := uint64(len(table) - 1)
	h := uint64(x)
	perturb := h
	i := h & mask
	for {
		probes := 0
		if i+linProbes <= mask {
			probes = linProbes
		}
		for j := uint64(0); j <= uint64(probes); j++ {
			v := table[i+j]
			if v == 0 || (stopAtEqual && v == x) {
				return int(i + j)
			}
		}
		perturb >>= 5
		i = (i*5 + 1 + perturb) & mask
	}
}

func (s *linSet) Add(x int64) {
	k := linSetSlot(s.table, x, true)
	if s.table[k] == x {
		return
	}
	s.table[k] = x
	s.fill++
	s.used++
	if s.fill*5 < (len(s.table)-1)*3 {
		return
	}
	minused := s.used * 4
	if s.used > 50000 {
		minused = s.used * 2
	}
	size := 8
	for size <= minused {
		size <<= 1
	}
	old := s.table
	s.table = make([]int64, size)
	for _, v := range old {
		if v != 0 {
			s.table[linSetSlot(s.table, v, false)] = v
		}
	}
	s.fill = s.used
}

// ---------------------------------------------------------------- the networkx analysis

// linGraph is a DiGraph with insertion-ordered nodes and adjacency.
type linGraph struct {
	nodes []int64
	adj   map[int64][]int64
}

func (g *linGraph) addNode(n int64) {
	if _, ok := g.adj[n]; !ok {
		g.adj[n] = nil
		g.nodes = append(g.nodes, n)
	}
}

func (g *linGraph) addEdge(a, b int64) {
	g.addNode(a)
	g.addNode(b)
	for _, x := range g.adj[a] {
		if x == b {
			return
		}
	}
	g.adj[a] = append(g.adj[a], b)
}

func (g *linGraph) removeNode(v int64) {
	if _, ok := g.adj[v]; !ok {
		return
	}
	delete(g.adj, v)
	for i, n := range g.nodes {
		if n == v {
			g.nodes = append(g.nodes[:i:i], g.nodes[i+1:]...)
			break
		}
	}
	for n, nb := range g.adj {
		var keep []int64
		for _, x := range nb {
			if x != v {
				keep = append(keep, x)
			}
		}
		g.adj[n] = keep
	}
}

// linView is G.subgraph(c): nodes and neighbours filtered by a node set, iterated as networkx's FilterAtlas does
// (over the set when it is less than half the size of what it filters, else in the graph's order).
type linView struct {
	g    *linGraph
	keep *linSet // show_nodes.nodes
}

func linFilterOrder(order []int64, keep *linSet, in func(int64) bool) []int64 {
	var out []int64
	if 2*keep.Len() < len(order) {
		for _, n := range keep.Items() {
			if in(n) {
				out = append(out, n)
			}
		}
		return out
	}
	for _, n := range order {
		if keep.Has(n) {
			out = append(out, n)
		}
	}
	return out
}

func (v *linView) Nodes() []int64 {
	return linFilterOrder(v.g.nodes, v.keep, func(n int64) bool { _, ok := v.g.adj[n]; return ok })
}

func (v *linView) Nbrs(n int64) []int64 {
	// FilterAdjacency's inner atlas filters with a plain function (no .nodes): always the adjacency order
	var out []int64
	for _, x := range v.g.adj[n] {
		if v.keep.Has(x) {
			out = append(out, x)
		}
	}
	return out
}

// linSCC is networkx.strongly_connected_components over a view.
func linSCC(nodes []int64, nbrs func(int64) []int64) []*linSet {
	var out []*linSet
	N := len(nodes)
	if N == 0 {
		return nil
	}
	lowlink := map[int64]int{}
	found := map[int64]bool{}
	var dfsV []int64
	var dfsIt [][]int64
	var dfsLead []bool
	var comp []int64
	index := 0
	for _, source := range nodes {
		if _, ok := lowlink[source]; ok {
			continue
		}
		index++
		rootLow := index
		lowlink[source] = index
		dfsV = append(dfsV, source)
		dfsIt = append(dfsIt, nbrs(source))
		dfsLead = append(dfsLead, true)
		for len(dfsV) > 0 {
			v := dfsV[len(dfsV)-1]
			pushed := false
			for len(dfsIt[len(dfsIt)-1]) > 0 {
				it := dfsIt[len(dfsIt)-1]
				w := it[0]
				dfsIt[len(dfsIt)-1] = it[1:]
				if _, ok := lowlink[w]; !ok {
					index++
					lowlink[w] = index
					dfsV = append(dfsV, w)
					dfsIt = append(dfsIt, nbrs(w))
					dfsLead = append(dfsLead, true)
					pushed = true
					break
				}
				if !found[w] && lowlink[v] > lowlink[w] {
					dfsLead[len(dfsLead)-1] = false
					lowlink[v] = lowlink[w]
					if lowlink[v] == rootLow && index == N {
						s := newLinSet(comp...)
						for _, x := range dfsV {
							s.Add(x)
						}
						return append(out, s)
					}
				}
			}
			if pushed {
				continue
			}
			dfsV = dfsV[:len(dfsV)-1]
			dfsIt = dfsIt[:len(dfsIt)-1]
			lead := dfsLead[len(dfsLead)-1]
			dfsLead = dfsLead[:len(dfsLead)-1]
			if lead {
				vLow := lowlink[v]
				s := newLinSet(v)
				for len(comp) > 0 && lowlink[comp[len(comp)-1]] >= vLow {
					s.Add(comp[len(comp)-1])
					comp = comp[:len(comp)-1]
				}
				for _, x := range s.Items() {
					found[x] = true
				}
				out = append(out, s)
			} else {
				comp = append(comp, v)
				parent := dfsV[len(dfsV)-1]
				if lowlink[parent] > lowlink[v] {
					dfsLead[len(dfsLead)-1] = false
					lowlink[parent] = lowlink[v]
				}
			}
		}
	}
	return out
}

// linBoundedCycles is networkx._bounded_cycle_search (Gupta and Suzumura).
func linBoundedCycles(nbrsOf func(int64) []int64, start int64, L int, yield func([]int64)) {
	cache := map[int64][]int64{}
	nb := func(v int64) []int64 {
		if c, ok := cache[v]; ok {
			return c
		}
		cache[v] = nbrsOf(v)
		return cache[v]
	}
	path := []int64{start}
	lock := map[int64]int{start: 0}
	lockGet := func(v int64) int {
		if x, ok := lock[v]; ok {
			return x
		}
		return L
	}
	B := map[int64]map[int64]bool{}
	stack := [][]int64{nb(start)}
	blen := []int{L}
	for len(stack) > 0 {
		pushed := false
		for len(stack[len(stack)-1]) > 0 {
			it := stack[len(stack)-1]
			w := it[0]
			stack[len(stack)-1] = it[1:]
			if w == start {
				yield(append([]int64(nil), path...))
				blen[len(blen)-1] = 1
			} else if len(path) < lockGet(w) {
				path = append(path, w)
				blen = append(blen, L)
				lock[w] = len(path)
				stack = append(stack, nb(w))
				pushed = true
				break
			}
		}
		if pushed {
			continue
		}
		stack = stack[:len(stack)-1]
		v := path[len(path)-1]
		path = path[:len(path)-1]
		bl := blen[len(blen)-1]
		blen = blen[:len(blen)-1]
		if len(blen) > 0 {
			blen[len(blen)-1] = min(blen[len(blen)-1], bl)
		}
		if bl < L {
			type item struct {
				bl int
				u  int64
			}
			relax := []item{{bl, v}}
			for len(relax) > 0 {
				it := relax[len(relax)-1]
				relax = relax[:len(relax)-1]
				if lockGet(it.u) < L-it.bl+1 {
					lock[it.u] = L - it.bl + 1
					for w := range B[it.u] {
						inPath := false
						for _, p := range path {
							inPath = inPath || p == w
						}
						if !inPath {
							relax = append(relax, item{it.bl + 1, w})
						}
					}
				}
			}
		} else {
			for _, w := range nb(v) {
				if B[w] == nil {
					B[w] = map[int64]bool{}
				}
				B[w][v] = true
			}
		}
	}
}

// linSimpleCycles is networkx.simple_cycles(G, length_bound) for a DiGraph without self-loops.
func linSimpleCycles(nodes []int64, edges [][2]int64, L int, limit int) [][]int64 {
	g := &linGraph{adj: map[int64][]int64{}}
	// G = nx.DiGraph((u, v) for u, Gu in G.adj.items() for v in Gu if v != u)
	orig := &linGraph{adj: map[int64][]int64{}}
	for _, n := range nodes {
		orig.addNode(n)
	}
	for _, e := range edges {
		orig.addEdge(e[0], e[1])
	}
	for _, u := range orig.nodes {
		for _, v := range orig.adj[u] {
			if v != u {
				g.addEdge(u, v)
			}
		}
	}
	var out [][]int64
	var comps []*linSet
	for _, c := range linSCC(g.nodes, func(n int64) []int64 { return g.adj[n] }) {
		if c.Len() >= 2 {
			comps = append(comps, c)
		}
	}
	for len(comps) > 0 && len(out) < limit {
		c := comps[len(comps)-1]
		comps = comps[:len(comps)-1]
		keep := newLinSet()
		for _, n := range c.Items() { // G.nbunch_iter(c): the members still in G, in c's order
			if _, ok := g.adj[n]; ok {
				keep.Add(n)
			}
		}
		gc := &linView{g: g, keep: keep}
		v := c.Items()[0]
		linBoundedCycles(gc.Nbrs, v, L, func(p []int64) {
			if len(out) < limit {
				out = append(out, p)
			}
		})
		g.removeNode(v)
		for _, c2 := range linSCC(gc.Nodes(), gc.Nbrs) {
			if c2.Len() >= 2 {
				comps = append(comps, c2)
			}
		}
	}
	return out
}
