package clijobs

// graph-communities (dixie/graph_analysis.py, cli.job_graph_communities): communities (Louvain) and the people or
// bodies that broker between them (sampled betweenness, participation) in the graph of people, organisations and
// programmes. gonum's Louvain stands in for networkx's: both are randomised, and a Go run agrees with Python's as
// closely as Python's runs agree with each other (docs/stats-comparison.md), so community ids differ from run to
// run by design. The model names the larger communities as name_communities does, and the run is stored in
// graph_community_runs / graph_communities / entity_community as build() writes it, for /graph/communities, the
// entity pages and the disputes listing.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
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
	gaMinNamed     = 5   // communities of at least this many members get a name from the model
	gaNameTop      = 40  // ...at most this many of them
	gaBetweennessK = 500 // sampled sources for betweenness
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
	Order    [][2]int64 // the edges in the order Python's dict holds them (first relation's id)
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
			out.Order = append(out.Order, k)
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

// ── the command: graph-communities [--types T,…] [--rebuild] [--no-names] [--model M] (cli.job_graph_communities)

func init() {
	register(&Command{
		Name: "graph-communities",
		Opts: []Opt{Str("--types", "person,org,program"), Bool("--rebuild"), Bool("--no-names"), Str("--model", "small")},
		Run:  runGraphCommunities,
	})
}

var gaSeeds = []uint64{0, 1, 2, 3, 4} // seed 0 is kept; the others measure stability

func runGraphCommunities(ctx context.Context, env *Env, a Args) (any, error) {
	var have bool
	if err := env.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM graph_community_runs)").Scan(&have); err != nil {
		return nil, err
	}
	if a.Bool("rebuild") || !have {
		var types []string
		for _, t := range strings.Split(a.Str("types"), ",") {
			if t = PyStrip(t); t != "" {
				types = append(types, t)
			}
		}
		r, err := gaBuild(ctx, env, types, a.Str("model"), !a.Bool("no_names"), gaBetweennessK)
		if err != nil {
			return nil, err
		}
		env.Sayf("run %d: %s communities over %s entities (%s ties), modularity %.3f, stability %.2f, %.0fs", r.run,
			Commas(r.communities), Commas(r.nodes), Commas(r.edges), r.modularity, r.stability, r.runtime)
	}
	return gaPrintOverview(ctx, env, 15, 15)
}

type gaBuilt struct {
	run                       int64
	nodes, edges, communities int
	modularity, stability     float64
	runtime                   float64
}

// gaBuild is graph_analysis.build: communities (Louvain, seed 0; seeds 1-4 for stability), brokers (sampled
// betweenness, participation), the model's names for the larger communities, stored as a new run (the newest
// three are kept).
func gaBuild(ctx context.Context, env *Env, types []string, model string, name bool, k int) (*gaBuilt, error) {
	t0 := time.Now()
	ld, err := gaLoad(ctx, env.Pool, types)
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
	env.Sayf("analysis graph: %s entities, %s ties (%s linked entities left out)", Commas(len(g.IDs)), Commas(len(edges)),
		Commas(len(ld.Excluded)))
	var parts [][][]int64
	for _, s := range gaSeeds {
		parts = append(parts, g.Louvain(s))
	}
	base := parts[0]
	mod := 0.0
	if len(base) > 0 {
		mod = g.Modularity(base)
	}
	stab, per := stats.Stability(base, parts[1:])
	member := map[int64]int{}
	for i, c := range base {
		for _, n := range c {
			member[n] = i
		}
	}
	env.Sayf("%s communities, modularity %.3f, membership stability %.2f over %d other seeds", Commas(len(base)), mod, stab,
		len(gaSeeds)-1)
	kk := min(k, len(g.IDs))
	btw := make([]float64, len(g.IDs))
	if kk > 0 {
		btw = g.Betweenness(kk, 0)
	}
	part := g.Participation(member)
	strength := g.Strength()
	str := func(id int64) float64 { return strength[g.Index[id]] }

	// communities: top members, key documents, links to other communities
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
	// Counter.update over the edges in dict order, each edge's documents sorted: most_common keeps that order
	// among equal counts
	docCounts := make([]*pyCounter, len(base))
	for i := range docCounts {
		docCounts[i] = newPyCounter()
	}
	for _, k := range ld.Order {
		if ca := member[k[0]]; ca == member[k[1]] {
			for _, d := range ld.Edges[k].Docs {
				docCounts[ca].add(strconv.FormatInt(d, 10))
			}
		}
	}
	comms := make([]*gaComm, len(base))
	tops := make([][]int64, len(base))
	topDocs := make([][][2]int64, len(base))
	for i, c := range base {
		top := append([]int64(nil), c...)
		sort.SliceStable(top, func(a, b int) bool { return str(top[a]) > str(top[b]) })
		tops[i] = top
		tm := []map[string]any{}
		for _, n := range top[:min(25, len(top))] {
			tm = append(tm, map[string]any{"id": n, "name": ld.Nodes[n].Name, "type": ld.Nodes[n].Type, "strength": PyFloat(str(n))})
		}
		var dc [][2]int64
		for _, x := range docCounts[i].mostCommon(8) {
			d, _ := strconv.ParseInt(x[0].(string), 10, 64)
			dc = append(dc, [2]int64{d, int64(x[1].(int))})
		}
		topDocs[i] = dc
		l := links[i]
		sort.SliceStable(l, func(a, b int) bool {
			wa, wb := l[a]["weight"].(float64), l[b]["weight"].(float64)
			return wa > wb || wa == wb && l[a]["cid"].(int) < l[b]["cid"].(int)
		})
		if len(l) > 12 {
			l = l[:12]
		}
		ls := make([]map[string]any, len(l))
		for j, x := range l {
			ls[j] = map[string]any{"cid": x["cid"], "weight": PyFloat(x["weight"].(float64))}
		}
		comms[i] = &gaComm{cid: i, size: len(c), stability: per[i], topMembers: tm, links: ls, keyDocs: []map[string]any{}}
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
		rs, err := env.Pool.Query(ctx, "SELECT id, coalesce(title, '') FROM documents WHERE id = ANY($1::int[])", ids)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var id int64
			var title string
			if err := rs.Scan(&id, &title); err != nil {
				rs.Close()
				return nil, err
			}
			titles[id] = title
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
	}
	for i, cm := range comms {
		for _, d := range topDocs[i] {
			if t, ok := titles[d[0]]; ok {
				cm.keyDocs = append(cm.keyDocs, map[string]any{"id": d[0], "title": t, "links": d[1]})
			}
		}
	}
	if name {
		env.Say("naming the larger communities…")
		if err := gaName(ctx, env, comms, model); err != nil {
			return nil, err
		}
	}

	// roles and bridges
	ranked := make([]int, len(g.IDs))
	for i := range ranked {
		ranked[i] = i
	}
	sort.SliceStable(ranked, func(a, b int) bool { return btw[ranked[a]] > btw[ranked[b]] })
	topBtw := map[int]bool{}
	for _, i := range ranked[:min(len(ranked), max(50, len(ranked)/100))] {
		topBtw[i] = true
	}
	core := map[int64]bool{}
	for _, top := range tops {
		for _, n := range top[:min(5, len(top))] {
			core[n] = true
		}
	}
	type ecRow struct {
		id                 int64
		cid                int
		role               string
		strength, part, bw float64
		bridges            []byte
	}
	var ec []ecRow
	for i, n := range g.IDs {
		role := "member"
		if core[n] {
			role = "core"
		}
		bridges := []map[string]any{}
		if topBtw[i] && part[i] >= 0.3 {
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
				best := by[c][0] // max((weight, id)): the heaviest tie, then the highest id
				for _, x := range by[c][1:] {
					if x.w > best.w || x.w == best.w && x.m > best.m {
						best = x
					}
				}
				ev, err := gaBridgeEvidence(ctx, env.Pool, ld.Edges[[2]int64{min(n, best.m), max(n, best.m)}].RelIDs)
				if err != nil {
					return nil, err
				}
				bridges = append(bridges, map[string]any{"to_cid": c, "via": best.m, "via_name": ld.Nodes[best.m].Name,
					"weight": PyFloat(best.w), "evidence": ev})
			}
		}
		bj, err := json.Marshal(bridges)
		if err != nil {
			return nil, err
		}
		ec = append(ec, ecRow{n, member[n], role, strength[i], part[i], btw[i], bj})
	}
	runtime := time.Since(t0).Seconds()
	excl := ld.Excluded
	if len(excl) > 500 {
		excl = excl[:500]
	}
	if excl == nil {
		excl = []map[string]any{}
	}
	pj, _ := json.Marshal(map[string]any{"types": types, "weight": "relations + distinct documents",
		"louvain_seed": gaSeeds[0], "resolution": PyFloat(1.0), "betweenness_k": kk, "betweenness_weight": "1/weight",
		"stability_seeds": gaSeeds[1:], "bridge_rule": "top 1% betweenness (min 50) and participation >= 0.3",
		"implementation": "Go: gonum Louvain, Brandes betweenness"})
	xj, err := json.Marshal(excl)
	if err != nil {
		return nil, err
	}
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var run int64
	if err := tx.QueryRow(ctx, "INSERT INTO graph_community_runs(method,params,modularity,stability,n_nodes,n_edges,excluded,"+
		"runtime_s) VALUES('louvain',$1::jsonb,$2,$3,$4,$5,$6::jsonb,$7) RETURNING id", string(pj), float32(mod), float32(stab),
		len(g.IDs), len(edges), string(xj), float32(runtime)).Scan(&run); err != nil {
		return nil, err
	}
	crow := make([][]any, len(comms))
	for i, cm := range comms {
		tj, _ := json.Marshal(cm.topMembers)
		kj, _ := json.Marshal(cm.keyDocs)
		lj, _ := json.Marshal(cm.links)
		crow[i] = []any{run, cm.cid, cm.name, cm.summary, cm.size, string(tj), string(kj), string(lj), float32(cm.stability)}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"graph_communities"}, []string{"run_id", "cid", "name", "summary", "size",
		"top_members", "key_docs", "links", "stability"}, pgx.CopyFromRows(crow)); err != nil {
		return nil, err
	}
	erow := make([][]any, len(ec))
	for i, r := range ec {
		erow[i] = []any{run, r.id, r.cid, r.role, float32(r.strength), float32(r.part), float32(r.bw), string(r.bridges)}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"entity_community"}, []string{"run_id", "entity_id", "cid", "role", "strength",
		"participation", "betweenness", "bridges"}, pgx.CopyFromRows(erow)); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM graph_community_runs WHERE id NOT IN (SELECT id FROM graph_community_runs "+
		"ORDER BY id DESC LIMIT $1)", 3); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &gaBuilt{run: run, nodes: len(g.IDs), edges: len(edges), communities: len(base), modularity: mod,
		stability: stab, runtime: runtime}, nil
}

// gaComm is one community as build() keeps it before storing.
type gaComm struct {
	cid, size     int
	stability     float64
	topMembers    []map[string]any
	keyDocs       []map[string]any
	links         []map[string]any
	name, summary *string
}

const gaNamePrompt = `These are communities found in a research graph about UFO/UAP history (people, organisations and ` +
	`programmes linked by relations quoted from documents). For each numbered community, give a short descriptive ` +
	`name (3-8 words) from what its members have in common, and one plain sentence saying what ties them. Describe ` +
	`only what the members and documents show; no speculation or judgement.

{items}

Reply with JSON only: {"1": {"name": "...", "summary": "..."}, "2": ...}`

// gaName is graph_analysis.name_communities: the first 40 communities of 5 or more, 8 to a call (temperature 0,
// 12000 tokens, usage kind "graph_communities"); a failed call leaves its communities unnamed and says so.
func gaName(ctx context.Context, env *Env, comms []*gaComm, model string) error {
	var todo []*gaComm
	for _, c := range comms {
		if c.size >= gaMinNamed {
			todo = append(todo, c)
		}
	}
	if len(todo) > gaNameTop {
		todo = todo[:gaNameTop]
	}
	if len(todo) == 0 {
		return nil
	}
	ref, err := env.resolve(ctx, model)
	if err != nil {
		return err
	}
	for i := 0; i < len(todo); i += 8 {
		chunk := todo[i:min(i+8, len(todo))]
		items := make([]string, len(chunk))
		for n, c := range chunk {
			ms := make([]string, 0, 12)
			for _, m := range c.topMembers[:min(12, len(c.topMembers))] {
				ms = append(ms, m["name"].(string)+" ("+m["type"].(string)+")")
			}
			s := fmt.Sprintf("%d. members (%d): %s", n+1, c.size, strings.Join(ms, "; "))
			if len(c.keyDocs) > 0 {
				ds := make([]string, 0, 5)
				for _, d := range c.keyDocs[:min(5, len(c.keyDocs))] {
					ds = append(ds, Trunc(d["title"].(string), 90))
				}
				s += "\n   documents that tie them: " + strings.Join(ds, "; ")
			}
			items[n] = s
		}
		prompt := strings.Replace(gaNamePrompt, "{items}", strings.Join(items, "\n\n"), 1)
		raw, err := retry(ctx, 3, 10, func() (string, error) {
			return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 12000, Kind: "graph_communities"})
		})
		var ans jdict
		if err == nil && PyStrip(raw) != "" {
			ans, err = jsonObject(raw)
		}
		if err != nil {
			ans = nil
			typ, _, _ := strings.Cut(pyExc(err), ":")
			env.Sayf("  naming failed for communities %d-%d: %s", i+1, i+len(chunk), typ)
		}
		for n, c := range chunk {
			a, _ := ans.g(strconv.Itoa(n + 1)).(jdict)
			c.name, c.summary = nil, nil
			if s := Trunc(PyStrip(jOrStr(a.g("name"))), 120); s != "" {
				c.name = &s
			}
			if s := Trunc(PyStrip(jOrStr(a.g("summary"))), 400); s != "" {
				c.summary = &s
			}
		}
	}
	return nil
}

// gaPrintOverview prints the latest run as job_graph_communities does (graph_analysis.overview(c, 15, 15)) and
// returns its id.
func gaPrintOverview(ctx context.Context, env *Env, nComm, nBrk int) (any, error) {
	var run int64
	if err := env.Pool.QueryRow(ctx, "SELECT id FROM graph_community_runs ORDER BY id DESC LIMIT 1").Scan(&run); err != nil {
		return nil, err
	}
	names := map[int64]*string{}
	rs, err := env.Pool.Query(ctx, "SELECT cid, name FROM graph_communities WHERE run_id=$1", run)
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var cid int64
		var n *string
		if err := rs.Scan(&cid, &n); err != nil {
			rs.Close()
			return nil, err
		}
		names[cid] = n
	}
	rs.Close()
	comms, err := queryDicts(ctx, env.Pool, "SELECT * FROM graph_communities WHERE run_id=$1 ORDER BY size DESC LIMIT $2", run, nComm)
	if err != nil {
		return nil, err
	}
	env.Say("largest communities:")
	for _, cm := range comms {
		label := pyStr(cm["name"])
		if cm["name"] == nil || label == "" {
			var tm []map[string]any
			json.Unmarshal([]byte(pyStr(cm["top_members"])), &tm)
			if len(tm) > 0 {
				var ns []string
				for _, m := range tm[:min(3, len(tm))] {
					ns = append(ns, fmt.Sprint(m["name"]))
				}
				label = strings.Join(ns, ", ")
			} else {
				label = "community " + pyStr(cm["cid"])
			}
		}
		env.Sayf("  %s %s  %s", Rjust(pyStr(cm["cid"]), 4), Rjust(pyStr(cm["size"]), 5), Trunc(label, 70))
	}
	env.Say("top brokers:")
	brk, err := queryDicts(ctx, env.Pool, "SELECT ec.*, e.name, e.type FROM entity_community ec JOIN entities e ON "+
		"e.id=ec.entity_id WHERE ec.run_id=$1 AND ec.role='bridge' ORDER BY ec.betweenness DESC LIMIT $2", run, nBrk)
	if err != nil {
		return nil, err
	}
	for _, b := range brk {
		var bridges []struct {
			ToCID int64 `json:"to_cid"`
		}
		json.Unmarshal([]byte(pyStr(b["bridges"])), &bridges)
		var to []string
		for _, x := range bridges {
			s := strconv.FormatInt(x.ToCID, 10)
			if n := names[x.ToCID]; n != nil && *n != "" {
				s = *n
			}
			to = append(to, Trunc(s, 30))
		}
		f := func(v any) float64 { x, _ := v.(PyFloat); return float64(x) }
		env.Sayf("  %s betweenness %.3f · participation %.2f · bridges %s", Ljust(Trunc(pyStr(b["name"]), 40), 40),
			f(b["betweenness"]), f(b["participation"]), strings.Join(to, "; "))
	}
	return run, nil
}
