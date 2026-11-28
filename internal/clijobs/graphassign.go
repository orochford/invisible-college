package clijobs

// graph-audit --assign / --apply-assign (link_assign.py) and --match-names / --apply-match (name_match.py).
// --assign asks the model who the [X] side of each quoted link left on a split entity really is and writes the
// decisions to <workspace>/graph/assign-<time>[-sample].json; --apply-assign moves the confident ones whose
// target the page names. --match-names matches the names --assign couldn't place to existing entities
// (match-<time>.json); --apply-match merges the confirmed duplicates and moves those links. The files have
// Python's shape and key order (json.dumps(..., ensure_ascii=False, indent=1, default=str)), so either side
// reads the other's.
//
// Two differences, both about order: Python reports "N links read" as batches finish, which for a fast model
// is batch order; here it is always batch order. And the model's error text in an item's "error" is Go's.

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const assignPrompt = `A knowledge-graph entity, "{name}" ({type}{desc}), was a bad merge: it absorbed links that belong to other people and things. For each numbered link below, decide who or what [X] really is: the subject that fills the [X] role in that link, judged from the quote and the page around it.

Possible answers for each link:
- 0 if [X] really is "{name}" itself;
- the number of a candidate below, if it is that one;
- "name: <proper name>" if [X] is a specific, named person or thing not in the list (give the fullest name the text supports; the "I" of a first-person passage is the book's author unless the page says otherwise);
- "unclear" if the text does not identify [X] (a description such as "the pilot" with no name is unclear).

Candidates:
{candidates}

Links:
{items}

Reply with JSON only, one entry per link number, "c" being your confidence (high or low):
{"1": {"x": 0, "c": "high"}, "2": {"x": 3, "c": "high"}, "3": {"x": "name: Jacques Vallée", "c": "low"}, "4": {"x": "unclear", "c": "high"}}`

const matchPrompt = `These names were given for the subjects of quotes in a UAP/UFO research graph, but no entity has exactly that name. For each numbered name, the quote(s) it came from and candidate entities already in the graph are listed. Decide:
- "match": the candidate id that is this very person/thing/event/document, or null if none is (don't pick a merely related one: a book is not its author, a site is not an event at it);
- "same": ids of OTHER candidates that are the same thing as the match (duplicates in the graph), else [];
- "new": if no candidate matches and the name is one specific, nameable person/thing/event/document, give {"name": "<best proper name>", "type": "person|org|program|place|event|artifact|document|concept"}; null for descriptions, pronouns, body parts or several things at once.

%s

Reply with JSON only: {"1": {"match": 123, "same": [456], "new": null}, "2": {"match": null, "same": [], "new": {"name": "Cabell JIC estimate (1948)", "type": "document"}}, ...}`

const assignContext = 900

var (
	wsRe        = pyre(`\s+`)
	surnameRe   = pyre(`[A-ZÀ-Þ][\w'’-]+`)
	keywordRe   = pyre(`[A-ZÀ-Þ][\w'’-]{4,}`)
	matchWordRe = pyre(`[A-Za-zÀ-ÿ0-9][\w'’-]{2,}`)
	matchStop   = setOf("the", "and", "of", "for", "from", "with", "this", "that", "into", "near", "about", "report", "case",
		"incident", "sighting", "document", "file", "letter", "memo", "memorandum", "issue", "event", "story")
	junkBracket = regexp.MustCompile(`\([^)]*\)|\[[^\]]*\]`)
	junkAnd     = pyre(`\band\b|&`)
	junkOfThe   = pyre(`\b(of|and) the\b`)
	// assignBatch / assignConc are plan_assign's (and plan_matches') batch and concurrency
	assignBatch = 8
	assignConc  = 4
	// pageCitedWait is the first wait between page_cited retries (5 s in Python); tests shorten it
	pageCitedWait = 5 * time.Second
)

// jset sets d[k], keeping the key's place (or appending it), as a Python dict assignment does.
func jset(d *jdict, k string, v any) {
	for i := range *d {
		if (*d)[i].K == k {
			(*d)[i].V = v
			return
		}
	}
	*d = append(*d, jkv{k, v})
}

func normWS(s string) string { return PyStrip(wsRe.ReplaceAllLiteralString(s, " ")) }

// pageWindow is link_assign.page_window(text, quote).
func pageWindow(text, quote string) string {
	const width = assignContext
	t, q := []rune(normWS(text)), normWS(quote)
	ts := string(t)
	idx := -1
	if q != "" {
		if i := strings.Index(ts, Trunc(q, 60)); i >= 0 {
			idx = runeLen(ts[:i])
		} else if i := strings.Index(PyLower(ts), PyLower(Trunc(q, 40))); i >= 0 {
			idx = runeLen(PyLower(ts)[:i])
		}
	}
	if idx < 0 {
		return string(t[:min(len(t), 2*width)])
	}
	end := min(len(t), idx+runeLen(q))
	pre := ""
	if idx > width {
		pre = "…"
	}
	return pre + string(t[max(0, idx-width):idx]) + ">>" + string(t[idx:end]) + "<<" + string(t[end:min(len(t), end+width/2)])
}

// ── --assign ────────────────────────────────────────────────────────────────────────────────────────────────

type assignTarget struct {
	id          int64
	name, typ   string
	names       []string
}

// splitTargets is link_assign.split_targets: the entities split off from this one, from the fix-plan files.
func splitTargets(ctx context.Context, env *Env, eid int64) ([]assignTarget, error) {
	files, _ := filepath.Glob(filepath.Join(env.Workspace, "graph", "fix-plan-*.json"))
	sort.Strings(files)
	var order []string
	names := map[string][]string{}
	for _, f := range files {
		v, err := readJSONFile(f)
		if err != nil {
			continue
		}
		for _, p := range asList(v) {
			pd, _ := p.(jdict)
			if id, ok := jInt(pd.g("id")); !ok || int64(id) != eid {
				continue
			}
			for _, g := range asList(pd.g("groups")) {
				gd, _ := g.(jdict)
				n := jStr(gd.g("name"))
				if _, ok := names[n]; !ok {
					order = append(order, n)
				}
				names[n] = append(names[n], strList(gd.g("aliases"))...)
			}
		}
	}
	var out []assignTarget
	seen := map[int64]bool{}
	for _, gname := range order {
		var tid *int64
		err := env.Pool.QueryRow(ctx, "SELECT id FROM entities WHERE id <> $1 AND (lower(name)=lower($2) OR lower($2) = ANY("+
			"SELECT lower(a) FROM unnest(aliases) a)) ORDER BY (lower(name)=lower($2)) DESC, id LIMIT 1", eid, gname).Scan(&tid)
		if err != nil && !isNoRows(err) {
			return nil, err
		}
		if tid == nil || *tid == 0 || seen[*tid] {
			continue
		}
		seen[*tid] = true
		t := assignTarget{id: *tid}
		var aliases []string
		if err := env.Pool.QueryRow(ctx, "SELECT name, type, aliases FROM entities WHERE id=$1", *tid).Scan(&t.name, &t.typ, &aliases); err != nil {
			return nil, err
		}
		for _, n := range append(append([]string{t.name}, aliases...), names[gname]...) {
			if distinctive(n) {
				t.names = append(t.names, n)
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// loadAssignItems is link_assign.load_items: every quoted link on the entity.
func loadAssignItems(ctx context.Context, env *Env, eid int64) ([]*jdict, error) {
	rs, err := env.Pool.Query(ctx, "SELECT r.id, r.src_id, r.dst_id, r.rel, s.name AS src, d.name AS dst, "+
		"(array_agg(v.quote ORDER BY length(v.quote) DESC))[1:2] AS quotes, "+
		"(array_agg(v.document_id ORDER BY length(v.quote) DESC))[1] AS doc, "+
		"(array_agg(v.page_idx ORDER BY length(v.quote) DESC))[1] AS page "+
		"FROM relations r JOIN entities s ON s.id=r.src_id JOIN entities d ON d.id=r.dst_id "+
		"JOIN evidence v ON v.relation_id=r.id WHERE (r.src_id=$1 OR r.dst_id=$1) AND v.quote <> '' "+
		"GROUP BY r.id, s.name, d.name ORDER BY r.id", eid)
	if err != nil {
		return nil, err
	}
	var items []*jdict
	for rs.Next() {
		var id, src, dst int64
		var rel, sn, dn string
		var quotes []*string
		var doc, page *int64
		if err := rs.Scan(&id, &src, &dst, &rel, &sn, &dn, &quotes, &doc, &page); err != nil {
			rs.Close()
			return nil, err
		}
		if src == eid && dst == eid {
			continue
		}
		link, other := sn+" "+rel+" [X]", src
		if src == eid {
			link, other = "[X] "+rel+" "+dn, dst
		}
		qs := []any{}
		for _, q := range quotes {
			if q != nil && *q != "" {
				qs = append(qs, *q)
			}
		}
		items = append(items, &jdict{{"kind", "rel"}, {"id", id}, {"link", link}, {"quotes", qs}, {"doc", i64p(doc)},
			{"page", i64p(page)}, {"other", other}})
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	rs, err = env.Pool.Query(ctx, "SELECT id, quote, document_id AS doc, page_idx AS page FROM evidence "+
		"WHERE entity_id=$1 AND quote <> '' ORDER BY id", eid)
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var id int64
		var quote string
		var doc, page *int64
		if err := rs.Scan(&id, &quote, &doc, &page); err != nil {
			rs.Close()
			return nil, err
		}
		items = append(items, &jdict{{"kind", "ev"}, {"id", id}, {"link", "[X] is mentioned"}, {"quotes", []any{quote}},
			{"doc", i64p(doc)}, {"page", i64p(page)}, {"other", nil}})
	}
	rs.Close()
	return items, rs.Err()
}

func i64p(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func itemQuotes(it *jdict) []string { return strList(it.g("quotes")) }

// assignContexts is link_assign._contexts: the book and the page around each item's first quote.
func assignContexts(ctx context.Context, env *Env, items []*jdict) error {
	for _, it := range items {
		if v, ok := it.get("context"); ok && v != nil {
			continue
		}
		doc, hasDoc := jInt(it.g("doc"))
		page, hasPage := jInt(it.g("page"))
		book := "?"
		if hasDoc {
			var title string
			var author *string
			err := env.Pool.QueryRow(ctx, "SELECT title, author FROM documents WHERE id=$1", doc).Scan(&title, &author)
			if err != nil && !isNoRows(err) {
				return err
			}
			if err == nil {
				book = `"` + title + `"`
				if author != nil && *author != "" {
					book += " by " + *author
				}
			}
		}
		text := ""
		if hasDoc && hasPage {
			var t *string
			if err := env.Pool.QueryRow(ctx, "SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", doc, page).Scan(&t); err != nil && !isNoRows(err) {
				return err
			}
			text = strp(t)
		}
		jset(it, "book", book)
		c := ""
		if text != "" {
			c = pageWindow(text, itemQuotes(it)[0])
		}
		jset(it, "context", c)
	}
	return nil
}

func assignBlock(n int, it *jdict) string {
	var qs []string
	for _, q := range itemQuotes(it) {
		qs = append(qs, `"`+Trunc(normWS(q), 400)+`"`)
	}
	ctx := ""
	if c := jStr(it.g("context")); c != "" {
		ctx = "\n   Page: " + c
	}
	return fmt.Sprintf("%d. Source: %s\n   Link: %s\n   Quote: %s%s", n, jStr(it.g("book")), jStr(it.g("link")),
		strings.Join(qs, " / "), ctx)
}

// resolveName is link_assign.resolve_name.
func resolveName(ctx context.Context, env *Env, name, etype string) (int64, error) {
	rs, err := env.Pool.Query(ctx, "SELECT e.id, e.type, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) AS n "+
		"FROM entities e WHERE lower(e.name)=lower($1) OR lower($1) = ANY(SELECT lower(a) FROM unnest(e.aliases) a)", name)
	if err != nil {
		return 0, err
	}
	type row struct {
		id  int64
		typ string
		n   int64
	}
	var all, same []row
	for rs.Next() {
		var r row
		rs.Scan(&r.id, &r.typ, &r.n)
		all = append(all, r)
		if r.typ == etype {
			same = append(same, r)
		}
	}
	rs.Close()
	if len(all) == 0 {
		return 0, rs.Err()
	}
	if len(same) == 0 {
		same = all
	}
	sort.SliceStable(same, func(i, j int) bool { return same[i].n > same[j].n })
	if len(same) > 1 && float64(same[1].n) >= float64(same[0].n)*0.5 {
		return 0, nil
	}
	return same[0].id, nil
}

const citedSQL = `
SELECT e.id, e.name, e.type, count(*) AS n FROM evidence v LEFT JOIN relations r ON r.id=v.relation_id
CROSS JOIN LATERAL unnest(CASE WHEN v.entity_id IS NOT NULL THEN ARRAY[v.entity_id] ELSE ARRAY[r.src_id, r.dst_id] END)
  AS x(eid)
JOIN entities e ON e.id=x.eid
WHERE (v.document_id, v.page_idx) IN (SELECT * FROM unnest($1::int[], $2::int[])) AND e.type=$3 AND e.id <> ALL($4::int[])
GROUP BY e.id, e.name, e.type ORDER BY n DESC LIMIT 60`

// pageCited is link_assign.page_cited(repo, items, etype, exclude, limit=25).
func pageCited(ctx context.Context, env *Env, items []*jdict, etype string, exclude []int64) ([]assignTarget, error) {
	seen := map[[2]int]bool{}
	var docs, pages []int
	for _, it := range items {
		d, ok1 := jInt(it.g("doc"))
		p, ok2 := jInt(it.g("page"))
		if ok1 && ok2 && !seen[[2]int{d, p}] {
			seen[[2]int{d, p}] = true
			docs, pages = append(docs, d), append(pages, p)
		}
	}
	if len(docs) == 0 {
		return nil, nil
	}
	rs, err := env.Pool.Query(ctx, citedSQL, docs, pages, etype, exclude)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []assignTarget
	for rs.Next() {
		var t assignTarget
		var n int64
		if err := rs.Scan(&t.id, &t.name, &t.typ, &n); err != nil {
			return nil, err
		}
		if distinctive(t.name) && len(out) < 25 {
			t.names = []string{t.name}
			out = append(out, t)
		}
	}
	return out, rs.Err()
}

// planAssign is link_assign.plan_assign(repo, ws, id, model, sample, page_candidates, exclude).
func planAssign(ctx context.Context, env *Env, eid int64, model string, sample int, pageCands bool, exclude []int64) (jdict, error) {
	var name, typ string
	var desc *string
	err := env.Pool.QueryRow(ctx, "SELECT name, type, description FROM entities WHERE id=$1", eid).Scan(&name, &typ, &desc)
	if isNoRows(err) {
		return nil, valueError("no entity %d", eid)
	}
	if err != nil {
		return nil, err
	}
	targets, err := splitTargets(ctx, env, eid)
	if err != nil {
		return nil, err
	}
	items, err := loadAssignItems(ctx, env, eid)
	if err != nil {
		return nil, err
	}
	total := len(items)
	if sample > 0 && sample < total {
		idx := newPyRandom(7).sample(len(items), sample)
		picked := make([]*jdict, len(idx))
		for i, j := range idx {
			picked[i] = items[j]
		}
		items = picked
	}
	if err := assignContexts(ctx, env, items); err != nil {
		return nil, err
	}
	ref, err := env.resolve(ctx, model)
	if err != nil {
		return nil, err
	}
	descText := ""
	if strp(desc) != "" {
		descText = "; described as: " + Trunc(normWS(*desc), 200)
	}
	var chunks [][]*jdict
	for i := 0; i < len(items); i += assignBatch {
		chunks = append(chunks, items[i:min(i+assignBatch, len(items))])
	}
	finished := make([]chan struct{}, len(chunks))
	for i := range finished {
		finished[i] = make(chan struct{})
	}
	sem := make(chan struct{}, assignConc)
	var wg sync.WaitGroup
	for ci, chunk := range chunks {
		wg.Add(1)
		go func(ci int, chunk []*jdict) {
			defer wg.Done()
			defer close(finished[ci])
			var hay strings.Builder
			for i, it := range chunk {
				if i > 0 {
					hay.WriteString(" ")
				}
				hay.WriteString(jStr(it.g("context")) + " " + strings.Join(itemQuotes(it), " "))
			}
			var cands []assignTarget
			for _, t := range targets {
				if mentions(hay.String(), t.names) {
					cands = append(cands, t)
				}
			}
			if pageCands {
				have := map[int64]bool{}
				for _, t := range cands {
					have[t.id] = true
				}
				var lastErr error
				ok := false
				for attempt := 0; attempt < 3; attempt++ {
					cited, err := pageCited(ctx, env, chunk, typ, append([]int64{eid}, exclude...))
					if err == nil {
						for _, t := range cited {
							if !have[t.id] {
								cands = append(cands, t)
							}
						}
						ok = true
						break
					}
					lastErr = err
					time.Sleep(time.Duration(attempt+1) * pageCitedWait)
				}
				if !ok {
					for _, it := range chunk {
						jset(it, "answer", "unclear")
						jset(it, "confidence", "low")
						jset(it, "error", "page lookup: "+pyExc(lastErr))
					}
					return
				}
			}
			var cl []string
			for i, t := range cands {
				cl = append(cl, fmt.Sprintf("%d. %s (%s)", i+1, t.name, t.typ))
			}
			candText := strings.Join(cl, "\n")
			if candText == "" {
				candText = "(none)"
			}
			var blocks []string
			for i, it := range chunk {
				blocks = append(blocks, assignBlock(i+1, it))
			}
			prompt := strings.NewReplacer("{name}", name, "{type}", typ, "{desc}", descText, "{candidates}", candText,
				"{items}", strings.Join(blocks, "\n\n")).Replace(assignPrompt)
			sem <- struct{}{}
			raw, err := retry(ctx, 3, 10, func() (string, error) {
				return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 16000, Kind: "graph_assign"})
			})
			<-sem
			ans := jdict{}
			errText := ""
			if err == nil && PyStrip(raw) != "" {
				var o jdict
				if o, err = jsonObject(raw); err == nil {
					ans = o
				}
			}
			if err != nil {
				errText = pyExc(err)
			}
			for i, it := range chunk {
				a := ans.g(fmt.Sprint(i + 1))
				ad, isDict := a.(jdict)
				if !jTruthy(a) {
					ad, isDict = jdict{}, true
				}
				var x any = "unclear"
				conf := any("low")
				if isDict {
					if v, ok := ad.get("x"); ok {
						x = v
					}
					if c := ad.g("c"); jTruthy(c) {
						conf = c
					}
				}
				jset(it, "answer", x)
				jset(it, "confidence", conf)
				if errText != "" {
					jset(it, "error", errText)
				}
				if s, ok := x.(string); ok {
					if t := PyStrip(s); t != "" && allDigits(t) {
						if n, ok := pyInt(t); ok {
							x = int64(n)
						}
					}
				}
				switch v := x.(type) {
				case int64, bool:
					n, _ := jInt(v)
					if n == 0 {
						jset(it, "target", eid)
						jset(it, "target_name", name)
					} else if 1 <= n && n <= len(cands) {
						jset(it, "target", cands[n-1].id)
						jset(it, "target_name", cands[n-1].name)
					}
				case string:
					if strings.HasPrefix(PyLower(v), "name:") {
						_, rest, _ := strings.Cut(v, ":")
						jset(it, "named", PyStrip(rest))
					}
				}
			}
		}(ci, chunk)
	}
	done := 0
	for ci := range chunks { // "N links read" in batch order
		<-finished[ci]
		done += len(chunks[ci])
		env.Sayf("  %s: %d/%d links read", Trunc(name, 40), done, len(items))
	}
	wg.Wait()
	found := map[string]int64{}
	for _, it := range items {
		named := jStr(it.g("named"))
		if !jTruthy(it.g("named")) {
			continue
		}
		key := PyLower(named)
		tid, ok := found[key]
		if !ok {
			if tid, err = resolveName(ctx, env, named, typ); err != nil {
				return nil, err
			}
			found[key] = tid
		}
		if tid != 0 {
			var tn string
			env.Pool.QueryRow(ctx, "SELECT name FROM entities WHERE id=$1", tid).Scan(&tn)
			jset(it, "target", tid)
			jset(it, "target_name", tn)
		}
	}
	list := make([]any, len(items))
	for i, it := range items {
		t, hasT := jInt(it.g("target"))
		o, hasO := jInt(it.g("other"))
		move := jTruthy(it.g("target")) && hasT && int64(t) != eid && it.g("confidence") == "high" && !(hasO && o == t)
		jset(it, "move", move)
		list[i] = *it
	}
	return jdict{{"id", eid}, {"name", name}, {"type", typ}, {"total", int64(total)}, {"asked", int64(len(items))},
		{"items", list}}, nil
}

func allDigits(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9') && !isUnicodeDigit(r) {
			return false
		}
	}
	return s != ""
}

func isUnicodeDigit(r rune) bool { _, ok := digitValue(r); return ok }

func planItems(p jdict) []jdict {
	var out []jdict
	for _, x := range asList(p.g("items")) {
		d, _ := x.(jdict)
		out = append(out, d)
	}
	return out
}

// describeAssign is link_assign.describe(p, show).
func describeAssign(p jdict, show int) string {
	items := planItems(p)
	pid, _ := jInt(p.g("id"))
	var move, keep, unres, unclear, low, errs int
	for _, it := range items {
		if jTruthy(it.g("move")) {
			move++
		}
		if t, ok := jInt(it.g("target")); ok && t == pid && it.g("target") != nil {
			keep++
		}
		if jTruthy(it.g("named")) && !jTruthy(it.g("target")) {
			unres++
		}
		if it.g("answer") == "unclear" {
			unclear++
		}
		if jTruthy(it.g("target")) && it.g("confidence") != "high" {
			low++
		}
		if jTruthy(it.g("error")) {
			errs++
		}
	}
	line := fmt.Sprintf("%s %s: %d of %s links read · move %d · stays %d · named but not in the graph %d · unclear %d · low confidence %d",
		jStr(p.g("id")), jStr(p.g("name")), len(items), jStr(p.g("total")), move, keep, unres, unclear, low)
	if errs > 0 {
		line += fmt.Sprintf(" · errors %d", errs)
	}
	lines := []string{line}
	for _, it := range items[:min(show, len(items))] {
		to := "→ unclear"
		if jTruthy(it.g("target")) {
			to = "→ " + jStr(it.g("target_name"))
		} else if jTruthy(it.g("named")) {
			to = "→ ? " + jStr(it.g("named")) + " (not in graph)"
		}
		flag := "    "
		if jTruthy(it.g("move")) {
			flag = "MOVE"
		}
		q := ""
		if qs := strList(it.g("quotes")); len(qs) > 0 {
			q = qs[0]
		}
		lines = append(lines, fmt.Sprintf("  %s %s [%s] | %s | %s", flag, to, jStr(it.g("confidence")), Trunc(jStr(it.g("link")), 60),
			Trunc(normWS(q), 110)))
	}
	return strings.Join(lines, "\n")
}

func graphAuditAssign(ctx context.Context, env *Env, a Args) (any, error) {
	var ids []int64
	for _, x := range strings.Split(a.Str("assign"), ",") {
		if PyStrip(x) == "" {
			continue
		}
		n, ok := pyInt(x)
		if !ok {
			return nil, valueError("invalid literal for int() with base 10: %s", PyRepr(x))
		}
		ids = append(ids, int64(n))
	}
	per := 0
	if s := a.Int("sample"); s != 0 {
		if len(ids) == 0 {
			return nil, &PyError{"ZeroDivisionError", "integer division or modulo by zero"}
		}
		per = -floorDiv(-s, len(ids))
	}
	plans := []any{}
	for _, i := range ids {
		env.Sayf("reading the links on entity %d…", i)
		p, err := planAssign(ctx, env, i, a.Str("model"), per, a.Bool("page_candidates"), ids)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
		env.Say(describeAssign(p, per))
	}
	suffix := ""
	if a.Int("sample") != 0 {
		suffix = "-sample"
	}
	out := filepath.Join(env.Workspace, "graph", "assign-"+stamp()+suffix+".json")
	if err := writeJSONFile(out, plans); err != nil {
		return nil, err
	}
	env.Sayf("decisions written to %s; nothing changed yet. To move the marked links: graph-audit --apply-assign %s", out, out)
	return jsonRound(plans), nil
}

// ── --apply-assign ──────────────────────────────────────────────────────────────────────────────────────────

func surnameOf(name string) string {
	ws := surnameRe.FindAllString(name, -1)
	if len(ws) > 0 && runeLen(ws[len(ws)-1]) >= 4 {
		return ws[len(ws)-1]
	}
	return ""
}

// groundAssign is link_assign.ground: hold back moves whose target the page never names.
func groundAssign(ctx context.Context, env *Env, items []*jdict) (int, error) {
	var ids []int64
	seen := map[int64]bool{}
	for _, it := range items {
		if jTruthy(it.g("move")) {
			t, _ := jInt(it.g("target"))
			if !seen[int64(t)] {
				seen[int64(t)] = true
				ids = append(ids, int64(t))
			}
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	rs, err := env.Pool.Query(ctx, "SELECT id, name, type, aliases FROM entities WHERE id = ANY($1::int[])", ids)
	if err != nil {
		return 0, err
	}
	names := map[int64][]string{}
	keywords := map[int64][]string{}
	for rs.Next() {
		var id int64
		var name, typ string
		var aliases []string
		rs.Scan(&id, &name, &typ, &aliases)
		all := append([]string{name}, aliases...)
		for _, n := range all {
			if distinctive(n) {
				names[id] = append(names[id], n)
			}
		}
		if len(names[id]) == 0 {
			names[id] = []string{name}
		}
		if typ != "person" {
			kw := map[string]bool{}
			for _, n := range all {
				for _, w := range keywordRe.FindAllString(n, -1) {
					if !genericWords[PyLower(w)] && distinctive(w) && !kw[w] {
						kw[w] = true
						keywords[id] = append(keywords[id], w)
					}
				}
			}
		}
	}
	rs.Close()
	held := 0
	for _, it := range items {
		if !jTruthy(it.g("move")) {
			continue
		}
		t, _ := jInt(it.g("target"))
		hay := jOrStr(it.g("context")) + " " + strings.Join(itemQuotes(it), " ")
		ns := names[int64(t)]
		var sns []string
		for _, n := range ns {
			if s := surnameOf(n); s != "" {
				sns = append(sns, s)
			}
		}
		ok := mentions(hay, ns)
		for _, s := range sns {
			ok = ok || mentions(hay, []string{s}) || strings.Contains(fold(jOrStr(it.g("book"))), fold(s))
		}
		for _, w := range keywords[int64(t)] {
			ok = ok || mentions(hay, []string{w})
		}
		if !ok {
			jset(it, "move", false)
			jset(it, "held", "target not named on the page")
			held++
		}
	}
	return held, nil
}

// applyAssign is link_assign.apply_assign(repo, p, progress).
func applyAssign(ctx context.Context, env *Env, p jdict) (jdict, error) {
	eid64, _ := jInt(p.g("id"))
	eid := int64(eid64)
	var items []*jdict
	for _, it := range planItems(p) {
		c := append(jdict(nil), it...)
		items = append(items, &c)
	}
	held, err := groundAssign(ctx, env, items)
	if err != nil {
		return nil, err
	}
	movedRel, movedEv, skipped := 0, 0, 0
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	for _, it := range items {
		if !jTruthy(it.g("move")) {
			continue
		}
		t, _ := jInt(it.g("target"))
		tid := int64(t)
		var one int
		if err := tx.QueryRow(ctx, "SELECT 1 FROM entities WHERE id=$1", tid).Scan(&one); err != nil {
			if !isNoRows(err) {
				return nil, err
			}
			skipped++
			continue
		}
		id, _ := jInt(it.g("id"))
		if it.g("kind") == "ev" {
			tag, err := tx.Exec(ctx, "UPDATE evidence SET entity_id=$2 WHERE id=$1 AND entity_id=$3", id, tid, eid)
			if err != nil {
				return nil, err
			}
			if tag.RowsAffected() == 1 {
				movedEv++
			} else {
				skipped++
			}
			continue
		}
		var src, dst int64
		var rel string
		err := tx.QueryRow(ctx, "SELECT src_id, dst_id, rel FROM relations WHERE id=$1 AND (src_id=$2 OR dst_id=$2)", id, eid).Scan(&src, &dst, &rel)
		if isNoRows(err) {
			skipped++
			continue
		}
		if err != nil {
			return nil, err
		}
		if src == eid {
			src = tid
		}
		if dst == eid {
			dst = tid
		}
		if src == dst {
			skipped++
			continue
		}
		var dup *int64
		if err := tx.QueryRow(ctx, "SELECT id FROM relations WHERE src_id=$1 AND dst_id=$2 AND rel=$3", src, dst, rel).Scan(&dup); err != nil && !isNoRows(err) {
			return nil, err
		}
		if dup != nil && *dup != 0 {
			if _, err := tx.Exec(ctx, "UPDATE evidence SET relation_id=$2 WHERE relation_id=$1", id, *dup); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, "DELETE FROM relations WHERE id=$1", id); err != nil {
				return nil, err
			}
		} else if _, err := tx.Exec(ctx, "UPDATE relations SET src_id=$2, dst_id=$3 WHERE id=$1", id, src, dst); err != nil {
			return nil, err
		}
		movedRel++
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	env.Sayf("%d %s: %d links and %d quotes moved, %d held back (target not named on the page), %d skipped",
		eid, jStr(p.g("name")), movedRel, movedEv, held, skipped)
	return jdict{{"relations_moved", int64(movedRel)}, {"evidence_moved", int64(movedEv)}, {"skipped", int64(skipped)},
		{"held", int64(held)}}, nil
}

func graphAuditApplyAssign(ctx context.Context, env *Env, path string) (any, error) {
	v, err := readJSONFile(path)
	if err != nil {
		return nil, err
	}
	if err := backupFirst(ctx, env, "assign"); err != nil {
		return nil, err
	}
	out := []any{}
	for _, p := range asList(v) {
		pd, _ := p.(jdict)
		r, err := applyAssign(ctx, env, pd)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return jsonRound(out), nil
}

// ── --match-names / --apply-match ───────────────────────────────────────────────────────────────────────────

// matchJunk is name_match.junk.
func matchJunk(name string) bool {
	n := PyLower(PyStrip(name))
	if runeLen(n) < 3 || runeLen(n) > 90 || n == "the author" || n == "author" || n == "unknown" || n == "unnamed" {
		return true
	}
	bare := junkBracket.ReplaceAllLiteralString(n, " ")
	listy := junkAnd.MatchString(bare) || strings.Count(bare, ",") >= 2
	return listy && !junkOfThe.MatchString(bare)
}

func isUpperStr(w string) bool { // str.isupper()
	cased := false
	for _, r := range w {
		if strings.ToUpper(string(r)) != strings.ToLower(string(r)) {
			cased = true
			if strings.ToUpper(string(r)) != string(r) {
				return false
			}
		}
	}
	return cased
}

func matchWords(name string) []string {
	var out []string
	for _, w := range matchWordRe.FindAllString(name, -1) {
		if matchStop[PyLower(w)] {
			continue
		}
		if runeLen(w) >= 4 || isUpperStr(w) || allDigits(w) {
			out = append(out, w)
		}
	}
	return out
}

type matchName struct {
	name, typ string
	items     [][2]int
	cands     []jdict
	match     any
	same      []any
	new_      any
}

func (v *matchName) dict() jdict {
	items := make([]any, len(v.items))
	for i, x := range v.items {
		items[i] = []any{int64(x[0]), int64(x[1])}
	}
	cands := make([]any, len(v.cands))
	for i, c := range v.cands {
		cands[i] = c
	}
	same := []any{}
	same = append(same, v.same...)
	return jdict{{"name", v.name}, {"items", items}, {"type", v.typ}, {"candidates", cands}, {"match", v.match},
		{"same", same}, {"new", v.new_}}
}

// matchCandidates is name_match.candidates(c, name, limit=8).
func matchCandidates(ctx context.Context, env *Env, name string) ([]jdict, error) {
	ws := matchWords(name)
	if len(ws) > 6 {
		ws = ws[:6]
	}
	if len(ws) == 0 {
		return []jdict{}, nil
	}
	pats := make([]string, len(ws))
	for i, w := range ws {
		pats[i] = "%" + PyLower(w) + "%"
	}
	rs, err := env.Pool.Query(ctx, "WITH hit AS (SELECT e.id, e.name, e.type, e.aliases, (SELECT count(*) FROM unnest($1::text[]) p "+
		"WHERE lower(e.name) LIKE p) AS score FROM entities e WHERE lower(e.name) LIKE ANY($1::text[])) "+
		"SELECT h.id, h.name, h.type, h.aliases, h.score, (SELECT count(*) FROM relations r WHERE r.src_id=h.id "+
		"OR r.dst_id=h.id) AS n FROM hit h ORDER BY h.score DESC, n DESC LIMIT $2", pats, 24)
	if err != nil {
		return nil, err
	}
	type row struct {
		id          int64
		name, typ   string
		aliases     []string
		score, n    int64
	}
	var rows []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.id, &r.name, &r.typ, &r.aliases, &r.score, &r.n); err != nil {
			rs.Close()
			return nil, err
		}
		rows = append(rows, r)
	}
	rs.Close()
	need := int64(1)
	if len(ws) >= 3 {
		need = 2
	}
	var keep []row
	for _, r := range rows {
		if r.score >= need {
			keep = append(keep, r)
		}
	}
	if len(keep) == 0 {
		keep = rows[:min(8, len(rows))]
	}
	out := []jdict{}
	for _, r := range keep[:min(8, len(keep))] {
		aka := []any{}
		for _, a := range r.aliases[:min(4, len(r.aliases))] {
			aka = append(aka, a)
		}
		out = append(out, jdict{{"id", r.id}, {"name", r.name}, {"type", r.typ}, {"links", r.n}, {"aka", aka}})
	}
	return out, nil
}

func flatPlans(files []string) ([]jdict, error) {
	var plans []jdict
	for _, f := range files {
		v, err := readJSONFile(f)
		if err != nil {
			return nil, err
		}
		for _, p := range asList(v) {
			pd, _ := p.(jdict)
			plans = append(plans, pd)
		}
	}
	return plans, nil
}

// planMatches is name_match.plan_matches(repo, plans, model).
func planMatches(ctx context.Context, env *Env, plans []jdict, model string) ([]*matchName, error) {
	var todo []*matchName
	by := map[string]*matchName{}
	for pi, p := range plans {
		for ii, it := range planItems(p) {
			n := PyStrip(jOrStr(it.g("named")))
			if n == "" || jTruthy(it.g("target")) || it.g("confidence") != "high" || matchJunk(n) {
				continue
			}
			k := PyLower(n)
			v := by[k]
			if v == nil {
				v = &matchName{name: n, typ: jStr(p.g("type"))}
				by[k] = v
				todo = append(todo, v)
			}
			v.items = append(v.items, [2]int{pi, ii})
		}
	}
	for _, v := range todo {
		c, err := matchCandidates(ctx, env, v.name)
		if err != nil {
			return nil, err
		}
		v.cands = c
	}
	ref, err := env.resolve(ctx, model)
	if err != nil {
		return nil, err
	}
	block := func(n int, v *matchName) string {
		var quotes []string
		for _, x := range v.items[:min(2, len(v.items))] {
			it := planItems(plans[x[0]])[x[1]]
			c := jOrStr(it.g("context"))
			q := ""
			if qs := strList(it.g("quotes")); len(qs) > 0 {
				q = qs[0]
			}
			book := "?"
			if b, ok := it.get("book"); ok {
				book = jStr(b)
			}
			line := fmt.Sprintf(`   "%s" — %s`, Trunc(normWS(q), 200), Trunc(book, 80))
			rc := []rune(c)
			if i := strings.Index(c, ">>"); i >= 0 {
				ri := runeLen(c[:i])
				line += "\n     page: …" + string(rc[max(0, ri-300):min(len(rc), ri+250)]) + "…"
			}
			quotes = append(quotes, line)
		}
		var cl []string
		for _, x := range v.cands {
			s := fmt.Sprintf("   [%s] %s (%s, %s links)", jStr(x.g("id")), jStr(x.g("name")), jStr(x.g("type")), jStr(x.g("links")))
			if aka := strList(x.g("aka")); len(aka) > 0 {
				s += " aka " + strings.Join(aka, ", ")
			}
			cl = append(cl, s)
		}
		cands := strings.Join(cl, "\n")
		if cands == "" {
			cands = "   (none)"
		}
		return fmt.Sprintf("%d. \"%s\" (%d link(s))\n  quotes:\n", n, v.name, len(v.items)) + strings.Join(quotes, "\n") +
			"\n  candidates:\n" + cands
	}
	var chunks [][]*matchName
	for i := 0; i < len(todo); i += assignBatch {
		chunks = append(chunks, todo[i:min(i+assignBatch, len(todo))])
	}
	finished := make([]chan struct{}, len(chunks))
	for i := range finished {
		finished[i] = make(chan struct{})
	}
	sem := make(chan struct{}, assignConc)
	for ci, chunk := range chunks {
		go func(ci int, chunk []*matchName) {
			defer close(finished[ci])
			var bs []string
			for i, v := range chunk {
				bs = append(bs, block(i+1, v))
			}
			prompt := fmt.Sprintf(matchPrompt, strings.Join(bs, "\n\n"))
			sem <- struct{}{}
			raw, err := retry(ctx, 3, 10, func() (string, error) {
				return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 16000, Kind: "graph_match"})
			})
			<-sem
			ans := jdict{}
			if err == nil && PyStrip(raw) != "" {
				if o, err := jsonObject(raw); err == nil {
					ans = o
				}
			}
			for i, v := range chunk {
				a, _ := ans.g(fmt.Sprint(i + 1)).(jdict)
				ids := map[int64]jdict{}
				for _, c := range v.cands {
					id, _ := jInt(c.g("id"))
					ids[int64(id)] = c
				}
				v.match, v.same, v.new_ = nil, []any{}, nil
				var mid int64
				if m, ok := a.g("match").(int64); ok {
					if c, ok := ids[m]; ok {
						v.match, mid = c, m
					}
				}
				if v.match != nil {
					for _, s := range asList(a.g("same")) {
						sid, ok := s.(int64)
						if ok && ids[sid] != nil && sid != mid && ids[sid].g("type") == v.match.(jdict).g("type") {
							v.same = append(v.same, ids[sid])
						}
					}
				}
				if nw, ok := a.g("new").(jdict); ok && v.match == nil && jTruthy(nw.g("name")) {
					v.new_ = nw
				}
			}
		}(ci, chunk)
	}
	done := 0
	for ci := range chunks {
		<-finished[ci]
		done += len(chunks[ci])
		env.Sayf("  %d/%d names checked", done, len(todo))
	}
	return todo, nil
}

// describeMatches is name_match.describe.
func describeMatches(names []*matchName) string {
	var hit, nw []*matchName
	hl, nl := 0, 0
	for _, v := range names {
		if v.match != nil {
			hit = append(hit, v)
			hl += len(v.items)
		}
		if jTruthy(v.new_) {
			nw = append(nw, v)
			nl += len(v.items)
		}
	}
	lines := []string{fmt.Sprintf("%d names: %d matched to an existing entity (%d links), %d look new (%d links), %d neither",
		len(names), len(hit), hl, len(nw), nl, len(names)-len(hit)-len(nw))}
	byLen := func(xs []*matchName) []*matchName {
		out := append([]*matchName(nil), xs...)
		sort.SliceStable(out, func(i, j int) bool { return len(out[i].items) > len(out[j].items) })
		return out[:min(40, len(out))]
	}
	for _, v := range byLen(hit) {
		m := v.match.(jdict)
		same := ""
		if len(v.same) > 0 {
			var ns []string
			for _, s := range v.same {
				ns = append(ns, jStr(s.(jdict).g("name")))
			}
			same = "  + duplicates: " + strings.Join(ns, ", ")
		}
		lines = append(lines, fmt.Sprintf("  %s %s → %s [%s]%s", Rjust(fmt.Sprint(len(v.items)), 3), PyRepr(Trunc(v.name, 50)),
			jStr(m.g("name")), jStr(m.g("id")), same))
	}
	if len(nw) > 0 {
		lines = append(lines, "new:")
		for _, v := range byLen(nw) {
			n := v.new_.(jdict)
			t := "?"
			if x, ok := n.get("type"); ok {
				t = jStr(x)
			}
			lines = append(lines, fmt.Sprintf("  %s %s (%s)", Rjust(fmt.Sprint(len(v.items)), 3), jStr(n.g("name")), t))
		}
	}
	return strings.Join(lines, "\n")
}

func graphAuditMatchNames(ctx context.Context, env *Env, a Args) (any, error) {
	var files []any
	var paths []string
	for _, f := range strings.Split(a.Str("match_names"), ",") {
		if PyStrip(f) != "" {
			p := expandUser(f)
			paths = append(paths, p)
			files = append(files, p)
		}
	}
	plans, err := flatPlans(paths)
	if err != nil {
		return nil, err
	}
	names, err := planMatches(ctx, env, plans, a.Str("model"))
	if err != nil {
		return nil, err
	}
	nl := make([]any, len(names))
	for i, v := range names {
		nl[i] = v.dict()
	}
	m := jdict{{"names", nl}, {"files", files}}
	out := filepath.Join(env.Workspace, "graph", "match-"+stamp()+".json")
	if err := writeJSONFile(out, m); err != nil {
		return nil, err
	}
	env.Say(describeMatches(names))
	env.Sayf("plan written to %s; nothing changed yet. To apply: graph-audit --apply-match %s", out, out)
	return jsonRound(m), nil
}

// applyMatches is name_match.apply_matches(repo, plans, m, merge=True).
func applyMatches(ctx context.Context, env *Env, plans []jdict, m jdict) (jdict, error) {
	merged := map[int64]int64{}
	final := func(i int64) int64 {
		for {
			n, ok := merged[i]
			if !ok {
				return i
			}
			i = n
		}
	}
	merges := 0
	names := asList(m.g("names"))
	for _, x := range names {
		v, _ := x.(jdict)
		if !jTruthy(v.g("match")) || !jTruthy(v.g("same")) {
			continue
		}
		group := []jdict{v.g("match").(jdict)}
		for _, s := range asList(v.g("same")) {
			sd, _ := s.(jdict)
			group = append(group, sd)
		}
		sort.SliceStable(group, func(i, j int) bool {
			a, _ := jFloat(group[i].g("links"))
			b, _ := jFloat(group[j].g("links"))
			return a > b
		})
		k, _ := jInt(group[0].g("id"))
		keep := final(int64(k))
		for _, g := range group[1:] {
			gid, _ := jInt(g.g("id"))
			gone := final(int64(gid))
			if gone == keep {
				continue
			}
			ok, err := mergeEntities(ctx, env, keep, gone)
			if err != nil {
				return nil, err
			}
			if ok {
				merged[gone] = keep
				merges++
			}
		}
	}
	itemsOf := make([][]*jdict, len(plans))
	for pi, p := range plans {
		for _, it := range planItems(p) {
			c := append(jdict(nil), it...)
			itemsOf[pi] = append(itemsOf[pi], &c)
		}
	}
	var planOrder []int
	byPlan := map[int][]int{}
	for _, x := range names {
		v, _ := x.(jdict)
		md, ok := v.g("match").(jdict)
		if !ok || len(md) == 0 {
			continue
		}
		mid, _ := jInt(md.g("id"))
		tid := final(int64(mid))
		var one int
		if err := env.Pool.QueryRow(ctx, "SELECT 1 FROM entities WHERE id=$1", tid).Scan(&one); err != nil {
			if !isNoRows(err) {
				return nil, err
			}
			now, err := findEntity(ctx, env, jStr(md.g("name")), jStr(md.g("type")))
			if err != nil {
				return nil, err
			}
			if now == 0 {
				continue
			}
			tid = now
		}
		for _, pair := range asList(v.g("items")) {
			pl := asList(pair)
			if len(pl) != 2 {
				continue
			}
			pi, _ := jInt(pl[0])
			ii, _ := jInt(pl[1])
			it := itemsOf[pi][ii]
			jset(it, "target", tid)
			jset(it, "target_name", jStr(md.g("name")))
			o, hasO := jInt(it.g("other"))
			pid, _ := jInt(plans[pi].g("id"))
			jset(it, "move", !(hasO && int64(o) == tid && it.g("other") != nil) && tid != int64(pid))
			if _, ok := byPlan[pi]; !ok {
				planOrder = append(planOrder, pi)
			}
			byPlan[pi] = append(byPlan[pi], ii)
		}
	}
	moved, held := int64(0), int64(0)
	for _, pi := range planOrder {
		sub := append(jdict(nil), plans[pi]...)
		var items []any
		for _, ii := range byPlan[pi] {
			items = append(items, *itemsOf[pi][ii])
		}
		jset(&sub, "items", items)
		r, err := applyAssign(ctx, env, sub)
		if err != nil {
			return nil, err
		}
		rm, _ := jInt(r.g("relations_moved"))
		em, _ := jInt(r.g("evidence_moved"))
		h, _ := jInt(r.g("held"))
		moved += int64(rm + em)
		held += int64(h)
	}
	return jdict{{"merged", int64(merges)}, {"moved", moved}, {"held", held}}, nil
}

func graphAuditApplyMatch(ctx context.Context, env *Env, path string) (any, error) {
	v, err := readJSONFile(path)
	if err != nil {
		return nil, err
	}
	m, _ := v.(jdict)
	plans, err := flatPlans(strList(m.g("files")))
	if err != nil {
		return nil, err
	}
	if err := backupFirst(ctx, env, "match"); err != nil {
		return nil, err
	}
	r, err := applyMatches(ctx, env, plans, m)
	if err != nil {
		return nil, err
	}
	env.Sayf("%s duplicate(s) merged, %s link(s) moved, %s held back", jStr(r.g("merged")), jStr(r.g("moved")), jStr(r.g("held")))
	return jsonRound(r), nil
}
