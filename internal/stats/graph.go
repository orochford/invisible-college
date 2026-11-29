// Package stats holds the statistics the analysis jobs use, in pure Go (gonum, no cgo): Louvain communities and
// modularity, partition comparison (adjusted Rand index, normalised mutual information, best-match Jaccard),
// sampled betweenness, Poisson tails, TF-IDF and multinomial logistic regression.
//
// It replaces networkx, scipy and scikit-learn for graph_analysis.py, flaps.py and resemblance.py. Nothing here
// touches a database; internal/clijobs loads the inputs and decides what is written.
package stats

import (
	"container/heap"
	"math"
	"math/rand/v2"
	"sort"

	"gonum.org/v1/gonum/graph"
	"gonum.org/v1/gonum/graph/community"
	"gonum.org/v1/gonum/graph/simple"
)

// Edge is one undirected, weighted tie between two node ids.
type Edge struct {
	A, B   int64
	Weight float64
}

// Graph is an undirected weighted graph with adjacency lists, built once from edges. Nodes are the endpoints
// of the edges (as in networkx, where the graph is built with add_edge only).
type Graph struct {
	IDs   []int64       // node ids, ascending
	Index map[int64]int // id -> position in IDs
	Adj   [][]Neighbour // per node position
	Edges []Edge        // as given
	g     *simple.WeightedUndirectedGraph
}

// Neighbour is one entry of an adjacency list.
type Neighbour struct {
	To     int // position in IDs
	Weight float64
}

// NewGraph builds the graph. Duplicate edges are summed (the callers never pass any).
func NewGraph(edges []Edge) *Graph {
	seen := map[int64]bool{}
	for _, e := range edges {
		seen[e.A], seen[e.B] = true, true
	}
	ids := make([]int64, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	idx := make(map[int64]int, len(ids))
	for i, id := range ids {
		idx[id] = i
	}
	g := &Graph{IDs: ids, Index: idx, Adj: make([][]Neighbour, len(ids)), Edges: edges,
		g: simple.NewWeightedUndirectedGraph(0, 0)}
	for _, id := range ids {
		g.g.AddNode(simple.Node(id))
	}
	for _, e := range edges {
		a, b := idx[e.A], idx[e.B]
		g.Adj[a] = append(g.Adj[a], Neighbour{b, e.Weight})
		g.Adj[b] = append(g.Adj[b], Neighbour{a, e.Weight})
		w := e.Weight
		if old := g.g.WeightedEdge(e.A, e.B); old != nil {
			w += old.Weight()
		}
		g.g.SetWeightedEdge(simple.WeightedEdge{F: simple.Node(e.A), T: simple.Node(e.B), W: w})
	}
	return g
}

// Strength is the weighted degree of every node (networkx g.degree(weight=...)).
func (g *Graph) Strength() []float64 {
	out := make([]float64, len(g.IDs))
	for i, ns := range g.Adj {
		for _, n := range ns {
			out[i] += n.Weight
		}
	}
	return out
}

// Louvain is gonum's Louvain modularisation at resolution 1 with this seed, flattened to its top level:
// communities of node ids, each sorted, the communities sorted by size (largest first, then smallest id).
func (g *Graph) Louvain(seed uint64) [][]int64 {
	r := community.Modularize(g.g, 1.0, rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	var out [][]int64
	for _, c := range r.Communities() {
		ids := make([]int64, len(c))
		for i, n := range c {
			ids[i] = n.ID()
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		out = append(out, ids)
	}
	SortCommunities(out)
	return out
}

// SortCommunities orders communities by size (largest first), then by their smallest id, so runs compare.
func SortCommunities(cs [][]int64) {
	sort.SliceStable(cs, func(i, j int) bool {
		if len(cs[i]) != len(cs[j]) {
			return len(cs[i]) > len(cs[j])
		}
		return cs[i][0] < cs[j][0]
	})
}

// Modularity is Newman's weighted modularity at resolution 1 (networkx modularity(g, parts, weight=...)).
func (g *Graph) Modularity(parts [][]int64) float64 {
	member := map[int64]int{}
	for c, ids := range parts {
		for _, id := range ids {
			member[id] = c
		}
	}
	var m2 float64 // 2m
	str := g.Strength()
	for _, s := range str {
		m2 += s
	}
	if m2 == 0 {
		return 0
	}
	in := make([]float64, len(parts))  // sum of A_ij inside (both directions)
	tot := make([]float64, len(parts)) // sum of strengths
	for i, ns := range g.Adj {
		ci, ok := member[g.IDs[i]]
		if !ok {
			continue
		}
		tot[ci] += str[i]
		for _, n := range ns {
			if cj, ok := member[g.IDs[n.To]]; ok && cj == ci {
				in[ci] += n.Weight
			}
		}
	}
	q := 0.0
	for c := range parts {
		q += in[c]/m2 - (tot[c]/m2)*(tot[c]/m2)
	}
	return q
}

// GonumQ is gonum's own modularity score for the partition (a cross-check of Modularity).
func (g *Graph) GonumQ(parts [][]int64) float64 {
	cs := make([][]graph.Node, len(parts))
	for i, p := range parts {
		for _, id := range p {
			cs[i] = append(cs[i], simple.Node(id))
		}
	}
	return community.Q(g.g, cs, 1.0)
}

// Participation is 1 - sum over communities of (weight to that community / total weight)^2, per node position.
func (g *Graph) Participation(member map[int64]int) []float64 {
	out := make([]float64, len(g.IDs))
	for i, ns := range g.Adj {
		by := map[int]float64{}
		tot := 0.0
		for _, n := range ns {
			by[member[g.IDs[n.To]]] += n.Weight
			tot += n.Weight
		}
		if tot == 0 {
			continue
		}
		s := 0.0
		for _, w := range by {
			s += (w / tot) * (w / tot)
		}
		out[i] = 1 - s
	}
	return out
}

// Betweenness is Brandes' betweenness centrality on distances 1/weight, from k sources sampled with this seed
// (all nodes when k >= n), normalised as networkx does (1/((n-1)(n-2)), times n/k when sampled). Values are
// per node position.
func (g *Graph) Betweenness(k int, seed uint64) []float64 {
	n := len(g.IDs)
	bc := make([]float64, n)
	if n < 3 {
		return bc
	}
	sources := make([]int, n)
	for i := range sources {
		sources[i] = i
	}
	sampled := k < n
	if sampled {
		r := rand.New(rand.NewPCG(seed, seed+1))
		r.Shuffle(n, func(i, j int) { sources[i], sources[j] = sources[j], sources[i] })
		sources = sources[:k]
	}
	dist := make([]float64, n)
	sigma := make([]float64, n)
	delta := make([]float64, n)
	preds := make([][]int, n)
	var order []int
	for _, s := range sources {
		for i := range dist {
			dist[i] = math.Inf(1)
			sigma[i], delta[i] = 0, 0
			preds[i] = preds[i][:0]
		}
		order = order[:0]
		dist[s], sigma[s] = 0, 1
		pq := &distHeap{{s, 0}}
		done := make(map[int]bool)
		for pq.Len() > 0 {
			it := heap.Pop(pq).(distItem)
			v := it.node
			if done[v] || it.d > dist[v] {
				continue
			}
			done[v] = true
			order = append(order, v)
			for _, nb := range g.Adj[v] {
				d := dist[v] + 1/nb.Weight
				w := nb.To
				switch {
				case d < dist[w]:
					dist[w] = d
					sigma[w] = sigma[v]
					preds[w] = append(preds[w][:0], v)
					heap.Push(pq, distItem{w, d})
				case d == dist[w]:
					sigma[w] += sigma[v]
					preds[w] = append(preds[w], v)
				}
			}
		}
		for i := len(order) - 1; i >= 0; i-- {
			w := order[i]
			for _, v := range preds[w] {
				delta[v] += sigma[v] / sigma[w] * (1 + delta[w])
			}
			if w != s {
				bc[w] += delta[w]
			}
		}
	}
	scale := 1 / float64((n-1)*(n-2))
	if sampled {
		scale *= float64(n) / float64(k)
	}
	for i := range bc {
		bc[i] *= scale
	}
	return bc
}

type distItem struct {
	node int
	d    float64
}
type distHeap []distItem

func (h distHeap) Len() int           { return len(h) }
func (h distHeap) Less(i, j int) bool { return h[i].d < h[j].d }
func (h distHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *distHeap) Push(x any)        { *h = append(*h, x.(distItem)) }
func (h *distHeap) Pop() any          { o := *h; it := o[len(o)-1]; *h = o[:len(o)-1]; return it }
