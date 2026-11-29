package clijobs

// dixie disputes --rebuild (dixie/disputes.py build): contested claims (asserted and contradicted by actors), rival
// claims (claim contradicts claim) and incidents whose verdicts disagree between collections; each position
// measured (years, independent sources by the claims citation analysis, claimlineage.go), summarised by the model
// from its numbered quotes and every sentence checked against them (dossier.check_sentence, dossier.go), stored in
// disputes, dispute_positions and dispute_assertions (the graph is never changed).

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	dpMaxRivals = 3
	dpMaxQuotes = 8
)

var dpOutcomeGroup = map[string]string{"resolved": "explained", "hoax": "explained", "insufficient data": "insufficient data",
	"insufficient_data": "insufficient data", "unresolved": "unexplained"}

const dpSummaryPrompt = `Below are the positions in a dispute found in UAP/UFO records and books, each with numbered quotes from the sources that take it. For each position, write a neutral one- to three-sentence summary of what its sources say, using ONLY the quotes. Cite the quotes you use with their numbers in square brackets, e.g. [3] or [2, 5]. Do not judge which side is right, do not add facts, names, dates or numbers that are not in the quotes. Also give the dispute a short neutral title (what the disagreement is about, not who is right).

{positions}

Reply with JSON only:
{"title": "...", "positions": [{"n": 1, "summary": ["sentence [1]", "sentence [2, 3]"]}, ...]}`

const dpContestedSQL = `
SELECT r.dst_id AS claim,
       count(*) FILTER (WHERE r.rel = ANY($1::text[])) AS a,
       count(*) FILTER (WHERE r.rel = ANY($2::text[])) AS d
FROM relations r
JOIN entities c ON c.id = r.dst_id AND c.type = 'claim'
JOIN entities o ON o.id = r.src_id AND o.type = ANY($3::text[])
GROUP BY r.dst_id`

const dpRivalSQL = `
SELECT r.id, r.src_id, r.dst_id FROM relations r
JOIN entities a ON a.id = r.src_id AND a.type = 'claim'
JOIN entities b ON b.id = r.dst_id AND b.type = 'claim'
WHERE r.rel = ANY($1::text[]) AND r.src_id <> r.dst_id`

var (
	dpAssert      = []string{"accused", "asserted", "authored", "claimed", "reported", "stated", "supports", "testified_to"}
	dpDisputeRels = []string{"contradicts", "denied", "disputes", "refuted"}
	dpActors      = []string{"document", "org", "person", "program"}
)

// dpUnit is one claim unit (a claim thread, or a single claim outside any).
type dpUnit struct {
	key      string
	title    string
	members  []int64
	threadID *int64
	pro      []clAtt
	against  []clAtt
	stated   []clAtt
}

type dpPosition struct {
	stance, label    string
	unit             *dpUnit
	atts             []clAtt
	first, last      *int
	independent      *int64
	summary, dropped []any // [{text, verdict, why, cites}]
}

type dpDispute struct {
	kind, key, title string
	neutral          string
	threadID         *int64
	eventID          *int64
	positions        []*dpPosition
}

type dpUnits struct {
	of      map[int64]string
	members map[string][]int64
	thread  map[string]*int64
}

func (u *dpUnits) unit(eid int64) string {
	if k, ok := u.of[eid]; ok {
		return k
	}
	k := fmt.Sprintf("c%d", eid)
	if _, ok := u.members[k]; !ok {
		u.members[k] = []int64{eid}
	}
	if _, ok := u.thread[k]; !ok {
		u.thread[k] = nil
	}
	return k
}

func dpLoadUnits(ctx context.Context, env *Env) (*dpUnits, error) {
	u := &dpUnits{of: map[int64]string{}, members: map[string][]int64{}, thread: map[string]*int64{}}
	var ok bool
	if err := env.Pool.QueryRow(ctx, "SELECT to_regclass('claim_thread_members') IS NOT NULL").Scan(&ok); err != nil || !ok {
		return u, err
	}
	rs, err := env.Pool.Query(ctx, "SELECT thread_id, entity_id FROM claim_thread_members")
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	for rs.Next() {
		var tid, eid int64
		rs.Scan(&tid, &eid)
		k := fmt.Sprintf("t%d", tid)
		u.of[eid] = k
		u.members[k] = append(u.members[k], eid)
		t := tid
		u.thread[k] = &t
	}
	return u, rs.Err()
}

// dpUnitAttestations is disputes.unit_attestations: every attestation of a unit with its stance and dated source.
func dpUnitAttestations(ctx context.Context, env *Env, members []int64) (string, []clAtt, error) {
	rows, err := clAttRows(ctx, env, members)
	if err != nil {
		return "", nil, err
	}
	rs, err := env.Pool.Query(ctx, "SELECT e.name FROM entities e WHERE e.id = ANY($1::int[]) ORDER BY (SELECT count(*) FROM relations r "+
		"WHERE r.src_id=e.id OR r.dst_id=e.id) DESC", members)
	if err != nil {
		return "", nil, err
	}
	var names []string
	for rs.Next() {
		var n string
		rs.Scan(&n)
		names = append(names, n)
	}
	rs.Close()
	rec, err := claimRecordYears(ctx, env, clDocs(rows))
	if err != nil {
		return "", nil, err
	}
	var out []clAtt
	for _, a := range rows {
		st := claimStance(a.rel, a.claimIsDst, a.otherType)
		if st == "context" || (scDerefS(a.otherType) == "claim" && contains(dpDisputeRels, a.rel)) {
			continue
		}
		clDate(&a, rec, "the record's own date (released %s)")
		if st == "mentions" {
			st = "states"
		}
		a.stance = st
		out = append(out, a)
	}
	title := "claim"
	if len(names) > 0 {
		title = names[0]
	}
	return title, out, nil
}

// dpDedupe is disputes._dedupe: oldest first, one per (doc, page, quote[:120], actor).
func dpDedupe(atts []clAtt) []clAtt {
	s := append([]clAtt{}, atts...)
	sort.SliceStable(s, func(i, j int) bool {
		a, b := s[i], s[j]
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
		return scDerefI(a.doc) < scDerefI(b.doc)
	})
	seen := map[string]bool{}
	var out []clAtt
	for _, a := range s {
		k := fmt.Sprint(scI64(a.doc), "|", scI64(a.page), "|", Trunc(scDerefS(a.quote), 120), "|", scI64(a.otherID))
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, a)
	}
	return out
}

// dpSplit is disputes._split: for / against / merely stating.
func dpSplit(atts []clAtt) ([]clAtt, []clAtt, []clAtt) {
	var pro, against, states []clAtt
	taken := map[int64]bool{}
	for _, a := range atts {
		switch a.stance {
		case "disputes":
			against = append(against, a)
			taken[scDerefI(a.doc)] = true
		case "asserts":
			pro = append(pro, a)
			taken[scDerefI(a.doc)] = true
		}
	}
	for _, a := range atts {
		if a.stance == "states" && !taken[scDerefI(a.doc)] {
			states = append(states, a)
		}
	}
	return dpDedupe(pro), dpDedupe(against), dpDedupe(states)
}

func dpDocCount(atts []clAtt) int {
	seen := map[int64]bool{}
	for _, a := range atts {
		if a.doc != nil && *a.doc != 0 {
			seen[*a.doc] = true
		}
	}
	return len(seen)
}

// dpCollect is disputes.collect: the disputes with positions and attestations, before summaries.
func dpCollect(ctx context.Context, env *Env) ([]*dpDispute, error) {
	units, err := dpLoadUnits(ctx, env)
	if err != nil {
		return nil, err
	}
	rs, err := env.Pool.Query(ctx, dpContestedSQL, dpAssert, dpDisputeRels, dpActors)
	if err != nil {
		return nil, err
	}
	var contested []int64
	for rs.Next() {
		var claim, a, d int64
		rs.Scan(&claim, &a, &d)
		if d > 0 {
			contested = append(contested, claim)
		}
	}
	rs.Close()
	rs, err = env.Pool.Query(ctx, dpRivalSQL, dpDisputeRels)
	if err != nil {
		return nil, err
	}
	type rival struct{ id, src, dst int64 }
	var rivals []rival
	for rs.Next() {
		var r rival
		rs.Scan(&r.id, &r.src, &r.dst)
		rivals = append(rivals, r)
	}
	rs.Close()
	unitsContested := map[string]bool{}
	for _, e := range contested {
		unitsContested[units.unit(e)] = true
	}
	type pair struct{ a, b string }
	var pairOrder []pair
	pairSeen := map[pair]bool{}
	for _, r := range rivals {
		a, b := units.unit(r.src), units.unit(r.dst)
		if a == b {
			continue
		}
		if a > b {
			a, b = b, a
		}
		p := pair{a, b}
		if !pairSeen[p] {
			pairSeen[p] = true
			pairOrder = append(pairOrder, p)
		}
	}
	needed := map[string]bool{}
	for k := range unitsContested {
		needed[k] = true
	}
	for _, p := range pairOrder {
		needed[p.a], needed[p.b] = true, true
	}
	env.Sayf("%d contested claim unit(s), %d rival pair(s); reading %d unit(s)…", len(unitsContested), len(pairOrder), len(needed))
	ks := make([]string, 0, len(needed))
	for k := range needed {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	info := map[string]*dpUnit{}
	var mu sync.Mutex
	var firstErr error
	for i := 0; i < len(ks); i += 200 {
		batch := ks[i:min(i+200, len(ks))]
		sem := make(chan struct{}, 6)
		var wg sync.WaitGroup
		for _, k := range batch {
			wg.Add(1)
			go func(k string) {
				defer wg.Done()
				sem <- struct{}{}
				title, atts, err := dpUnitAttestations(ctx, env, units.members[k])
				<-sem
				if err == nil && units.thread[k] != nil {
					var t *string
					if e := env.Pool.QueryRow(ctx, "SELECT title FROM claim_threads WHERE id=$1", *units.thread[k]).Scan(&t); e == nil && scDerefS(t) != "" {
						title = *t
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
					return
				}
				pro, against, states := dpSplit(atts)
				u := &dpUnit{key: k, title: title, members: units.members[k], threadID: units.thread[k], pro: pro, against: against, stated: pro}
				if len(pro) == 0 {
					u.stated = states
				}
				info[k] = u
			}(k)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
		env.Sayf("  %d/%d units read", min(i+200, len(ks)), len(ks))
	}
	rivalsOf := map[string][]string{}
	for _, p := range pairOrder {
		rivalsOf[p.a] = append(rivalsOf[p.a], p.b)
		rivalsOf[p.b] = append(rivalsOf[p.b], p.a)
	}
	var out []*dpDispute
	covered := map[pair]bool{}
	ck := make([]string, 0, len(unitsContested))
	for k := range unitsContested {
		ck = append(ck, k)
	}
	sort.Strings(ck)
	for _, k := range ck {
		u := info[k]
		if len(u.pro) == 0 || len(u.against) == 0 {
			continue
		}
		positions := []*dpPosition{{stance: "for", label: u.title, unit: u, atts: u.pro},
			{stance: "against", label: "Disputes: " + u.title, unit: u, atts: u.against}}
		rs := append([]string{}, rivalsOf[k]...)
		sort.SliceStable(rs, func(i, j int) bool { return len(info[rs[i]].stated) > len(info[rs[j]].stated) })
		if len(rs) > dpMaxRivals {
			rs = rs[:dpMaxRivals]
		}
		for _, r := range rs {
			if len(info[r].stated) > 0 {
				positions = append(positions, &dpPosition{stance: "rival", label: info[r].title, unit: info[r], atts: info[r].stated})
				a, b := k, r
				if a > b {
					a, b = b, a
				}
				covered[pair{a, b}] = true
			}
		}
		out = append(out, &dpDispute{kind: "contested", key: k, title: u.title, threadID: u.threadID, positions: positions})
	}
	for _, p := range pairOrder {
		if covered[p] {
			continue
		}
		a, b := info[p.a], info[p.b]
		if len(a.stated) == 0 || len(b.stated) == 0 {
			continue
		}
		out = append(out, &dpDispute{kind: "rival", key: p.a + "|" + p.b, title: a.title + " — or — " + b.title,
			positions: []*dpPosition{{stance: "rival", label: a.title, unit: a, atts: a.stated}, {stance: "rival", label: b.title, unit: b, atts: b.stated}}})
	}
	vd, err := dpVerdictDisputes(ctx, env)
	if err != nil {
		return nil, err
	}
	out = append(out, vd...)
	env.Sayf("%d dispute(s) found", len(out))
	return out, nil
}

const dpVerdictSQL = `
SELECT es.event_id, e.date AS edate, e.place, s.id AS sid, s.outcome, s.explanation, s.source_class, s.quote,
       s.document_id AS doc, s.page_idx AS page, d.title, d.author, d.published, c.name AS collection, s.year
FROM event_sightings es JOIN events e ON e.id = es.event_id
JOIN sightings s ON s.id = es.sighting_id AND s.review IS DISTINCT FROM 'dropped'
JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
WHERE es.event_id IN (
  SELECT es2.event_id FROM event_sightings es2 JOIN sightings s2 ON s2.id = es2.sighting_id
  JOIN documents d2 ON d2.id = s2.document_id
  WHERE s2.outcome IS NOT NULL AND s2.outcome <> '' AND s2.outcome <> 'under analysis'
  GROUP BY es2.event_id HAVING count(DISTINCT d2.collection_id) >= 2)
  AND s.outcome IS NOT NULL AND s.outcome <> '' AND s.outcome <> 'under analysis'`

var dpPlaceSplit = pyre(`\s*[(;]`)

// dpVerdictDisputes is disputes.verdict_disputes.
func dpVerdictDisputes(ctx context.Context, env *Env) ([]*dpDispute, error) {
	var ok bool
	if err := env.Pool.QueryRow(ctx, "SELECT to_regclass('event_sightings') IS NOT NULL").Scan(&ok); err != nil || !ok {
		return nil, err
	}
	rows, err := queryDicts(ctx, env.Pool, dpVerdictSQL)
	if err != nil {
		return nil, err
	}
	var order []int64
	byEvent := map[int64][]map[string]any{}
	for _, r := range rows {
		g, ok := dpOutcomeGroup[PyLower(PyStrip(scPyStrOr(r["outcome"])))]
		if !ok {
			continue
		}
		r["group"] = g
		eid := dosRI(r, "event_id")
		if _, ok := byEvent[eid]; !ok {
			order = append(order, eid)
		}
		byEvent[eid] = append(byEvent[eid], r)
	}
	var out []*dpDispute
	for _, eid := range order {
		rs := byEvent[eid]
		var gOrder []string
		groups := map[string][]map[string]any{}
		for _, r := range rs {
			g := r["group"].(string)
			if _, ok := groups[g]; !ok {
				gOrder = append(gOrder, g)
			}
			groups[g] = append(groups[g], r)
		}
		colls := map[string]bool{}
		for _, r := range rs {
			colls[fmt.Sprint(r["collection"])] = true
		}
		if len(groups) < 2 || len(colls) < 2 {
			continue
		}
		place := PyStrip(dpPlaceSplit.Split(orQ(rs[0]["place"], "?"), 2)[0])
		if runeLen(place) > 60 {
			cut := Trunc(place, 58)
			if i := strings.LastIndex(cut, " "); i >= 0 {
				cut = cut[:i]
			}
			place = cut + "…"
		}
		title := fmt.Sprintf("Verdicts disagree: %s, %s", place, orQ(rs[0]["edate"], "?"))
		sort.SliceStable(gOrder, func(i, j int) bool { return len(groups[gOrder[i]]) > len(groups[gOrder[j]]) })
		var positions []*dpPosition
		for _, g := range gOrder {
			var atts []clAtt
			verdicts := map[string]bool{}
			for _, r := range groups[g] {
				y := claimYearOf(scStrPtr(r["published"]))
				basis := "publication year"
				if y == nil {
					basis = "year of the report"
					if v, ok := r["year"].(int64); ok {
						yy := int(v)
						y = &yy
					}
				}
				v := pyStr(r["outcome"])
				if pyTruthy(r["explanation"]) {
					v += " (" + pyStr(r["explanation"]) + ")"
				}
				verdicts[v] = true
				doc, page := r["doc"].(int64), scI64Ptr(r["page"])
				atts = append(atts, clAtt{verdictRow: true, stance: "verdict", rel: "outcome", other: scStrPtr(r["collection"]),
					otherType: sp("collection"), doc: &doc, page: page, title: scStrPtr(r["title"]), author: scStrPtr(r["author"]),
					coll: scStrPtr(r["collection"]), quote: sp(scPyStrOr(r["quote"])), year: y, basis: &basis, verdict: v})
			}
			vs := make([]string, 0, len(verdicts))
			for v := range verdicts {
				vs = append(vs, v)
			}
			sort.Strings(vs)
			if len(vs) > 3 {
				vs = vs[:3]
			}
			positions = append(positions, &dpPosition{stance: "outcome", label: g + ": " + strings.Join(vs, ", "), atts: dpDedupe(atts)})
		}
		e := eid
		out = append(out, &dpDispute{kind: "verdicts", key: fmt.Sprintf("e%d", eid), title: title, eventID: &e, positions: positions})
	}
	return out, nil
}

func scPyStrOr(v any) string {
	if v == nil {
		return ""
	}
	return pyStr(v)
}

func scStrPtr(v any) *string {
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

func scI64Ptr(v any) *int64 {
	if n, ok := v.(int64); ok {
		return &n
	}
	return nil
}

// ---------------------------------------------------------------- measuring and summaries

// dpIndependent is disputes.independent: sources (one per document) citing no other source of the position.
func dpIndependent(ctx context.Context, env *Env, atts []clAtt) (int64, error) {
	var order []int64
	src := map[int64]*clSource{}
	for _, a := range atts {
		if a.doc == nil {
			continue
		}
		s := src[*a.doc]
		if s == nil {
			s = &clSource{doc: *a.doc, title: a.title, author: a.author, year: a.year}
			src[*a.doc] = s
			order = append(order, *a.doc)
		}
		if s.year == nil && a.year != nil {
			s.year = a.year
		}
		s.pages = append(s.pages, a.page)
	}
	if len(order) <= 1 {
		return int64(len(order)), nil
	}
	var sources []clSource
	for _, d := range order {
		sources = append(sources, *src[d])
	}
	edges, err := clCitationEdges(ctx, env, sources)
	if err != nil {
		return 0, err
	}
	return int64(clAnalyse(sources, edges).independent), nil
}

var dpWS = pyre(`\s+`)

// dpNumbered is disputes._numbered: the prompt's positions block and n -> quote record (check_sentence's report).
func dpNumbered(d *dpDispute) (string, map[int]map[string]any) {
	var lines []string
	byN := map[int]map[string]any{}
	n := 0
	for i, p := range d.positions {
		lines = append(lines, fmt.Sprintf("Position %d: %s", i+1, p.label))
		for j, a := range p.atts {
			if j == dpMaxQuotes {
				break
			}
			if PyStrip(scDerefS(a.quote)) == "" {
				continue
			}
			n++
			who := scDerefS(a.other)
			if who == "" {
				who = scDerefS(a.author)
			}
			if who == "" {
				who = "the source"
			}
			t := scDerefS(a.title)
			if t == "" {
				t = "?"
			}
			lines = append(lines, fmt.Sprintf(`  [%d] %s, "%s" (%s): "%s"`, n, who, t, orQ(scInt(a.year), "?"),
				Trunc(dpWS.ReplaceAllString(scDerefS(a.quote), " "), 500)))
			var page any
			if a.page != nil {
				page = *a.page
			}
			byN[n] = map[string]any{"n": int64(n), "quote": scDerefS(a.quote), "summary": a.verdict, "document_id": scI64(a.doc), "page_idx": page,
				"doc_title": scStr(a.title), "doc_author": scStr(a.author), "collection": scStr(a.coll), "quote_located": false,
				"position": int64(i + 1), "date": nil, "year": scInt(a.year), "location": scDerefS(a.other)}
		}
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n"), byN
}

// dpSummarise is disputes.summarise: the neutral title and each position's checked summary.
func dpSummarise(ctx context.Context, env *Env, d *dpDispute, model string) error {
	block, byN := dpNumbered(d)
	if len(byN) == 0 {
		return nil
	}
	ref, err := env.resolve(ctx, model)
	if err != nil {
		return err
	}
	prompt := strings.Replace(dpSummaryPrompt, "{positions}", block, 1)
	raw, err := retry(ctx, 3, 10, func() (string, error) {
		return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 8000, Kind: "disputes"})
	})
	if err != nil {
		return err
	}
	ans := jdict{}
	if PyStrip(raw) != "" {
		if ans, err = jsonObject(raw); err != nil {
			return err
		}
	}
	pages := map[dosPageKey]string{}
	for _, r := range byN {
		if r["page_idx"] == nil || r["document_id"] == nil {
			continue
		}
		k := dosPageKey{r["document_id"].(int64), r["page_idx"].(int64)}
		if _, ok := pages[k]; ok {
			continue
		}
		var t *string
		env.Pool.QueryRow(ctx, "SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", k.doc, k.page).Scan(&t)
		pages[k] = scDerefS(t)
	}
	if t, ok := ans.g("title").(string); ok {
		if n := runeLen(PyStrip(t)); n >= 8 && n <= 160 {
			d.neutral = PyStrip(t)
		}
	}
	ps, _ := ans.g("positions").([]any)
	for _, pv := range ps {
		p, ok := pv.(jdict)
		if !ok {
			return &PyError{"AttributeError", "'" + pyTypeName(pv) + "' object has no attribute 'get'"}
		}
		i, ok := dpIntOf(p.g("n"))
		if !ok {
			continue
		}
		i--
		if i < 0 || i >= len(d.positions) {
			continue
		}
		pos := d.positions[i]
		own := map[int]map[string]any{}
		for n, r := range byN {
			if r["position"].(int64) == int64(i+1) {
				own[n] = r
			}
		}
		kept, dropped := []any{}, []any{}
		ss, _ := p.g("summary").([]any)
		for _, sv := range ss {
			s := PyStrip(jStr(sv))
			if s == "" {
				continue
			}
			res := dosCheckSentence(s, own, pages)
			cites := []any{}
			for _, c := range res.cites {
				cites = append(cites, int64(c))
			}
			row := jdict{{"text", s}, {"verdict", res.verdict}, {"why", res.why}, {"cites", cites}}
			if res.verdict == "unsupported" {
				dropped = append(dropped, row)
			} else {
				kept = append(kept, row)
			}
		}
		pos.summary, pos.dropped = kept, dropped
	}
	return nil
}

// dpIntOf is int(x) for a decoded JSON value (ok false where Python raises TypeError or ValueError).
func dpIntOf(v any) (int, bool) {
	switch x := v.(type) {
	case int64:
		return int(x), true
	case PyFloat:
		return int(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		n, ok := pyInt(PyStrip(x))
		return n, ok
	}
	return 0, false
}

// ---------------------------------------------------------------- storing

func dpCommunity(ctx context.Context, env *Env, actors []int64) (any, any, error) {
	var ok bool
	if len(actors) == 0 {
		return nil, nil, nil
	}
	if err := env.Pool.QueryRow(ctx, "SELECT to_regclass('entity_community') IS NOT NULL").Scan(&ok); err != nil || !ok {
		return nil, nil, err
	}
	var run *int64
	if err := env.Pool.QueryRow(ctx, "SELECT max(id) FROM graph_community_runs").Scan(&run); err != nil || run == nil {
		return nil, nil, err
	}
	rows, err := queryDicts(ctx, env.Pool, "SELECT ec.cid, gc.name, count(*) n FROM entity_community ec JOIN graph_communities gc "+
		"ON gc.run_id=ec.run_id AND gc.cid=ec.cid WHERE ec.run_id=$1 AND ec.entity_id = ANY($2::int[]) "+
		"GROUP BY ec.cid, gc.name ORDER BY n DESC LIMIT 1", *run, actors)
	if err != nil || len(rows) == 0 {
		return nil, nil, err
	}
	return rows[0]["cid"], rows[0]["name"], nil
}

// dpStore is disputes.store: the tables rewritten in one transaction.
func dpStore(ctx context.Context, env *Env, disputes []*dpDispute) (int, error) {
	liveSince := time.Now().Year() - 10
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "DELETE FROM disputes"); err != nil {
		return 0, err
	}
	n := 0
	for _, d := range disputes {
		var actors []int64
		docs := map[int64]bool{}
		var years []int
		for _, p := range d.positions {
			for _, a := range p.atts {
				if a.otherID != nil && *a.otherID != 0 && (scDerefS(a.otherType) == "person" || scDerefS(a.otherType) == "org" || scDerefS(a.otherType) == "program") {
					actors = append(actors, *a.otherID)
				}
				if a.doc != nil && *a.doc != 0 {
					docs[*a.doc] = true
				}
				if a.year != nil && *a.year != 0 {
					years = append(years, *a.year)
				}
			}
		}
		cid, cname, err := dpCommunity(ctx, env, actors)
		if err != nil {
			return 0, err
		}
		live := false
		for _, p := range d.positions {
			if p.last != nil && *p.last != 0 && *p.last >= liveSince {
				live = true
			}
		}
		var first, last any
		if len(years) > 0 {
			lo, hi := years[0], years[0]
			for _, y := range years {
				lo, hi = min(lo, y), max(hi, y)
			}
			first, last = lo, hi
		}
		activity := float64(len(docs)) * (1.0 + 0.5*float64(len(d.positions)-1))
		if live {
			activity += 2.0
		}
		summarised := false
		for _, p := range d.positions {
			summarised = summarised || len(p.summary) > 0
		}
		title := d.title
		if d.neutral != "" {
			title = d.neutral
		}
		var did int64
		if err := tx.QueryRow(ctx, "INSERT INTO disputes(kind,title,unit_key,thread_id,event_id,community_cid,community,n_positions,"+
			"n_sources,first_year,last_year,live,activity,summarised) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING id",
			d.kind, Trunc(title, 300), d.key, d.threadID, d.eventID, cid, cname, len(d.positions), len(docs), first, last, live,
			float32(activity), summarised).Scan(&did); err != nil {
			return 0, err
		}
		k := 0
		for i, p := range d.positions {
			var members []int64
			var tid *int64
			if p.unit != nil {
				members, tid = p.unit.members, p.unit.threadID
			}
			if members == nil {
				members = []int64{}
			}
			sum, _ := json.Marshal(dpNonNil(p.summary))
			drop, _ := json.Marshal(dpNonNil(p.dropped))
			var pid int64
			if err := tx.QueryRow(ctx, "INSERT INTO dispute_positions(dispute_id,idx,stance,label,claim_ids,thread_id,n_sources,"+
				"independent,first_year,last_year,summary,dropped) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb,$12::jsonb) RETURNING id",
				did, i, p.stance, Trunc(p.label, 300), members, tid, dpDocCount(p.atts), p.independent, scInt(p.first), scInt(p.last),
				string(sum), string(drop)).Scan(&pid); err != nil {
				return 0, err
			}
			for _, a := range p.atts {
				k++
				if _, err := tx.Exec(ctx, "INSERT INTO dispute_assertions(dispute_id,position_id,n,stance,rel,actor_id,actor,actor_type,"+
					"document_id,page_idx,title,author,collection,quote,year,date_basis) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)",
					did, pid, k, a.stance, a.rel, a.otherID, a.other, a.otherType, a.doc, a.page, a.title, a.author, a.coll,
					Trunc(scDerefS(a.quote), 2000), scInt(a.year), a.basis); err != nil {
					return 0, err
				}
			}
		}
		n++
	}
	return n, tx.Commit(ctx)
}

func dpNonNil(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}

// ---------------------------------------------------------------- the command

// runDisputesRebuild is job_disputes with --rebuild (disputes.build).
func runDisputesRebuild(ctx context.Context, env *Env, a Args) (any, error) {
	t0 := time.Now()
	model := a.Str("model")
	summaries := !a.Bool("no_summaries")
	minSources := a.Int("min_sources")
	found, err := dpCollect(ctx, env)
	if err != nil {
		return nil, err
	}
	// measure: each position's years and independent sources (four at a time, as Python's semaphore)
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, d := range found {
		for _, p := range d.positions {
			var years []int
			for _, at := range p.atts {
				if at.year != nil && *at.year != 0 {
					years = append(years, *at.year)
				}
			}
			if len(years) > 0 {
				lo, hi := years[0], years[0]
				for _, y := range years {
					lo, hi = min(lo, y), max(hi, y)
				}
				p.first, p.last = &lo, &hi
			}
			if d.kind == "verdicts" {
				colls := map[string]bool{}
				for _, at := range p.atts {
					colls[fmt.Sprint(scStr(at.coll))] = true
				}
				n := int64(len(colls))
				p.independent = &n
				continue
			}
			wg.Add(1)
			go func(p *dpPosition) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				n, err := dpIndependent(ctx, env, p.atts)
				mu.Lock()
				defer mu.Unlock()
				if err != nil && firstErr == nil {
					firstErr = err
				}
				p.independent = &n
			}(p)
		}
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	env.Sayf("positions measured (%.0f s)", time.Since(t0).Seconds())
	failed := 0
	if summaries {
		var todo []*dpDispute
		for _, d := range found {
			docs := map[int64]bool{}
			for _, p := range d.positions {
				for _, at := range p.atts {
					if at.doc != nil && *at.doc != 0 {
						docs[*at.doc] = true
					}
				}
			}
			if d.kind != "verdicts" && len(docs) >= minSources {
				todo = append(todo, d)
			}
		}
		done := 0
		for _, d := range todo {
			wg.Add(1)
			go func(d *dpDispute) {
				defer wg.Done()
				sem <- struct{}{}
				err := dpSummarise(ctx, env, d, model)
				<-sem
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					failed++ // the dispute is kept; its positions just have no summary
				}
				done++
				if done%25 == 0 {
					env.Sayf("  %d/%d disputes summarised", done, len(todo))
				}
			}(d)
		}
		wg.Wait()
		env.Sayf("summaries written for %d of %d dispute(s) with %d+ sources", len(todo)-failed, len(todo), minSources)
	}
	n, err := dpStore(ctx, env, found)
	if err != nil {
		return nil, err
	}
	kinds := jdict{}
	idx := map[string]int{}
	for _, d := range found {
		if i, ok := idx[d.kind]; ok {
			kinds[i].V = kinds[i].V.(int64) + 1
		} else {
			idx[d.kind] = len(kinds)
			kinds = append(kinds, jkv{d.kind, int64(1)})
		}
	}
	runtime := math.Round(time.Since(t0).Seconds()*10) / 10
	var parts []string
	for _, kv := range kinds {
		parts = append(parts, fmt.Sprintf("%d %s", kv.V, kv.K))
	}
	line := fmt.Sprintf("%d dispute(s): %s · %s s", n, strings.Join(parts, ", "), PyFloatRepr(runtime))
	if failed > 0 {
		line += fmt.Sprintf(" · %d summary failure(s)", failed)
	}
	env.Say(line)
	return jdict{{"disputes", int64(n)}, {"kinds", kinds}, {"summary_failures", int64(failed)}, {"runtime_s", PyFloat(runtime)}}, nil
}
