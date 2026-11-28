package clijobs

// claims --threads: claims.build_threads. Claim entities that share uncommon words become candidate pairs; the
// model (--model, default small) says in batches of 30 which pairs state the same claim; the confirmed pairs
// are joined into threads (none bigger than 30), which replace claim_threads, and each thread's counts are
// filled from its lineage (claims.refresh_stats: sources, assertions, disputes, earliest year).
//
// Python visits a set in hash order, so which of two equally similar pairs comes first (and so which batch a
// pair lands in, and the order threads are numbered) varies from run to run there; here ties keep the order
// the claims were read in, and batches are joined in their own order.

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/jackc/pgx/v5"
)

const claimsReviewPrompt = `Below are pairs of claims extracted from UAP/UFO records and books. For each numbered pair, decide whether both state the SAME claim: the same assertion about the same subject, possibly worded differently or with more or less detail. Pairs that are merely on the same topic, about different subjects or instances (e.g. different addresses, aircraft, dates or places), or that say opposite things, are NOT the same.

%s

Reply with JSON only: {"same": [numbers of the pairs that are the same claim]}`

var (
	claimStop = setOf(strings.Fields(`the a an of and or to in on at for from with by is are was were be been being that this these those
it its as not no but into over under than then there their they them he she his her we our you your i my me which
who whom whose what when where why how all any some such can could would should may might will shall do does did has
have had also only very more most less many much one two three about after before during claim claims`)...)
	claimTokRe = regexp.MustCompile(`[a-z0-9']+`)
	// claimBatch / claimConc are claims.review's batch and concurrency
	claimBatch = 30
	claimConc  = 6
)

type claimEnt struct {
	id   int64
	name string
	n    int64
	toks map[string]bool
}

// claimTokens is claims.tokens.
func claimTokens(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range claimTokRe.FindAllString(PyLower(text), -1) {
		w = strings.Trim(w, "'")
		if runeLen(w) < 3 || claimStop[w] {
			continue
		}
		for _, suf := range []string{"ing", "ed", "es", "s"} {
			if runeLen(w) > 5 && strings.HasSuffix(w, suf) {
				w = w[:len(w)-len(suf)]
				break
			}
		}
		out[w] = true
	}
	return out
}

type claimPair struct {
	jac  float64
	a, b *claimEnt
}

// claimCandidates is claims.candidate_pairs(claims, max_df=80).
func claimCandidates(claims []*claimEnt) []claimPair {
	const maxDF = 80
	df := map[string]int{}
	for _, c := range claims {
		for w := range c.toks {
			df[w]++
		}
	}
	index := map[string][]int{} // word -> positions of the claims holding it, in claim order
	for i, c := range claims {
		for w := range c.toks {
			if df[w] <= maxDF {
				index[w] = append(index[w], i)
			}
		}
	}
	var out []claimPair
	for i, c := range claims {
		shared := map[int]int{}
		var order []int
		words := sortedKeys(c.toks)
		for _, w := range words {
			if df[w] > maxDF {
				continue
			}
			for _, j := range index[w] {
				if j > i {
					if shared[j] == 0 {
						order = append(order, j)
					}
					shared[j]++
				}
			}
		}
		sort.Ints(order)
		for _, j := range order {
			k := shared[j]
			if k < 2 {
				continue
			}
			s, t := c.toks, claims[j].toks
			inter := 0
			for w := range s {
				if t[w] {
					inter++
				}
			}
			union := len(s) + len(t) - inter
			small := min(len(s), len(t))
			jac, cont := float64(inter)/float64(union), float64(inter)/float64(max(1, small))
			if jac >= 0.45 || (cont >= 0.75 && small >= 3) || (k >= 3 && jac >= 0.3) {
				out = append(out, claimPair{jac, c, claims[j]})
			}
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].jac > out[b].jac })
	return out
}

// claimSame reads the reply's "same" list as claims.review does: numbers whose str() is all digits; anything
// unreadable makes the whole batch unanswered (an empty set).
func claimSame(raw string) map[int]bool {
	obj, err := jsonObject(raw)
	if err != nil {
		return nil
	}
	lst := obj.g("same")
	if !jTruthy(lst) {
		return nil
	}
	var items []any
	switch x := lst.(type) {
	case []any:
		items = x
	case jdict:
		for _, kv := range x {
			items = append(items, kv.K)
		}
	case string:
		for _, r := range x {
			items = append(items, string(r))
		}
	default:
		return nil
	}
	out := map[int]bool{}
	for _, it := range items {
		s := jStr(it)
		if s == "" {
			continue
		}
		digits := true
		for _, r := range s {
			if !unicode.IsDigit(r) && !unicode.Is(unicode.No, r) {
				digits = false
				break
			}
		}
		if !digits {
			continue
		}
		n, ok := jInt(it)
		if !ok {
			return nil // int() of a non-decimal digit raises: the batch is lost
		}
		out[n] = true
	}
	return out
}

// claimComponents is claims.components(pairs, max_size=30).
func claimComponents(pairs [][2]*claimEnt) [][]*claimEnt {
	const maxSize = 30
	parent, size := map[int64]int64{}, map[int64]int{}
	node := map[int64]*claimEnt{}
	var order []int64
	var find func(x int64) int64
	find = func(x int64) int64 {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	for _, p := range pairs {
		for _, n := range p {
			if _, ok := parent[n.id]; !ok {
				parent[n.id], size[n.id], node[n.id] = n.id, 1, n
				order = append(order, n.id)
			}
		}
		ra, rb := find(p[0].id), find(p[1].id)
		if ra == rb || size[ra]+size[rb] > maxSize {
			continue
		}
		if size[ra] < size[rb] {
			ra, rb = rb, ra
		}
		parent[rb] = ra
		size[ra] += size[rb]
	}
	groups := map[int64][]*claimEnt{}
	var roots []int64
	for _, i := range order {
		r := find(i)
		if _, ok := groups[r]; !ok {
			roots = append(roots, r)
		}
		groups[r] = append(groups[r], node[i])
	}
	var out [][]*claimEnt
	for _, r := range roots {
		if len(groups[r]) > 1 {
			out = append(out, groups[r])
		}
	}
	return out
}

func buildClaimThreads(ctx context.Context, env *Env, model string) (any, error) {
	rs, err := env.Pool.Query(ctx, "SELECT e.id, e.name, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) AS n "+
		"FROM entities e WHERE e.type='claim'")
	if err != nil {
		return nil, err
	}
	var claims []*claimEnt
	for rs.Next() {
		c := &claimEnt{}
		if err := rs.Scan(&c.id, &c.name, &c.n); err != nil {
			rs.Close()
			return nil, err
		}
		c.toks = claimTokens(c.name)
		claims = append(claims, c)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	pairs := claimCandidates(claims)
	env.Sayf("%d claims, %d candidate pairs; asking the model which are the same claim…", len(claims), len(pairs))
	var confirmed [][2]*claimEnt
	if len(pairs) > 0 {
		if confirmed, err = reviewClaimPairs(ctx, env, pairs, model); err != nil {
			return nil, err
		}
	}
	groups := claimComponents(confirmed)
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "DELETE FROM claim_threads"); err != nil {
		return nil, err
	}
	for _, g := range groups {
		best := g[0]
		for _, x := range g[1:] { // max(g, key=(n, -len(name))): the first of equals
			if x.n > best.n || (x.n == best.n && runeLen(x.name) < runeLen(best.name)) {
				best = x
			}
		}
		var tid int64
		if err := tx.QueryRow(ctx, "INSERT INTO claim_threads(title, method, n_claims) VALUES($1,$2,$3) RETURNING id",
			best.name, "lexical candidates + "+model+" review", len(g)).Scan(&tid); err != nil {
			return nil, err
		}
		b := &pgx.Batch{}
		for _, x := range g {
			b.Queue("INSERT INTO claim_thread_members(thread_id, entity_id) VALUES($1,$2)", tid, x.id)
		}
		if err := tx.SendBatch(ctx, b).Close(); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	env.Sayf("%d pairs confirmed → %d thread(s); computing their sources…", len(confirmed), len(groups))
	if err := refreshClaimStats(ctx, env); err != nil {
		return nil, err
	}
	r := map[string]any{"claims": len(claims), "pairs": len(pairs), "confirmed": len(confirmed), "threads": len(groups)}
	env.Sayf("%d claim thread(s) from %d confirmed of %d candidate pairs (%d claims)", len(groups), len(confirmed), len(pairs), len(claims))
	return r, nil
}

// reviewClaimPairs is claims.review: batches of 30, six at a time, retried; an unanswered batch leaves its
// pairs apart. The progress line comes after every tenth batch, counted as batches finish (as in Python).
func reviewClaimPairs(ctx context.Context, env *Env, pairs []claimPair, model string) ([][2]*claimEnt, error) {
	ref, err := env.resolve(ctx, model)
	if err != nil {
		return nil, err
	}
	var chunks [][]claimPair
	for i := 0; i < len(pairs); i += claimBatch {
		chunks = append(chunks, pairs[i:min(i+claimBatch, len(pairs))])
	}
	results := make([][][2]*claimEnt, len(chunks))
	var (
		mu        sync.Mutex
		done, nok int
		wg        sync.WaitGroup
	)
	sem := make(chan struct{}, claimConc)
	for ci, chunk := range chunks {
		wg.Add(1)
		go func(ci int, chunk []claimPair) {
			defer wg.Done()
			lines := make([]string, len(chunk))
			for i, p := range chunk {
				lines[i] = fmt.Sprintf("%d. \"%s\"  vs  \"%s\"", i+1, Trunc(p.a.name, 300), Trunc(p.b.name, 300))
			}
			prompt := fmt.Sprintf(claimsReviewPrompt, strings.Join(lines, "\n"))
			sem <- struct{}{}
			raw, err := retry(ctx, 3, 10, func() (string, error) {
				return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 6000, Kind: "claim_threads"})
			})
			<-sem
			var same map[int]bool
			if err == nil {
				same = claimSame(raw)
			}
			ns := make([]int, 0, len(same))
			for n := range same {
				ns = append(ns, n)
			}
			sort.Ints(ns)
			var got [][2]*claimEnt
			for _, n := range ns {
				if 1 <= n && n <= len(chunk) {
					got = append(got, [2]*claimEnt{chunk[n-1].a, chunk[n-1].b})
				}
			}
			mu.Lock()
			defer mu.Unlock()
			results[ci] = got
			nok += len(got)
			done += len(chunk)
			if (done/claimBatch)%10 == 0 {
				env.Sayf("  reviewed %d/%d pairs, %d confirmed", done, len(pairs), nok)
			}
		}(ci, chunk)
	}
	wg.Wait()
	var out [][2]*claimEnt
	for _, r := range results {
		out = append(out, r...)
	}
	return out, nil
}

// ── claims.refresh_stats: the counts of lineage(thread_id=..., citations=False) ─────────────────────────────────

var (
	claimYearRe   = regexp.MustCompile(`\b(1[6-9]\d\d|20\d\d)\b`)
	claimRecordRe = regexp.MustCompile(`\b(19[2-9]\d|20[0-2]\d)\b`)
	claimQuoteRe  = regexp.MustCompile(`\b(19\d\d|20[0-2]\d)\b`)
)

// asciiWordMap keeps a string's ASCII and turns other letters and numbers into 'x' (others '#'), so RE2's ASCII
// \b falls where Python's Unicode \b does around the years these patterns look for.
func asciiWordMap(s string) string {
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

func claimYearOf(s *string) *int {
	if m := claimYearRe.FindStringSubmatch(asciiWordMap(strp(s))); m != nil {
		y, _ := strconv.Atoi(m[1])
		return &y
	}
	return nil
}

func claimStance(rel string, claimIsDst bool, otherType *string) string {
	ot := strp(otherType)
	actor := ot == "person" || ot == "org" || ot == "document" || ot == "program"
	if claimIsDst && actor {
		switch rel {
		case "reported", "supports", "claimed", "testified_to", "authored", "accused", "stated", "asserted":
			return "asserts"
		case "contradicts", "denied", "refuted", "disputes":
			return "disputes"
		}
	}
	if !claimIsDst && ot == "claim" {
		switch rel {
		case "contradicts", "denied", "refuted", "disputes":
			return "context"
		}
	}
	return "mentions"
}

const claimAttestSQL = `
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

type claimStats struct {
	sources, asserts, disputes int
	earliest                   *int
}

// claimThreadStats is what refresh_stats takes from lineage(repo, thread_id=tid, citations=False).
func claimThreadStats(ctx context.Context, env *Env, tid int64) (claimStats, error) {
	var st claimStats
	var members []int64
	rs, err := env.Pool.Query(ctx, "SELECT entity_id FROM claim_thread_members WHERE thread_id=$1", tid)
	if err != nil {
		return st, err
	}
	for rs.Next() {
		var id int64
		rs.Scan(&id)
		members = append(members, id)
	}
	rs.Close()
	if len(members) == 0 {
		return st, valueError("no claim matches %s", PyRepr(fmt.Sprint(tid)))
	}
	type att struct {
		stance string
		doc    int64
		year   *int
	}
	var atts []att
	var docs []int64
	seenDoc := map[int64]bool{}
	type raw struct {
		rel             string
		claimIsDst      bool
		otherType       *string
		doc             int64
		quote           string
		published, coll *string
	}
	var rows []raw
	rs, err = env.Pool.Query(ctx, claimAttestSQL, members)
	if err != nil {
		return st, err
	}
	for rs.Next() {
		var r raw
		var rid, otherID, claimID, page *int64
		var other, claim, title, author *string
		var quote *string
		if err := rs.Scan(&rid, &r.rel, &r.claimIsDst, &otherID, &other, &r.otherType, &claimID, &claim, &r.doc, &page,
			&quote, &title, &author, &r.published, &r.coll); err != nil {
			rs.Close()
			return st, err
		}
		r.quote = strp(quote)
		rows = append(rows, r)
		if !seenDoc[r.doc] {
			seenDoc[r.doc] = true
			docs = append(docs, r.doc)
		}
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return st, err
	}
	rec, err := claimRecordYears(ctx, env, docs)
	if err != nil {
		return st, err
	}
	for _, r := range rows {
		s := claimStance(r.rel, r.claimIsDst, r.otherType)
		if s == "context" {
			continue
		}
		y := claimYearOf(r.published)
		if ry, ok := rec[r.doc]; ok {
			y = &ry
		}
		if y == nil {
			best := 0
			for _, m := range claimQuoteRe.FindAllStringSubmatch(asciiWordMap(r.quote), -1) {
				q, _ := strconv.Atoi(m[1])
				if best == 0 || q < best {
					best = q
				}
			}
			if best != 0 {
				y = &best
			}
		}
		atts = append(atts, att{s, r.doc, y})
	}
	year := map[int64]*int{}
	var order []int64
	for _, a := range atts {
		if _, ok := year[a.doc]; !ok {
			year[a.doc] = a.year
			order = append(order, a.doc)
		} else if year[a.doc] == nil && a.year != nil {
			year[a.doc] = a.year
		}
		switch a.stance {
		case "asserts":
			st.asserts++
		case "disputes":
			st.disputes++
		}
	}
	st.sources = len(order)
	for _, d := range order {
		if y := year[d]; y != nil && (st.earliest == nil || *y < *st.earliest) {
			v := *y
			st.earliest = &v
		}
	}
	return st, nil
}

// claimRecordYears is claims.record_years.
func claimRecordYears(ctx context.Context, env *Env, docs []int64) (map[int64]int, error) {
	out := map[int64]int{}
	if len(docs) == 0 {
		return out, nil
	}
	rs, err := env.Pool.Query(ctx, "SELECT d.id, d.published, string_agg(p.text, ' ' ORDER BY p.idx) AS txt FROM documents d "+
		"JOIN collections c ON c.id=d.collection_id AND c.kind='records' "+
		"JOIN doc_pages p ON p.document_id=d.id AND p.idx < 3 WHERE d.id = ANY($1::int[]) GROUP BY d.id, d.published", docs)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	for rs.Next() {
		var id int64
		var pub, txt *string
		if err := rs.Scan(&id, &pub, &txt); err != nil {
			return nil, err
		}
		release := 2100
		if y := claimYearOf(pub); y != nil {
			release = *y
		}
		counts := map[int]int{}
		var order []int
		for _, m := range claimRecordRe.FindAllStringSubmatch(asciiWordMap(strp(txt)), -1) {
			y, _ := strconv.Atoi(m[1])
			if y >= release {
				continue
			}
			if counts[y] == 0 {
				order = append(order, y)
			}
			counts[y]++
		}
		best, bestN := 0, 0
		for _, y := range order { // Counter.most_common(1): the first of the most frequent
			if counts[y] > bestN {
				best, bestN = y, counts[y]
			}
		}
		if bestN > 0 {
			out[id] = best
		}
	}
	return out, rs.Err()
}

func refreshClaimStats(ctx context.Context, env *Env) error {
	rs, err := env.Pool.Query(ctx, "SELECT id FROM claim_threads")
	if err != nil {
		return err
	}
	var tids []int64
	for rs.Next() {
		var id int64
		rs.Scan(&id)
		tids = append(tids, id)
	}
	rs.Close()
	for _, tid := range tids {
		st, err := claimThreadStats(ctx, env, tid)
		if err != nil {
			return err
		}
		if _, err := env.Pool.Exec(ctx, "UPDATE claim_threads SET n_sources=$2, n_asserts=$3, n_disputes=$4, earliest_year=$5 WHERE id=$1",
			tid, st.sources, st.asserts, st.disputes, st.earliest); err != nil {
			return err
		}
	}
	return nil
}
