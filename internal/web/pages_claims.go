package web

// Claim lineage (dixie/web_claims.py, data from dixie/claims.py): GET /claims, /claims/<thread>, /claims/e/<entity>.
// The lineage is computed per request as dixie.claims.lineage does: the attestations of a thread, the sources'
// dates, citation edges found in the evidence, and the networkx analysis (cycles, independence), ported with
// CPython's set ordering so the cycles come out in the same order and rotation.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"dixie/webassets"
)

// ---------------------------------------------------------------- Python helpers

// clH is pageview._h: html.escape(str(s or "")).
func clH(v any) string {
	if !anJtruthy(v) {
		return ""
	}
	return H(anPyStr(v))
}

// pyFold is dixie.graph_audit.fold: NFKD, combining marks dropped, lower case.
func pyFold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(s) {
		if norm.NFD.PropertiesString(string(r)).CCC() != 0 {
			continue
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// pyWordMap maps each rune to one ASCII byte of the same regex class, so a Go regexp with \b over the result
// matches where Python's Unicode-aware \b would, and byte offsets are code point offsets of s: ASCII stays, other
// word characters (letters, numbers) become 'x', anything else '#'.
func pyWordMap(s string) string {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r < 0x80:
			b = append(b, byte(r))
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			b = append(b, 'x')
		default:
			b = append(b, '#')
		}
	}
	return string(b)
}

// runeSlice is Python's s[i:j] on code points (j < 0 means to the end).
func runeSlice(s string, i, j int) string {
	rs := []rune(s)
	if i < 0 {
		i = 0
	}
	if j < 0 || j > len(rs) {
		j = len(rs)
	}
	if i >= j {
		return ""
	}
	return string(rs[i:j])
}

// pySet is a CPython set of positive ints: same table, probing and resizing, so iteration order matches.
type pySet struct {
	table      []int64
	fill, used int
}

func newPySet(xs ...int64) *pySet {
	s := &pySet{table: make([]int64, 8)}
	for _, x := range xs {
		s.Add(x)
	}
	return s
}

func (s *pySet) Has(x int64) bool {
	for _, v := range s.table {
		if v == x {
			return true
		}
	}
	return false
}

func (s *pySet) Len() int { return s.used }

func (s *pySet) Items() []int64 {
	var out []int64
	for _, v := range s.table {
		if v != 0 {
			out = append(out, v)
		}
	}
	return out
}

const pyLinearProbes = 9

func pySetSlot(table []int64, x int64, stopAtEqual bool) int {
	mask := uint64(len(table) - 1)
	h := uint64(x)
	perturb := h
	i := h & mask
	for {
		probes := 0
		if i+pyLinearProbes <= mask {
			probes = pyLinearProbes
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

func (s *pySet) Add(x int64) {
	k := pySetSlot(s.table, x, true)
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
			s.table[pySetSlot(s.table, v, false)] = v
		}
	}
	s.fill = s.used
}

// ---------------------------------------------------------------- the networkx analysis

// nxGraph is a DiGraph with insertion-ordered nodes and adjacency.
type nxGraph struct {
	nodes []int64
	adj   map[int64][]int64
}

func (g *nxGraph) addNode(n int64) {
	if _, ok := g.adj[n]; !ok {
		g.adj[n] = nil
		g.nodes = append(g.nodes, n)
	}
}

func (g *nxGraph) addEdge(a, b int64) {
	g.addNode(a)
	g.addNode(b)
	for _, x := range g.adj[a] {
		if x == b {
			return
		}
	}
	g.adj[a] = append(g.adj[a], b)
}

func (g *nxGraph) removeNode(v int64) {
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

// nxView is G.subgraph(c): nodes and neighbours filtered by a node set, iterated as networkx's FilterAtlas does
// (over the set when it is less than half the size of what it filters, else in the graph's order).
type nxView struct {
	g    *nxGraph
	keep *pySet // show_nodes.nodes
}

func filterOrder(order []int64, keep *pySet, in func(int64) bool) []int64 {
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

func (v *nxView) Nodes() []int64 {
	return filterOrder(v.g.nodes, v.keep, func(n int64) bool { _, ok := v.g.adj[n]; return ok })
}

func (v *nxView) Nbrs(n int64) []int64 {
	// FilterAdjacency's inner atlas filters with a plain function (no .nodes): always the adjacency order
	var out []int64
	for _, x := range v.g.adj[n] {
		if v.keep.Has(x) {
			out = append(out, x)
		}
	}
	return out
}

// nxSCC is networkx.strongly_connected_components over a view.
func nxSCC(nodes []int64, nbrs func(int64) []int64) []*pySet {
	var out []*pySet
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
						s := newPySet(comp...)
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
				s := newPySet(v)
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

// nxBoundedCycles is networkx._bounded_cycle_search (Gupta and Suzumura).
func nxBoundedCycles(nbrsOf func(int64) []int64, start int64, L int, yield func([]int64)) {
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

// nxSimpleCycles is networkx.simple_cycles(G, length_bound) for a DiGraph without self-loops.
func nxSimpleCycles(nodes []int64, edges [][2]int64, L int, limit int) [][]int64 {
	g := &nxGraph{adj: map[int64][]int64{}}
	// G = nx.DiGraph((u, v) for u, Gu in G.adj.items() for v in Gu if v != u)
	orig := &nxGraph{adj: map[int64][]int64{}}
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
	var comps []*pySet
	for _, c := range nxSCC(g.nodes, func(n int64) []int64 { return g.adj[n] }) {
		if c.Len() >= 2 {
			comps = append(comps, c)
		}
	}
	for len(comps) > 0 && len(out) < limit {
		c := comps[len(comps)-1]
		comps = comps[:len(comps)-1]
		keep := newPySet()
		for _, n := range c.Items() { // G.nbunch_iter(c): the members still in G, in c's order
			if _, ok := g.adj[n]; ok {
				keep.Add(n)
			}
		}
		gc := &nxView{g: g, keep: keep}
		v := c.Items()[0]
		nxBoundedCycles(gc.Nbrs, v, L, func(p []int64) {
			if len(out) < limit {
				out = append(out, p)
			}
		})
		g.removeNode(v)
		for _, c2 := range nxSCC(gc.Nodes(), gc.Nbrs) {
			if c2.Len() >= 2 {
				comps = append(comps, c2)
			}
		}
	}
	return out
}

// ---------------------------------------------------------------- lineage (dixie/claims.py)

var reYearOf = regexp.MustCompile(`\b(1[6-9]\d\d|20\d\d)\b`)
var reRecordYear = regexp.MustCompile(`\b(19[2-9]\d|20[0-2]\d)\b`)
var reQuoteYear = regexp.MustCompile(`\b(19\d\d|20[0-2]\d)\b`)
var reNonAlnum = regexp.MustCompile(`[^a-z0-9 ]+`)

func clYearOf(published *string) *int {
	m := reYearOf.FindStringSubmatchIndex(pyWordMap(anSp(published)))
	if m == nil {
		return nil
	}
	y, _ := strconv.Atoi(pyWordMap(anSp(published))[m[2]:m[3]])
	return &y
}

func clQuoteYear(q string) int {
	best := 0
	for _, m := range reQuoteYear.FindAllString(pyWordMap(q), -1) {
		y, _ := strconv.Atoi(m)
		if best == 0 || y < best {
			best = y
		}
	}
	return best
}

func clNormTitle(t string) string {
	s := reNonAlnum.ReplaceAllString(strings.ToLower(t), " ")
	s, _, _ = strings.Cut(s, ":")
	return strings.TrimSpace(s)
}

var reAuthorSplit = regexp.MustCompile(`[;,&]| and `)
var reAuthorSplit2 = regexp.MustCompile(`[;&]| and `)
var reParen = regexp.MustCompile(`\(.*?\)`)
var reNameWord = regexp.MustCompile(`[A-Za-zÀ-ÿ'-]+`)

func clSurname(author *string) string {
	if anSp(author) == "" {
		return ""
	}
	first := strings.TrimSpace(reAuthorSplit.Split(*author, 2)[0])
	first = strings.TrimSpace(reParen.ReplaceAllString(first, ""))
	var words []string
	for _, w := range reNameWord.FindAllString(first, -1) {
		if len([]rune(w)) > 1 {
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		return ""
	}
	return words[len(words)-1]
}

type clClaim struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type clActor struct {
	ID     int64
	Name   string
	Type   *string
	Stance string
}

type clItem struct {
	Stance string
	Page   *int64
	Quote  *string
}

type clSource struct {
	Doc                int64
	Title              string
	Author, Collection *string
	Year               *int
	DateBasis          string
	Asserts, Disputes  int
	Mentions           int
	actorOrder         []int64
	actors             map[int64]*clActor
	Items              []clItem
	Cites              []int64
	analysed           bool
}

type clEdge struct {
	From       int64  `json:"from"`
	To         int64  `json:"to"`
	How        string `json:"how"`
	Confidence string `json:"confidence"`
	Detail     string `json:"detail"`
}

type clLineage struct {
	ThreadID     *int64
	Title        string
	Claims       []clClaim
	Sources      []*clSource
	EarliestYear *int
	Earliest     []int64
	Counts       map[string]int
	Edges        []clEdge
	Cycles       [][]int64
	Anachronisms []clEdge
	Independent  int
}

var errNoClaim = errors.New("no such claim")

// clResolve is dixie.claims.resolve for an int ref. A ref is tried as a thread id first, then as a claim entity;
// with entity set (the /claims/e/<id> route) it is only an entity, so an entity id that happens to equal some
// thread id still shows the entity's own thread.
func (s *Server) clResolve(ctx context.Context, n int64, entity bool) (*int64, []int64, error) {
	members := func(tid int64) ([]int64, error) {
		rows, err := s.Pool.Query(ctx, "SELECT entity_id FROM claim_thread_members WHERE thread_id=$1", tid)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			out = append(out, id)
		}
		return out, rows.Err()
	}
	if !entity {
		m, err := members(n)
		if err != nil || len(m) > 0 {
			return &n, m, err
		}
	}
	var tid *int64
	if err := s.Pool.QueryRow(ctx, "SELECT thread_id FROM claim_thread_members WHERE entity_id=$1", n).Scan(&tid); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, err
	}
	if tid != nil && *tid != 0 {
		m, err := members(*tid)
		return tid, m, err
	}
	var one int
	err := s.Pool.QueryRow(ctx, "SELECT 1 FROM entities WHERE id=$1 AND type='claim'", n).Scan(&one)
	if err == nil {
		return nil, []int64{n}, nil
	} else if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	return nil, nil, err
}

const clAttestSQL = `
SELECT r.id AS rid, r.rel, (r.dst_id = ANY($1::int[])) AS claim_is_dst,
       o.id AS other_id, o.name AS other, o.type AS other_type, cl.id AS claim_id, cl.name AS claim,
       v.document_id AS doc, v.page_idx AS page, v.quote, d.title, d.author, d.published, c.name AS collection
FROM relations r
JOIN entities cl ON cl.id = CASE WHEN r.dst_id = ANY($1::int[]) THEN r.dst_id ELSE r.src_id END
JOIN entities o ON o.id = CASE WHEN r.dst_id = ANY($1::int[]) THEN r.src_id ELSE r.dst_id END
JOIN evidence v ON v.relation_id = r.id
JOIN documents d ON d.id = v.document_id
LEFT JOIN collections c ON c.id = d.collection_id
WHERE (r.src_id = ANY($1::int[]) OR r.dst_id = ANY($1::int[])) AND r.src_id <> r.dst_id
UNION ALL
SELECT NULL, 'mentions', true, NULL, NULL, NULL, cl.id, cl.name, v.document_id, v.page_idx, v.quote, d.title,
       d.author, d.published, c.name
FROM evidence v JOIN entities cl ON cl.id = v.entity_id JOIN documents d ON d.id = v.document_id
LEFT JOIN collections c ON c.id = d.collection_id
WHERE v.entity_id = ANY($1::int[])
`

var clAssert = map[string]bool{"reported": true, "supports": true, "claimed": true, "testified_to": true, "authored": true,
	"accused": true, "stated": true, "asserted": true}
var clDispute = map[string]bool{"contradicts": true, "denied": true, "refuted": true, "disputes": true}
var clActorTypes = map[string]bool{"person": true, "org": true, "document": true, "program": true}

func clStance(rel string, claimIsDst bool, otherType *string) string {
	ot := anSp(otherType)
	if claimIsDst && clActorTypes[ot] {
		if clAssert[rel] {
			return "asserts"
		}
		if clDispute[rel] {
			return "disputes"
		}
	}
	if !claimIsDst && clDispute[rel] && ot == "claim" {
		return "context"
	}
	return "mentions"
}

// clRecordYears is dixie.claims.record_years.
func (s *Server) clRecordYears(ctx context.Context, docs []int64) (map[int64]int, error) {
	rows, err := s.Pool.Query(ctx,
		"SELECT d.id, d.published, string_agg(p.text, ' ') AS txt FROM documents d "+
			"JOIN collections c ON c.id=d.collection_id AND c.kind='records' "+
			"JOIN doc_pages p ON p.document_id=d.id AND p.idx < 3 WHERE d.id = ANY($1::int[]) GROUP BY d.id, d.published", docs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var pub, txt *string
		if err := rows.Scan(&id, &pub, &txt); err != nil {
			return nil, err
		}
		release := 2100
		if y := clYearOf(pub); y != nil {
			release = *y
		}
		counts := map[int]int{}
		var order []int
		for _, m := range reRecordYear.FindAllString(pyWordMap(anSp(txt)), -1) {
			y, _ := strconv.Atoi(m)
			if y >= release {
				continue
			}
			if counts[y] == 0 {
				order = append(order, y)
			}
			counts[y]++
		}
		best, bestN := 0, 0
		for _, y := range order {
			if counts[y] > bestN {
				best, bestN = y, counts[y]
			}
		}
		if bestN > 0 {
			out[id] = best
		}
	}
	return out, rows.Err()
}

// clLineage builds the lineage of ref: a thread id or a claim entity id, or only an entity id with entity set.
func (s *Server) clLineage(ctx context.Context, ref int64, entity bool) (*clLineage, error) {
	tid, members, err := s.clResolve(ctx, ref, entity)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, errNoClaim
	}
	lin := &clLineage{ThreadID: tid, Counts: map[string]int{}}
	crows, err := s.Pool.Query(ctx, "SELECT id, name FROM entities WHERE id = ANY($1::int[])", members)
	if err != nil {
		return nil, err
	}
	for crows.Next() {
		var c clClaim
		crows.Scan(&c.ID, &c.Name)
		lin.Claims = append(lin.Claims, c)
	}
	crows.Close()
	type att struct {
		rel                     string
		claimIsDst              bool
		otherID                 *int64
		other, otherType        *string
		doc                     int64
		page                    *int64
		quote                   *string
		title                   *string
		author, published, coll *string
	}
	rows, err := s.Pool.Query(ctx, clAttestSQL, members)
	if err != nil {
		return nil, err
	}
	var atts []att
	docSet := map[int64]bool{}
	var docs []int64
	for rows.Next() {
		var a att
		var rid, claimID *int64
		var claim *string
		if err := rows.Scan(&rid, &a.rel, &a.claimIsDst, &a.otherID, &a.other, &a.otherType, &claimID, &claim, &a.doc, &a.page,
			&a.quote, &a.title, &a.author, &a.published, &a.coll); err != nil {
			rows.Close()
			return nil, err
		}
		atts = append(atts, a)
		if !docSet[a.doc] {
			docSet[a.doc] = true
			docs = append(docs, a.doc)
		}
	}
	rows.Close()
	if tid != nil {
		var t *string
		if err := s.Pool.QueryRow(ctx, "SELECT title FROM claim_threads WHERE id=$1", *tid).Scan(&t); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		lin.Title = anSp(t)
	}
	rec, err := s.clRecordYears(ctx, docs)
	if err != nil {
		return nil, err
	}
	if lin.Title == "" {
		if len(lin.Claims) > 0 {
			lin.Title = lin.Claims[0].Name
		} else {
			lin.Title = strconv.FormatInt(ref, 10)
		}
	}
	src := map[int64]*clSource{}
	var srcOrder []*clSource
	for _, a := range atts {
		st := clStance(a.rel, a.claimIsDst, a.otherType)
		if st == "context" {
			continue
		}
		y := clYearOf(a.published)
		basis := ""
		if y != nil {
			basis = "publication year"
		}
		if ry, ok := rec[a.doc]; ok {
			ys := "?"
			if y != nil && *y != 0 {
				ys = strconv.Itoa(*y)
			}
			basis = "the record's own date (most common earlier year on its first pages; released " + ys + ")"
			y = &ry
		} else if y != nil && *y != 0 && anSp(a.coll) != "" && *a.coll != "UFO books" {
			basis = "publication or release year"
		}
		if y == nil {
			if qy := clQuoteYear(anSp(a.quote)); qy != 0 {
				y, basis = &qy, "a year named in the quote"
			}
		}
		sr := src[a.doc]
		if sr == nil {
			sr = &clSource{Doc: a.doc, Title: anSp(a.title), Author: a.author, Collection: a.coll, Year: y, DateBasis: basis,
				actors: map[int64]*clActor{}}
			src[a.doc] = sr
			srcOrder = append(srcOrder, sr)
		}
		if sr.Year == nil && y != nil {
			sr.Year, sr.DateBasis = y, basis
		}
		switch st {
		case "asserts":
			sr.Asserts++
		case "disputes":
			sr.Disputes++
		default:
			sr.Mentions++
		}
		if a.otherID != nil && *a.otherID != 0 {
			if _, ok := sr.actors[*a.otherID]; !ok {
				sr.actorOrder = append(sr.actorOrder, *a.otherID)
			}
			sr.actors[*a.otherID] = &clActor{ID: *a.otherID, Name: anSp(a.other), Type: a.otherType, Stance: st}
		}
		sr.Items = append(sr.Items, clItem{Stance: st, Page: a.page, Quote: a.quote})
	}
	sources := srcOrder
	sort.SliceStable(sources, func(i, j int) bool {
		a, b := sources[i], sources[j]
		if (a.Year == nil) != (b.Year == nil) {
			return a.Year != nil
		}
		ay, by := 0, 0
		if a.Year != nil {
			ay = *a.Year
		}
		if b.Year != nil {
			by = *b.Year
		}
		if ay != by {
			return ay < by
		}
		return a.Title < b.Title
	})
	lin.Sources = sources
	for _, sr := range sources {
		if sr.Year != nil && (lin.EarliestYear == nil || *sr.Year < *lin.EarliestYear) {
			y := *sr.Year
			lin.EarliestYear = &y
		}
		lin.Counts["asserts"] += sr.Asserts
		lin.Counts["disputes"] += sr.Disputes
		lin.Counts["mentions"] += sr.Mentions
	}
	if lin.EarliestYear != nil && *lin.EarliestYear != 0 {
		for _, sr := range sources {
			if sr.Year != nil && *sr.Year == *lin.EarliestYear {
				lin.Earliest = append(lin.Earliest, sr.Doc)
			}
		}
	}
	if len(sources) > 1 {
		if lin.Edges, err = s.clCitationEdges(ctx, sources); err != nil {
			return nil, err
		}
		clAnalyse(lin)
	} else {
		lin.Independent = len(sources)
	}
	return lin, nil
}

func (s *Server) clCitationEdges(ctx context.Context, sources []*clSource) ([]clEdge, error) {
	rank := map[string]int{"high": 2, "medium": 1, "low": 0}
	type key struct{ a, b int64 }
	idx := map[key]int{}
	var edges []clEdge
	add := func(a, b int64, how, conf, detail string) {
		if a == b {
			return
		}
		k := key{a, b}
		i, ok := idx[k]
		if !ok {
			idx[k] = len(edges)
			edges = append(edges, clEdge{a, b, how, conf, detail})
		} else if rank[conf] > rank[edges[i].Confidence] {
			edges[i] = clEdge{a, b, how, conf, detail}
		}
	}
	ids := func(q string, args ...any) ([]int64, error) {
		rows, err := s.Pool.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			out = append(out, id)
		}
		return out, rows.Err()
	}
	owner := map[int64]*pySet{}
	var allIDs []int64
	for _, sr := range sources {
		t := clNormTitle(sr.Title)
		mine := map[int64]bool{}
		if len([]rune(t)) >= 8 {
			got, err := ids("SELECT id FROM entities WHERE type='document' AND (lower(regexp_replace(name,'[^a-zA-Z0-9 ]+',' ','g')) "+
				"LIKE $1 || '%')", anCut(t, 60))
			if err != nil {
				return nil, err
			}
			for _, i := range got {
				mine[i] = true
			}
		}
		if anSp(sr.Author) != "" {
			first := strings.TrimSpace(reAuthorSplit2.Split(*sr.Author, 2)[0])
			got, err := ids("SELECT id FROM entities WHERE type='person' AND lower(name)=lower($1)", first)
			if err != nil {
				return nil, err
			}
			for _, i := range got {
				mine[i] = true
			}
		}
		for i := range mine {
			if owner[i] == nil {
				owner[i] = newPySet()
				allIDs = append(allIDs, i)
			}
			owner[i].Add(sr.Doc)
		}
	}
	if len(allIDs) > 0 {
		rows, err := s.Pool.Query(ctx, "SELECT r.src_id, r.dst_id, (SELECT v.quote FROM evidence v WHERE v.relation_id=r.id LIMIT 1) q "+
			"FROM relations r WHERE r.rel='cites' AND r.src_id = ANY($1::int[]) AND r.dst_id = ANY($1::int[])", allIDs)
		if err != nil {
			return nil, err
		}
		type rel struct {
			src, dst int64
			q        *string
		}
		var rels []rel
		for rows.Next() {
			var x rel
			rows.Scan(&x.src, &x.dst, &x.q)
			rels = append(rels, x)
		}
		rows.Close()
		for _, x := range rels {
			for _, a := range owner[x.src].Items() {
				for _, b := range owner[x.dst].Items() {
					add(a, b, "a 'cites' link in the graph", "medium", anCut(anSp(x.q), 160))
				}
			}
		}
	}
	type page struct {
		doc  int64
		text string
	}
	var pages []page
	for _, sr := range sources {
		seen := map[int64]bool{}
		var idxs []int64
		for _, it := range sr.Items {
			if it.Page != nil && !seen[*it.Page] {
				seen[*it.Page] = true
				idxs = append(idxs, *it.Page)
			}
		}
		if len(idxs) == 0 {
			continue
		}
		sort.Slice(idxs, func(i, j int) bool { return idxs[i] < idxs[j] })
		rows, err := s.Pool.Query(ctx, "SELECT text FROM doc_pages WHERE document_id=$1 AND idx = ANY($2::int[])", sr.Doc, idxs)
		if err != nil {
			return nil, err
		}
		var parts []string
		for rows.Next() {
			var t string
			rows.Scan(&t)
			parts = append(parts, t)
		}
		rows.Close()
		pages = append(pages, page{sr.Doc, strings.Join(parts, "\n")})
	}
	for _, pg := range pages {
		ftext := pyFold(pg.text)
		mapped := pyWordMap(ftext)
		var squashed string
		for _, sb := range sources {
			if sb.Doc == pg.doc {
				continue
			}
			sn := clSurname(sb.Author)
			if sn != "" && len([]rune(sn)) >= 3 && sb.Year != nil && *sb.Year != 0 {
				pat := `\b` + regexp.QuoteMeta(pyWordMap(pyFold(sn))) + `\b[^()\n]{0,40}?[ ,(]\(?` + strconv.Itoa(*sb.Year) + `[a-z]?\b`
				if re, err := regexp.Compile(pat); err == nil {
					if m := re.FindStringIndex(mapped); m != nil {
						add(pg.doc, sb.Doc, "a reference on the page", "high", anCut(runeSlice(pg.text, m[0]-10, m[1]+10), 120))
						continue
					}
				}
			}
			t := clNormTitle(sb.Title)
			if len([]rune(t)) >= 14 {
				if squashed == "" {
					squashed = reNonAlnum.ReplaceAllString(ftext, " ")
				}
				if strings.Contains(squashed, pyFold(t)) {
					add(pg.doc, sb.Doc, "the title named on the page", "medium", anCut(sb.Title, 120))
				}
			}
		}
	}
	return edges, nil
}

func clAnalyse(lin *clLineage) {
	var nodes []int64
	yr := map[int64]int{}
	for _, sr := range lin.Sources {
		nodes = append(nodes, sr.Doc)
		if sr.Year != nil {
			yr[sr.Doc] = *sr.Year
		}
	}
	var edges [][2]int64
	succ := map[int64]map[int64]bool{}
	for _, e := range lin.Edges {
		edges = append(edges, [2]int64{e.From, e.To})
		if succ[e.From] == nil {
			succ[e.From] = map[int64]bool{}
		}
		succ[e.From][e.To] = true
	}
	if len(edges) > 0 {
		lin.Cycles = nxSimpleCycles(nodes, edges, 6, 20)
	}
	for _, e := range lin.Edges {
		if yr[e.To] != 0 && yr[e.From] != 0 && yr[e.To] > yr[e.From] {
			lin.Anachronisms = append(lin.Anachronisms, e)
		}
	}
	lin.Independent = 0
	for _, n := range nodes {
		if len(succ[n]) == 0 {
			lin.Independent++
		}
	}
	for _, sr := range lin.Sources {
		sr.analysed = true
		sr.Cites = nil
		for d := range succ[sr.Doc] {
			sr.Cites = append(sr.Cites, d)
		}
		sort.Slice(sr.Cites, func(i, j int) bool { return sr.Cites[i] < sr.Cites[j] })
	}
}

// ---------------------------------------------------------------- lists

type clThread struct {
	ID                                     int64
	Title                                  string
	NClaims, NSources, NAsserts, NDisputes int64
	EarliestYear                           *int64
}

func (s *Server) clThreads(ctx context.Context, q, order string, limit int) ([]clThread, error) {
	col := map[string]string{"sources": "n_sources", "disputed": "n_disputes", "asserted": "n_asserts", "oldest": "earliest_year"}[order]
	dir := "DESC"
	if order == "oldest" {
		dir = "ASC NULLS LAST"
	}
	var rows pgx.Rows
	var err error
	if q != "" {
		rows, err = s.Pool.Query(ctx, "SELECT DISTINCT t.* FROM claim_threads t JOIN claim_thread_members m ON m.thread_id=t.id "+
			"JOIN entities e ON e.id=m.entity_id WHERE e.name ILIKE '%' || $1 || '%' ORDER BY t."+col+" "+dir+" "+
			"LIMIT $2", q, limit)
	} else {
		rows, err = s.Pool.Query(ctx, "SELECT * FROM claim_threads ORDER BY "+col+" "+dir+" LIMIT $1", limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []clThread
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		var t clThread
		for i, fd := range rows.FieldDescriptions() {
			v := vals[i]
			n, _ := v.(int32)
			switch fd.Name {
			case "id":
				t.ID = int64(n)
			case "title":
				t.Title, _ = v.(string)
			case "n_claims":
				t.NClaims = int64(n)
			case "n_sources":
				t.NSources = int64(n)
			case "n_asserts":
				t.NAsserts = int64(n)
			case "n_disputes":
				t.NDisputes = int64(n)
			case "earliest_year":
				if v != nil {
					x := int64(n)
					t.EarliestYear = &x
				}
			}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

type clSingle struct {
	ID       int64
	Name     string
	ThreadID *int64
	N        int64
}

func (s *Server) clSearch(ctx context.Context, q string, limit int) ([]clSingle, error) {
	rows, err := s.Pool.Query(ctx,
		"SELECT e.id, e.name, m.thread_id, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) "+
			"AS n FROM entities e LEFT JOIN claim_thread_members m ON m.entity_id=e.id WHERE e.type='claim' AND "+
			"e.name ILIKE '%' || $1 || '%' ORDER BY n DESC LIMIT $2", q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []clSingle
	for rows.Next() {
		var c clSingle
		if err := rows.Scan(&c.ID, &c.Name, &c.ThreadID, &c.N); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- rendering

// clQ is web_claims._q: urlencode of t and the given pairs (only None is skipped; pass "\x00" for None).
func clQ(token string, kv ...string) string {
	s := Q(token, "", kv...)
	return strings.TrimPrefix(s, "?")
}

func clStat(label, val, hue, sub, href string) string { return resStat(label, val, hue, sub, href) }

func clViews(t string) string {
	return `<nav class="seg" aria-label="Claim views">` +
		`<a class="on" aria-current="page" href="/claims?` + clQ(t) + `">Claims</a>` +
		`<a href="/disputes?` + clQ(t) + `">Disputes</a><a href="/retellings?` + clQ(t) + `">Retellings</a></nav>`
}

func orQ(p *int64) string {
	if p == nil || *p == 0 {
		return "?"
	}
	return strconv.FormatInt(*p, 10)
}

func clRows(t string, threads []clThread) string {
	if len(threads) == 0 {
		return `<div class="card"><p class="k" style="margin:0">No claim threads yet.</p></div>` + anEmpty("claims")
	}
	var b strings.Builder
	b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th>Claim thread</th>` +
		`<th class="n">Sources` + helpQ("The documents that assert, dispute or mention the claim.") + `</th>` +
		`<th>Disputed` + helpQ("How many times a source contradicts or denies the claim. One document can count more than once.") +
		`</th></tr></thead><tbody>`)
	for _, th := range threads {
		d := `<span class="pill muted">0</span>`
		if th.NDisputes != 0 {
			d = fmt.Sprintf(`<span class="pill bad dot">%d</span>`, th.NDisputes)
		}
		fmt.Fprintf(&b, `<tr><td><a href="/claims/%d?%s">%s</a><span class="sub">%d wordings · earliest %s</span></td>`+
			`<td class="n">%d</td><td>%s</td></tr>`,
			th.ID, clQ(t), clH(th.Title), th.NClaims, orQ(th.EarliestYear), th.NSources, d)
	}
	return b.String() + "</tbody></table></div>"
}

func clIndexHTML(t, q string, found []clThread, single []clSingle, top, disputed []clThread, nThreads, nDisputed, nClaims int64,
	earliest *int64, view string) string {
	head := `<div class="phead"><div><h1>Claims</h1><p>Where a claim comes from: who asserts or disputes it, and who ` +
		`cites whom.</p></div>` + clViews(t) + `</div>`
	head += helpAbout("claims", "", `<p>A <b>claim</b> is a short statement made by a person, group or document, for
example “the object was a weather balloon”. The app extracts claims from your documents and records where each one
appears: the document, the exact quote and the page number. Click the page number to open the document.</p>
<p>The same claim is often worded differently in different books. A <b>claim thread</b> groups those wordings. The
computer finds claims that share uncommon words, and a language model confirms which pairs really say the same thing.
A claim with no confirmed twin stays on its own and is not listed here (search finds it).</p>
<p>For each thread you see how many documents talk about it, how often a source contradicts it, and the earliest year
it appears. Open a thread to see every source, oldest first, and who cites whom. This shows where a claim came from
and how it spread. It does not say whether the claim is true.</p>`)
	cards := `<div class="statgrid">` +
		clStat("Claim threads"+helpQ("A claim thread groups claims that say the same thing in different words. A claim joins a thread only when at least one other wording is confirmed as the same claim."),
			N(nThreads), "g3", "reworded claims grouped", "") +
		clStat("Claims"+helpQ("Every claim the app found in the documents, whether or not it belongs to a thread."), N(nClaims), "", "single statements found", "") +
		clStat("Disputed threads"+helpQ("Claim threads that at least one source contradicts or denies. The Disputes tab shows both sides."),
			N(nDisputed), "bad", "some source contradicts them", "/disputes?"+clQ(t)) +
		clStat("Earliest year seen"+helpQ("The oldest year among the sources of all claim threads, taken from a publication year, the date on an official record "+
			"or a year in a quote. A single wrong date can set this value, so check the source."), orQ(earliest), "g1", "oldest dated source", "") +
		"</div>"
	seg := ""
	if q == "" {
		seg = `<span class="seg" role="group" aria-label="Order">`
		for _, v := range [][2]string{{"attested", "Most attested"}, {"disputed", "Most disputed"}} {
			vv := v[0]
			if vv == "attested" {
				vv = ""
			}
			on := ""
			if view == v[0] {
				on = " class=on aria-current=true"
			}
			tip := map[string]string{"attested": "List the claims with the most sources first", "disputed": "List the claims that the most sources dispute"}[v[0]]
			seg += `<a href="/claims?` + clQ(t, "view", vv) + `"` + on + ` title="` + tip + `">` + v[1] + `</a>`
		}
		seg += "</span>"
	}
	form := `<form class="filters" method="get" action="/claims"><input type="hidden" name="t" value="` + H(t) + `">` +
		`<input type="search" name="q" value="` + H(q) + `" placeholder="Search claims, e.g. swamp gas" ` +
		`aria-label="Search claims">` + seg + `<button class="btn" title="Find claims with these words">Search</button></form>`
	body := head + cards + form + helpHowto(`<p>Each row is a claim thread, titled with its most-linked wording.</p>
<ul><li><i>Wordings</i> is the number of differently worded claims in the thread.</li>
<li><i>Earliest</i> is the oldest year among its sources.</li>
<li><b>Sources</b> is the number of documents in which the claim appears.</li>
<li><b>Disputed</b> is the number of times a source contradicts the claim.</li></ul>
<p><i>Most attested</i> puts the threads with the most sources first, and <i>Most disputed</i> puts first the threads
that sources contradict most often.</p>`)
	if q != "" {
		body += `<div><h2 class="k" style="margin:0 0 8px;font-size:13px">Threads matching “` + H(q) + `”</h2>` + clRows(t, found) + `</div>`
		var b strings.Builder
		b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th>Single claims matching</th>` +
			`<th class="n">Links</th></tr></thead><tbody>`)
		for _, c := range single {
			href := fmt.Sprintf("/claims/e/%d", c.ID)
			if c.ThreadID != nil && *c.ThreadID != 0 {
				href = fmt.Sprintf("/claims/%d", *c.ThreadID)
			}
			fmt.Fprintf(&b, `<tr><td><a href="%s?%s">%s</a></td><td class="n">%d</td></tr>`, href, clQ(t), clH(c.Name), c.N)
		}
		if len(single) == 0 {
			b.WriteString(`<tr><td class="k" colspan="2">none</td></tr>`)
		}
		body += b.String() + "</tbody></table></div>"
	} else if view == "disputed" {
		body += clRows(t, disputed)
	} else {
		body += clRows(t, top)
	}
	return body + webassets.Get("claims_how.html") + anBar("claims")
}

var clStancePill = map[string]string{"asserts": "ok", "disputes": "bad", "mentions": "muted"}

// clJS is the page's js(): JSON with "</" escaped.
func clJS(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return strings.ReplaceAll(strings.TrimRight(b.String(), "\n"), "</", `<\/`)
}

func clLineageHTML(t string, lin *clLineage) string {
	titles := map[int64]string{}
	for _, s := range lin.Sources {
		titles[s.Doc] = s.Title
	}
	title := func(d int64) string {
		if x, ok := titles[d]; ok {
			return x
		}
		return strconv.FormatInt(d, 10)
	}
	cyc := map[int64]bool{}
	for _, c := range lin.Cycles {
		for _, d := range c {
			cyc[d] = true
		}
	}
	earliestSet := map[int64]bool{}
	for _, d := range lin.Earliest {
		earliestSet[d] = true
	}
	which := "Claim · "
	if lin.ThreadID != nil && *lin.ThreadID != 0 {
		which = fmt.Sprintf("Claim thread %d · ", *lin.ThreadID)
	}
	head := `<div class="phead"><div><h1>` + H(lin.Title) + `</h1><p>` + which +
		fmt.Sprintf("%d wording(s) · %d source(s)</p></div>", len(lin.Claims), len(lin.Sources)) +
		`<a class="btn ghost" href="/claims?` + clQ(t) + `">All claims</a></div>`
	earliest := ""
	ey := "?"
	if lin.EarliestYear != nil && *lin.EarliestYear != 0 {
		ey = strconv.Itoa(*lin.EarliestYear)
		var parts []string
		for i, d := range lin.Earliest {
			if i >= 2 {
				break
			}
			parts = append(parts, fmt.Sprintf(`<a href="/doc/%d?%s">%s</a>`, d, clQ(t), clH(anCut(titles[d], 60))))
		}
		earliest = strings.Join(parts, "; ")
	}
	if earliest == "" {
		earliest = "no dated source"
	}
	about := helpAbout("claim", "What this page shows", `<p>This page shows one claim and everything the documents say about it. A
<b>claim thread</b> groups the different wordings of the same claim from different documents.</p>
<p>The page lists, oldest first, the sources that state, contradict or mention the claim, with their quotes. Where the
evidence allows, it also shows which sources cite which.</p>
<p>Use it to see where a claim first appears and how it spread. A claim found in many documents can still have a
single origin, if all those documents cite the same source. This page does not judge whether the claim is true.</p>`)
	cards := `<div class="statgrid">` +
		clStat("Asserted"+helpQ("How many times a person, group or document states the claim. One document can count more than once."),
			strconv.Itoa(lin.Counts["asserts"]), "ok", "times a source states it", "") +
		clStat("Disputed"+helpQ("How many times a source contradicts, denies or refutes the claim."),
			strconv.Itoa(lin.Counts["disputes"]), "bad", "times a source contradicts it", "") +
		clStat("Mentioned"+helpQ("How many times a source mentions the claim without taking a side."),
			strconv.Itoa(lin.Counts["mentions"]), "", "without taking a side", "") +
		clStat("Earliest"+helpQ("The oldest year among the sources of this claim. The app uses the publication year or, for an official record, "+
			"the date on its first pages. If neither is known, it uses a year named in the quote. Check the source: an edition date can be late, "+
			"and a year in a quote can refer to an earlier event."), ey, "g1", earliest, "") +
		clStat("Independent sources"+helpQ("Sources that cite no other source of this claim, as far as the evidence shows. "+
			"If ten books state a claim and nine of them cite the tenth, there is only one independent source. A low number suggests a single origin."),
			fmt.Sprintf(`%d <small class="k">of %d</small>`, lin.Independent, len(lin.Sources)),
			"g3", "cite no other source of this claim", "") +
		"</div>"
	parts := []string{head, about, cards}
	if len(lin.Cycles) > 0 || len(lin.Anachronisms) > 0 {
		var items []string
		for _, c := range lin.Cycles {
			var ns []string
			for _, d := range append(append([]int64(nil), c...), c[0]) {
				ns = append(ns, clH(title(d)))
			}
			items = append(items, "Circular: "+strings.Join(ns, " → "))
		}
		for _, e := range lin.Anachronisms {
			items = append(items, clH(titles[e.From])+" cites "+clH(titles[e.To])+", which is dated later "+
				"(probably an edition or release date)")
		}
		parts = append(parts, `<div class="card chk"><h2><span class="pill warn dot">Check the sourcing</span></h2>`+
			`<p class="k" style="margin:4px 0">Some of the citations are inconsistent. <i>Circular</i>: the sources cite each other in a loop, `+
			`so none of them can be the origin. <i>Dated later</i>: a source cites another source that has a later date. This usually means `+
			`that one date is an edition or release date rather than the date of first writing.</p><ul class="bul">`+
			"<li>"+strings.Join(items, "</li><li>")+"</li></ul></div>")
	}
	if len(lin.Claims) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, `<div class="card"><h2>Wordings in this thread <span class="k">%d</span></h2><ul class="bul">`, len(lin.Claims))
		for _, c := range lin.Claims {
			fmt.Fprintf(&b, `<li><a href="/graph/entity/%d?%s">%s</a></li>`, c.ID, clQ(t), clH(c.Name))
		}
		parts = append(parts, b.String()+"</ul></div>")
	}
	if len(lin.Edges) > 0 {
		var b strings.Builder
		b.WriteString(`<div class="card"><h2>Who cites whom</h2><div class="k">Each arrow points from the citing source ` +
			`to the cited one, with the sources placed by year. Red arrows are part of a loop.</div>` + helpHowto(`<p>Each dot is a source,
placed from left to right by year, with undated sources at the right edge. An arrow from A to B means that A cites B.</p>
<p>The app draws an arrow only when it has evidence:</p>
<ul><li>a “cites” link found in the documents;</li>
<li>a reference such as “Keyhoe, 1953” on the page where the claim appears;</li>
<li>the title of B named on that page.</li></ul>
<p>Similar wording alone does not count as a citation.</p>
<p>Follow the arrows to the sources that cite nothing: these are the likely origins. Red arrows form a loop, and the
outlined dot is the earliest source. A missing arrow does not prove that two sources are independent, because the
evidence can miss a link.</p>`) + `<div id="dag"></div>` +
			`<details><summary class="k" style="cursor:pointer" title="Show or hide the same links as a list">As a list</summary><ul class="bul">`)
		for _, e := range lin.Edges {
			d := ""
			if e.Detail != "" {
				d = ": “" + clH(anCut(e.Detail, 140)) + "”"
			}
			b.WriteString("<li>" + clH(titles[e.From]) + " → " + clH(titles[e.To]) + " · " + clH(e.How) + " (" + clH(e.Confidence) + ")" + d + "</li>")
		}
		parts = append(parts, b.String()+"</ul></details></div>")
	}
	var tl strings.Builder
	for _, s := range lin.Sources {
		first := earliestSet[s.Doc]
		var actors []string
		for i, id := range s.actorOrder {
			if i >= 6 {
				break
			}
			a := s.actors[id]
			pill, ok := clStancePill[a.Stance]
			if !ok {
				pill = "muted"
			}
			actors = append(actors, fmt.Sprintf(`<span><span class="pill %s">%s</span> <a href="/graph/entity/%d?%s">%s</a></span>`,
				pill, clH(a.Stance), a.ID, clQ(t), clH(a.Name)))
		}
		var quotes strings.Builder
		for i, it := range s.Items {
			if i >= 3 {
				break
			}
			if anSp(it.Quote) == "" {
				continue
			}
			pg := int64(0)
			pgs := "\x00"
			if it.Page != nil {
				pg = *it.Page
				pgs = strconv.FormatInt(pg, 10)
			}
			qq := anCut(*it.Quote, 80)
			if qq == "" {
				qq = "\x00"
			}
			fmt.Fprintf(&quotes, `<div><q>%s</q> <a class="k" href="/doc/%d?%s">page %d</a></div>`, clH(anCut(*it.Quote, 260)), s.Doc,
				clQNone(t, "p", pgs, "q", qq), pg+1)
		}
		cites := ""
		if len(s.Cites) > 0 {
			var cs []string
			for _, d := range s.Cites {
				cs = append(cs, clH(title(d)))
			}
			cites = `<div class="k">cites: ` + strings.Join(cs, "; ") + "</div>"
		}
		cls := ""
		if first {
			cls = "first"
		}
		if cyc[s.Doc] {
			cls += " cyc"
		}
		yr := "????"
		if s.Year != nil && *s.Year != 0 {
			yr = strconv.Itoa(*s.Year)
		}
		badge := ""
		if first {
			badge = ` <span class="pill info">earliest</span>`
		}
		basis := s.DateBasis
		if basis == "" {
			basis = "unknown"
		}
		who := ""
		if len(actors) > 0 {
			who = "<div class=who>" + strings.Join(actors, " ") + "</div>"
		}
		fmt.Fprintf(&tl, `<li class="%s"><span class="yr">%s</span> · <a href="/doc/%d?%s">%s</a>%s <span class="k">%s · %s · date: %s</span>%s%s%s</li>`,
			cls, yr, s.Doc, clQ(t), clH(s.Title), badge, clH(anSp(s.Author)), clH(anSp(s.Collection)), clH(basis), who, quotes.String(), cites)
	}
	parts = append(parts, fmt.Sprintf(`<div class="card"><h2>Sources, oldest first <span class="k">%d</span></h2>`, len(lin.Sources))+
		helpHowto(`<p>Each row is one document, with its year, title, author and collection. <i>date:</i> says where the
year comes from: the publication year, the record's own date, or a year named in the quote.</p>
<p>The coloured tags show who in the document <span class="pill ok">asserts</span>, <span class="pill bad">disputes</span> or
<span class="pill muted">mentions</span> the claim. Below them are the quotes, each linked to its page, and the
sources that the document cites.</p>
<p>The <span class="pill info">earliest</span> tag marks the oldest dated source, or sources if several share the year.</p>`)+
		`<ol class="tl">`+tl.String()+"</ol></div>")
	script := ""
	if len(lin.Edges) > 0 {
		inEdge := map[int64]bool{}
		for _, e := range lin.Edges {
			inEdge[e.From], inEdge[e.To] = true, true
		}
		type node struct {
			ID    int64  `json:"id"`
			Title string `json:"title"`
			Year  *int   `json:"year"`
			First bool   `json:"first"`
			Cyc   bool   `json:"cyc"`
		}
		nodes := []node{}
		for _, s := range lin.Sources {
			if inEdge[s.Doc] {
				nodes = append(nodes, node{s.Doc, s.Title, s.Year, earliestSet[s.Doc], cyc[s.Doc]})
			}
		}
		script = strings.NewReplacer("__NODES__", clJS(nodes), "__EDGES__", clJS(lin.Edges), "__TOKEN__", clJS(t)).
			Replace(webassets.Get("claims_dag.js.html"))
	}
	return strings.Join(parts, "") + script
}

// clQNone is _q with some values possibly None ("\x00"), which are skipped; "" is kept, as urlencode does.
func clQNone(token string, kv ...string) string {
	var b strings.Builder
	b.WriteString("t=" + url.QueryEscape(token))
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == "\x00" {
			continue
		}
		b.WriteString("&" + url.QueryEscape(kv[i]) + "=" + url.QueryEscape(kv[i+1]))
	}
	return b.String()
}

// ---------------------------------------------------------------- routes

func (s *Server) registerClaims() {
	s.Handle("/claims", http.HandlerFunc(s.clIndex))
	s.Handle("/claims/", http.HandlerFunc(s.clShow))
}

func (s *Server) clShell(w http.ResponseWriter, r *http.Request, title, body string) {
	s.anPyShell(w, r, title, "Claims", "claims", webassets.Get("claims.css")+helpCSS(), body+helpJS())
}

func (s *Server) clIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	ctx := r.Context()
	qp := r.URL.Query()
	q := anCut(strings.TrimSpace(qp.Get("q")), 200)
	var found, top, disputed []clThread
	var single []clSingle
	var err error
	if q != "" {
		if found, err = s.clThreads(ctx, q, "sources", 60); err == nil {
			single, err = s.clSearch(ctx, q, 40)
		}
	} else {
		if top, err = s.clThreads(ctx, "", "sources", 25); err == nil {
			var all []clThread
			all, err = s.clThreads(ctx, "", "disputed", 25)
			for _, x := range all {
				if x.NDisputes != 0 {
					disputed = append(disputed, x)
				}
			}
		}
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	view := "attested"
	if qp.Get("view") == "disputed" {
		view = "disputed"
	}
	var nThreads, nDisputed, nClaims int64
	var earliest *int64
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) AS threads, count(*) FILTER (WHERE n_disputes > 0) AS disputed, "+
		"min(earliest_year) AS earliest FROM claim_threads").Scan(&nThreads, &nDisputed, &earliest); err != nil {
		anServerErr(w, err)
		return
	}
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM entities WHERE type='claim'").Scan(&nClaims); err != nil {
		anServerErr(w, err)
		return
	}
	s.clShell(w, r, "Claims", s.anMarkers(r.Context(), qp.Get("t"), "/claims",
		clIndexHTML(qp.Get("t"), q, found, single, top, disputed, nThreads, nDisputed, nClaims, earliest, view)))
}

var reDigits = regexp.MustCompile(`^[0-9]+$`)

func (s *Server) clShow(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/claims/")
	entity := false
	if strings.HasPrefix(rest, "e/") {
		rest, entity = rest[2:], true
	}
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !reDigits.MatchString(rest) {
		s.notServed(w, r)
		return
	}
	id, err := strconv.ParseInt(rest, 10, 32)
	if err != nil {
		s.notServed(w, r)
		return
	}
	ctx := r.Context()
	if entity {
		var one int
		if err := s.Pool.QueryRow(ctx, "SELECT 1 FROM entities WHERE id=$1 AND type='claim'", id).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
			anPlain(w, http.StatusNotFound, "no such claim")
			return
		} else if err != nil {
			anServerErr(w, err)
			return
		}
	}
	lin, err := s.clLineage(ctx, id, entity)
	if errors.Is(err, errNoClaim) {
		anPlain(w, http.StatusNotFound, "no such claim")
		return
	} else if err != nil {
		anServerErr(w, err)
		return
	}
	s.clShell(w, r, anCut(lin.Title, 80), clLineageHTML(r.URL.Query().Get("t"), lin))
}
