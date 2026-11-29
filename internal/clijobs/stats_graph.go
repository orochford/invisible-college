package clijobs

// graph-communities in Go (dixie/graph_analysis.py), for comparison only: not registered as a command, so
// Route never sends a job here. GraphCommunities computes what build() would store, and returns it; it reads
// the database and never writes. The naming step doesn't ask a model: names come from the newest stored run
// where a community matches one there, and the rest are "unnamed (comparison)".

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/stats"
)

var (
	gaDefaultTypes  = []string{"person", "org", "program"}
	gaKnownCatchall = set_("U.S. Navy F/A-18F pilot", "Al Taqaddum Object Sighting", "The Al Taqaddum Object")
	gaHeadWords     = []string{"the", "a", "an", "this", "that", "these", "those", "unnamed", "unidentified",
		"anonymous", "unknown", "subject", "witness", "person", "individual", "redacted", "some", "several", "two",
		"three", "four", "other"}
	gaTitles = set_("dr", "mr", "mrs", "ms", "miss", "prof", "professor", "col", "colonel", "capt", "captain", "maj",
		"major", "gen", "general", "lt", "lieutenant", "sgt", "sergeant", "adm", "admiral", "cdr", "commander", "sen",
		"senator", "rep", "rev", "father", "sir", "dame", "cpl", "pvt", "officer", "agent", "deputy", "chief")
	gaProperRe = pyre(`[A-Za-zÀ-ÿ][\w'’-]*`)
	gaCapsRe   = regexp.MustCompile(`[A-Z]{2,}`)
)

const (
	gaMinNamed        = 5
	gaNameTop         = 40
	gaBetweennessK    = 500
	gaReuseMinJaccard = 0.5
	gaUnnamed         = "unnamed (comparison)"
)

// pyWordRune is a character Python's re counts as \w.
func pyWordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// gaHeadMatch is HEAD.match(name) (re.I, Python's Unicode \b): the length of the matched head word, or -1.
func gaHeadMatch(name string) int {
	low := strings.ToLower(name)
	for _, w := range gaHeadWords {
		if strings.HasPrefix(low, w) && len(name) >= len(w) {
			rest := name[len(w):]
			r := []rune(rest)
			if len(r) == 0 || !pyWordRune(r[0]) {
				return len(w)
			}
		}
	}
	return -1
}

func gaProperWords(name string) []string {
	var out []string
	for _, w := range gaProperRe.FindAllString(name, -1) {
		l := PyLower(w)
		if firstUpper(w) && !gaTitles[strings.TrimRight(l, ".")] && !genericWords[l] {
			out = append(out, w)
		}
	}
	return out
}

// gaExclusion is graph_analysis.exclusion_reason.
func gaExclusion(name, typ string, aliases []string) string {
	name = PyStrip(name)
	if gaKnownCatchall[name] {
		return "known catch-all"
	}
	if isDescription(name) {
		return "a description, not a name"
	}
	if h := gaHeadMatch(name); h >= 0 && len(gaProperWords(name[h:])) == 0 {
		return "a description, not a name"
	}
	proper := gaProperWords(name)
	if len(proper) == 0 {
		return "a description, not a name"
	}
	single := len(proper) == 1 && !gaCapsRe.MatchString(name)
	if typ == "person" && single && runeLen(proper[0]) < 5 {
		return "single short name (ambiguous)"
	}
	if single {
		for _, p := range checkEntity(auditEntity{name: name, typ: typ, aliases: aliases}) {
			if strings.HasPrefix(p.Kind, "catch-all") {
				return "catch-all (many unrelated names)"
			}
		}
	}
	return ""
}

// GANode is one entity of the analysis graph.
type GANode struct {
	Name, Type string
	Degree     int64
}

// GAEdge is the tie between two entities.
type GAEdge struct {
	Rels   int
	Docs   []int64
	RelIDs []int64
	Weight float64
}

// GALoaded is graph_analysis.load's result.
type GALoaded struct {
	Nodes    map[int64]GANode
	Edges    map[[2]int64]*GAEdge
	Excluded []map[string]any
}

// gaLoad is graph_analysis.load.
func gaLoad(ctx context.Context, pool *pgxpool.Pool, types []string) (*GALoaded, error) {
	out := &GALoaded{Nodes: map[int64]GANode{}, Edges: map[[2]int64]*GAEdge{}}
	rs, err := pool.Query(ctx, "SELECT e.id, e.name, e.type, coalesce(e.aliases, '{}'), (SELECT count(*) FROM relations r "+
		"WHERE r.src_id=e.id OR r.dst_id=e.id) AS degree FROM entities e WHERE e.type = ANY($1::text[])", types)
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var id, deg int64
		var name, typ *string
		var aliases []string
		if err := rs.Scan(&id, &name, &typ, &aliases, &deg); err != nil {
			rs.Close()
			return nil, err
		}
		n, t := "", ""
		if name != nil {
			n = *name
		}
		if typ != nil {
			t = *typ
		}
		if why := gaExclusion(n, t, aliases); why != "" {
			if deg != 0 {
				out.Excluded = append(out.Excluded, map[string]any{"id": id, "name": n, "type": t, "degree": deg, "why": why})
			}
			continue
		}
		out.Nodes[id] = GANode{n, t, deg}
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	rs, err = pool.Query(ctx, "SELECT r.id, r.src_id, r.dst_id, coalesce(array_agg(DISTINCT v.document_id) FILTER (WHERE "+
		"v.document_id IS NOT NULL), '{}') AS docs FROM relations r JOIN entities a ON a.id=r.src_id JOIN entities b "+
		"ON b.id=r.dst_id LEFT JOIN evidence v ON v.relation_id=r.id WHERE a.type = ANY($1::text[]) AND b.type = "+
		"ANY($1::text[]) AND r.src_id <> r.dst_id GROUP BY r.id ORDER BY r.id", types)
	if err != nil {
		return nil, err
	}
	docSets := map[[2]int64]map[int64]bool{}
	for rs.Next() {
		var rid, src, dst int64
		var docs []int64
		if err := rs.Scan(&rid, &src, &dst, &docs); err != nil {
			rs.Close()
			return nil, err
		}
		a, b := min(src, dst), max(src, dst)
		if _, ok := out.Nodes[a]; !ok {
			continue
		}
		if _, ok := out.Nodes[b]; !ok {
			continue
		}
		k := [2]int64{a, b}
		e := out.Edges[k]
		if e == nil {
			e = &GAEdge{}
			out.Edges[k] = e
			docSets[k] = map[int64]bool{}
		}
		e.Rels++
		e.RelIDs = append(e.RelIDs, rid)
		for _, d := range docs {
			docSets[k][d] = true
		}
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	for k, e := range out.Edges {
		for d := range docSets[k] {
			e.Docs = append(e.Docs, d)
		}
		sort.Slice(e.Docs, func(i, j int) bool { return e.Docs[i] < e.Docs[j] })
		e.Weight = float64(e.Rels + len(e.Docs))
	}
	sort.SliceStable(out.Excluded, func(i, j int) bool {
		return out.Excluded[i]["degree"].(int64) > out.Excluded[j]["degree"].(int64)
	})
	return out, nil
}

// GAResult is what graph-communities would store: the run, its communities and the per-entity rows.
type GAResult struct {
	Run         map[string]any     `json:"run"`
	Communities []map[string]any   `json:"communities"`
	Entities    []map[string]any   `json:"entity_community"`
	Brokers     []map[string]any   `json:"brokers"`
	Partitions  [][][]int64        `json:"-"` // per seed: communities of entity ids (seed 0 first)
	Modularity  []float64          `json:"-"`
	Betweenness map[int64]float64  `json:"-"`
	Bridges     []int64            `json:"-"`
	Graph       *stats.Graph       `json:"-"`
	Loaded      *GALoaded          `json:"-"`
	Seconds     map[string]float64 `json:"seconds"`
}

// GraphCommunities computes graph_analysis.build's run without storing it. seeds[0] is the kept partition, the
// others measure stability (Python: 0 and 1..4).
func GraphCommunities(ctx context.Context, pool *pgxpool.Pool, seeds []uint64, k int) (*GAResult, error) {
	t0 := time.Now()
	ld, err := gaLoad(ctx, pool, gaDefaultTypes)
	if err != nil {
		return nil, err
	}
	keys := make([][2]int64, 0, len(ld.Edges))
	for k := range ld.Edges {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i][0] < keys[j][0] || keys[i][0] == keys[j][0] && keys[i][1] < keys[j][1]
	})
	edges := make([]stats.Edge, len(keys))
	for i, k := range keys {
		edges[i] = stats.Edge{A: k[0], B: k[1], Weight: ld.Edges[k].Weight}
	}
	g := stats.NewGraph(edges)
	res := &GAResult{Graph: g, Loaded: ld, Seconds: map[string]float64{"load": time.Since(t0).Seconds()}}
	t := time.Now()
	for _, s := range seeds {
		p := g.Louvain(s)
		res.Partitions = append(res.Partitions, p)
		res.Modularity = append(res.Modularity, g.Modularity(p))
	}
	res.Seconds["louvain_each"] = time.Since(t).Seconds() / float64(len(seeds))
	base := res.Partitions[0]
	others := res.Partitions[1:]
	if len(others) > 4 {
		others = others[:4]
	}
	stab, per := stats.Stability(base, others)
	member := map[int64]int{}
	for i, c := range base {
		for _, n := range c {
			member[n] = i
		}
	}
	t = time.Now()
	kk := min(k, len(g.IDs))
	var btw []float64
	if kk > 0 {
		btw = g.Betweenness(kk, 0)
	} else {
		btw = make([]float64, len(g.IDs))
	}
	res.Seconds["betweenness"] = time.Since(t).Seconds()
	res.Betweenness = map[int64]float64{}
	for i, v := range btw {
		res.Betweenness[g.IDs[i]] = v
	}
	part := g.Participation(member)
	strength := g.Strength()
	str := func(id int64) float64 { return strength[g.Index[id]] }

	cross := map[[2]int]float64{}
	for _, k := range keys {
		ca, cb := member[k[0]], member[k[1]]
		if ca != cb {
			cross[[2]int{min(ca, cb), max(ca, cb)}] += ld.Edges[k].Weight
		}
	}
	links := map[int][]map[string]any{}
	for xy, w := range cross {
		links[xy[0]] = append(links[xy[0]], map[string]any{"cid": xy[1], "weight": w})
		links[xy[1]] = append(links[xy[1]], map[string]any{"cid": xy[0], "weight": w})
	}
	docCounts := make([]map[int64]int, len(base))
	for i := range docCounts {
		docCounts[i] = map[int64]int{}
	}
	for _, k := range keys {
		if ca := member[k[0]]; ca == member[k[1]] {
			for _, d := range ld.Edges[k].Docs {
				docCounts[ca][d]++
			}
		}
	}
	comms := make([]map[string]any, len(base))
	tops := make([][]int64, len(base))
	topDocs := make([][][2]int64, len(base))
	for i, c := range base {
		top := append([]int64(nil), c...)
		sort.SliceStable(top, func(a, b int) bool { return str(top[a]) > str(top[b]) })
		tops[i] = top
		var tm []map[string]any
		for _, n := range top[:min(25, len(top))] {
			tm = append(tm, map[string]any{"id": n, "name": ld.Nodes[n].Name, "type": ld.Nodes[n].Type, "strength": str(n)})
		}
		var dc [][2]int64
		for d, n := range docCounts[i] {
			dc = append(dc, [2]int64{d, int64(n)})
		}
		sort.Slice(dc, func(a, b int) bool { return dc[a][1] > dc[b][1] || dc[a][1] == dc[b][1] && dc[a][0] < dc[b][0] })
		topDocs[i] = dc[:min(8, len(dc))]
		l := links[i]
		sort.SliceStable(l, func(a, b int) bool {
			return l[a]["weight"].(float64) > l[b]["weight"].(float64) ||
				l[a]["weight"].(float64) == l[b]["weight"].(float64) && l[a]["cid"].(int) < l[b]["cid"].(int)
		})
		if len(l) > 12 {
			l = l[:12]
		}
		if l == nil {
			l = []map[string]any{}
		}
		comms[i] = map[string]any{"cid": i, "size": len(c), "stability": per[i], "top_members": tm, "links": l,
			"name": nil, "summary": nil}
	}
	docIDs := map[int64]bool{}
	for i := 0; i < len(comms) && i < gaNameTop*2; i++ {
		for _, d := range topDocs[i] {
			docIDs[d[0]] = true
		}
	}
	titles := map[int64]string{}
	if len(docIDs) > 0 {
		ids := make([]int64, 0, len(docIDs))
		for d := range docIDs {
			ids = append(ids, d)
		}
		rs, err := pool.Query(ctx, "SELECT id, coalesce(title, '') FROM documents WHERE id = ANY($1::int[])", ids)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var id int64
			var title string
			rs.Scan(&id, &title)
			titles[id] = title
		}
		rs.Close()
	}
	for i, cm := range comms {
		var kd []map[string]any
		for _, d := range topDocs[i] {
			if t, ok := titles[d[0]]; ok {
				kd = append(kd, map[string]any{"id": d[0], "title": t, "links": d[1]})
			}
		}
		if kd == nil {
			kd = []map[string]any{}
		}
		cm["key_docs"] = kd
	}
	if err := gaReuseNames(ctx, pool, base, comms); err != nil {
		return nil, err
	}

	// roles and bridges
	ranked := append([]int64(nil), g.IDs...)
	sort.SliceStable(ranked, func(a, b int) bool { return res.Betweenness[ranked[a]] > res.Betweenness[ranked[b]] })
	topBtw := map[int64]bool{}
	for _, n := range ranked[:min(len(ranked), max(50, len(ranked)/100))] {
		topBtw[n] = true
	}
	core := map[int64]bool{}
	for _, top := range tops {
		for _, n := range top[:min(5, len(top))] {
			core[n] = true
		}
	}
	for i, n := range g.IDs {
		role := "member"
		if core[n] {
			role = "core"
		}
		bridges := []map[string]any{}
		if topBtw[n] && part[i] >= 0.3 {
			role = "bridge"
			own := member[n]
			type wv struct {
				w float64
				m int64
			}
			by := map[int][]wv{}
			for _, nb := range g.Adj[i] {
				m := g.IDs[nb.To]
				if member[m] != own {
					by[member[m]] = append(by[member[m]], wv{nb.Weight, m})
				}
			}
			var cs []int
			sums := map[int]float64{}
			for c, l := range by {
				cs = append(cs, c)
				for _, x := range l {
					sums[c] += x.w
				}
			}
			sort.Slice(cs, func(a, b int) bool { return sums[cs[a]] > sums[cs[b]] || sums[cs[a]] == sums[cs[b]] && cs[a] < cs[b] })
			for _, c := range cs[:min(3, len(cs))] {
				best := by[c][0]
				for _, x := range by[c][1:] {
					if x.w > best.w || x.w == best.w && x.m > best.m {
						best = x
					}
				}
				ev, err := gaBridgeEvidence(ctx, pool, ld.Edges[[2]int64{min(n, best.m), max(n, best.m)}].RelIDs)
				if err != nil {
					return nil, err
				}
				bridges = append(bridges, map[string]any{"to_cid": c, "via": best.m, "via_name": ld.Nodes[best.m].Name,
					"weight": best.w, "evidence": ev})
			}
			res.Bridges = append(res.Bridges, n)
		}
		res.Entities = append(res.Entities, map[string]any{"entity_id": n, "cid": member[n], "role": role,
			"strength": strength[i], "participation": part[i], "betweenness": btw[i], "bridges": bridges})
	}
	brokers := append([]int64(nil), res.Bridges...)
	sort.SliceStable(brokers, func(a, b int) bool { return res.Betweenness[brokers[a]] > res.Betweenness[brokers[b]] })
	for _, n := range brokers[:min(10, len(brokers))] {
		res.Brokers = append(res.Brokers, map[string]any{"id": n, "name": ld.Nodes[n].Name,
			"betweenness": res.Betweenness[n], "participation": part[g.Index[n]]})
	}
	seedList := make([]uint64, 0, len(seeds))
	seedList = append(seedList, seeds...)
	excl := ld.Excluded
	if len(excl) > 500 {
		excl = excl[:500]
	}
	res.Run = map[string]any{"method": "louvain (gonum)", "params": map[string]any{"types": gaDefaultTypes,
		"weight": "relations + distinct documents", "louvain_seed": seeds[0], "resolution": 1.0, "betweenness_k": kk,
		"betweenness_weight": "1/weight", "stability_seeds": seedList[1:min(5, len(seedList))],
		"bridge_rule": "top 1% betweenness (min 50) and participation >= 0.3"},
		"modularity": res.Modularity[0], "stability": stab, "n_nodes": len(g.IDs), "n_edges": len(edges),
		"excluded": excl, "n_excluded": len(ld.Excluded), "runtime_s": time.Since(t0).Seconds()}
	res.Communities = comms
	return res, nil
}

// gaBridgeEvidence is graph_analysis._bridge_evidence.
func gaBridgeEvidence(ctx context.Context, pool *pgxpool.Pool, relIDs []int64) (map[string]any, error) {
	rows, err := queryDicts(ctx, pool, "SELECT r.id, r.rel, s.name AS src, d.name AS dst, v.quote, v.document_id, "+
		"v.page_idx, doc.title FROM relations r JOIN entities s ON s.id=r.src_id JOIN entities d ON d.id=r.dst_id "+
		"LEFT JOIN evidence v ON v.relation_id=r.id AND v.quote <> '' LEFT JOIN documents doc ON doc.id=v.document_id "+
		"WHERE r.id = ANY($1::int[]) ORDER BY (v.quote IS NULL), length(v.quote) DESC LIMIT 1", relIDs)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// gaReuseNames stands in for name_communities: each community the model would name (size >= 5, the first 40)
// takes the name and summary of its best-matching named community in the newest stored run, when they overlap
// enough (Jaccard >= 0.5); otherwise it is "unnamed (comparison)". No model is called.
func gaReuseNames(ctx context.Context, pool *pgxpool.Pool, base [][]int64, comms []map[string]any) error {
	var run *int64
	if err := pool.QueryRow(ctx, "SELECT max(id) FROM graph_community_runs").Scan(&run); err != nil || run == nil {
		return err
	}
	stored := map[int][]int64{}
	rs, err := pool.Query(ctx, "SELECT cid, entity_id FROM entity_community WHERE run_id=$1 ORDER BY cid, entity_id", *run)
	if err != nil {
		return err
	}
	for rs.Next() {
		var cid int
		var id int64
		rs.Scan(&cid, &id)
		stored[cid] = append(stored[cid], id)
	}
	rs.Close()
	names := map[int][2]*string{}
	rs, err = pool.Query(ctx, "SELECT cid, name, summary FROM graph_communities WHERE run_id=$1 AND name IS NOT NULL", *run)
	if err != nil {
		return err
	}
	for rs.Next() {
		var cid int
		var n, s *string
		rs.Scan(&cid, &n, &s)
		names[cid] = [2]*string{n, s}
	}
	rs.Close()
	cids := make([]int, 0, len(stored))
	for c := range stored {
		cids = append(cids, c)
	}
	sort.Ints(cids)
	parts := make([][]int64, len(cids))
	for i, c := range cids {
		parts[i] = stored[c]
	}
	labels := stats.Labels(parts)
	todo := 0
	for i, c := range base {
		if len(c) < gaMinNamed || todo >= gaNameTop {
			continue
		}
		todo++
		m := stats.BestMatch(c, parts, labels)
		comms[i]["name"], comms[i]["named_by"] = gaUnnamed, "no stored community matches"
		if m.Index < 0 {
			continue
		}
		cid := cids[m.Index]
		nm, ok := names[cid]
		switch {
		case !ok:
			comms[i]["named_by"] = fmt.Sprintf("best stored match (run %d, cid %d, Jaccard %.2f) has no name", *run, cid, m.Jaccard)
		case m.Jaccard < gaReuseMinJaccard:
			comms[i]["named_by"] = fmt.Sprintf("best stored match %q (run %d, cid %d) overlaps only %.2f", *nm[0], *run, cid, m.Jaccard)
		default:
			comms[i]["name"], comms[i]["summary"] = *nm[0], nm[1]
			comms[i]["named_by"] = fmt.Sprintf("reused from run %d, cid %d (Jaccard %.2f)", *run, cid, m.Jaccard)
		}
	}
	return nil
}
