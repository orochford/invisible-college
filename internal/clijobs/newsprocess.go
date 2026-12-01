package clijobs

// Job news.process (queued by news.fetch and by the news page's refresh): what rss.refresh does after fetching,
// ported from jobs_runner.run_news_process, news_intel.process_items and the classification step of
// news_sightings.run. For the new items: relevance scores from the 'small' model (news_score), links to the
// graph entities named in them, watchlist hits. Then the relevant items not asked yet are classified (new
// sighting, retelling, none; news_sightings).
//
// Saving the items of feeds with an auto-collection (rss.save_item) and turning sighting items into library
// documents with their sightings extracted (news_sightings.process_item, then geocoding and the sky checks) go
// on to a job news.sightings (newsjobs.go), queued when there is such work (unique: never two waiting), as the
// summary says.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/jobs"
	"dixie/internal/llm"
	"dixie/internal/news"
)

// NewsProcessJob is the Go executor's handler for kind news.process.
func NewsProcessJob(s Setup) jobs.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		env := s.env()
		return NewsProcess(context.WithoutCancel(ctx), env, raw, jobs.Queue{Pool: s.Pool})
	}
}

const (
	newsScorePrompt = `You triage news items for a research collection on UAP (UFOs, unidentified anomalous phenomena).
Score each item 0-3:
3 = central: UAP/UFO cases, sightings, videos, AARO, disclosure, UAP legislation or hearings, whistleblowers,
    government UAP programmes, scientific UAP studies, notable debunks
2 = relevant: substantial UAP content inside a broader story, UAP researchers or organisations, related FOIA
1 = tangential: drones, space, defence, astronomy or science with at most a passing UAP angle
0 = unrelated
Reply with JSON only: {"scores": [{"n": <item number>, "score": <0-3>, "why": "<at most 12 words>"}]}

Items:
`
	newsClassifyPrompt = `For each numbered news item, say whether it reports a specific UFO/UAP sighting or incident (something seen or detected at a particular time and place by particular witnesses or sensors).
- "new": it reports a sighting or incident that happened recently (this year or last), as news;
- "retelling": it recounts a specific older sighting or incident (a historical case, an anniversary, a new look at an old case);
- "none": anything else — policy, legislation, hearings, statements, disclosure debate, opinion, books, interviews about the subject in general, events, science without a specific sighting.

%s

Reply with JSON only: {"1": {"kind": "new|retelling|none", "why": "<a few words>"}, ...}`
	// the creature variants (an area with the creatures module, Env.Creatures: the Bestiary); the UAP prompts
	// above are Python's and stay as they are
	newsScorePromptCreatures = `You triage news items for a research collection on cryptozoology (animals reported but not described by science, such as Bigfoot, lake monsters and big cats out of place, and the records and folklore around them).
Score each item 0-3:
3 = central: a reported sighting, track, photograph, sound or other trace of an unknown or out-of-place animal; cryptid
    investigations, expeditions and hoaxes; lab tests (DNA, hair, casts) of claimed cryptid evidence
2 = relevant: substantial cryptid content inside a broader story, rediscovered or newly described large animals,
    escaped exotic animals, the folklore of such creatures, cryptozoology researchers or organisations
1 = tangential: wildlife, zoology, palaeontology or folklore with at most a passing cryptid angle
0 = unrelated
Reply with JSON only: {"scores": [{"n": <item number>, "score": <0-3>, "why": "<at most 12 words>"}]}

Items:
`
	newsClassifyPromptCreatures = `For each numbered news item, say whether it reports a specific encounter with an unknown, unidentified or out-of-place animal (a cryptid): something seen, heard, photographed or found (tracks, hair, scat, a carcass) at a particular time and place by particular witnesses.
- "new": it reports an encounter that happened recently (this year or last), as news;
- "retelling": it recounts a specific older encounter (a historical case, an anniversary, a new look at an old case);
- "none": anything else — folklore told as tradition with no witness, general discussion, books, films, festivals, interviews about the subject in general, ordinary wildlife news, science without a specific encounter.

%s

Reply with JSON only: {"1": {"kind": "new|retelling|none", "why": "<a few words>"}, ...}`
	newsMinDegree   = 3
	newsMaxAliases  = 60
	newsIndexTTL    = time.Hour
	newsPerRefresh  = 5 // news_sightings.PER_REFRESH: items the follow-up job turns into documents per run
	newsSightingKey = "news_sightings"
)

var (
	newsLinkTypes = []string{"person", "org", "program", "place", "event", "artifact"}
	newsGeneric   = setOf("ufo", "ufos", "uap", "uaps", "usa", "us", "u s", "the us", "america", "earth", "the government",
		"government", "military", "the military", "news", "today", "report", "the report", "congress members",
		"united states", "the united states", "u s government", "united states government", "twitter", "x",
		"facebook", "youtube", "the debrief", "new york", "the world")
	newsCapWordRe = regexp.MustCompile(`[A-Za-zÀ-ÿ'.-]+`)
	newsAcronymRe = regexp.MustCompile(`^[A-Z][A-Z0-9]{2,9}$`)
	// newsScoreBatch / newsScoreConc are score_items' batch and concurrency
	newsScoreBatch = 20
	newsScoreConc  = 4
)

func setOf(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// isWordRune is Python's \w for one character: letters, numbers and the underscore.
func isWordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// newsNorm is news_intel._norm: lower case, runs of non-word characters to one space, trimmed.
func newsNorm(s string) string { return strings.Join(newsTokens(s), " ") }

func newsTokens(s string) []string {
	return strings.FieldsFunc(PyLower(s), func(r rune) bool { return !isWordRune(r) })
}

// newsItemText is news_intel._item_text: title, summary and content, cut at limit characters.
func newsItemText(it map[string]any, limit int) string {
	return Trunc(dbOr(it["title"])+"\n"+dbOr(it["summary"])+"\n"+dbOr(it["content"]), limit)
}

// orEmpty is f"{v or ''}" for a database value.
func dbOr(v any) string {
	if !pyTruthy(v) {
		return ""
	}
	return pyStr(v)
}

// ── entity index ──────────────────────────────────────────────────────────────────────────────────────────────

type newsHit struct {
	id  int64
	deg float64
}

type newsIndex struct {
	at       time.Time
	phrases  map[string]newsHit
	acronyms map[string]newsHit
}

var (
	newsIdxMu sync.Mutex
	newsIdx   = map[string]*newsIndex{} // by database (the DSN), as _index keeps one per repo.db.dsn
)

// ordinaryWords adds the matches of (?<![\w.])([a-z]{3,})\b in s.
func ordinaryWords(s string, into map[string]bool) {
	rs := []rune(s)
	az := func(r rune) bool { return r >= 'a' && r <= 'z' }
	for i := 0; i < len(rs); {
		if !az(rs[i]) {
			i++
			continue
		}
		j := i
		for j < len(rs) && az(rs[j]) {
			j++
		}
		if j-i >= 3 && (i == 0 || !(isWordRune(rs[i-1]) || rs[i-1] == '.')) && (j == len(rs) || !isWordRune(rs[j])) {
			into[string(rs[i:j])] = true
		}
		i = j
	}
}

func isUpperRune(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return r != utf8.RuneError && unicode.IsUpper(r)
}

// loadNewsIndex is news_intel._load_index: the names and aliases of well-connected entities, kept an hour.
func loadNewsIndex(ctx context.Context, pool *pgxpool.Pool, key string, force bool) (*newsIndex, error) {
	newsIdxMu.Lock()
	defer newsIdxMu.Unlock()
	if ix := newsIdx[key]; !force && ix != nil && len(ix.phrases) > 0 && time.Since(ix.at) < newsIndexTTL {
		return ix, nil
	}
	rs, err := pool.Query(ctx, "WITH deg AS (SELECT id, sum(n) AS n FROM ("+
		"  SELECT src_id AS id, count(*) AS n FROM relations GROUP BY 1 UNION ALL "+
		"  SELECT dst_id, count(*) FROM relations GROUP BY 1 UNION ALL "+
		"  SELECT entity_id, count(*) FROM evidence WHERE entity_id IS NOT NULL GROUP BY 1) x GROUP BY id) "+
		"SELECT e.id, e.name, e.aliases, e.type, deg.n::float8 FROM entities e JOIN deg ON deg.id=e.id "+
		"WHERE e.type = ANY($1::text[]) AND deg.n >= $2 AND cardinality(e.aliases) <= $3",
		newsLinkTypes, newsMinDegree, newsMaxAliases)
	if err != nil {
		return nil, err
	}
	type ent struct {
		id      int64
		name    string
		aliases []*string
		typ     string
		n       float64
	}
	var ents []ent
	for rs.Next() {
		var e ent
		if err := rs.Scan(&e.id, &e.name, &e.aliases, &e.typ, &e.n); err != nil {
			rs.Close()
			return nil, err
		}
		ents = append(ents, e)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	// words the news itself uses in lowercase are ordinary words ("intelligence", "director"), not names
	ordinary := map[string]bool{}
	rs, err = pool.Query(ctx, "SELECT title, summary, left(content, 5000) AS content FROM rss_items ORDER BY id DESC LIMIT 5000")
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var t, s, c *string
		if err := rs.Scan(&t, &s, &c); err != nil {
			rs.Close()
			return nil, err
		}
		ordinaryWords(pyNone(t)+" "+pyNone(s)+" "+pyNone(c), ordinary)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	ix := &newsIndex{at: time.Now(), phrases: map[string]newsHit{}, acronyms: map[string]newsHit{}}
	skip := setOf("the", "a", "an", "of", "and")
	for _, e := range ents {
		names := []string{e.name}
		for _, a := range e.aliases {
			if a != nil {
				names = append(names, *a)
			} else {
				names = append(names, "")
			}
		}
		for _, nm := range names {
			nm = PyStrip(nm)
			if nm == "" || runeLen(nm) > 80 {
				continue
			}
			key := newsNorm(nm)
			if key == "" || newsGeneric[key] {
				continue
			}
			switch {
			case strings.Contains(key, " "):
				caps := 0
				for _, w := range newsCapWordRe.FindAllString(nm, -1) {
					if isUpperRune(w) && !skip[PyLower(w)] {
						caps++
					}
				}
				if runeLen(key) < 6 || caps < 2 { // proper names only: not "the object", "the authors"
					continue
				}
				if h, ok := ix.phrases[key]; !ok || h.deg < e.n {
					ix.phrases[key] = newsHit{e.id, e.n}
				}
			case newsAcronymRe.MatchString(nm):
				if h, ok := ix.acronyms[nm]; !ok || h.deg < e.n {
					ix.acronyms[nm] = newsHit{e.id, e.n}
				}
			case e.typ == "place" && runeLen(key) >= 6 && isUpperRune(nm) && !ordinary[key]:
				// single distinctive place names (Roswell, Rendlesham), matched only when capitalised in text
				k := "^" + nm
				if h, ok := ix.acronyms[k]; !ok || h.deg < e.n {
					ix.acronyms[k] = newsHit{e.id, e.n}
				}
			}
		}
	}
	newsIdx[key] = ix
	return ix, nil
}

// pyNone is str(v) for a nullable text column (None prints as "None").
func pyNone(s *string) string {
	if s == nil {
		return "None"
	}
	return *s
}

// capWords are the matches of \b[A-Z][A-Za-z0-9]{2,}\b in text (Python's Unicode \b).
func capWords(text string) []string {
	rs := []rune(text)
	alnum := func(r rune) bool { return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)) }
	var out []string
	for i := 0; i < len(rs); {
		if !(rs[i] >= 'A' && rs[i] <= 'Z') || (i > 0 && isWordRune(rs[i-1])) {
			i++
			continue
		}
		j := i + 1
		for j < len(rs) && alnum(rs[j]) {
			j++
		}
		if j-i >= 3 && (j == len(rs) || !isWordRune(rs[j])) {
			out = append(out, string(rs[i:j]))
		}
		i = j
	}
	return out
}

// findEntities is news_intel.find_entities: phrases of 2-6 words, then acronyms and capitalised place names.
func findEntities(text string, ix *newsIndex) map[int64]bool {
	toks := newsTokens(text)
	found := map[int64]bool{}
	for i := range toks {
		for n := 2; n <= 6 && i+n <= len(toks); n++ {
			if h, ok := ix.phrases[strings.Join(toks[i:i+n], " ")]; ok {
				found[h.id] = true
			}
		}
	}
	seen := map[string]bool{}
	for _, w := range capWords(text) {
		if seen[w] {
			continue
		}
		seen[w] = true
		k := w
		if strings.ToUpper(w) != w {
			k = "^" + w
		}
		if h, ok := ix.acronyms[k]; ok {
			found[h.id] = true
		}
	}
	return found
}

// ── watchlist ─────────────────────────────────────────────────────────────────────────────────────────────────

// termRe is news_intel._term_re without its lookarounds (RE2 has none): termMatch checks them.
func termRe(term string) *regexp.Regexp {
	words := PyFields(term)
	for i, w := range words {
		words[i] = regexp.QuoteMeta(w)
	}
	return regexp.MustCompile(`(?i)` + strings.Join(words, `[^\p{L}\p{N}]+`))
}

// termMatch is _term_re(term).search(text): a match not preceded or followed by a word character.
func termMatch(re *regexp.Regexp, text string) bool {
	for pos := 0; pos <= len(text); {
		loc := re.FindStringIndex(text[pos:])
		if loc == nil {
			return false
		}
		s, e := pos+loc[0], pos+loc[1]
		before, _ := utf8.DecodeLastRuneInString(text[:s])
		after, _ := utf8.DecodeRuneInString(text[e:])
		if (s == 0 || !isWordRune(before)) && (e == len(text) || !isWordRune(after)) {
			return true
		}
		_, size := utf8.DecodeRuneInString(text[s:])
		if size == 0 {
			size = 1
		}
		pos = s + size
	}
	return false
}

type watchHit struct{ W, It map[string]any }

func (h watchHit) MarshalJSON() ([]byte, error) { return json.Marshal([]any{h.W, h.It}) }

// matchWatch is news_intel.match_watch: record the watchlist hits for these items; the new ones are returned.
func matchWatch(ctx context.Context, pool *pgxpool.Pool, items []map[string]any) ([]watchHit, error) {
	watches, err := queryDicts(ctx, pool, "SELECT w.*, e.name AS entity_name, (SELECT count(*) FROM news_watch_hits h "+
		"WHERE h.watch_id=w.id) AS hits FROM news_watch w LEFT JOIN entities e ON e.id=w.entity_id ORDER BY lower(w.term)")
	if err != nil || len(watches) == 0 || len(items) == 0 {
		return nil, err
	}
	ids := make([]int64, len(items))
	for i, it := range items {
		ids[i] = int64(asInt(it["id"]))
	}
	linked := map[int64]map[int64]bool{}
	rs, err := pool.Query(ctx, "SELECT item_id, entity_id FROM rss_item_entities WHERE item_id = ANY($1::int[])", ids)
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var i, e int64
		rs.Scan(&i, &e)
		if linked[i] == nil {
			linked[i] = map[int64]bool{}
		}
		linked[i][e] = true
	}
	rs.Close()
	var hits []watchHit
	var wid, iid []int64
	for _, w := range watches {
		rx := termRe(pyStr(w["term"]))
		ent := asInt(w["entity_id"])
		for _, it := range items {
			id := int64(asInt(it["id"]))
			if termMatch(rx, newsItemText(it, 20000)) || (ent != 0 && linked[id][int64(ent)]) {
				hits = append(hits, watchHit{w, it})
				wid, iid = append(wid, int64(asInt(w["id"]))), append(iid, id)
			}
		}
	}
	if len(hits) == 0 {
		return nil, nil
	}
	rs, err = pool.Query(ctx, "INSERT INTO news_watch_hits(watch_id, item_id) SELECT * FROM unnest($1::int[], $2::int[]) "+
		"ON CONFLICT DO NOTHING RETURNING watch_id, item_id", wid, iid)
	if err != nil {
		return nil, err
	}
	fresh := map[[2]int64]bool{}
	for rs.Next() {
		var a, b int64
		rs.Scan(&a, &b)
		fresh[[2]int64{a, b}] = true
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	var out []watchHit
	for k, h := range hits {
		if fresh[[2]int64{wid[k], iid[k]}] {
			out = append(out, h)
		}
	}
	return out, nil
}

// describeHits is news_intel.describe_hits.
func describeHits(hits []watchHit) string {
	var order []string
	by := map[string][]map[string]any{}
	for _, h := range hits {
		t := pyStr(h.W["term"])
		if _, ok := by[t]; !ok {
			order = append(order, t)
		}
		by[t] = append(by[t], h.It)
	}
	lines := make([]string, 0, len(order))
	for _, t := range order {
		its := by[t]
		if len(its) > 12 {
			its = its[:12]
		}
		parts := make([]string, len(its))
		for i, it := range its {
			parts[i] = fmt.Sprintf("%s (item %d)", Trunc(pyStr(it["title"]), 90), asInt(it["id"]))
		}
		lines = append(lines, "- **"+t+"**: "+strings.Join(parts, "; "))
	}
	return strings.Join(lines, "\n")
}

// ── relevance ─────────────────────────────────────────────────────────────────────────────────────────────────

// scoreItems is news_intel.score_items(repo, items): batches of 20, four at a time, each retried on transient
// errors; a batch whose call fails stays unscored (as in Python, where the error is swallowed). The failures
// are returned so the job can report them.
func scoreItems(ctx context.Context, env *Env, items []map[string]any) (int, []string, error) {
	if len(items) == 0 {
		return 0, nil, nil
	}
	ref, err := env.resolve(ctx, "small")
	if err != nil {
		return 0, nil, err
	}
	var (
		mu     sync.Mutex
		scored int
		fails  []string
		hard   error
		wg     sync.WaitGroup
	)
	sem := make(chan struct{}, newsScoreConc)
	for i := 0; i < len(items); i += newsScoreBatch {
		chunk := items[i:min(i+newsScoreBatch, len(items))]
		wg.Add(1)
		go func(chunk []map[string]any) {
			defer wg.Done()
			parts := make([]string, len(chunk))
			for n, it := range chunk {
				body := dbOr(it["summary"])
				if body == "" {
					body = dbOr(it["content"])
				}
				parts[n] = fmt.Sprintf("%d. [%s] %s\n%s", n+1, dbOr(it["feed_title"]), pyStr(it["title"]),
					Trunc(strings.Join(PyFields(body), " "), 500))
			}
			prompt := env.newsScorePrompt() + strings.Join(parts, "\n\n")
			sem <- struct{}{}
			raw, err := retry(ctx, 3, 5, func() (string, error) {
				return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 3000, Kind: "news_score"})
			})
			var rows any
			if err == nil {
				var obj jdict
				if obj, err = jsonObject(raw); err == nil {
					rows = obj.g("scores")
				}
			}
			<-sem
			if err != nil {
				mu.Lock()
				fails = append(fails, pyExc(err))
				mu.Unlock()
				return
			}
			var list []any
			switch x := rows.(type) {
			case []any:
				list = x
			case jdict:
				for _, kv := range x {
					list = append(list, kv.K)
				}
			case string:
				for _, r := range x {
					list = append(list, string(r))
				}
			}
			type upd struct {
				id    int64
				score int
				why   string
			}
			var out []upd
			for _, r := range list {
				d, ok := r.(jdict)
				if !ok { // r.get(...) on a non-dict: AttributeError, which ends score_items in Python
					mu.Lock()
					hard = &PyError{"AttributeError", fmt.Sprintf("'%s' object has no attribute 'get'", pyTypeName(r))}
					mu.Unlock()
					return
				}
				n, ok1 := jInt(d.g("n"))
				s, ok2 := jInt(d.g("score"))
				if !ok1 || !ok2 {
					continue
				}
				if 1 <= n && n <= len(chunk) && 0 <= s && s <= 3 {
					out = append(out, upd{int64(asInt(chunk[n-1]["id"])), s, Trunc(jOrStr(d.g("why")), 200)})
				}
			}
			if len(out) == 0 {
				return
			}
			if env.scoreSink != nil { // ScoreNewsDry: report, don't store
				mu.Lock()
				for _, u := range out {
					env.scoreSink(u.id, u.score, u.why)
				}
				scored += len(out)
				mu.Unlock()
				return
			}
			b := &pgx.Batch{}
			for _, u := range out {
				b.Queue("UPDATE rss_items SET relevance=$2, relevance_why=$3 WHERE id=$1", u.id, u.score, u.why)
			}
			if err := env.Pool.SendBatch(ctx, b).Close(); err != nil {
				mu.Lock()
				hard = err
				mu.Unlock()
				return
			}
			mu.Lock()
			scored += len(out)
			mu.Unlock()
		}(chunk)
	}
	wg.Wait()
	if hard != nil {
		return 0, fails, hard
	}
	return scored, fails, nil
}

func pyTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case string:
		return "str"
	case int64, int:
		return "int"
	case PyFloat:
		return "float"
	case bool:
		return "bool"
	case []any:
		return "list"
	case jdict:
		return "dict"
	}
	return "object"
}

// newsScorePrompt is the relevance prompt of the area: the creature variant with the creatures module, else UAP's.
func (e *Env) newsScorePrompt() string {
	if e.Creatures {
		return newsScorePromptCreatures
	}
	return newsScorePrompt
}

// newsClassifyPrompt is the sighting classification prompt of the area (a creature encounter, or a UAP sighting).
func (e *Env) newsClassifyPrompt() string {
	if e.Creatures {
		return newsClassifyPromptCreatures
	}
	return newsClassifyPrompt
}

// ── sightings classification ──────────────────────────────────────────────────────────────────────────────────

const newsItemCols = "SELECT i.id, i.title, i.summary, i.content, i.link, i.resolved_link, i.published, i.document_id, i.relevance, " +
	"i.sighting_kind, f.title AS feed_title FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id "

// classifyItems is news_sightings.classify(repo, items): batches of 10; items the model didn't answer stay
// unclassified (asked again next time). A failed call raises, as in Python.
func classifyItems(ctx context.Context, env *Env, items []map[string]any) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	ref, err := env.resolve(ctx, "small")
	if err != nil {
		return 0, err
	}
	answered := 0
	for i := 0; i < len(items); i += 10 {
		chunk := items[i:min(i+10, len(items))]
		parts := make([]string, len(chunk))
		for n, it := range chunk {
			body := dbOr(it["content"])
			if body == "" {
				body = dbOr(it["summary"])
			}
			parts[n] = fmt.Sprintf("%d. %s\n%s", n+1, pyStr(it["title"]), Trunc(news.ToText(body), 1500))
		}
		prompt := fmt.Sprintf(env.newsClassifyPrompt(), strings.Join(parts, "\n\n"))
		raw, err := retry(ctx, 3, 10, func() (string, error) {
			return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 8000, Kind: "news_sightings"})
		})
		if err != nil {
			return answered, err
		}
		var ans jdict
		if PyStrip(raw) != "" {
			if o, err := jsonObject(raw); err == nil {
				ans = o
			}
		}
		for n, it := range chunk {
			a, _ := ans.g(fmt.Sprint(n + 1)).(jdict)
			var kv any
			if a != nil {
				kv = a.g("kind")
			}
			kind := ""
			if jTruthy(kv) {
				s, ok := kv.(string)
				if !ok {
					return answered, &PyError{"AttributeError", fmt.Sprintf("'%s' object has no attribute 'strip'", pyTypeName(kv))}
				}
				kind = s
			}
			kind = PyLower(PyStrip(kind))
			if kind != "new" && kind != "retelling" && kind != "none" {
				continue
			}
			if _, err := env.Pool.Exec(ctx, "UPDATE rss_items SET sighting_kind=$2, sighting_why=$3 WHERE id=$1",
				asInt(it["id"]), kind, Trunc(jOrStr(a.g("why")), 300)); err != nil {
				return answered, err
			}
			answered++
		}
	}
	return answered, nil
}

// ── the job ───────────────────────────────────────────────────────────────────────────────────────────────────

type newsOut struct {
	New, Saved, Feeds int
	Errors            [][2]string
	ByFeed            jdict
	Scored, Linked    *int
	Hits              []watchHit
	Sightings         map[string]any
	SightingsError    string
	ScoreErrors       []string
}

func (o *newsOut) raw() map[string]any {
	errs := make([]any, len(o.Errors))
	for i, e := range o.Errors {
		errs[i] = []any{e[0], e[1]}
	}
	hits := make([]any, len(o.Hits))
	for i, h := range o.Hits {
		hits[i] = h
	}
	m := map[string]any{"new": o.New, "saved": o.Saved, "errors": errs, "by_feed": o.ByFeed, "hits": hits,
		"feeds": o.Feeds}
	if o.ByFeed == nil {
		m["by_feed"] = map[string]any{}
	}
	if o.Scored != nil {
		m["scored"], m["linked"] = *o.Scored, *o.Linked
	}
	if o.Sightings != nil {
		m["sightings"] = o.Sightings
	}
	if o.SightingsError != "" {
		m["sightings_error"] = o.SightingsError
	}
	if len(o.ScoreErrors) > 0 {
		m["score_errors"] = o.ScoreErrors
	}
	return m
}

// describe is rss.describe_refresh for this job's result, plus the follow-up job and failed score batches.
func (o *newsOut) describe() string {
	s := fmt.Sprintf("news: %d feed(s) checked, %d new item(s)", o.Feeds, o.New)
	if o.Saved > 0 {
		s += fmt.Sprintf(", %d saved to the library", o.Saved)
	}
	if len(o.ByFeed) > 0 {
		bf := sortedByCountDesc(o.ByFeed)
		if len(bf) > 8 {
			bf = bf[:8]
		}
		parts := make([]string, len(bf))
		for i, kv := range bf {
			parts[i] = kv.K + " " + jStr(kv.V)
		}
		s += " (" + strings.Join(parts, ", ") + ")"
	}
	if o.Scored != nil && o.New > 0 {
		s += fmt.Sprintf("; %d scored, %d entity link(s)", *o.Scored, *o.Linked)
	}
	if len(o.ScoreErrors) > 0 {
		s += fmt.Sprintf("; scoring failed for %d batch(es): %s", len(o.ScoreErrors), Trunc(o.ScoreErrors[0], 80))
	}
	if len(o.Hits) > 0 {
		s += fmt.Sprintf("; %d watchlist match(es)", len(o.Hits))
	}
	if j, ok := o.Sightings["job"].(int64); ok {
		if j > 0 {
			s += fmt.Sprintf("; saving and sighting checks queued as job %d", j)
		} else {
			s += "; saving and sighting checks already queued"
		}
	}
	if o.SightingsError != "" {
		s += "; sightings from news failed: " + Trunc(o.SightingsError, 80)
	}
	if len(o.Errors) > 0 {
		parts := []string{}
		for i, e := range o.Errors {
			if i == 5 {
				break
			}
			parts = append(parts, e[0]+": "+Trunc(e[1], 80))
		}
		s += fmt.Sprintf("; %d failed: ", len(o.Errors)) + strings.Join(parts, "; ")
	}
	return s
}

// NewsProcess runs job news.process with these args ({"new_ids", "auto", "by_feed", "errors", "feeds"}).
func NewsProcess(ctx context.Context, env *Env, rawArgs json.RawMessage, q jobs.Queue) (map[string]any, error) {
	av, _ := pyLoads(string(rawArgs))
	args, _ := av.(jdict)
	out := &newsOut{}
	var newIDs []int64
	if l, ok := args.g("new_ids").([]any); ok {
		for _, x := range l {
			if n, ok := jInt(x); ok {
				newIDs = append(newIDs, int64(n))
			} else {
				return nil, valueError("invalid literal for int() with base 10: %s", jRepr(x))
			}
		}
	}
	out.New = len(newIDs)
	if l, ok := args.g("errors").([]any); ok {
		for _, e := range l {
			if p, ok := e.([]any); ok && len(p) == 2 {
				out.Errors = append(out.Errors, [2]string{jStr(p[0]), jStr(p[1])})
			}
		}
	}
	out.ByFeed, _ = args.g("by_feed").(jdict)
	out.Feeds, _ = jInt(args.g("feeds"))
	var auto []any
	if l, ok := args.g("auto").([]any); ok {
		for _, a := range l {
			if d, ok := a.(jdict); ok && len(asList(d.g("ids"))) > 0 {
				auto = append(auto, d)
			}
		}
	}

	if len(newIDs) > 0 {
		items, err := queryDicts(ctx, env.Pool, "SELECT i.id, i.title, i.summary, i.content, i.link, f.title AS feed_title "+
			"FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id WHERE i.id = ANY($1::int[]) ORDER BY i.id", newIDs)
		if err != nil {
			return nil, err
		}
		scored, fails, err := scoreItems(ctx, env, items)
		if err != nil { // process_items reports it (to nobody) and goes on with links and the watchlist
			scored = 0
			fails = append(fails, pyExc(err))
		}
		out.ScoreErrors = fails
		linked, err := linkItems(ctx, env, items)
		if err != nil {
			return nil, err
		}
		hits, err := matchWatch(ctx, env.Pool, items)
		if err != nil {
			return nil, err
		}
		out.Scored, out.Linked, out.Hits = &scored, &linked, hits
	}
	// Items whose scoring failed (the model was down, rate-limited, or answered nothing) used to stay "Not
	// scored" for good: each run now retries up to 40 from the past week (older than 10 minutes, so the run that
	// fetched them has had its turn).
	if retry, err := queryDicts(ctx, env.Pool, "SELECT i.id, i.title, i.summary, i.content, i.link, f.title AS feed_title "+
		"FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id WHERE i.relevance IS NULL AND i.created_at > now() - interval '7 days' "+
		"AND i.created_at < now() - interval '10 minutes' AND NOT (i.id = ANY(coalesce($1::int[], '{}'))) ORDER BY i.id DESC LIMIT 40",
		newIDs); err == nil && len(retry) > 0 { // coalesce: with no new items the list is NULL, and NOT (id = ANY(NULL)) matches nothing
		if _, fails, err := scoreItems(ctx, env, retry); err != nil {
			out.ScoreErrors = append(out.ScoreErrors, pyExc(err))
		} else {
			out.ScoreErrors = append(out.ScoreErrors, fails...)
		}
	}

	on := true
	var setting *string
	env.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", newsSightingKey).Scan(&setting)
	if (setting != nil && *setting == "off") || env.NoSightings {
		on = false
	}
	sg := map[string]any{}
	if on {
		ask, err := queryDicts(ctx, env.Pool, newsItemCols+"WHERE i.relevance >= $1 AND (i.sighting_kind IS NULL) "+
			"ORDER BY i.published NULLS LAST, i.id", 2)
		if err == nil {
			var n int
			n, err = classifyItems(ctx, env, ask)
			sg["classified"], sg["answered"] = len(ask), n
		}
		if err == nil {
			var waiting int
			err = env.Pool.QueryRow(ctx, "SELECT count(*) FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id "+
				"WHERE i.relevance >= $1 AND i.sighting_kind IN ('new','retelling') AND i.sightings_at IS NULL", 2).Scan(&waiting)
			sg["waiting"] = waiting
		}
		if err != nil {
			out.SightingsError = pyExc(err)
		}
	}
	if len(auto) > 0 || (on && asInt64(sg["waiting"]) > 0) {
		jargs := map[string]any{"auto": auto, "limit": newsPerRefresh}
		if auto == nil {
			jargs["auto"] = []any{}
		}
		id, err := q.Enqueue(ctx, "news.sightings", jargs, "news.process", true)
		if err != nil {
			return nil, err
		}
		sg["job"] = id
		if len(auto) > 0 {
			sg["auto"] = len(auto)
		}
	}
	if len(sg) > 0 {
		out.Sightings = sg
	}
	res := map[string]any{"summary": out.describe()}
	if len(out.Hits) > 0 {
		res["watchlist"] = describeHits(out.Hits)
	}
	res["raw"] = jsonRound(out.raw())
	return res, nil
}

func asList(v any) []any { l, _ := v.([]any); return l }

func asInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	}
	return 0
}

// linkItems is news_intel.link_items: link items to the graph entities named in them; returns the links made.
func linkItems(ctx context.Context, env *Env, items []map[string]any) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	ix, err := loadNewsIndex(ctx, env.Pool, env.DSN, false)
	if err != nil {
		return 0, err
	}
	var is, es []int64
	for _, it := range items {
		found := findEntities(newsItemText(it, 20000), ix)
		ids := make([]int64, 0, len(found))
		for e := range found {
			ids = append(ids, e)
		}
		sort.Slice(ids, func(a, b int) bool { return ids[a] < ids[b] })
		for _, e := range ids {
			is, es = append(is, int64(asInt(it["id"]))), append(es, e)
		}
	}
	if len(is) == 0 {
		return 0, nil
	}
	// entities merged away since the index was built are skipped
	if _, err := env.Pool.Exec(ctx, "INSERT INTO rss_item_entities(item_id, entity_id) SELECT x.i, x.e FROM "+
		"unnest($1::int[], $2::int[]) AS x(i, e) JOIN entities en ON en.id = x.e ON CONFLICT DO NOTHING", is, es); err != nil {
		return 0, err
	}
	return len(is), nil
}

var _ Completer = (*llm.Client)(nil)

// NewsScore is one item's score from ScoreNewsDry.
type NewsScore struct {
	ID    int64
	Score int
	Why   string
}

// ScoreNewsDry scores these items exactly as news.process would (same prompt, model alias "small", options and
// parsing) but stores nothing: for comparing the Go scoring with the scores Python stored. Usage is recorded
// only if the client records it.
func ScoreNewsDry(ctx context.Context, pool *pgxpool.Pool, client Completer, ids []int64) ([]NewsScore, []string, error) {
	items, err := queryDicts(ctx, pool, "SELECT i.id, i.title, i.summary, i.content, i.link, f.title AS feed_title "+
		"FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id WHERE i.id = ANY($1::int[]) ORDER BY i.id", ids)
	if err != nil {
		return nil, nil, err
	}
	var out []NewsScore
	env := &Env{Pool: pool, LLM: client, scoreSink: func(id int64, s int, why string) { out = append(out, NewsScore{id, s, why}) }}
	_, fails, err := scoreItems(ctx, env, items)
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, fails, err
}
