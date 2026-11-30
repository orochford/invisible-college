package clijobs

// Sighting extraction (dixie/sightings.py extract_sightings / extract_document, cli job_sightings; --export,
// --stats and --reprocess are in sightingsmore.go): a collection's documents page by page, two pages per
// model call, one row per reported sighting with its quote located on the page (exact, then fuzzy). Documents
// are marked done in meta.sightings, so a re-run continues where it stopped; documents with failed calls are
// redone. The prompt is copied verbatim.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/dossierchat"
	"dixie/internal/llm"
)

func init() {
	register(&Command{
		Name: "sightings",
		Opts: []Opt{Str("--collection", nil).S("-c"), Int("--concurrency", 6), Bool("--redo"), Str("--model", nil),
			Str("--fallback", nil), Str("--export", nil), Str("--reprocess", nil), Bool("--reread"),
			Str("--stats", nil).OneOf("year", "decade", "country", "region", "shape", "color", "witness_kind", "sensor",
				"outcome", "explanation", "collection", "document")},
		Run: runSightings,
	})
}

var (
	sgFields = []string{"case_ref", "date", "year", "time_of_day", "location", "region", "country", "duration",
		"object_count", "shape", "color", "witnesses", "witness_kind", "sensors", "behavior", "outcome", "explanation",
		"summary", "quote"}
	sgOutcomes = []string{"unresolved", "resolved", "insufficient data", "under analysis", "hoax", "unknown"}
	sgSensors  = []string{"visual", "radar", "flir", "infrared", "camera", "video", "satellite", "sonar", "ground sensor",
		"electronic", "photo"}
	sgWitnessKinds = []string{"military pilot", "military aircrew", "military ground", "police", "civilian pilot",
		"airline crew", "civilian", "scientist", "government official", "intelligence officer", "astronaut",
		"sensor only", "unknown"}
)

const (
	glmFast = "huggingface/baseten/zai-org/GLM-5.3-Flash" // sightings.GLM_FAST
	glmSlow = "huggingface/novita/zai-org/GLM-5.3-Flash"  // sightings.GLM_SLOW
)

const sightingsPrompt = `You are building a database of UAP/UFO sightings from source documents (government records and books).

List every DISTINCT sighting or incident that the text REPORTS: someone saw, detected or recorded something
at a time and place. Skip general discussion, policy, theories, and passing references with no details.
If the same incident appears on several pages here, list it once.

For each sighting return these keys (null when the text does not say; never guess, never use outside knowledge):
- case_ref: case/report/serial number if given
- date: as precise as the text allows, ISO style (YYYY, YYYY-MM or YYYY-MM-DD)
- time_of_day: e.g. "21:30", "dusk", "night"
- location: the place as written (base, town, sea area, coordinates)
- region: state/province or sea/ocean region
- country: modern country name in English ("United States", "Iraq"); for open sea use the nearest sea name
- duration: as written
- object_count: number of objects
- shape, color: as described
- witnesses: who saw it, briefly ("two F-16 pilots", "farmer and his wife")
- witness_kind: one of {kinds}
- sensors: list from {sensors}
- behavior: what it did, briefly (hovered, accelerated, split, followed the aircraft)
- outcome: one of {outcomes} (resolved = an explanation was found)
- explanation: if resolved or explained: balloon, birds, aircraft, satellite, starlink, planet, star, meteor,
  drone, debris, lantern, reflection, sensor artifact, other (say what)
- summary: one sentence
- page: the [page N] label it is on
- quote: 10-40 words copied EXACTLY from the text that describe it

Return ONLY JSON: {"sightings": [ ... ]}  (an empty list when there are none)

TEXT:
{text}`

var (
	sgYearRe   = regexp.MustCompile(`\b(1[6-9]\d\d|20\d\d)\b`)
	sgSplitRe  = regexp.MustCompile(`[,/;]| and `)
	sgNotAlnum = regexp.MustCompile(`[^a-z0-9]`)
	sgJunk     = map[string]bool{"null": true, "none": true, "n/a": true, "unknown": true, "not stated": true, "not given": true}
	sgSensorAs = map[string]string{"flir": "flir", "ir": "infrared", "eo/ir": "infrared", "eyes": "visual", "eye": "visual",
		"naked eye": "visual", "photograph": "photo", "photos": "photo", "film": "camera"}
)

// sgClean is sightings._clean: None for empty or "unknown"-like values, lists joined, whitespace squeezed,
// at most 400 characters.
func sgClean(v any) *string {
	if v == nil {
		return nil
	}
	s := ""
	if l, ok := v.([]any); ok {
		var parts []string
		for _, x := range l {
			if jTruthy(x) {
				parts = append(parts, jStr(x))
			}
		}
		s = strings.Join(parts, ", ")
	} else {
		s = jStr(v)
	}
	s = strings.Trim(strings.Join(PyFields(s), " "), " .;")
	if s == "" || sgJunk[PyLower(s)] {
		return nil
	}
	s = Trunc(s, 400)
	return &s
}

// sgSensorList is sightings._sensors.
func sgSensorList(v any) []string {
	var items []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			items = append(items, jStr(x))
		}
	} else {
		items = sgSplitRe.Split(jOrStr(v), -1)
	}
	out := []string{}
	for _, x := range items {
		x = PyLower(PyStrip(x))
		if x == "" {
			continue
		}
		if m, ok := sgSensorAs[x]; ok {
			x = m
		}
		if !contains(out, x) {
			out = append(out, x)
		}
	}
	if len(out) > 6 {
		out = out[:6]
	}
	return out
}

// sgOutcome is sightings._outcome.
func sgOutcome(v any) *string {
	c := sgClean(v)
	if c == nil {
		return nil
	}
	s := PyLower(*c)
	for _, o := range sgOutcomes {
		if strings.HasPrefix(s, o) || strings.Contains(s, o) {
			return &o
		}
	}
	for _, p := range []string{"explained", "identified", "solved"} {
		if strings.HasPrefix(s, p) {
			r := "resolved"
			return &r
		}
	}
	s = Trunc(s, 40)
	return &s
}

func sgYear(date *string) *int {
	if date == nil {
		return nil
	}
	if m := sgYearRe.FindStringSubmatch(*date); m != nil {
		n, _ := pyInt(m[1])
		return &n
	}
	return nil
}

// sgRow is one sightings row as extract_document builds it.
type sgRow struct {
	vals         map[string]*string // the text fields
	Sensors      []string
	Model        string
	Year         *int
	PageIdx      *int
	QuoteLocated bool
}

type sgPage struct {
	idx   int
	label string
	piece string
}

// sgUnits is sightings._units: groups of up to perCall pages (and maxChars), near-empty pages skipped.
func sgUnits(pages []docPage, perCall, maxChars int) [][]sgPage {
	var out [][]sgPage
	var group []sgPage
	size := 0
	for _, p := range pages {
		t := PyStrip(p.Text)
		if runeLen(t) < 120 {
			continue
		}
		lab := p.Label
		if lab == "" {
			lab = fmt.Sprint(p.Idx + 1)
		}
		piece := "[page " + lab + "]\n" + Trunc(t, maxChars)
		if len(group) > 0 && (len(group) >= perCall || size+runeLen(piece) > maxChars) {
			out = append(out, group)
			group, size = nil, 0
		}
		group = append(group, sgPage{p.Idx, p.Label, piece})
		size += runeLen(piece)
	}
	if len(group) > 0 {
		out = append(out, group)
	}
	return out
}

// sgPageFor is sightings._page_for.
func sgPageFor(label any, group []sgPage) *int {
	s := PyStrip(jOrStr(label))
	for _, g := range group {
		if s != "" && (s == g.label || s == fmt.Sprint(g.idx+1)) {
			i := g.idx
			return &i
		}
	}
	if len(group) == 1 {
		i := group[0].idx
		return &i
	}
	return nil
}

// salvageRows is sightings.salvage_rows: the complete {...} objects of a reply cut off mid-list.
func salvageRows(raw string) []jdict {
	r := []rune(raw)
	i := strings.Index(raw, "[")
	from := 0
	if i >= 0 {
		from = runeLen(raw[:i]) + 1
	}
	var out []jdict
	depth, start := 0, -1
	inStr, esc := false, false
	for j := from; j < len(r); j++ {
		ch := r[j]
		if inStr {
			esc = ch == '\\' && !esc
			if ch == '"' && !esc {
				inStr = false
			}
			continue
		}
		switch {
		case ch == '"':
			inStr, esc = true, false
		case ch == '{':
			depth++
			if depth == 1 {
				start = j
			}
		case ch == '}' && depth > 0:
			depth--
			if depth == 0 && start >= 0 {
				if v, err := pyLoads(string(r[start : j+1])); err == nil {
					if d, ok := v.(jdict); ok {
						out = append(out, d)
					}
				}
			}
		}
	}
	return out
}

// fuzzyLocate is sightings.fuzzy_locate: the page window that best matches the quote (longest common run,
// then the window around it), if at least 60% alike.
func fuzzyLocate(pages []docPage, quote string) (int, int, int, bool) {
	q := []rune(PyLower(strings.Join(PyFields(quote), " ")))
	if len(q) < 20 {
		return 0, 0, 0, false
	}
	found := false
	var bRatio float64
	var bIdx, bStart, bEnd int
	for _, p := range pages {
		low := []rune(PyLower(p.Text))
		m := newSeqMatcher(low, q, false).findLongestMatch(0, len(low), 0, len(q))
		if m.size < 12 {
			continue
		}
		start := max(0, m.a-m.b)
		end := min(runeLen(p.Text), start+int(float64(len(q))*1.15))
		window := []rune(strings.Join(PyFields(string(low[min(start, len(low)):min(end, len(low))])), " "))
		ratio := newSeqMatcher(window, q, false).ratio()
		if ratio >= 0.6 && (!found || ratio > bRatio) {
			found, bRatio, bIdx, bStart, bEnd = true, ratio, p.Idx, start, end
		}
	}
	return bIdx, bStart, bEnd, found
}

func strPtrEq(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func place(s *string, n int) string {
	return Trunc(sgNotAlnum.ReplaceAllString(PyLower(strp(s)), ""), n)
}

// sgDedupe is sightings._dedupe: one row per incident within a document (same case number, or the same date
// and place), gaps filled from the twin.
func sgDedupe(rows []*sgRow) []*sgRow { return sgDedupeBy(rows, sgRowOrder) }

// sgDedupeBy is sgDedupe with the row's key order (the creature-report variant has more keys).
func sgDedupeBy(rows []*sgRow, order []string) []*sgRow {
	var out []*sgRow
	for _, r := range rows {
		keyPlace := place(r.vals["location"], 30)
		var twin *sgRow
		for _, o := range out {
			if c := r.vals["case_ref"]; c != nil && *c != "" && strPtrEq(c, o.vals["case_ref"]) {
				twin = o
			} else if d := r.vals["date"]; d != nil && *d != "" && strPtrEq(d, o.vals["date"]) && keyPlace != "" &&
				Trunc(keyPlace, 8) == place(o.vals["location"], 8) {
				twin = o
			}
			if twin != nil {
				break
			}
		}
		if twin == nil {
			out = append(out, r)
			continue
		}
		// r.items() in its insertion order; twin.get(k) in (None, "", False) (0 == False) and v not in (None, "")
		for _, k := range order {
			switch k {
			case "sensors":
				merged := append([]string{}, twin.Sensors...)
				for _, s := range r.Sensors {
					if !contains(merged, s) {
						merged = append(merged, s)
					}
				}
				twin.Sensors = merged
			case "model":
				if twin.Model == "" && r.Model != "" {
					twin.Model = r.Model
				}
			case "year":
				if twin.Year == nil && r.Year != nil {
					twin.Year = r.Year
				}
			case "page_idx":
				if (twin.PageIdx == nil || *twin.PageIdx == 0) && r.PageIdx != nil {
					twin.PageIdx = r.PageIdx
				}
			case "quote_located":
				if !twin.QuoteLocated {
					twin.QuoteLocated = r.QuoteLocated
				}
			default:
				if t := twin.vals[k]; (t == nil || *t == "") && r.vals[k] != nil && *r.vals[k] != "" {
					twin.vals[k] = r.vals[k]
				}
			}
		}
	}
	return out
}

// sgRowOrder is the key order of a row dict in extract_document.
var sgRowOrder = []string{"case_ref", "date", "time_of_day", "location", "region", "country", "duration", "object_count",
	"shape", "color", "witnesses", "witness_kind", "behavior", "outcome", "explanation", "summary", "quote", "sensors",
	"model", "year", "page_idx", "quote_located"}

type sgExtractor struct {
	e        *Env
	ref      llm.ModelRef
	fallback *llm.ModelRef
	calls    chan struct{}
	mu       sync.Mutex
	nCalls   int
	errors   []string
	cr       *crVariant // the creature-report variant (an area with the creatures module), nil for UAP
}

// prompt is the extraction prompt for these pages: the UAP prompt, or the creature-report one.
func (x *sgExtractor) prompt(texts []string) string {
	if x.cr != nil {
		return x.cr.prompt(texts)
	}
	prompt := strings.NewReplacer("{kinds}", strings.Join(sgWitnessKinds, ", "), "{sensors}", strings.Join(sgSensors, ", "),
		"{outcomes}", strings.Join(sgOutcomes, ", ")).Replace(sightingsPrompt)
	return strings.Replace(prompt, "{text}", strings.Join(texts, "\n\n"), 1)
}

func (x *sgExtractor) order() []string {
	if x.cr != nil {
		return x.cr.order()
	}
	return sgRowOrder
}

func (x *sgExtractor) call(ctx context.Context, ref llm.ModelRef, prompt string, maxTokens int) (string, error) {
	x.calls <- struct{}{}
	defer func() { <-x.calls }()
	res, err := x.e.model().Complete(ctx, ref, []llm.Message{llm.User(prompt)}, llm.Options{Temperature: llm.Temp(0.1),
		MaxTokens: maxTokens, Meta: llm.Meta{Kind: "sightings"}})
	if err == nil {
		x.mu.Lock()
		x.nCalls++
		x.mu.Unlock()
	}
	return res.Text, err
}

func sgParse(raw string) ([]any, bool) {
	if d, err := jsonObject(raw); err == nil {
		v := d.g("sightings")
		if !jTruthy(v) {
			return []any{}, true
		}
		if l, ok := v.([]any); ok {
			return l, true
		}
		items, _ := pyIter(v)
		return items, true
	}
	rows := salvageRows(raw)
	if len(rows) == 0 {
		return nil, false
	}
	out := make([]any, len(rows))
	for i, r := range rows {
		out[i] = r
	}
	return out, true
}

// ask is extract_document's ask: retries, keeps the rows of a cut-off reply, splits the group in half when a
// reply can't be read, and asks the fallback model for a single page the main one keeps failing on.
func (x *sgExtractor) ask(ctx context.Context, group []sgPage, split bool) ([]any, bool) {
	texts := make([]string, len(group))
	for i, g := range group {
		texts[i] = g.piece
	}
	prompt := x.prompt(texts)
	last := ""
	for attempt := 0; attempt < 3; attempt++ {
		started := time.Now()
		raw, err := x.call(ctx, x.ref, prompt, 12000)
		if err != nil { // 502/504/429 from the router, timeouts
			last = excName(err)
			if time.Since(started) > 90*time.Second && len(group) > 1 {
				break // the router's 120 s limit: a smaller piece will fit
			}
			sleepScaled(ctx, float64(int(5)<<attempt))
			continue
		}
		if rows, ok := sgParse(raw); ok {
			return rows, true
		}
		last = "unreadable reply"
		break
	}
	if split && len(group) > 1 {
		half := len(group) / 2
		a, okA := x.ask(ctx, group[:half], len(group) > 2)
		b, okB := x.ask(ctx, group[half:], len(group) > 2)
		if okA || okB {
			return append(append([]any{}, a...), b...), true
		}
	}
	if x.fallback != nil && len(group) == 1 {
		raw, err := x.call(ctx, *x.fallback, prompt, 6000)
		if err == nil {
			rows, _ := sgParse(raw)
			return x.markModel(rows), true
		}
		last = last + "; fallback " + excName(err)
	}
	x.mu.Lock()
	x.errors = append(x.errors, fmt.Sprintf("pages %s-%s: %s", group[0].label, group[len(group)-1].label, last))
	x.mu.Unlock()
	return nil, false
}

// markModel is r["_model"] = fallback_ref.label on the fallback's rows.
func (x *sgExtractor) markModel(rows []any) []any {
	out := make([]any, len(rows))
	for i, r := range rows {
		if d, ok := r.(jdict); ok {
			out[i] = append(append(jdict{}, d...), jkv{"_model", x.fallback.Label()})
		} else {
			out[i] = r
		}
	}
	return out
}

func sleepScaled(ctx context.Context, secs float64) {
	d := time.Duration(secs * retryScale * float64(time.Second))
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// extractDocument is sightings.extract_document: (rows, calls, errors). With onlyPages (nil: the whole
// document), just those pages are read and just the rows that came from them replaced.
func (e *Env) extractDocument(ctx context.Context, docID int64, model, fallback string, calls chan struct{},
	onlyPages map[int]bool) (int, int, []string, error) {
	// the researcher's own records hold sightings entered by hand: nothing to extract, and nothing to replace
	var manual bool
	if err := e.Pool.QueryRow(ctx, "SELECT source = $2 FROM documents WHERE id=$1", docID, dossierchat.ManualSource).Scan(&manual); err == nil && manual {
		return 0, 0, nil, nil
	}
	pages, err := e.getPages(ctx, docID)
	if err != nil {
		return 0, 0, nil, err
	}
	ref, err := e.resolve(ctx, model)
	if err != nil {
		return 0, 0, nil, err
	}
	x := &sgExtractor{e: e, ref: ref, calls: calls}
	if e.Creatures {
		if x.cr, err = e.creatureVariant(ctx); err != nil {
			return 0, 0, nil, err
		}
	}
	if fallback != "" && fallback != model {
		if fr, err := e.resolve(ctx, fallback); err == nil {
			x.fallback = &fr
		}
	}
	if x.calls == nil {
		x.calls = make(chan struct{}, 1)
	}
	read := pages
	if onlyPages != nil {
		read = nil
		for _, p := range pages {
			if onlyPages[p.Idx] {
				read = append(read, p)
			}
		}
	}
	groups := sgUnits(read, 2, 7000)
	results := make([][]*sgRow, len(groups))
	var wg sync.WaitGroup
	for gi, group := range groups {
		wg.Add(1)
		go func(gi int, group []sgPage) {
			defer wg.Done()
			rows, ok := x.ask(ctx, group, true)
			if !ok {
				return
			}
			inGroup := map[int]bool{}
			for _, g := range group {
				inGroup[g.idx] = true
			}
			var sub []docPage
			for _, p := range pages {
				if inGroup[p.Idx] {
					sub = append(sub, p)
				}
			}
			for _, sv := range rows {
				s, ok := sv.(jdict)
				if !ok {
					continue
				}
				r := &sgRow{vals: map[string]*string{}}
				for _, k := range sgFields {
					if k != "sensors" && k != "year" {
						r.vals[k] = sgClean(s.g(k))
					}
				}
				r.Sensors = sgSensorList(s.g("sensors"))
				r.Model = ref.Label()
				if m := jOrStr(s.g("_model")); m != "" {
					r.Model = m
				}
				r.vals["outcome"] = sgOutcome(s.g("outcome"))
				if x.cr != nil {
					x.cr.fill(r, s)
				}
				r.Year = sgYear(r.vals["date"])
				pageIdx := sgPageFor(s.g("page"), group)
				quote := strp(r.vals["quote"])
				located := false
				if quote != "" {
					idx, a, b, ok := locateQuote(sub, quote, pageIdx)
					if !ok {
						idx, a, b, ok = fuzzyLocate(sub, quote)
					}
					if ok {
						located = true
						i := idx
						pageIdx = &i
						for _, p := range sub {
							if p.Idx == idx {
								q := runeSlice(p.Text, a, b)
								r.vals["quote"] = &q
								break
							}
						}
					}
				}
				if pageIdx == nil && onlyPages != nil {
					i := group[0].idx // so a later reprocess of these pages replaces it
					pageIdx = &i
				}
				r.PageIdx = pageIdx
				r.QuoteLocated = located
				if strp(r.vals["summary"]) != "" || strp(r.vals["location"]) != "" || strp(r.vals["date"]) != "" {
					results[gi] = append(results[gi], r)
				}
			}
		}(gi, group)
	}
	wg.Wait()
	var found []*sgRow
	for _, rs := range results {
		found = append(found, rs...)
	}
	found = sgDedupeBy(found, x.order())
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return 0, 0, nil, err
	}
	defer tx.Rollback(ctx)
	var window []int
	if onlyPages != nil {
		window = sortedInts(onlyPages)
	}
	// creature links made by hand or by an agent outlive the rows they point at (sightings_links.go)
	kept, err := snapshotLinks(ctx, tx, docID, window)
	if err != nil {
		return 0, 0, nil, err
	}
	if onlyPages == nil {
		if _, err := tx.Exec(ctx, "DELETE FROM sightings WHERE document_id=$1 AND origin IS DISTINCT FROM 'manual'", docID); err != nil {
			return 0, 0, nil, err
		}
	} else {
		if _, err := tx.Exec(ctx, "DELETE FROM sightings WHERE document_id=$1 AND page_idx = ANY($2::int[]) AND origin IS DISTINCT FROM 'manual'", docID, window); err != nil {
			return 0, 0, nil, err
		}
		var keep []*sgRow
		for _, r := range found {
			if r.PageIdx == nil || onlyPages[*r.PageIdx] {
				keep = append(keep, r)
			}
		}
		found = keep
	}
	for _, r := range found {
		v := r.vals
		st := sgStored{PageIdx: r.PageIdx, CaseRef: v["case_ref"], Date: v["date"], Year: r.Year,
			TimeOfDay: v["time_of_day"], Location: v["location"], Region: v["region"], Country: v["country"],
			Duration: v["duration"], ObjectCount: v["object_count"], Shape: v["shape"], Color: v["color"],
			Witnesses: v["witnesses"], WitnessKind: v["witness_kind"], Sensors: r.Sensors, Behavior: v["behavior"],
			Outcome: v["outcome"], Explanation: v["explanation"], Summary: v["summary"], Quote: v["quote"],
			QuoteLocated: r.QuoteLocated, Model: nullStrPtr(r.Model)}
		if x.cr != nil {
			err = x.cr.insert(ctx, tx, docID, r, st)
		} else {
			err = sgInsert(ctx, tx, docID, st)
		}
		if err != nil {
			return 0, 0, nil, err
		}
	}
	if err := kept.restore(ctx, tx, docID, window); err != nil {
		return 0, 0, nil, err
	}
	var mark jdict
	if onlyPages == nil {
		mark = jdict{{"sightings", jdict{{"at", pyIsoUTCNow()}, {"rows", len(found)}, {"calls", x.nCalls}, {"model", ref.Label()},
			{"errors", len(x.errors)}}}}
	} else {
		var prevText string
		if err := tx.QueryRow(ctx, "SELECT coalesce(meta->'sightings','{}')::text FROM documents WHERE id=$1", docID).Scan(&prevText); err != nil &&
			!errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, nil, err
		}
		if prevText == "" {
			prevText = "{}"
		}
		pv, _ := pyLoads(prevText)
		prev, _ := pv.(jdict)
		var n int64
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM sightings WHERE document_id=$1", docID).Scan(&n); err != nil {
			return 0, 0, nil, err
		}
		prev = prev.set("rows", n)
		pagesOut := make([]any, len(window))
		for i, w := range window {
			pagesOut[i] = w + 1
		}
		entry := jdict{{"at", pyIsoUTCNow()}, {"pages", pagesOut}, {"rows", len(found)}, {"model", ref.Label()},
			{"errors", len(x.errors)}}
		list, _ := prev.g("reprocessed").([]any)
		prev = prev.set("reprocessed", append(list, entry))
		mark = jdict{{"sightings", prev}}
	}
	mj, _ := mark.MarshalJSON()
	if _, err := tx.Exec(ctx, "UPDATE documents SET meta = meta || $2::jsonb WHERE id=$1", docID, string(mj)); err != nil {
		return 0, 0, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, nil, err
	}
	return len(found), x.nCalls, x.errors, nil
}

// extractSightings is sightings.extract_sightings: every document of the collection not done yet (or with
// failed calls), concurrency model calls at a time across documents.
func (e *Env) extractSightings(ctx context.Context, c *collection, model string, concurrency int, redo bool,
	fallback string) (jdict, error) {
	docs, err := e.collectionDocs(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	var todo []collDoc
	for _, d := range docs {
		m := metaAt(d.Meta, "sightings")
		if redo || !pyTruthy(m["at"]) || pyTruthy(m["errors"]) {
			todo = append(todo, d)
		}
	}
	calls := make(chan struct{}, max(1, concurrency))
	docSem := make(chan struct{}, max(2, concurrency/2))
	var mu sync.Mutex
	counts := map[string]int{"documents": len(todo), "skipped": len(docs) - len(todo)}
	var wg sync.WaitGroup
	for _, d := range todo {
		wg.Add(1)
		go func(d collDoc) {
			defer wg.Done()
			if e.Stopped() {
				return
			}
			docSem <- struct{}{}
			n, k, errs, err := e.extractDocument(ctx, d.ID, model, fallback, calls, nil)
			<-docSem
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				counts["errors"]++
				e.Sayf("doc %d %s: failed: %s", d.ID, Trunc(d.Title, 50), pyExcText(err))
				return
			}
			counts["rows"] += n
			counts["calls"] += k
			counts["errors"] += len(errs)
			counts["done"]++
			line := fmt.Sprintf("[%d/%d] doc %d %s: %d sighting(s)", counts["done"], len(todo), d.ID, Trunc(d.Title, 50), n)
			if len(errs) > 0 {
				line += fmt.Sprintf(", %d call(s) failed", len(errs))
			}
			e.Say(line)
		}(d)
	}
	wg.Wait()
	return jdict{{"documents", counts["documents"]}, {"skipped", counts["skipped"]}, {"rows", counts["rows"]},
		{"calls", counts["calls"]}, {"errors", counts["errors"]}, {"done", counts["done"]}}, nil
}

func runSightings(ctx context.Context, env *Env, a Args) (any, error) {
	if res, ok, err := sightingsOtherModes(ctx, env, a); ok {
		return res, err
	}
	if !a.Has("collection") {
		return nil, valueError("--collection is required to extract (bare `sightings` in chat shows a summary)")
	}
	c, err := env.getCollection(ctx, a.Str("collection"))
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, valueError("no collection '%s'", a.Str("collection"))
	}
	model := a.Str("model")
	if model == "" {
		model = "role:extraction"
	}
	res, err := env.extractSightings(ctx, c, model, a.Int("concurrency"), a.Bool("redo"), a.Str("fallback"))
	if err != nil {
		return nil, err
	}
	env.Sayf("sightings: %d row(s) from %d document(s), %d already done, %d model call(s), %d error(s)",
		res.g("rows"), res.g("done"), res.g("skipped"), res.g("calls"), res.g("errors"))
	return res, nil
}
