package clijobs

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"
)

// dixie retellings (dixie/retelling.py): within each incident told in 2+ documents, which documents share
// wording (a long common run of words around the reports' quotes) or cite each other (claims.citation_edges),
// and how many independent accounts remain. Rewrites retell_edges and incident_independence.

func init() {
	register(&Command{
		Name: "retellings",
		Opts: []Opt{Bool("--rebuild"), AppendInt("--event"), Int("--top", 15), Bool("--no-citations")},
		Run:  runRetellings,
	})
}

const (
	minRun     = 12
	shortRun   = 9
	minOverlap = 0.04
	windowSize = 1500
)

func isShared(words int, score float64, mr int) bool {
	return words >= mr || (words >= min(shortRun, mr) && score >= minOverlap)
}

// pyIsWord is Python's \w for one character.
func pyIsWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

var (
	reHyphenBreak = pyre(`(\w)-\s*\n\s*(\w)`)
	reAZ09        = regexp.MustCompile(`[a-z0-9]+`)
	reYearOf      = pyre(`\b(1[6-9]\d\d|20\d\d)\b`)
	reRecordYear  = pyre(`\b(19[2-9]\d|20[0-2]\d)\b`)
	reNotAZ09Sp   = regexp.MustCompile(`[^a-z0-9 ]+`)
	reAuthorSplit = regexp.MustCompile(`[;&]| and `)
	reSurSplit    = regexp.MustCompile(`[;,&]| and `)
)

// ocrFix applies retelling.OCR_FIX: hyphenation across lines, "l" before a digit at a word start -> "1",
// "O" after a digit at a word end -> "0", "|" -> "l". The look-around rules are scanned by hand (RE2 has none).
func ocrFix(t string) string {
	t = reHyphenBreak.ReplaceAllString(t, "${1}${2}")
	rs := []rune(t)
	// \bl(?=\d)
	for i, r := range rs {
		if r == 'l' && (i == 0 || !pyIsWord(rs[i-1])) && i+1 < len(rs) && unicode.Is(unicode.Nd, rs[i+1]) {
			rs[i] = '1'
		}
	}
	// (?<=\d)O\b  (matched on the text before this step's replacements; '0' doesn't change boundaries)
	orig := append([]rune(nil), rs...)
	for i, r := range orig {
		if r == 'O' && i > 0 && unicode.Is(unicode.Nd, orig[i-1]) && (i+1 == len(orig) || !pyIsWord(orig[i+1])) {
			rs[i] = '0'
		}
	}
	return strings.ReplaceAll(string(rs), "|", "l")
}

// asciiFold is unicodedata.normalize("NFKD", t).encode("ascii", "ignore").decode().
func asciiFold(t string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(t) {
		if r < 0x80 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func normWords(text string) []string {
	t := strings.ToLower(asciiFold(ocrFix(text)))
	return reAZ09.FindAllString(t, -1)
}

func shingleSet(words []string) map[string]bool {
	out := map[string]bool{}
	for i := 0; i+5 <= len(words); i++ {
		out[strings.Join(words[i:i+5], "\x00")] = true
	}
	return out
}

// passageWindow is retelling.window, on code points.
func passageWindow(text, quote string) string {
	if text == "" {
		return ""
	}
	q := []rune(PyStrip(reSpaces.ReplaceAllLiteralString(quote, " ")))
	flat := reSpaces.ReplaceAllLiteralString(text, " ")
	i := -1
	if len(q) >= 20 {
		low := PyLower(flat)
		if off := strings.Index(low, PyLower(string(q[:min(60, len(q))]))); off >= 0 {
			i = runeLen(low[:off])
		}
	}
	if i < 0 {
		return flat
	}
	fr := []rune(flat)
	lo, hi := max(0, i-windowSize), min(len(fr), i+len(q)+windowSize)
	if lo >= hi {
		return ""
	}
	return string(fr[lo:hi])
}

type cmpResult struct {
	words int
	score float64
	text  string
}

func pyRound(x float64, n int) float64 {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', n, 64), 64)
	return f
}

func comparePassages(a, b string) cmpResult {
	wa, wb := normWords(a), normWords(b)
	if len(wa) == 0 || len(wb) == 0 {
		return cmpResult{}
	}
	m := newSeqMatcher(wa, wb, false).findLongestMatch(0, len(wa), 0, len(wb))
	sa, sb := shingleSet(wa), shingleSet(wb)
	inter := 0
	for k := range sa {
		if sb[k] {
			inter++
		}
	}
	score := float64(inter) / float64(max(1, min(len(sa), len(sb))))
	return cmpResult{m.size, pyRound(score, 3), strings.Join(wa[m.a:m.a+m.size], " ")}
}

// excerpt is retelling._excerpt.
func excerpt(raw, runText string) string {
	const pad = 120
	words := strings.Fields(runText)
	if len(words) == 0 {
		return ""
	}
	flat := asciiFold(reSpaces.ReplaceAllLiteralString(raw, " "))
	var loc []int
	for _, k := range []int{min(10, len(words)), 6, 4} {
		ws := words[:min(k, len(words))]
		q := make([]string, len(ws))
		for i, w := range ws {
			q[i] = regexp.QuoteMeta(w)
		}
		if loc = regexp.MustCompile(`(?i)` + strings.Join(q, `[^a-zA-Z0-9_]+`)).FindStringIndex(flat); loc != nil {
			break
		}
	}
	if loc == nil {
		return Trunc(runText, 600)
	}
	start := loc[0]
	end := start + len(runText) + 40
	pre := ""
	if start > pad {
		pre = "…"
	}
	lo, hi := max(0, start-pad), min(len(flat), end+pad)
	s := ""
	if lo < hi {
		s = flat[lo:hi]
	}
	return pre + s + "…"
}

// yearOf is claims.year_of.
func yearOf(p *string) *int {
	if m := reYearOf.FindStringSubmatch(strp(p)); m != nil {
		y := atoiPy(m[1])
		return &y
	}
	return nil
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// recordYears is claims.record_years: for official records, the commonest year before the release on their
// first three pages.
func recordYears(ctx context.Context, c querier, docs []int) (map[int]int, error) {
	out := map[int]int{}
	if len(docs) == 0 {
		return out, nil
	}
	rs, err := c.Query(ctx, `SELECT d.id, d.published, string_agg(p.text, ' ' ORDER BY p.idx) AS txt FROM documents d
		JOIN collections c ON c.id=d.collection_id AND c.kind='records'
		JOIN doc_pages p ON p.document_id=d.id AND p.idx < 3 WHERE d.id = ANY($1::int[]) GROUP BY d.id, d.published`, docs)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	for rs.Next() {
		var id int
		var pub, txt *string
		if err := rs.Scan(&id, &pub, &txt); err != nil {
			return nil, err
		}
		release := 2100
		if y := yearOf(pub); y != nil && *y != 0 {
			release = *y
		}
		c := newCounter()
		for _, m := range reRecordYear.FindAllStringSubmatch(strp(txt), -1) {
			if y := atoiPy(m[1]); y < release {
				c.add(strconv.Itoa(y))
			}
		}
		if len(c.keys) > 0 {
			out[id] = atoiPy(c.mostCommon()[0])
		}
	}
	return out, rs.Err()
}

func normTitle(t string) string {
	s := reNotAZ09Sp.ReplaceAllLiteralString(PyLower(t), " ")
	s, _, _ = strings.Cut(s, ":")
	return PyStrip(s)
}

func surname(author *string) string {
	if author == nil || *author == "" {
		return ""
	}
	first := *author
	if loc := reSurSplit.FindStringIndex(first); loc != nil {
		first = first[:loc[0]]
	}
	first = PyStrip(reParenLazy.ReplaceAllLiteralString(PyStrip(first), ""))
	var words []string
	for _, w := range reNameWord.FindAllString(first, -1) {
		if runeLen(w) > 1 {
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		return ""
	}
	return words[len(words)-1]
}

// citeSource is what claims.citation_edges reads of a source.
type citeSource struct {
	doc    int
	title  string
	author *string
	year   *int
	pages  []*int // items' pages
}

type citeEdge struct {
	from, to         int
	how, conf, detail string
}

// citationEdges is claims.citation_edges: citing doc -> cited doc, in the order Python's dict holds them.
func citationEdges(ctx context.Context, c querier, sources []citeSource) ([]citeEdge, error) {
	docs := map[int]citeSource{}
	var order []int
	for _, s := range sources {
		if _, ok := docs[s.doc]; !ok {
			order = append(order, s.doc)
		}
		docs[s.doc] = s
	}
	rank := map[string]int{"high": 2, "medium": 1, "low": 0}
	var keys [][2]int
	edges := map[[2]int]citeEdge{}
	add := func(a, b int, how, conf, detail string) {
		if a == b {
			return
		}
		k := [2]int{a, b}
		e, ok := edges[k]
		if !ok {
			keys = append(keys, k)
		}
		if !ok || rank[conf] > rank[e.conf] {
			edges[k] = citeEdge{a, b, how, conf, detail}
		}
	}
	ids := func(sql string, args ...any) ([]int, error) {
		rs, err := c.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		defer rs.Close()
		var out []int
		for rs.Next() {
			var i int
			rs.Scan(&i)
			out = append(out, i)
		}
		return out, rs.Err()
	}
	owner := map[int]map[int]bool{}
	for _, d := range order {
		s := docs[d]
		var got []int
		if t := normTitle(s.title); runeLen(t) >= 8 {
			x, err := ids(`SELECT id FROM entities WHERE type='document' AND (lower(regexp_replace(name,'[^a-zA-Z0-9 ]+',' ','g'))
				LIKE $1 || '%')`, Trunc(t, 60))
			if err != nil {
				return nil, err
			}
			got = append(got, x...)
		}
		if strp(s.author) != "" {
			first := *s.author
			if loc := reAuthorSplit.FindStringIndex(first); loc != nil {
				first = first[:loc[0]]
			}
			x, err := ids("SELECT id FROM entities WHERE type='person' AND lower(name)=lower($1)", PyStrip(first))
			if err != nil {
				return nil, err
			}
			got = append(got, x...)
		}
		for _, i := range got {
			if owner[i] == nil {
				owner[i] = map[int]bool{}
			}
			owner[i][d] = true
		}
	}
	if len(owner) > 0 {
		var all []int
		for i := range owner {
			all = append(all, i)
		}
		rs, err := c.Query(ctx, `SELECT r.src_id, r.dst_id, (SELECT v.quote FROM evidence v WHERE v.relation_id=r.id LIMIT 1) q
			FROM relations r WHERE r.rel='cites' AND r.src_id = ANY($1::int[]) AND r.dst_id = ANY($1::int[])`, all)
		if err != nil {
			return nil, err
		}
		type cr struct {
			s, d int
			q    *string
		}
		var crs []cr
		for rs.Next() {
			var x cr
			rs.Scan(&x.s, &x.d, &x.q)
			crs = append(crs, x)
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
		for _, x := range crs {
			for _, a := range sortedInts(owner[x.s]) {
				for _, b := range sortedInts(owner[x.d]) {
					add(a, b, "a 'cites' link in the graph", "medium", Trunc(strp(x.q), 160))
				}
			}
		}
	}
	var pageOrder []int
	pages := map[int]string{}
	for _, d := range order {
		set := map[int]bool{}
		for _, p := range docs[d].pages {
			if p != nil {
				set[*p] = true
			}
		}
		if len(set) == 0 {
			continue
		}
		rs, err := c.Query(ctx, "SELECT text FROM doc_pages WHERE document_id=$1 AND idx = ANY($2::int[])", d, sortedInts(set))
		if err != nil {
			return nil, err
		}
		var texts []string
		for rs.Next() {
			var t string
			rs.Scan(&t)
			texts = append(texts, t)
		}
		rs.Close()
		pageOrder = append(pageOrder, d)
		pages[d] = strings.Join(texts, "\n")
	}
	for _, a := range pageOrder {
		text := pages[a]
		ftext := fold(text)
		var flatF string
		for _, b := range order {
			if a == b {
				continue
			}
			sb := docs[b]
			if sn := surname(sb.author); sn != "" && runeLen(sn) >= 3 && sb.year != nil && *sb.year != 0 {
				pat := `\b` + regexp.QuoteMeta(fold(sn)) + `\b[^()\n]{0,40}?[ ,(]\(?` + strconv.Itoa(*sb.year) + `[a-z]?\b`
				if loc := regexp.MustCompile(pat).FindStringIndex(ftext); loc != nil {
					// Python slices the original text with the folded text's (code point) offsets
					s, e := runeLen(ftext[:loc[0]]), runeLen(ftext[:loc[1]])
					tr := []rune(text)
					lo, hi := max(0, s-10), min(len(tr), e+10)
					det := ""
					if lo < hi {
						det = Trunc(string(tr[lo:hi]), 120)
					}
					add(a, b, "a reference on the page", "high", det)
					continue
				}
			}
			if t := normTitle(sb.title); runeLen(t) >= 14 {
				if flatF == "" {
					flatF = reNotAZ09Sp.ReplaceAllLiteralString(ftext, " ")
				}
				if strings.Contains(flatF, fold(t)) {
					add(a, b, "the title named on the page", "medium", Trunc(sb.title, 120))
				}
			}
		}
	}
	out := make([]citeEdge, len(keys))
	for i, k := range keys {
		out[i] = edges[k]
	}
	return out, nil
}

func sortedInts(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

type retellRow struct {
	eventID, sid, doc int
	page              *int
	quote, author     *string
	published         *string
	title             string
}

type retellDoc struct {
	doc      int
	title    string
	author   *string
	year     *int
	items    []*int
	passages []passage
}

type passage struct {
	page int
	text string
}

type retellEdge struct {
	fromDoc, toDoc       int
	kind                 string
	directed             bool
	words                *int
	score                *float64
	passFrom, passTo     *string
	fromPage, toPage     *int
	how                  string
}

type incidentResult struct {
	eventID      int
	edges        []retellEdge
	errors       []string
	nDocs, nInd  int
	echo         float64
	earliestDoc  *int
	earliestYear *int
	groups       []map[string]any
}

func analyseIncident(ctx context.Context, env *Env, eventID int, rows []retellRow, years map[int]int, mr int, citations bool) (incidentResult, error) {
	docs := map[int]*retellDoc{}
	var dorder []int
	for _, r := range rows {
		d := docs[r.doc]
		if d == nil {
			var y *int
			if v, ok := years[r.doc]; ok && v != 0 {
				v := v
				y = &v
			} else if p := yearOf(r.published); p != nil && *p != 0 {
				y = p
			}
			d = &retellDoc{doc: r.doc, title: r.title, author: r.author, year: y}
			docs[r.doc] = d
			dorder = append(dorder, r.doc)
		}
		d.items = append(d.items, r.page)
	}
	for _, id := range dorder {
		d := docs[id]
		set := map[int]bool{}
		for _, p := range d.items {
			if p != nil {
				set[*p] = true
			}
		}
		texts := map[int]string{}
		rs, err := env.Pool.Query(ctx, "SELECT idx, text FROM doc_pages WHERE document_id=$1 AND idx = ANY($2::int[])", d.doc, sortedInts(set))
		if err != nil {
			return incidentResult{}, err
		}
		for rs.Next() {
			var i int
			var t string
			rs.Scan(&i, &t)
			texts[i] = t
		}
		rs.Close()
		for _, r := range rows {
			if r.doc == d.doc && r.page != nil {
				if t, ok := texts[*r.page]; ok {
					d.passages = append(d.passages, passage{*r.page, passageWindow(t, strp(r.quote))})
				}
			}
		}
	}
	ids := append([]int(nil), dorder...)
	sort.Ints(ids)
	var edges []retellEdge
	var errs []string
	for x := 0; x < len(ids); x++ {
		for y := x + 1; y < len(ids); y++ {
			a, b := docs[ids[x]], docs[ids[y]]
			var best *cmpResult
			var pa, pb int
			var ta, tb string
			for _, p := range a.passages {
				for _, q := range b.passages {
					c := comparePassages(p.text, q.text)
					if best == nil || c.words > best.words {
						cc := c
						best, pa, pb, ta, tb = &cc, p.page, q.page, p.text, q.text
					}
				}
			}
			if best == nil || !isShared(best.words, best.score, mr) {
				continue
			}
			ya, yb := 0, 0
			if a.year != nil {
				ya = *a.year
			}
			if b.year != nil {
				yb = *b.year
			}
			directed := ya != 0 && yb != 0 && ya != yb
			first, then := a, b
			fp, tp, ft, tt := pa, pb, ta, tb
			if directed && !(ya < yb) {
				first, then = b, a
				fp, tp, ft, tt = pb, pa, tb, ta
			}
			w, sc := best.words, best.score
			pf, pt := excerpt(ft, best.text), excerpt(tt, best.text)
			edges = append(edges, retellEdge{fromDoc: first.doc, toDoc: then.doc, kind: "shared wording", directed: directed,
				words: &w, score: &sc, passFrom: &pf, passTo: &pt, fromPage: &fp, toPage: &tp,
				how: fmt.Sprintf("%d consecutive words in common", w)})
		}
	}
	if citations && len(docs) >= 2 {
		var srcs []citeSource
		for _, id := range dorder {
			d := docs[id]
			srcs = append(srcs, citeSource{doc: d.doc, title: d.title, author: d.author, year: d.year, pages: d.items})
		}
		ces, err := citationEdges(ctx, env.Pool, srcs)
		if err != nil {
			errs = append(errs, "citation check failed: "+err.Error())
		}
		for _, e := range ces {
			a, b := docs[e.from], docs[e.to]
			if a == nil || b == nil {
				continue
			}
			pt := Trunc(e.detail, 300)
			edges = append(edges, retellEdge{fromDoc: b.doc, toDoc: a.doc, kind: "cites", directed: true, passTo: &pt,
				how: fmt.Sprintf("%s (%s)", e.how, e.conf)})
		}
	}
	p := map[int]int{}
	for _, d := range ids {
		p[d] = d
	}
	find := func(x int) int {
		for p[x] != x {
			p[x] = p[p[x]]
			x = p[x]
		}
		return x
	}
	for _, e := range edges {
		p[find(e.fromDoc)] = find(e.toDoc)
	}
	var gorder []int
	groups := map[int][]int{}
	for _, d := range ids {
		r := find(d)
		if _, ok := groups[r]; !ok {
			gorder = append(gorder, r)
		}
		groups[r] = append(groups[r], d)
	}
	yr := func(d int) int {
		if docs[d].year != nil {
			return *docs[d].year
		}
		return 0
	}
	res := incidentResult{eventID: eventID, edges: edges, errors: errs, nDocs: len(ids), nInd: len(groups),
		echo: pyRound(float64(len(ids))/float64(max(1, len(groups))), 2)}
	for _, d := range ids {
		if yr(d) != 0 && (res.earliestDoc == nil || yr(d) < yr(*res.earliestDoc)) {
			dd := d
			res.earliestDoc = &dd
		}
	}
	if res.earliestDoc != nil {
		y := yr(*res.earliestDoc)
		res.earliestYear = &y
	}
	type glist struct {
		docs []int
		ey   int
	}
	var gl []glist
	for _, r := range gorder {
		members := append([]int(nil), groups[r]...)
		sort.SliceStable(members, func(i, j int) bool { return or9999(yr(members[i])) < or9999(yr(members[j])) })
		ey := 0
		for _, m := range members {
			if y := yr(m); y != 0 && (ey == 0 || y < ey) {
				ey = y
			}
		}
		gl = append(gl, glist{members, ey})
	}
	sort.SliceStable(gl, func(i, j int) bool { return or9999(gl[i].ey) < or9999(gl[j].ey) })
	for _, g := range gl {
		var ey any
		if g.ey != 0 {
			ey = g.ey
		}
		res.groups = append(res.groups, map[string]any{"docs": g.docs, "earliest_year": ey})
	}
	return res, nil
}

func or9999(y int) int {
	if y == 0 {
		return 9999
	}
	return y
}

func buildRetellings(ctx context.Context, env *Env, eventIDs []int, mr int, citations bool) (map[string]any, error) {
	var arg any
	if eventIDs != nil {
		arg = eventIDs
	}
	rs, err := env.Pool.Query(ctx, `SELECT es.event_id, s.id AS sid, s.document_id AS doc, s.page_idx AS page, s.quote, d.title,
		d.author, d.published FROM event_sightings es JOIN events e ON e.id=es.event_id
		JOIN sightings s ON s.id=es.sighting_id AND s.review IS DISTINCT FROM 'dropped'
		JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id
		WHERE e.n_documents >= 2 AND ($1::int[] IS NULL OR es.event_id = ANY($1::int[]))
		ORDER BY es.event_id, s.document_id, s.id`, arg)
	if err != nil {
		return nil, err
	}
	var rows []retellRow
	for rs.Next() {
		var r retellRow
		if err := rs.Scan(&r.eventID, &r.sid, &r.doc, &r.page, &r.quote, &r.title, &r.author, &r.published); err != nil {
			rs.Close()
			return nil, err
		}
		rows = append(rows, r)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	dset := map[int]bool{}
	for _, r := range rows {
		dset[r.doc] = true
	}
	years, err := recordYears(ctx, env.Pool, sortedInts(dset))
	if err != nil {
		return nil, err
	}
	var eorder []int
	byEvent := map[int][]retellRow{}
	for _, r := range rows {
		if _, ok := byEvent[r.eventID]; !ok {
			eorder = append(eorder, r.eventID)
		}
		byEvent[r.eventID] = append(byEvent[r.eventID], r)
	}
	var results []incidentResult
	for i, eid := range eorder {
		rs := byEvent[eid]
		ds := map[int]bool{}
		for _, r := range rs {
			ds[r.doc] = true
		}
		if len(ds) < 2 {
			continue
		}
		r, err := analyseIncident(ctx, env, eid, rs, years, mr, citations)
		if err != nil {
			return nil, err
		}
		results = append(results, r)
		if (i+1)%50 == 0 {
			env.Sayf("  %d/%d incidents compared", i+1, len(eorder))
		}
	}
	err = pgx.BeginFunc(ctx, env.Pool, func(tx pgx.Tx) error {
		if eventIDs == nil {
			if _, err := tx.Exec(ctx, "DELETE FROM retell_edges"); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "DELETE FROM incident_independence"); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, "DELETE FROM retell_edges WHERE event_id = ANY($1::int[])", eventIDs); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "DELETE FROM incident_independence WHERE event_id = ANY($1::int[])", eventIDs); err != nil {
				return err
			}
		}
		for _, r := range results {
			b := &pgx.Batch{}
			for _, e := range r.edges {
				var score any
				if e.score != nil {
					score = float32(*e.score)
				}
				b.Queue(`INSERT INTO retell_edges(event_id,from_doc,to_doc,kind,directed,words,score,passage_from,
					passage_to,from_page,to_page,how) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, r.eventID, e.fromDoc,
					e.toDoc, e.kind, e.directed, e.words, score, e.passFrom, e.passTo, e.fromPage, e.toPage, e.how)
			}
			gj, _ := json.Marshal(r.groups)
			if r.groups == nil {
				gj = []byte("[]")
			}
			b.Queue(`INSERT INTO incident_independence(event_id,n_documents,n_independent,echo,earliest_doc,
				earliest_year,groups) VALUES($1,$2,$3,$4,$5,$6,$7::jsonb)`, r.eventID, r.nDocs, r.nInd, float32(r.echo),
				r.earliestDoc, r.earliestYear, string(gj))
			if err := tx.SendBatch(ctx, b).Close(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	kinds := newCounter()
	echo, nerr := 0, 0
	for _, r := range results {
		for _, e := range r.edges {
			kinds.add(e.kind)
		}
		if r.nInd < r.nDocs {
			echo++
		}
		nerr += len(r.errors)
	}
	ed := map[string]any{}
	for _, k := range kinds.keys {
		ed[k] = kinds.n[k]
	}
	return map[string]any{"incidents": len(results), "edges": ed, "with_echo": echo, "errors": nerr}, nil
}

func runRetellings(ctx context.Context, env *Env, a Args) (any, error) {
	res, err := buildRetellings(ctx, env, a.Ints("event"), minRun, !a.Bool("no_citations"))
	if err != nil {
		return nil, err
	}
	ed := res["edges"].(map[string]any)
	get := func(k string) int {
		if v, ok := ed[k].(int); ok {
			return v
		}
		return 0
	}
	msg := fmt.Sprintf("%d incident(s) told in 2+ documents compared: %d shared-wording edge(s), %d citation edge(s); "+
		"%d incident(s) have fewer independent accounts than documents", res["incidents"], get("shared wording"),
		get("cites"), res["with_echo"])
	if n := res["errors"].(int); n > 0 {
		msg += fmt.Sprintf("; %d citation check error(s)", n)
	}
	env.Say(msg)
	rs, err := env.Pool.Query(ctx, `SELECT i.event_id, e.date, e.place, i.n_documents, i.n_independent, i.earliest_year
		FROM incident_independence i JOIN events e ON e.id=i.event_id WHERE i.n_documents >= $2
		ORDER BY (i.n_documents - i.n_independent) DESC, i.echo DESC, i.n_documents DESC LIMIT $1`, a.Int("top"), 2)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var lines []string
	for rs.Next() {
		var eid, nd, ni int
		var date, place *string
		var ey *int
		if err := rs.Scan(&eid, &date, &place, &nd, &ni, &ey); err != nil {
			return nil, err
		}
		d := strp(date)
		if d == "" {
			d = "?"
		}
		eys := "?"
		if ey != nil && *ey != 0 {
			eys = strconv.Itoa(*ey)
		}
		lines = append(lines, fmt.Sprintf("  e%s %s %s %s documents → %d independent · earliest %s", Ljust(strconv.Itoa(eid), 7),
			Ljust(d, 10), Ljust(Trunc(strp(place), 34), 34), Rjust(strconv.Itoa(nd), 2), ni, eys))
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	for _, l := range lines {
		env.Say(l)
	}
	return res, nil
}
