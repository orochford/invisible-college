package clijobs

// dixie claims --claim (dixie/claims.py lineage, citation_edges, _analyse, describe): every attestation of a claim
// (thread), one entry per source document oldest first, the citation edges between those sources found in the
// evidence, and the networkx analysis (cycles of at most six, anachronisms, independent sources). The same
// attestation and citation helpers serve disputes --rebuild (disputesbuild.go).

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// clAtt is one row of claims.ATTEST_SQL with the stance, year and date basis lineage adds.
type clAtt struct {
	rid, otherID, claimID, page    *int64
	rel                            string
	claimIsDst                     bool
	other, otherType, claim, quote *string
	title, author, published, coll *string
	doc                            *int64
	stance                         string
	year                           *int
	basis                          *string
	verdict                        string // disputes' verdict positions only
	verdictRow                     bool
}

func scI64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func scStr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func scInt(p *int) any {
	if p == nil {
		return nil
	}
	return int64(*p)
}

func clAttRows(ctx context.Context, env *Env, members []int64) ([]clAtt, error) {
	rs, err := env.Pool.Query(ctx, claimAttestSQL, members)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []clAtt
	for rs.Next() {
		var a clAtt
		if err := rs.Scan(&a.rid, &a.rel, &a.claimIsDst, &a.otherID, &a.other, &a.otherType, &a.claimID, &a.claim, &a.doc, &a.page,
			&a.quote, &a.title, &a.author, &a.published, &a.coll); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rs.Err()
}

func clDocs(atts []clAtt) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, a := range atts {
		if a.doc != nil && !seen[*a.doc] {
			seen[*a.doc] = true
			out = append(out, *a.doc)
		}
	}
	return out
}

// clQuoteYear is claims._quote_year (0: none).
func clQuoteYear(q string) int {
	best := 0
	for _, m := range claimQuoteRe.FindAllStringSubmatch(asciiWordMap(q), -1) {
		y, _ := strconv.Atoi(m[1])
		if best == 0 || y < best {
			best = y
		}
	}
	return best
}

// clDate is lineage's (and unit_attestations') year and date basis for one attestation; recordBasis is the text
// for a record's own date ("%s" is the release year or "?").
func clDate(a *clAtt, rec map[int64]int, recordBasis string) {
	y := claimYearOf(a.published)
	var basis *string
	if y != nil {
		basis = sp("publication year")
	}
	if ry, ok := rec[scDerefI(a.doc)]; ok && a.doc != nil {
		ys := "?"
		if y != nil && *y != 0 {
			ys = strconv.Itoa(*y)
		}
		basis = sp(fmt.Sprintf(recordBasis, ys))
		y = &ry
	} else if y != nil && *y != 0 && scDerefS(a.coll) != "" && *a.coll != "UFO books" {
		basis = sp("publication or release year")
	}
	if y == nil {
		if qy := clQuoteYear(scDerefS(a.quote)); qy != 0 {
			y, basis = &qy, sp("a year named in the quote")
		}
	}
	a.year, a.basis = y, basis
}

func scDerefI(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// clResolveRef is claims.resolve: a thread id, a claim entity id, or words of the claim.
func clResolveRef(ctx context.Context, env *Env, ref string) (*int64, []int64, error) {
	ids := func(q string, args ...any) ([]int64, error) {
		rs, err := env.Pool.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rs.Close()
		var out []int64
		for rs.Next() {
			var id int64
			rs.Scan(&id)
			out = append(out, id)
		}
		return out, rs.Err()
	}
	r := PyStrip(ref)
	if scIsDigits(r) {
		n, _ := pyInt(r)
		nn := int64(n)
		m, err := ids("SELECT entity_id FROM claim_thread_members WHERE thread_id=$1", nn)
		if err != nil || len(m) > 0 {
			return &nn, m, err
		}
		var tid *int64
		if err := env.Pool.QueryRow(ctx, "SELECT thread_id FROM claim_thread_members WHERE entity_id=$1", nn).Scan(&tid); err != nil &&
			!errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
		if tid != nil && *tid != 0 {
			m, err := ids("SELECT entity_id FROM claim_thread_members WHERE thread_id=$1", *tid)
			return tid, m, err
		}
		var one int
		err = env.Pool.QueryRow(ctx, "SELECT 1 FROM entities WHERE id=$1 AND type='claim'", nn).Scan(&one)
		if err == nil {
			return nil, []int64{nn}, nil
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var id int64
	var tid *int64
	err := env.Pool.QueryRow(ctx, "SELECT e.id, m.thread_id FROM entities e LEFT JOIN claim_thread_members m ON m.entity_id=e.id "+
		"WHERE e.type='claim' AND e.name ILIKE '%' || $1 || '%' ORDER BY (SELECT count(*) FROM relations r "+
		"WHERE r.src_id=e.id OR r.dst_id=e.id) DESC LIMIT 1", r).Scan(&id, &tid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if tid != nil && *tid != 0 {
		return clResolveRef(ctx, env, strconv.FormatInt(*tid, 10))
	}
	return nil, []int64{id}, nil
}

// ---------------------------------------------------------------- citation edges and the analysis

// clSource is what citation_edges reads of a source: doc, title, author, year and the pages of its items.
type clSource struct {
	doc    int64
	title  *string
	author *string
	year   *int
	pages  []*int64
}

type clEdge struct {
	from, to          int64
	how, conf, detail string
}

func (e clEdge) value() jdict {
	return jdict{{"from", e.from}, {"to", e.to}, {"how", e.how}, {"confidence", e.conf}, {"detail", e.detail}}
}

var (
	clNonAlnumRe   = regexp.MustCompile(`[^a-z0-9 ]+`)
	clAuthorSplit  = regexp.MustCompile(`[;,&]| and `)
	clAuthorSplit2 = regexp.MustCompile(`[;&]| and `)
	clParenRe      = regexp.MustCompile(`\(.*?\)`)
	clNameWordRe   = regexp.MustCompile(`[A-Za-zÀ-ÿ'-]+`)
)

func clNormTitle(t string) string {
	s := clNonAlnumRe.ReplaceAllString(PyLower(t), " ")
	s, _, _ = strings.Cut(s, ":")
	return PyStrip(s)
}

func clSurname(author string) string {
	if author == "" {
		return ""
	}
	first := PyStrip(clAuthorSplit.Split(author, 2)[0])
	first = PyStrip(clParenRe.ReplaceAllString(first, ""))
	var words []string
	for _, w := range clNameWordRe.FindAllString(first, -1) {
		if runeLen(w) > 1 {
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		return ""
	}
	return words[len(words)-1]
}

// clWordMap is s with one byte per code point: ASCII kept, other word characters 'x', the rest '#', so RE2's ASCII
// \b sees Python's boundaries and offsets are code point offsets.
func clWordMap(s string) string {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r < 0x80:
			b = append(b, byte(r))
		case dosIsWordRune(r):
			b = append(b, 'x')
		default:
			b = append(b, '#')
		}
	}
	return string(b)
}

// clCitationEdges is claims.citation_edges.
func clCitationEdges(ctx context.Context, env *Env, sources []clSource) ([]clEdge, error) {
	rank := map[string]int{"high": 2, "medium": 1, "low": 0}
	type key struct{ a, b int64 }
	idx := map[key]int{}
	var edges []clEdge
	add := func(a, b int64, how, conf, detail string) {
		if a == b {
			return
		}
		k := key{a, b}
		if i, ok := idx[k]; !ok {
			idx[k] = len(edges)
			edges = append(edges, clEdge{a, b, how, conf, detail})
		} else if rank[conf] > rank[edges[i].conf] {
			edges[i] = clEdge{a, b, how, conf, detail}
		}
	}
	ids := func(q string, args ...any) ([]int64, error) {
		rs, err := env.Pool.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rs.Close()
		var out []int64
		for rs.Next() {
			var id int64
			rs.Scan(&id)
			out = append(out, id)
		}
		return out, rs.Err()
	}
	// entities that stand for each source; owner: entity -> the docs it stands for (CPython set order)
	owner := map[int64]*linSet{}
	var ownerOrder []int64
	for _, s := range sources {
		mine := newLinSet()
		if t := clNormTitle(scDerefS(s.title)); runeLen(t) >= 8 {
			got, err := ids("SELECT id FROM entities WHERE type='document' AND (lower(regexp_replace(name,'[^a-zA-Z0-9 ]+',' ','g')) "+
				"LIKE $1 || '%')", Trunc(t, 60))
			if err != nil {
				return nil, err
			}
			c := newLinSet(got...) // ids |= {r["id"] for r in rows}
			for _, i := range c.Items() {
				mine.Add(i)
			}
		}
		if a := scDerefS(s.author); a != "" {
			first := PyStrip(clAuthorSplit2.Split(a, 2)[0])
			got, err := ids("SELECT id FROM entities WHERE type='person' AND lower(name)=lower($1)", first)
			if err != nil {
				return nil, err
			}
			c := newLinSet(got...)
			for _, i := range c.Items() {
				mine.Add(i)
			}
		}
		for _, i := range mine.Items() {
			if owner[i] == nil {
				owner[i] = newLinSet()
				ownerOrder = append(ownerOrder, i)
			}
			owner[i].Add(s.doc)
		}
	}
	if len(ownerOrder) > 0 {
		rs, err := env.Pool.Query(ctx, "SELECT r.src_id, r.dst_id, (SELECT v.quote FROM evidence v WHERE v.relation_id=r.id LIMIT 1) q "+
			"FROM relations r WHERE r.rel='cites' AND r.src_id = ANY($1::int[]) AND r.dst_id = ANY($1::int[])", ownerOrder)
		if err != nil {
			return nil, err
		}
		type rel struct {
			src, dst int64
			q        *string
		}
		var rels []rel
		for rs.Next() {
			var x rel
			rs.Scan(&x.src, &x.dst, &x.q)
			rels = append(rels, x)
		}
		rs.Close()
		for _, x := range rels {
			for _, a := range owner[x.src].Items() {
				for _, b := range owner[x.dst].Items() {
					add(a, b, "a 'cites' link in the graph", "medium", Trunc(scDerefS(x.q), 160))
				}
			}
		}
	}
	// references on the pages that carry the claim
	type page struct {
		doc  int64
		text string
	}
	var pages []page
	for _, s := range sources {
		seen := map[int64]bool{}
		var idxs []int64
		for _, p := range s.pages {
			if p != nil && !seen[*p] {
				seen[*p] = true
				idxs = append(idxs, *p)
			}
		}
		if len(idxs) == 0 {
			continue
		}
		sort.Slice(idxs, func(i, j int) bool { return idxs[i] < idxs[j] })
		rs, err := env.Pool.Query(ctx, "SELECT text FROM doc_pages WHERE document_id=$1 AND idx = ANY($2::int[])", s.doc, idxs)
		if err != nil {
			return nil, err
		}
		var parts []string
		for rs.Next() {
			var t string
			rs.Scan(&t)
			parts = append(parts, t)
		}
		rs.Close()
		pages = append(pages, page{s.doc, strings.Join(parts, "\n")})
	}
	for _, pg := range pages {
		ftext := fold(pg.text)
		mapped := clWordMap(ftext)
		squashed := ""
		for _, sb := range sources {
			if sb.doc == pg.doc {
				continue
			}
			sn := clSurname(scDerefS(sb.author))
			if sn != "" && runeLen(sn) >= 3 && sb.year != nil && *sb.year != 0 {
				pat := `\b` + regexp.QuoteMeta(clWordMap(fold(sn))) + `\b[^()\n]{0,40}?[ ,(]\(?` + strconv.Itoa(*sb.year) + `[a-z]?\b`
				if re, err := regexp.Compile(pat); err == nil {
					if m := re.FindStringIndex(mapped); m != nil {
						add(pg.doc, sb.doc, "a reference on the page", "high", Trunc(runeSlice(pg.text, max(0, m[0]-10), m[1]+10), 120))
						continue
					}
				}
			}
			if t := clNormTitle(scDerefS(sb.title)); runeLen(t) >= 14 {
				if squashed == "" {
					squashed = clNonAlnumRe.ReplaceAllString(ftext, " ")
				}
				if strings.Contains(squashed, fold(t)) {
					add(pg.doc, sb.doc, "the title named on the page", "medium", Trunc(scDerefS(sb.title), 120))
				}
			}
		}
	}
	return edges, nil
}

// clAnalysis is claims._analyse's answer.
type clAnalysis struct {
	cycles       [][]int64
	anachronisms []clEdge
	independent  int
	cites        map[int64][]int64
	citedBy      map[int64][]int64
}

func clAnalyse(sources []clSource, edges []clEdge) clAnalysis {
	var nodes []int64
	yr := map[int64]int{}
	for _, s := range sources {
		nodes = append(nodes, s.doc)
		if s.year != nil {
			yr[s.doc] = *s.year
		}
	}
	an := clAnalysis{cites: map[int64][]int64{}, citedBy: map[int64][]int64{}}
	var es [][2]int64
	succ, pred := map[int64]map[int64]bool{}, map[int64]map[int64]bool{}
	for _, e := range edges {
		es = append(es, [2]int64{e.from, e.to})
		if succ[e.from] == nil {
			succ[e.from] = map[int64]bool{}
		}
		if pred[e.to] == nil {
			pred[e.to] = map[int64]bool{}
		}
		succ[e.from][e.to], pred[e.to][e.from] = true, true
	}
	if len(es) > 0 {
		an.cycles = linSimpleCycles(nodes, es, 6, 20)
	}
	for _, e := range edges {
		if yr[e.to] != 0 && yr[e.from] != 0 && yr[e.to] > yr[e.from] {
			an.anachronisms = append(an.anachronisms, e)
		}
	}
	for _, n := range nodes {
		if len(succ[n]) == 0 {
			an.independent++
		}
	}
	keys := func(m map[int64]bool) []int64 {
		out := []int64{}
		for k := range m {
			out = append(out, k)
		}
		sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
		return out
	}
	for _, n := range nodes {
		an.cites[n], an.citedBy[n] = keys(succ[n]), keys(pred[n])
	}
	return an
}

func clEdgesValue(es []clEdge) []any {
	out := []any{}
	for _, e := range es {
		out = append(out, e.value())
	}
	return out
}

func scInt64List(xs []int64) []any {
	out := []any{}
	for _, x := range xs {
		out = append(out, x)
	}
	return out
}

// ---------------------------------------------------------------- lineage

type clLinSource struct {
	doc                        int64
	title, author, coll        *string
	year                       *int
	basis                      *string
	asserts, disputes, mention int
	actorOrder                 []int64
	actors                     map[int64]jdict
	items                      []jdict
	pages                      []*int64
}

// claimLineage is claims.lineage(repo, ref) with citations.
func claimLineage(ctx context.Context, env *Env, ref string) (jdict, error) {
	tid, members, err := clResolveRef(ctx, env, ref)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, valueError("no claim matches %s", PyRepr(ref))
	}
	claims, err := queryDicts(ctx, env.Pool, "SELECT id, name FROM entities WHERE id = ANY($1::int[])", members)
	if err != nil {
		return nil, err
	}
	atts, err := clAttRows(ctx, env, members)
	if err != nil {
		return nil, err
	}
	var title *string
	if tid != nil {
		if err := env.Pool.QueryRow(ctx, "SELECT title FROM claim_threads WHERE id=$1", *tid).Scan(&title); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	rec, err := claimRecordYears(ctx, env, clDocs(atts))
	if err != nil {
		return nil, err
	}
	t := scDerefS(title)
	if t == "" {
		if len(claims) > 0 {
			t = pyStr(claims[0]["name"])
		} else {
			t = ref
		}
	}
	contra := []any{}
	src := map[int64]*clLinSource{}
	var order []*clLinSource
	for i := range atts {
		a := &atts[i]
		st := claimStance(a.rel, a.claimIsDst, a.otherType)
		if st == "context" {
			contra = append(contra, jdict{{"claim_id", scI64(a.claimID)}, {"other_id", scI64(a.otherID)}, {"other", scStr(a.other)}})
			continue
		}
		a.stance = st
		clDate(a, rec, "the record's own date (most common earlier year on its first pages; released %s)")
		d := scDerefI(a.doc)
		s := src[d]
		if s == nil {
			s = &clLinSource{doc: d, title: a.title, author: a.author, coll: a.coll, year: a.year, basis: a.basis, actors: map[int64]jdict{}}
			src[d] = s
			order = append(order, s)
		}
		if s.year == nil && a.year != nil {
			s.year, s.basis = a.year, a.basis
		}
		switch st {
		case "asserts":
			s.asserts++
		case "disputes":
			s.disputes++
		default:
			s.mention++
		}
		if a.otherID != nil && *a.otherID != 0 {
			if _, ok := s.actors[*a.otherID]; !ok {
				s.actorOrder = append(s.actorOrder, *a.otherID)
			}
			s.actors[*a.otherID] = jdict{{"id", *a.otherID}, {"name", scStr(a.other)}, {"type", scStr(a.otherType)}, {"stance", st}}
		}
		s.items = append(s.items, jdict{{"rid", scI64(a.rid)}, {"rel", a.rel}, {"stance", st}, {"page", scI64(a.page)}, {"quote", scStr(a.quote)},
			{"claim_id", scI64(a.claimID)}, {"claim", scStr(a.claim)}, {"other_id", scI64(a.otherID)}, {"other", scStr(a.other)}})
		s.pages = append(s.pages, a.page)
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if (a.year == nil) != (b.year == nil) {
			return a.year != nil
		}
		ay, by := 0, 0
		if a.year != nil {
			ay = *a.year
		}
		if b.year != nil {
			by = *b.year
		}
		if ay != by {
			return ay < by
		}
		return scDerefS(a.title) < scDerefS(b.title)
	})
	var earliest *int
	counts := map[string]int{}
	for _, s := range order {
		if s.year != nil && (earliest == nil || *s.year < *earliest) {
			y := *s.year
			earliest = &y
		}
		counts["asserts"] += s.asserts
		counts["disputes"] += s.disputes
		counts["mentions"] += s.mention
	}
	earliestDocs := []any{}
	if earliest != nil && *earliest != 0 {
		for _, s := range order {
			if s.year != nil && *s.year == *earliest {
				earliestDocs = append(earliestDocs, s.doc)
			}
		}
	}
	var cs []clSource
	for _, s := range order {
		cs = append(cs, clSource{doc: s.doc, title: s.title, author: s.author, year: s.year, pages: s.pages})
	}
	var an *clAnalysis
	edges := []clEdge{}
	independent := any(int64(len(order)))
	if len(order) > 1 {
		if edges, err = clCitationEdges(ctx, env, cs); err != nil {
			return nil, err
		}
		a := clAnalyse(cs, edges)
		an = &a
		independent = int64(a.independent)
	}
	sources := []any{}
	for _, s := range order {
		actors := []any{}
		for _, id := range s.actorOrder {
			actors = append(actors, s.actors[id])
		}
		items := []any{}
		for _, it := range s.items {
			items = append(items, it)
		}
		d := jdict{{"doc", s.doc}, {"title", scStr(s.title)}, {"author", scStr(s.author)}, {"collection", scStr(s.coll)}, {"year", scInt(s.year)},
			{"date_basis", scStr(s.basis)}, {"asserts", int64(s.asserts)}, {"disputes", int64(s.disputes)}, {"mentions", int64(s.mention)},
			{"actors", actors}, {"items", items}}
		if an != nil {
			d = append(d, jkv{"cites", scInt64List(an.cites[s.doc])}, jkv{"cited_by", scInt64List(an.citedBy[s.doc])})
		}
		sources = append(sources, d)
	}
	cl := []any{}
	for _, c := range claims {
		cl = append(cl, jdict{{"id", c["id"]}, {"name", c["name"]}})
	}
	cycles, anach := []any{}, []any{}
	if an != nil {
		for _, c := range an.cycles {
			cycles = append(cycles, scInt64List(c))
		}
		anach = clEdgesValue(an.anachronisms)
	}
	return jdict{{"thread_id", scI64(tid)}, {"title", t}, {"claims", cl}, {"sources", sources}, {"earliest_year", scInt(earliest)},
		{"earliest", earliestDocs}, {"counts", jdict{{"asserts", int64(counts["asserts"])}, {"disputes", int64(counts["disputes"])},
			{"mentions", int64(counts["mentions"])}}}, {"contradicts", contra}, {"edges", clEdgesValue(edges)}, {"cycles", cycles},
		{"anachronisms", anach}, {"independent", independent}}, nil
}

// describeLineage is claims.describe.
func describeLineage(lin jdict, limit int) string {
	g := lin.g
	head := "Claim"
	if pyTruthy(g("thread_id")) {
		head += " thread " + jStr(g("thread_id"))
	}
	counts := g("counts").(jdict)
	sources := g("sources").([]any)
	head += fmt.Sprintf(": %s\n%d wording(s) · %d source(s) · asserted %s, disputed %s, mentioned %s", jStr(g("title")), len(g("claims").([]any)),
		len(sources), jStr(counts.g("asserts")), jStr(counts.g("disputes")), jStr(counts.g("mentions")))
	lines := []string{head}
	if pyTruthy(g("earliest_year")) {
		earliest := map[int64]bool{}
		for _, d := range g("earliest").([]any) {
			earliest[d.(int64)] = true
		}
		var first []jdict
		for _, s := range sources {
			if sd := s.(jdict); earliest[sd.g("doc").(int64)] {
				first = append(first, sd)
			}
		}
		var parts []string
		for i, s := range first {
			if i == 3 {
				break
			}
			parts = append(parts, fmt.Sprintf("%s [doc %d]", jStr(s.g("title")), s.g("doc")))
		}
		lines = append(lines, fmt.Sprintf("Earliest attestation: %s (%s) — %s", jStr(g("earliest_year")), jStr(first[0].g("date_basis")),
			strings.Join(parts, "; ")))
	}
	if g("independent") != nil {
		lines = append(lines, fmt.Sprintf("Independent attestations: %s of %d (sources citing no other source of this claim; only "+
			"citations found in the evidence count)", jStr(g("independent")), len(sources)))
	}
	for i, e := range g("edges").([]any) {
		if i == 10 {
			break
		}
		ed := e.(jdict)
		lines = append(lines, fmt.Sprintf("  doc %s cites doc %s — %s (%s): %s", jStr(ed.g("from")), jStr(ed.g("to")), jStr(ed.g("how")),
			jStr(ed.g("confidence")), Trunc(jStr(ed.g("detail")), 90)))
	}
	for i, c := range g("cycles").([]any) {
		if i == 5 {
			break
		}
		cyc := c.([]any)
		var parts []string
		for _, d := range append(append([]any{}, cyc...), cyc[:1]...) {
			parts = append(parts, "doc "+jStr(d))
		}
		lines = append(lines, "  CIRCULAR: "+strings.Join(parts, " → "))
	}
	for i, e := range g("anachronisms").([]any) {
		if i == 5 {
			break
		}
		ed := e.(jdict)
		lines = append(lines, fmt.Sprintf("  doc %s cites doc %s, which is dated later (an edition date?)", jStr(ed.g("from")), jStr(ed.g("to"))))
	}
	lines = append(lines, "Sources, oldest first (dates are approximate):")
	for i, s := range sources {
		if i == limit {
			break
		}
		sd := s.(jdict)
		var who []string
		for j, a := range sd.g("actors").([]any) {
			if j == 3 {
				break
			}
			ad := a.(jdict)
			who = append(who, fmt.Sprintf("%s (%s)", jStr(ad.g("name")), jStr(ad.g("stance"))))
		}
		q := ""
		for _, it := range sd.g("items").([]any) {
			if v := it.(jdict).g("quote"); pyTruthy(v) {
				q = jStr(v)
				break
			}
		}
		w := ""
		if len(who) > 0 {
			w = " · " + strings.Join(who, ", ")
		}
		lines = append(lines, fmt.Sprintf("  %s · %s [doc %s] · %s assert, %s dispute%s\n      “%s”", orQ(sd.g("year"), "????"),
			Trunc(jStr(sd.g("title")), 70), jStr(sd.g("doc")), jStr(sd.g("asserts")), jStr(sd.g("disputes")), w, Trunc(q, 160)))
	}
	if len(sources) > limit {
		lines = append(lines, fmt.Sprintf("  … and %d more source(s)", len(sources)-limit))
	}
	return strings.Join(lines, "\n")
}

// runClaimLineage is job_claims with --claim.
func runClaimLineage(ctx context.Context, env *Env, ref string) (any, error) {
	lin, err := claimLineage(ctx, env, ref)
	if err != nil {
		return nil, err
	}
	env.Say(describeLineage(lin, 25))
	return lin, nil
}
