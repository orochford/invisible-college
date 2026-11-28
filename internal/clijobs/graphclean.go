package clijobs

// graph-clean: graph_clean.clean_graph. Three passes, logged to <workspace>/graph/cleanup-<UTC time>[-dryrun].jsonl:
// junk entities (document furniture) deleted; entities whose names differ only in case, spacing or
// punctuation merged; likely duplicates confirmed by the model (--model, default small; --no-review skips it)
// merged. A dry run (no --apply) still asks the model, and writes nothing else; --apply backs the graph up
// first (backup-<time>.json.gz).
//
// Python visits sets in hash order, so for pairs found by several routes which reason is recorded, and how the
// candidates are cut into batches of 30, varies from run to run there. Here words are visited in a fixed
// order. The progress line every ten batches counts in batch order.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

func init() {
	register(&Command{
		Name: "graph-clean",
		Opts: []Opt{Bool("--apply"), Bool("--no-review"), Str("--model", "small")},
		Run:  runGraphClean,
	})
}

const cleanReviewPrompt = `You are cleaning a research knowledge graph built from UAP/UFO records and books.
For each numbered pair, decide whether both entries name the SAME real-world thing.

Say yes only when you are confident. NOT the same:
- different people who share a surname or a rank and surname; different initials (D. K. Ladd vs D. M. Ladd)
  unless one is plainly an OCR misreading of the other
- a thing and a part, division, office, report, case file, resolution or study of it
  ("Atmospheric Wakes" vs "Atmospheric Wakes Case Resolution"; "X Requirements" vs "X Requirements Division")
- a general term and a specific numbered, dated, located or owned item ("position papers" vs "24-30 Position
  Papers"; "security clearance process" vs "BAASS security clearance process"; "pinkish object" vs
  "pinkish-orange glowing object")
- a place and a different place inside or near it (a base vs the nearby city; a state vs a county)
- different documents, cases or incidents that share a number pattern or a title word
- organisations with similar names from different eras: the War Department (1789-1947) is NOT the
  Department of War (the 2025 name of the Department of Defense)
SAME: spelling variants and OCR misreadings (Harrsor / Harrison), abbreviations and acronyms, with or
without rank or title, "Project X" vs "X", "the X" vs "X", word order ("Oral History Project" / "Project Oral History").

%s

Return ONLY JSON: {"same": [<pair numbers that are the same thing>]}`

var (
	cleanStop   = setOf("the", "of", "and", "for", "in", "on", "at", "to", "a", "an", "by", "with", "from", "or", "de", "la")
	cleanExpand = map[string]string{"afb": "air force base", "usaf": "united states air force", "usn": "united states navy",
		"dept": "department", "dod": "department of defense", "nasa": "nasa", "intl": "international",
		"natl": "national", "govt": "government", "us": "united states", "u s": "united states", "uk": "united kingdom",
		"mt": "mount", "st": "saint", "ft": "fort", "hq": "headquarters", "gen": "general", "col": "colonel",
		"lt": "lieutenant", "capt": "captain", "maj": "major", "dr": "doctor", "adm": "admiral", "sgt": "sergeant"}
	cleanSkipTypes  = setOf("claim", "date")
	cleanPlaceholder = pyre(`(?i)redact|illegible|\bname withheld|\bunnamed\b|\bunknown\b|\[\s*\]|\bxxx`)
	cleanNonAlnum    = regexp.MustCompile(`[^a-z0-9]+`)
	cleanUS          = regexp.MustCompile(`\bu s\b`)
	cleanInitialWord = regexp.MustCompile(`[A-Za-z][A-Za-z']*`)
	cleanPersonWord  = regexp.MustCompile(`[A-Za-zÀ-ÿ]+`)
	cleanDigits      = pyre(`\d+`)
	cleanHasDigit    = pyre(`\d`)
	junkName         = pyre(`(?i)^(?:` +
		`\(?\d\.\d\s*\(?[a-h]\)?(?:\s*,\s*\(?[a-h]\)?)*` +
		`|\(?b\)?\s*\(\s*\d\s*\)(?:\s*\([a-z]\))?(?:\s*[,;&]?\s*\(?b\)?\s*\(\s*\d\s*\)(?:\s*\([a-z]\))?)*` +
		`|(?:nnd|nara)\s*[-#]?\s*\d{3,}` +
		`|(?:top\s+)?secret|confidential|unclassified|noforn|fouo|cui|orcon|nofor|limdis|rel\s+to\b.*` +
		`|(?:(?:top\s+)?secret|confidential|unclassified|cui)\s*//.*` +
		`|redacted|\[redacted\]|illegible|\[illegible\]|unknown|n/?a|none|page\s*\d+` +
		`|declassified(?:\s+authority.*)?|authority\s+nnd.*` +
		`)$`)
	hasLetter = regexp.MustCompile(`[A-Za-z]`)
	// cleanBatch / cleanConc are review_pairs' batch and concurrency
	cleanBatch = 30
	cleanConc  = 6
)

const cleanMaxDF = 40

// isJunk is graph.is_junk(name, type).
func isJunk(name, typ string) bool {
	n := strings.Join(PyFields(name), " ")
	if runeLen(n) < 2 || junkName.MatchString(n) {
		return true
	}
	return typ != "date" && typ != "document" && !hasLetter.MatchString(n)
}

func cleanWords(name string) []string {
	s := PyStrip(cleanNonAlnum.ReplaceAllString(strings.ReplaceAll(PyLower(name), "&", " and "), " "))
	s = cleanUS.ReplaceAllString(s, "us")
	var out []string
	for _, w := range PyFields(s) {
		if e, ok := cleanExpand[w]; ok {
			w = e
		}
		out = append(out, PyFields(w)...)
	}
	return out
}

func cleanNorm(name string) string {
	var ws []string
	for _, w := range cleanWords(name) {
		if !cleanStop[w] || w == "of" {
			ws = append(ws, w)
		}
	}
	return strings.Join(ws, " ")
}

func cleanInitials(name string) []string {
	out := map[string]bool{}
	for _, split := range []bool{false, true} {
		s := name
		if split {
			s = strings.ReplaceAll(name, "-", " ")
		}
		ws := cleanInitialWord.FindAllString(s, -1)
		for _, dropStop := range []bool{true, false} {
			var b strings.Builder
			for _, w := range ws {
				if !(dropStop && cleanStop[PyLower(w)]) {
					b.WriteByte(w[0])
				}
			}
			if l := PyLower(b.String()); len(l) >= 3 {
				out[l] = true
			}
		}
	}
	return sortedKeys(out)
}

func cleanIsAcronym(name string) bool {
	n := strings.ReplaceAll(strings.ReplaceAll(name, ".", ""), " ", "")
	if runeLen(n) < 3 || runeLen(n) > 7 || !isUpperStr(n) {
		return false
	}
	for _, r := range n {
		if !isLetterRune(r) {
			return false
		}
	}
	return true
}

func isLetterRune(r rune) bool { return unicode.IsLetter(r) }

// personParts is graph_clean._person_parts: ("edward", "condon") from "Dr. Edward U. Condon".
func personParts(name string) (string, string, bool) {
	raw := cleanPersonWord.FindAllString(name, -1)
	if len(raw) == 0 || !isUpperRune(raw[len(raw)-1]) {
		return "", "", false
	}
	var words []string
	for _, w := range raw {
		if !titles[PyLower(w)] {
			words = append(words, PyLower(w))
		}
	}
	if len(words) == 0 || len(words) > 4 {
		return "", "", false
	}
	first := ""
	if len(words) > 1 {
		first = words[0]
	}
	return first, words[len(words)-1], true
}

type cleanEnt struct {
	id        int64
	name, typ string
	aliases   []string
	desc      string
	degree    int64
	ev        int64
}

type cleanPair struct {
	score float64
	a, b  *cleanEnt
	why   string
}

// cleanCandidates is graph_clean.candidate_pairs(ents, limit, reviewed).
func cleanCandidates(ents []*cleanEnt, limit int, reviewed map[[2]int64]bool) []cleanPair {
	var pool []*cleanEnt
	for _, e := range ents {
		if !cleanSkipTypes[e.typ] && runeLen(e.name) <= 90 && !cleanPlaceholder.MatchString(e.name) {
			pool = append(pool, e)
		}
	}
	norm := map[int64]string{}
	toks := map[int64]map[string]bool{}
	byid := map[int64]*cleanEnt{}
	var words []string
	index := map[string][]int64{}
	for _, e := range pool {
		byid[e.id] = e
		norm[e.id] = cleanNorm(e.name)
		t := map[string]bool{}
		for _, w := range PyFields(norm[e.id]) {
			if runeLen(w) >= 3 && !cleanStop[w] {
				t[w] = true
			}
		}
		toks[e.id] = t
		for _, w := range sortedKeys(t) {
			if _, ok := index[w]; !ok {
				words = append(words, w)
			}
			index[w] = append(index[w], e.id)
		}
	}
	seen := map[[2]int64]bool{}
	var out []cleanPair
	consider := func(a, b int64, why string) {
		key := [2]int64{min(a, b), max(a, b)}
		if a == b || seen[key] || reviewed[key] {
			return
		}
		seen[key] = true
		ea, eb := byid[a], byid[b]
		if entityKey(ea.name) == entityKey(eb.name) {
			return // the exact pass handles these
		}
		if fmt.Sprint(cleanDigits.FindAllString(ea.name, -1)) != fmt.Sprint(cleanDigits.FindAllString(eb.name, -1)) &&
			cleanHasDigit.MatchString(ea.name) && cleanHasDigit.MatchString(eb.name) {
			return // "Table 14" vs "Table 17"
		}
		na, nb := norm[a], norm[b]
		if why != "" {
			out = append(out, cleanPair{0.9, ea, eb, why})
			return
		}
		ratio := strRatio(na, nb)
		ta, tb := toks[a], toks[b]
		small, big := ta, tb
		if len(ta) > len(tb) {
			small, big = tb, ta
		}
		subset := true
		for w := range small {
			if !big[w] {
				subset = false
				break
			}
		}
		shared4 := false
		for w := range ta {
			if tb[w] && runeLen(w) >= 4 {
				shared4 = true
				break
			}
		}
		switch {
		case na == nb:
			out = append(out, cleanPair{1.0, ea, eb, "same words"})
		case ratio >= 0.86:
			out = append(out, cleanPair{ratio, ea, eb, fmt.Sprintf("similar %.2f", ratio)})
		case len(small) >= 2 && subset && len(big)-len(small) <= 2:
			out = append(out, cleanPair{0.8, ea, eb, "words contained"})
		case ea.typ == eb.typ && (ea.typ == "org" || ea.typ == "program") && len(ta) <= 3 && len(tb) <= 3 && shared4:
			out = append(out, cleanPair{0.7, ea, eb, "short names, same type, shared word"})
		}
	}
	type person struct {
		id    int64
		first string
	}
	var surnames []string
	bySurname := map[string][]person{}
	for _, e := range pool {
		if e.typ != "person" {
			continue
		}
		if first, sur, ok := personParts(e.name); ok && runeLen(sur) >= 3 {
			if _, ok := bySurname[sur]; !ok {
				surnames = append(surnames, sur)
			}
			bySurname[sur] = append(bySurname[sur], person{e.id, first})
		}
	}
	for _, sur := range surnames {
		people := bySurname[sur]
		if len(people) > 60 {
			continue
		}
		for i := range people {
			for j := i + 1; j < len(people); j++ {
				fa, fb := people[i].first, people[j].first
				if fa == "" || fb == "" || []rune(fa)[0] == []rune(fb)[0] {
					consider(people[i].id, people[j].id, "same surname "+sur)
				}
			}
		}
	}
	for _, w := range words {
		ids := index[w]
		if len(ids) > cleanMaxDF {
			continue
		}
		for i := range ids {
			for j := i + 1; j < len(ids); j++ {
				consider(ids[i], ids[j], "")
			}
		}
	}
	for _, w := range words {
		ids := index[w]
		if len(ids) <= cleanMaxDF {
			continue
		}
		var types []string
		byType := map[string][]int64{}
		for _, i := range ids {
			if len(toks[i]) <= 5 {
				t := byid[i].typ
				if _, ok := byType[t]; !ok {
					types = append(types, t)
				}
				byType[t] = append(byType[t], i)
			}
		}
		for _, typ := range types {
			tids := byType[typ]
			if len(tids) > 300 {
				continue
			}
			for i := range tids {
				for j := i + 1; j < len(tids); j++ {
					a, b := tids[i], tids[j]
					if byid[a].typ == "person" {
						continue
					}
					why := ""
					if len(toks[a]) <= 3 && len(toks[b]) <= 3 && (byid[a].typ == "org" || byid[a].typ == "program" || byid[a].typ == "place") {
						why = fmt.Sprintf("both '%s' %ss", w, typ)
					}
					consider(a, b, why)
				}
			}
		}
	}
	byIni := map[string][]int64{}
	for _, e := range pool {
		if len(PyFields(e.name)) >= 3 {
			for _, ini := range cleanInitials(e.name) {
				byIni[ini] = append(byIni[ini], e.id)
			}
		}
	}
	for _, e := range pool {
		if cleanIsAcronym(e.name) {
			others := byIni[PyLower(strings.ReplaceAll(strings.ReplaceAll(e.name, ".", ""), " ", ""))]
			for _, o := range others[:min(6, len(others))] {
				consider(e.id, o, "acronym")
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].score > out[j].score })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func cleanCard(e *cleanEnt) string {
	al := strings.Join(e.aliases[:min(4, len(e.aliases))], ", ")
	s := fmt.Sprintf(`"%s" (%s`, e.name, e.typ)
	if al != "" {
		s += "; aka " + al
	}
	if d := Trunc(e.desc, 110); d != "" {
		s += "; " + d
	}
	return s + ")"
}

type cleanDecision struct {
	a, b int64
	same bool
}

// cleanReview is graph_clean.review_pairs: no retry; a batch that fails stays undecided.
func cleanReview(ctx context.Context, env *Env, pairs []cleanPair, model string) ([][2]*cleanEnt, []cleanDecision, error) {
	ref, err := env.resolve(ctx, model)
	if err != nil {
		return nil, nil, err
	}
	var chunks [][]cleanPair
	for i := 0; i < len(pairs); i += cleanBatch {
		chunks = append(chunks, pairs[i:min(i+cleanBatch, len(pairs))])
	}
	type res struct {
		confirmed [][2]*cleanEnt
		decided   []cleanDecision
	}
	results := make([]res, len(chunks))
	finished := make([]chan struct{}, len(chunks))
	for i := range finished {
		finished[i] = make(chan struct{})
	}
	sem := make(chan struct{}, cleanConc)
	var wg sync.WaitGroup
	for ci, chunk := range chunks {
		wg.Add(1)
		go func(ci int, chunk []cleanPair) {
			defer wg.Done()
			defer close(finished[ci])
			lines := make([]string, len(chunk))
			for i, p := range chunk {
				lines[i] = fmt.Sprintf("%d. %s  vs  %s", i+1, cleanCard(p.a), cleanCard(p.b))
			}
			sem <- struct{}{}
			raw, err := env.complete(ctx, ref, fmt.Sprintf(cleanReviewPrompt, strings.Join(lines, "\n")),
				call{Temp: 0, MaxTokens: 6000, Kind: "graph_clean"})
			<-sem
			if err != nil {
				return
			}
			same, ok := claimSameAnswered(raw)
			if !ok {
				return
			}
			var r res
			for n := 1; n <= len(chunk); n++ {
				if same[n] {
					r.confirmed = append(r.confirmed, [2]*cleanEnt{chunk[n-1].a, chunk[n-1].b})
				}
			}
			for i, p := range chunk {
				r.decided = append(r.decided, cleanDecision{p.a.id, p.b.id, same[i+1]})
			}
			results[ci] = r
		}(ci, chunk)
	}
	var confirmed [][2]*cleanEnt
	var decided []cleanDecision
	for ci := range chunks {
		<-finished[ci]
		confirmed = append(confirmed, results[ci].confirmed...)
		decided = append(decided, results[ci].decided...)
		if (ci+1)%10 == 0 {
			env.Sayf("reviewed %d/%d pairs, %d confirmed", (ci+1)*cleanBatch, len(pairs), len(confirmed))
		}
	}
	wg.Wait()
	return confirmed, decided, nil
}

// claimSameAnswered is claimSame telling an unanswered batch (Python's exception path) from an empty answer.
func claimSameAnswered(raw string) (map[int]bool, bool) {
	obj, err := jsonObject(raw)
	if err != nil {
		return nil, false
	}
	lst := obj.g("same")
	if !jTruthy(lst) {
		return map[int]bool{}, true
	}
	switch lst.(type) {
	case []any, jdict, string:
	default:
		return nil, false // not iterable: TypeError
	}
	s := claimSame(raw)
	if s == nil {
		// claimSame returns nil for a non-decimal digit (ValueError) as well as for nothing
		return nil, false
	}
	return s, true
}

type cleanUF struct {
	p     map[int64]int64
	order []int64
}

func (u *cleanUF) find(x int64) int64 {
	if _, ok := u.p[x]; !ok {
		u.p[x] = x
		u.order = append(u.order, x)
	}
	for u.p[x] != x {
		u.p[x] = u.p[u.p[x]]
		x = u.p[x]
	}
	return x
}

func (u *cleanUF) union(a, b int64) { ra := u.find(a); u.p[ra] = u.find(b) }

func runGraphClean(ctx context.Context, env *Env, a Args) (any, error) {
	apply, review, model := a.Bool("apply"), !a.Bool("no_review"), a.Str("model")
	stampUTC := time.Now().UTC().Format("20060102-150405")
	gdir := filepath.Join(env.Workspace, "graph")
	if err := os.MkdirAll(gdir, 0o755); err != nil {
		return nil, err
	}
	suffix := "-dryrun"
	if apply {
		suffix = ""
	}
	logPath := filepath.Join(gdir, "cleanup-"+stampUTC+suffix+".jsonl")
	logf, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	note := func(kv ...any) { // json.dumps(dict(**kw), default=str): ", " and ": " separators
		var b strings.Builder
		b.WriteByte('{')
		for i := 0; i < len(kv); i += 2 {
			if i > 0 {
				b.WriteString(", ")
			}
			k, _ := json.Marshal(kv[i])
			b.Write(k)
			b.WriteString(": ")
			b.WriteString(pyDumpsASCII(kv[i+1]))
		}
		b.WriteString("}\n")
		logf.WriteString(b.String())
	}
	rs, err := env.Pool.Query(ctx, "SELECT e.id, e.name, e.type, e.aliases, e.description, "+
		"(SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) AS degree, "+
		"(SELECT count(*) FROM evidence v WHERE v.entity_id=e.id) AS ev FROM entities e")
	if err != nil {
		return nil, err
	}
	var ents []*cleanEnt
	for rs.Next() {
		e := &cleanEnt{}
		if err := rs.Scan(&e.id, &e.name, &e.typ, &e.aliases, &e.desc, &e.degree, &e.ev); err != nil {
			rs.Close()
			return nil, err
		}
		ents = append(ents, e)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	report := jdict{{"entities_before", int64(len(ents))}, {"junk", int64(0)}, {"junk_relations", int64(0)},
		{"exact_groups", int64(0)}, {"exact_merged", int64(0)}, {"candidates", int64(0)}, {"confirmed", int64(0)},
		{"review_merged", int64(0)}, {"log", logPath}, {"backup", nil}}
	incr := func(k string) {
		v, _ := jInt(report.g(k))
		jset(&report, k, int64(v+1))
	}
	if apply {
		bk := filepath.Join(gdir, "backup-"+stampUTC+".json.gz")
		n, err := backupGraph(ctx, env.Pool, bk)
		if err != nil {
			return nil, err
		}
		jset(&report, "backup", bk)
		env.Sayf("backup: %d rows in %s", n, bk)
	}
	var junk []*cleanEnt
	var junkRels int64
	for _, e := range ents {
		if isJunk(e.name, e.typ) {
			junk = append(junk, e)
			junkRels += e.degree
		}
	}
	jset(&report, "junk", int64(len(junk)))
	jset(&report, "junk_relations", junkRels)
	env.Sayf("junk: %d entities (%d relations)", len(junk), junkRels)
	junkIDs := map[int64]bool{}
	for _, e := range junk {
		note("action", "delete", "id", e.id, "name", e.name, "type", e.typ, "relations", e.degree)
		if apply {
			if _, err := env.Pool.Exec(ctx, "DELETE FROM entities WHERE id=$1", e.id); err != nil {
				return nil, err
			}
		}
		junkIDs[e.id] = true
	}
	var kept []*cleanEnt
	for _, e := range ents {
		if !junkIDs[e.id] {
			kept = append(kept, e)
		}
	}
	ents = kept
	uf := &cleanUF{p: map[int64]int64{}}
	var keys []string
	byKey := map[string][]*cleanEnt{}
	for _, e := range ents {
		if cleanPlaceholder.MatchString(e.name) {
			continue
		}
		k := entityKey(e.name)
		if len(k) >= 3 {
			if _, ok := byKey[k]; !ok {
				keys = append(keys, k)
			}
			byKey[k] = append(byKey[k], e)
		}
	}
	var groups [][]*cleanEnt
	for _, k := range keys {
		if len(byKey[k]) > 1 {
			groups = append(groups, byKey[k])
		}
	}
	jset(&report, "exact_groups", int64(len(groups)))
	for _, g := range groups {
		for _, e := range g[1:] {
			uf.union(e.id, g[0].id)
		}
	}
	if review {
		reviewed := map[[2]int64]bool{}
		rs, err := env.Pool.Query(ctx, "SELECT a, b FROM graph_reviews")
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var x, y int64
			rs.Scan(&x, &y)
			reviewed[[2]int64{x, y}] = true
		}
		rs.Close()
		pairs := cleanCandidates(ents, 8000, reviewed)
		jset(&report, "candidates", int64(len(pairs)))
		jset(&report, "skipped_reviewed", int64(len(reviewed)))
		env.Sayf("review: %d candidate pairs for the model (%d decided earlier, skipped)", len(pairs), len(reviewed))
		var confirmed [][2]*cleanEnt
		var decided []cleanDecision
		if len(pairs) > 0 {
			if confirmed, decided, err = cleanReview(ctx, env, pairs, model); err != nil {
				return nil, err
			}
		} else if _, err := env.resolve(ctx, model); err != nil { // review_pairs resolves the model even then
			return nil, err
		}
		byidAll := map[int64]*cleanEnt{}
		for _, e := range ents {
			byidAll[e.id] = e
		}
		var prior [][2]*cleanEnt
		rs, err = env.Pool.Query(ctx, "SELECT a, b FROM graph_reviews WHERE same")
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var x, y int64
			rs.Scan(&x, &y)
			if byidAll[x] != nil && byidAll[y] != nil {
				prior = append(prior, [2]*cleanEnt{byidAll[x], byidAll[y]})
			}
		}
		rs.Close()
		confirmed = append(prior, confirmed...)
		jset(&report, "prior_same", int64(len(prior)))
		if apply && len(decided) > 0 {
			for _, d := range decided {
				if _, err := env.Pool.Exec(ctx, "INSERT INTO graph_reviews(a, b, same) VALUES($1,$2,$3) ON CONFLICT (a, b) DO "+
					"UPDATE SET same=EXCLUDED.same, at=now()", min(d.a, d.b), max(d.a, d.b), d.same); err != nil {
					return nil, err
				}
			}
		}
		jset(&report, "confirmed", int64(len(confirmed)))
		jset(&report, "blocked", int64(0))
		firsts := map[int64]map[string]bool{}
		for _, e := range ents {
			if e.typ != "person" {
				continue
			}
			if first, _, ok := personParts(e.name); ok && first != "" && runeLen(first) > 1 {
				r := uf.find(e.id)
				if firsts[r] == nil {
					firsts[r] = map[string]bool{}
				}
				firsts[r][first] = true
			}
		}
		for _, p := range confirmed {
			ra, rb := uf.find(p[0].id), uf.find(p[1].id)
			fa, fb := firsts[ra], firsts[rb]
			clash := false
			for x := range fa {
				for y := range fb {
					if []rune(x)[0] != []rune(y)[0] {
						clash = true
					}
				}
			}
			if len(fa) > 0 && len(fb) > 0 && clash {
				incr("blocked")
				note("action", "blocked", "a", p[0].name, "b", p[1].name,
					"why", fmt.Sprintf("first names %s vs %s", pyStrList(sortedKeys(fa)), pyStrList(sortedKeys(fb))))
				continue
			}
			uf.union(p[0].id, p[1].id)
			root := uf.find(p[0].id)
			u := map[string]bool{}
			for x := range fa {
				u[x] = true
			}
			for x := range fb {
				u[x] = true
			}
			firsts[root] = u
			note("action", "same", "a", p[0].name, "a_type", p[0].typ, "b", p[1].name, "b_type", p[1].typ)
		}
	}
	byid := map[int64]*cleanEnt{}
	for _, e := range ents {
		byid[e.id] = e
	}
	var roots []int64
	comps := map[int64][]*cleanEnt{}
	for _, id := range append([]int64(nil), uf.order...) {
		r := uf.find(id)
		if _, ok := comps[r]; !ok {
			roots = append(roots, r)
		}
		comps[r] = append(comps[r], byid[id])
	}
	exactIDs := map[int64]bool{}
	for _, g := range groups {
		for _, e := range g {
			exactIDs[e.id] = true
		}
	}
	for _, r := range roots {
		members := comps[r]
		if len(members) < 2 {
			continue
		}
		keep := members[0]
		for _, e := range members[1:] { // max by (degree + ev, -id): the first of equals
			if e.degree+e.ev > keep.degree+keep.ev || (e.degree+e.ev == keep.degree+keep.ev && e.id < keep.id) {
				keep = e
			}
		}
		for _, e := range members {
			if e.id == keep.id {
				continue
			}
			kind := "review"
			if exactIDs[e.id] && exactIDs[keep.id] && entityKey(e.name) == entityKey(keep.name) {
				kind = "exact"
			}
			incr(kind + "_merged")
			note("action", "merge", "kind", kind, "keep", keep.name, "keep_id", keep.id, "keep_type", keep.typ,
				"merge", e.name, "merge_id", e.id, "merge_type", e.typ)
			if apply {
				ok, err := mergeEntities(ctx, env, keep.id, e.id)
				if err == nil && !ok {
					err = fmt.Errorf("merged or deleted meanwhile")
				}
				if err != nil { // merged or deleted meanwhile (an agent editing the graph)
					incr("skipped_merges")
					note("action", "skip", "keep_id", keep.id, "merge_id", e.id, "why", pyExc(err))
				}
			}
		}
	}
	var after int64
	env.Pool.QueryRow(ctx, "SELECT count(*) FROM entities").Scan(&after)
	jset(&report, "entities_after", after)
	word := "dry run"
	if apply {
		word = "done"
	}
	env.Sayf("%s: %s junk deleted, %s exact and %s reviewed duplicates merged; log %s", word, jStr(report.g("junk")),
		jStr(report.g("exact_merged")), jStr(report.g("review_merged")), logPath)
	return jsonRound(report), nil
}

// pyDumpsASCII is json.dumps(v) (ensure_ascii, ", " separators) for a log value.
func pyDumpsASCII(v any) string {
	var b strings.Builder
	switch x := v.(type) {
	case string:
		b.WriteString(pyJSONString(x))
	case int64:
		fmt.Fprint(&b, x)
	case int:
		fmt.Fprint(&b, x)
	case nil:
		b.WriteString("null")
	default:
		b.WriteString(pyJSONString(fmt.Sprint(x)))
	}
	return b.String()
}

func pyJSONString(s string) string {
	var b strings.Builder
	w := bufio.NewWriter(&b)
	writePyString(w, s)
	w.Flush()
	return b.String()
}

// pyStrList is str(sorted(set_of_strings)): ['a', 'b'].
func pyStrList(xs []string) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = PyRepr(x)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
