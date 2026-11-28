package clijobs

// events --review: events.review_near_misses. Event pairs on the same full date that look related (within
// 150 km, or sharing a distinctive place word) and were not reviewed yet go to the 'small' model in batches of
// 15 (six at a time); its decisions are stored in event_reviews and the events are rebuilt with the confirmed
// joins. A batch whose call or reply fails is counted (failed_batches) and its pairs stay unreviewed, as in
// Python.

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
)

const eventsReviewPrompt = `Each numbered item is a pair of UFO/UAP sighting reports from different documents, on the same date.
Decide for each pair whether both describe THE SAME INCIDENT: the same observation by the same witness(es), or one
event seen from nearby places at the same time (for example one fireball seen across a region).

Answer SAME only when the places and descriptions clearly match one incident. Answer different when they are:
- separate sightings in the same wave or the same city on that day (different witnesses, times or objects);
- the same place but clearly different times or different objects;
- too vague to tell.

%s

Reply with JSON only: {"same": [numbers of the pairs that are the same incident]}`

var (
	eventsGeneric = setOf("near", "over", "from", "miles", "mile", "north", "south", "east", "west", "northeast", "northwest",
		"southeast", "southwest", "county", "city", "town", "lake", "river", "mountain", "mountains", "area",
		"state", "states", "united", "field", "base", "force", "army", "naval", "station", "airport", "park",
		"road", "highway", "route", "valley", "beach", "island", "point", "home", "farm", "ranch", "vicinity",
		"about", "approximately", "outside", "between", "along", "above", "unknown", "unnamed", "several")
	eventsWordRe  = regexp.MustCompile(`[a-z]{4,}`)
	eventsThinkRe = regexp.MustCompile(`<think>[\s\S]*?</think>`)
	// reviewBatch / reviewConc are review_near_misses' batch and concurrency
	reviewBatch = 15
	reviewConc  = 6
)

type nearEvent struct {
	id, rep        int64
	date           string
	lat, lon       *float64
	country        *string
	docs           []int64
	places, sums   []*string
	tok            map[string]bool
}

type nearPair struct {
	a, b *nearEvent
	why  string
	km   float64
}

func placeTokens(place *string) []string {
	var out []string
	for _, w := range eventsWordRe.FindAllString(PyLower(cleanPlace(strp(place))), -1) {
		if !eventsGeneric[w] {
			out = append(out, w)
		}
	}
	return out
}

// nearMissPairs is events.near_miss_pairs: closest first, at most maxPairs.
func nearMissPairs(ctx context.Context, env *Env, maxPairs int) ([]nearPair, error) {
	rs, err := env.Pool.Query(ctx, "SELECT e.id, e.date, e.lat, e.lon, e.country, min(s.id) AS rep, array_agg(DISTINCT s.document_id) docs, "+
		"array_agg(s.location) places, array_agg(left(s.summary, 220)) sums, array_agg(s.id) ids "+
		"FROM events e JOIN event_sightings es ON es.event_id=e.id JOIN sightings s ON s.id=es.sighting_id "+
		"WHERE e.date ~ '^\\d{4}-\\d{2}-\\d{2}$' GROUP BY e.id")
	if err != nil {
		return nil, err
	}
	var evs []*nearEvent
	for rs.Next() {
		e := &nearEvent{}
		var ids []int64
		var docs []*int64
		if err := rs.Scan(&e.id, &e.date, &e.lat, &e.lon, &e.country, &e.rep, &docs, &e.places, &e.sums, &ids); err != nil {
			rs.Close()
			return nil, err
		}
		for _, d := range docs {
			if d != nil {
				e.docs = append(e.docs, *d)
			} else {
				e.docs = append(e.docs, -1) // None
			}
		}
		evs = append(evs, e)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	done := map[[2]int64]bool{}
	rs, err = env.Pool.Query(ctx, "SELECT a, b FROM event_reviews")
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var a, b int64
		rs.Scan(&a, &b)
		done[[2]int64{a, b}] = true
	}
	rs.Close()
	var days []string
	byDay := map[string][]*nearEvent{}
	for _, e := range evs {
		e.tok = map[string]bool{}
		for _, p := range e.places {
			for _, w := range placeTokens(p) {
				e.tok[w] = true
			}
		}
		if _, ok := byDay[e.date]; !ok {
			days = append(days, e.date)
		}
		byDay[e.date] = append(byDay[e.date], e)
	}
	sameDocs := func(a, b []int64) bool {
		sa, sb := map[int64]bool{}, map[int64]bool{}
		for _, x := range a {
			sa[x] = true
		}
		for _, x := range b {
			sb[x] = true
		}
		if len(sa) != len(sb) {
			return false
		}
		for x := range sa {
			if !sb[x] {
				return false
			}
		}
		return true
	}
	var out []nearPair
	for _, day := range days {
		es := byDay[day]
		for i, a := range es {
			for _, b := range es[i+1:] {
				if sameDocs(a.docs, b.docs) && len(a.docs) == 1 {
					continue // two rows of one document were already kept apart by extraction
				}
				if a.country != nil && *a.country != "" && b.country != nil && *b.country != "" && PyLower(*a.country) != PyLower(*b.country) {
					continue
				}
				key := [2]int64{min(a.rep, b.rep), max(a.rep, b.rep)}
				if done[key] {
					continue
				}
				var km *float64
				if a.lat != nil && b.lat != nil {
					k := kmBetween(*a.lat, *a.lon, *b.lat, *b.lon)
					km = &k
				}
				var shared []string
				for w := range a.tok {
					if b.tok[w] {
						shared = append(shared, w)
					}
				}
				sort.Strings(shared)
				if (km != nil && *km <= 150) || len(shared) > 0 {
					why := ""
					if km != nil {
						why = fmt.Sprintf("%.0f km apart", *km)
					}
					if len(shared) > 0 {
						if km != nil {
							why += "; "
						}
						why += "both mention " + strings.Join(shared[:min(3, len(shared))], ", ")
					}
					d := 999.0
					if km != nil {
						d = *km
					}
					out = append(out, nearPair{a, b, why, d})
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].km < out[j].km })
	if len(out) > maxPairs {
		out = out[:max(0, maxPairs)]
	}
	return out, nil
}

// describeEvent is events._describe.
func describeEvent(e *nearEvent) string {
	uniq := func(xs []*string) []string {
		seen := map[string]bool{}
		var out []string
		for _, x := range xs {
			if x != nil && *x != "" && !seen[*x] {
				seen[*x] = true
				out = append(out, *x)
			}
		}
		return out
	}
	places := Trunc(strings.Join(uniq(e.places), "; "), 200)
	if places == "" {
		places = "place not stated"
	}
	return places + " — " + Trunc(strings.Join(uniq(e.sums), " / "), 420)
}

// reviewSame parses the reply as review_near_misses does: think blocks removed, the outer {...}, its "same"
// list as integers; ok=false where Python's parse fails (the batch counts as failed).
func reviewSame(raw string) (map[int]bool, bool) {
	m := objRe.FindString(eventsThinkRe.ReplaceAllString(raw, ""))
	if m == "" {
		return nil, false
	}
	v, err := pyLoads(m)
	if err != nil {
		return nil, false
	}
	d, _ := v.(jdict)
	same := map[int]bool{}
	lst := d.g("same")
	if !jTruthy(lst) {
		return same, true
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
	default: // int, float, bool: not iterable
		return nil, false
	}
	for _, x := range items {
		n, ok := jInt(x)
		if !ok {
			return nil, false
		}
		same[n] = true
	}
	return same, true
}

// reviewNearMisses is events.review_near_misses(repo, max_pairs=...) followed by job_events' last line.
func reviewNearMisses(ctx context.Context, env *Env, maxPairs int) (any, error) {
	pairs, err := nearMissPairs(ctx, env, maxPairs)
	if err != nil {
		return nil, err
	}
	finish := func(res map[string]any) (any, error) {
		line := fmt.Sprintf("near-miss review: %v of %v pairs were the same incident", orZero(res["same"]), orZero(res["reviewed"]))
		if fb, _ := res["failed_batches"].(int); fb > 0 {
			line += fmt.Sprintf("; %d batch(es) failed", fb)
		}
		env.Say(line)
		return res, nil
	}
	if len(pairs) == 0 {
		env.Say("no near-miss pairs left to review")
		return finish(map[string]any{"pairs": 0, "same": 0})
	}
	ref, err := env.resolve(ctx, "small")
	if err != nil {
		return nil, err
	}
	type decision struct {
		a, b int64
		same bool
	}
	var (
		mu      sync.Mutex
		decided []decision
		errs    int
	)
	ask := func(chunk []nearPair) {
		lines := make([]string, len(chunk))
		for i, p := range chunk {
			lines[i] = fmt.Sprintf("%d. %s\n   A: %s\n   B: %s", i+1, p.a.date, describeEvent(p.a), describeEvent(p.b))
		}
		prompt := fmt.Sprintf(eventsReviewPrompt, strings.Join(lines, "\n"))
		raw, err := retry(ctx, 4, 15, func() (string, error) {
			return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 6000, Kind: "events_review"})
		})
		var same map[int]bool
		ok := err == nil
		if ok {
			same, ok = reviewSame(raw)
		}
		mu.Lock()
		defer mu.Unlock()
		if !ok {
			errs++
			return
		}
		for i, p := range chunk {
			decided = append(decided, decision{min(p.a.rep, p.b.rep), max(p.a.rep, p.b.rep), same[i+1]})
		}
	}
	var chunks [][]nearPair
	for i := 0; i < len(pairs); i += reviewBatch {
		chunks = append(chunks, pairs[i:min(i+reviewBatch, len(pairs))])
	}
	group := reviewConc * 4
	for n := 0; n < len(chunks); n += group {
		var wg sync.WaitGroup
		sem := make(chan struct{}, reviewConc)
		for _, ch := range chunks[n:min(n+group, len(chunks))] {
			wg.Add(1)
			go func(ch []nearPair) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				ask(ch)
			}(ch)
		}
		wg.Wait()
		nsame := 0
		for _, d := range decided {
			if d.same {
				nsame++
			}
		}
		env.Sayf("reviewed %d/%d pairs, %d the same incident", min(len(pairs), (n+group)*reviewBatch), len(pairs), nsame)
	}
	b := &pgx.Batch{}
	for _, d := range decided {
		b.Queue("INSERT INTO event_reviews(a, b, same, model) VALUES($1,$2,$3,$4) "+
			"ON CONFLICT (a, b) DO UPDATE SET same=EXCLUDED.same, model=EXCLUDED.model, at=now()", d.a, d.b, d.same, ref.Label())
	}
	if len(decided) > 0 {
		if err := env.Pool.SendBatch(ctx, b).Close(); err != nil {
			return nil, err
		}
	}
	built, err := buildEvents(ctx, env)
	if err != nil {
		return nil, err
	}
	nsame := 0
	for _, d := range decided {
		if d.same {
			nsame++
		}
	}
	res := map[string]any{"pairs": len(pairs), "reviewed": len(decided), "same": nsame, "failed_batches": errs}
	if bm, ok := built.(map[string]any); ok {
		for k, v := range bm {
			res[k] = v
		}
	}
	return finish(res)
}

// orZero is res.get(k, 0).
func orZero(v any) any {
	if v == nil {
		return 0
	}
	return v
}
