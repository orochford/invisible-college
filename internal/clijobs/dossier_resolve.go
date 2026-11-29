package clijobs

// dixie dossier and job dossier.build (dixie/dossier.py), part 1: resolving the incident (dossier.resolve), a copy
// of internal/web's port (pages_dossier_write.go) on a pool instead of a web.Server.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type dsResolver struct{ Pool *pgxpool.Pool }

// dossier.STOP and dossier.MONTHS
var dsStop = map[string]bool{"the": true, "and": true, "for": true, "with": true, "this": true, "that": true,
	"from": true, "near": true, "case": true, "incident": true, "sighting": true, "report": true, "reports": true,
	"object": true, "ufo": true, "uap": true, "event": true, "landing": true, "encounter": true, "affair": true}
var dsMonths = map[string]bool{"january": true, "february": true, "march": true, "april": true, "may": true,
	"june": true, "july": true, "august": true, "september": true, "october": true, "november": true, "december": true}

var (
	dsEventsRE   = regexp.MustCompile(`(?i)^(?:e|event|events)?\s*[:#]?\s*([0-9]+(?:\s*,\s*[0-9]+)*)$`)
	dsYearOnlyRE = regexp.MustCompile(`^(?:19|20)[0-9][0-9]$`)
	dsSightRE    = regexp.MustCompile(`(?i)^(?:s|sighting)\s*[:#]\s*([0-9]+)$`)
	dsEntityRE   = regexp.MustCompile(`(?i)^(?:entity|ent)\s*[:#]\s*([0-9]+)$`)
	dsDigitsRE   = regexp.MustCompile(`[0-9]+`)
	dsWordRE     = regexp.MustCompile(`[a-zà-ÿ0-9][\p{L}\p{N}_'-]+`)
	dsYearRE     = regexp.MustCompile(`1[89][0-9][0-9]|20[0-9][0-9]`)
	dsProperRE   = regexp.MustCompile(`[A-ZÀ-Þ][\p{L}\p{N}_'-]{3,}`)
)

func dsIsWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

func dsIsDigits(s string) bool {
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return s != ""
}

// dsBoundaryBefore is Python's \b before a word character at byte i.
func dsBoundaryBefore(s string, i int) bool {
	if i == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return !dsIsWord(r)
}

func dsBoundaryAfter(s string, j int) bool {
	if j >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[j:])
	return !dsIsWord(r)
}

// dsWords is dossier._words.
func dsWords(text string) []string {
	var out []string
	for _, w := range dsWordRE.FindAllString(strings.ToLower(text), -1) {
		if utf8.RuneCountInString(w) >= 3 && !dsStop[w] {
			out = append(out, w)
		}
	}
	return out
}

// dsFindBounded is re.findall for a pattern that starts with \b (the pattern itself without it).
func dsFindBounded(re *regexp.Regexp, s string, after bool) []string {
	var out []string
	for pos := 0; pos <= len(s); {
		m := re.FindStringIndex(s[pos:])
		if m == nil {
			break
		}
		a, b := pos+m[0], pos+m[1]
		if dsBoundaryBefore(s, a) && (!after || dsBoundaryAfter(s, b)) {
			out = append(out, s[a:b])
			pos = b
			continue
		}
		_, n := utf8.DecodeRuneInString(s[a:])
		pos = a + max(n, 1)
	}
	return out
}

// dsHasWord is re.search(rf"(?<!\w){re.escape(k)}(?!\w)", hay).
func dsHasWord(hay, k string) bool {
	for off := 0; ; {
		i := strings.Index(hay[off:], k)
		if i < 0 {
			return false
		}
		a := off + i
		if dsBoundaryBefore(hay, a) && dsBoundaryAfter(hay, a+len(k)) {
			return true
		}
		_, n := utf8.DecodeRuneInString(hay[a:])
		off = a + max(n, 1)
	}
}

type dsSubject struct {
	kind, label string
	events      []int64
	sightings   []int64
	note        string
	entity      int64 // the graph entity (kind entity)
}

type dsChoice struct{ query, label string }

// dsResult is dossier.resolve's answer: a subject, choices, or an error.
type dsResult struct {
	subject *dsSubject
	choices []dsChoice
	err     string
}

func (s dsResolver) dsEventLabel(ctx context.Context, id int64) (string, bool, error) {
	var date, place *string
	var n int64
	err := s.Pool.QueryRow(ctx, "SELECT date, place, n_reports FROM events WHERE id=$1", id).Scan(&date, &place, &n)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return dsOr(place, "unknown place") + ", " + dsOr(date, "undated"), true, nil
}

func dsOr(p *string, def string) string {
	if p == nil || *p == "" {
		return def
	}
	return *p
}

func (s dsResolver) dsInt64s(ctx context.Context, sql string, args ...any) ([]int64, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var n *int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if n != nil {
			out = append(out, *n)
		}
	}
	return out, rows.Err()
}

func (s dsResolver) dsSightingsOfEvents(ctx context.Context, ids []int64) ([]int64, error) {
	return s.dsInt64s(ctx, `SELECT DISTINCT es.sighting_id FROM event_sightings es JOIN sightings s ON s.id=es.sighting_id
		WHERE es.event_id = ANY($1::int[]) AND s.review IS DISTINCT FROM 'dropped'`, ids)
}

// dsEntitySightings is dossier.entity_sightings.
func (s dsResolver) dsEntitySightings(ctx context.Context, eid int64) ([]int64, []int64, string, error) {
	var name string
	var aliases []string
	err := s.Pool.QueryRow(ctx, "SELECT name, aliases FROM entities WHERE id=$1", eid).Scan(&name, &aliases)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, "", nil
	}
	if err != nil {
		return nil, nil, "", err
	}
	names := append([]string{name}, aliases...)
	keys := map[string]bool{}
	for _, n := range names {
		for _, w := range dsFindBounded(dsProperRE, n, false) {
			if lw := strings.ToLower(w); !dsStop[lw] && !dsMonths[lw] {
				keys[lw] = true
			}
		}
	}
	if len(keys) == 0 {
		for _, n := range names {
			for _, w := range dsWords(n) {
				if utf8.RuneCountInString(w) >= 4 && !dsIsDigits(w) {
					keys[w] = true
				}
			}
		}
	}
	rows, err := s.Pool.Query(ctx, `WITH pages AS (SELECT DISTINCT v.document_id d, v.page_idx p FROM evidence v LEFT JOIN relations r ON
		r.id=v.relation_id WHERE (v.entity_id=$1 OR r.src_id=$1 OR r.dst_id=$1) AND v.page_idx IS NOT NULL)
		SELECT s.id, s.year, lower(coalesce(s.location,'') || ' ' || coalesce(s.summary,'') || ' ' ||
		coalesce(s.quote,'')) AS hay FROM sightings s JOIN pages ON pages.d=s.document_id AND pages.p=s.page_idx
		WHERE s.review IS DISTINCT FROM 'dropped'`, eid)
	if err != nil {
		return nil, nil, "", err
	}
	type hit struct {
		id   int64
		year *int64
	}
	var all, hits []hit
	for rows.Next() {
		var h hit
		var hay string
		if err := rows.Scan(&h.id, &h.year, &hay); err != nil {
			rows.Close()
			return nil, nil, "", err
		}
		all = append(all, h)
		ok := len(keys) == 0
		for k := range keys {
			if !ok && dsHasWord(hay, k) {
				ok = true
			}
		}
		if ok {
			hits = append(hits, h)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, "", err
	}
	// Counter(...).most_common(1): the highest count, the first seen among equals
	counts := map[int64]int{}
	var order []int64
	for _, h := range hits {
		if h.year != nil && *h.year != 0 {
			if counts[*h.year] == 0 {
				order = append(order, *h.year)
			}
			counts[*h.year]++
		}
	}
	var year *int64
	best := 0
	for _, y := range order {
		if counts[y] > best {
			y := y
			year, best = &y, counts[y]
		}
	}
	keep := []int64{}
	for _, h := range hits {
		if year == nil || h.year == nil || *h.year == *year {
			keep = append(keep, h.id)
		}
	}
	events, err := s.dsInt64s(ctx, "SELECT DISTINCT event_id FROM event_sightings WHERE sighting_id = ANY($1::int[])", keep)
	if err != nil {
		return nil, nil, "", err
	}
	note := "reports found through the pages citing '" + name + "'"
	if year != nil {
		note += fmt.Sprintf(", held to %d", *year)
	}
	note += fmt.Sprintf(": %d of %d on those pages name it", len(keep), len(all))
	return keep, events, note, nil
}

// dsResolve is dossier.resolve.
func (s dsResolver) dsResolve(ctx context.Context, query string) (dsResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return dsResult{err: "say which incident: an event id (e:123), a sighting (s:456), an entity (entity:789) " +
			"or words such as 'Socorro 1964'"}, nil
	}
	if m := dsEventsRE.FindStringSubmatch(q); m != nil && !dsYearOnlyRE.MatchString(q) {
		var ids []int64
		var labels, missing []string
		for _, d := range dsDigitsRE.FindAllString(m[1], -1) {
			id, _ := strconv.ParseInt(d, 10, 64)
			ids = append(ids, id)
			l, ok, err := s.dsEventLabel(ctx, id)
			if err != nil {
				return dsResult{}, err
			}
			if !ok {
				missing = append(missing, strconv.FormatInt(id, 10))
			}
			labels = append(labels, l)
		}
		if len(missing) > 0 {
			return dsResult{err: "no event " + strings.Join(missing, ", ")}, nil
		}
		sids, err := s.dsSightingsOfEvents(ctx, ids)
		if err != nil {
			return dsResult{}, err
		}
		kind := "events"
		if len(ids) == 1 {
			kind = "event"
		}
		return dsResult{subject: &dsSubject{kind: kind, label: strings.Join(labels, "; "), events: ids, sightings: sids}}, nil
	}
	if m := dsSightRE.FindStringSubmatch(q); m != nil {
		sid, _ := strconv.ParseInt(m[1], 10, 64)
		var date, loc *string
		err := s.Pool.QueryRow(ctx, "SELECT date, location FROM sightings WHERE id=$1", sid).Scan(&date, &loc)
		if errors.Is(err, pgx.ErrNoRows) {
			return dsResult{err: fmt.Sprintf("no sighting %d", sid)}, nil
		} else if err != nil {
			return dsResult{}, err
		}
		var ev *int64
		err = s.Pool.QueryRow(ctx, "SELECT event_id FROM event_sightings WHERE sighting_id=$1", sid).Scan(&ev)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return dsResult{}, err
		}
		if ev != nil && *ev != 0 {
			l, _, err := s.dsEventLabel(ctx, *ev)
			if err != nil {
				return dsResult{}, err
			}
			sids, err := s.dsSightingsOfEvents(ctx, []int64{*ev})
			if err != nil {
				return dsResult{}, err
			}
			return dsResult{subject: &dsSubject{kind: "event", label: l, events: []int64{*ev}, sightings: sids,
				note: fmt.Sprintf("the incident that sighting %d belongs to", sid)}}, nil
		}
		return dsResult{subject: &dsSubject{kind: "sighting", label: dsOr(loc, "unknown place") + ", " + dsOr(date, "undated"),
			events: []int64{}, sightings: []int64{sid}}}, nil
	}
	if m := dsEntityRE.FindStringSubmatch(q); m != nil {
		eid, _ := strconv.ParseInt(m[1], 10, 64)
		var name string
		err := s.Pool.QueryRow(ctx, "SELECT name FROM entities WHERE id=$1", eid).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return dsResult{err: fmt.Sprintf("no entity %d", eid)}, nil
		} else if err != nil {
			return dsResult{}, err
		}
		sids, evs, note, err := s.dsEntitySightings(ctx, eid)
		if err != nil {
			return dsResult{}, err
		}
		if len(sids) == 0 {
			return dsResult{err: "no reports found on the pages that cite '" + name + "'"}, nil
		}
		return dsResult{subject: &dsSubject{kind: "entity", label: name, events: evs, sightings: sids, note: note, entity: eid}}, nil
	}
	// free text: graph event entities by name, and incidents by place, summary and year
	var year *int64
	if ys := dsFindBounded(dsYearRE, q, true); len(ys) > 0 {
		y, _ := strconv.ParseInt(ys[0], 10, 64)
		year = &y
	}
	names := []string{}
	for _, w := range dsWords(q) {
		if !dsIsDigits(w) {
			names = append(names, w)
		}
	}
	if len(names) == 0 && year == nil {
		return dsResult{err: "give a place, a name or a year"}, nil
	}
	type ent struct {
		id   int64
		name string
		n    int64
	}
	var ents []ent
	if len(names) > 0 {
		rows, err := s.Pool.Query(ctx, `SELECT e.id, e.name, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) n FROM
			entities e WHERE e.type='event' AND (SELECT bool_and(lower(e.name || ' ' || array_to_string(e.aliases,' '))
			LIKE '%' || w || '%') FROM unnest($1::text[]) w) ORDER BY n DESC LIMIT 6`, names)
		if err != nil {
			return dsResult{}, err
		}
		for rows.Next() {
			var e ent
			if err := rows.Scan(&e.id, &e.name, &e.n); err != nil {
				rows.Close()
				return dsResult{}, err
			}
			ents = append(ents, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return dsResult{}, err
		}
	}
	type evt struct {
		id          int64
		date, place *string
		n           int64
	}
	var evs []evt
	rows, err := s.Pool.Query(ctx, `SELECT id, date, place, n_reports FROM events WHERE ($2::int IS NULL OR year=$2) AND
		coalesce((SELECT bool_and(lower(coalesce(place,'') || ' ' || coalesce(summary,'')) LIKE '%' || w || '%')
		FROM unnest($1::text[]) w), true) ORDER BY n_reports DESC, id LIMIT 8`, names, year)
	if err != nil {
		return dsResult{}, err
	}
	for rows.Next() {
		var e evt
		if err := rows.Scan(&e.id, &e.date, &e.place, &e.n); err != nil {
			rows.Close()
			return dsResult{}, err
		}
		evs = append(evs, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return dsResult{}, err
	}
	var exact []ent
	for _, e := range ents {
		if strings.ToLower(e.name) == strings.ToLower(q) {
			exact = append(exact, e)
		}
	}
	if len(exact) == 1 || (len(ents) == 1 && len(evs) == 0) {
		pick := ents[0]
		if len(exact) > 0 {
			pick = exact[0]
		}
		return s.dsResolve(ctx, fmt.Sprintf("entity:%d", pick.id))
	}
	if len(evs) == 1 && len(ents) == 0 {
		return s.dsResolve(ctx, fmt.Sprintf("e:%d", evs[0].id))
	}
	var choices []dsChoice
	for _, e := range ents {
		choices = append(choices, dsChoice{fmt.Sprintf("entity:%d", e.id), fmt.Sprintf("%s (graph entity, %d links)", e.name, e.n)})
	}
	for _, e := range evs {
		choices = append(choices, dsChoice{fmt.Sprintf("e:%d", e.id), fmt.Sprintf("%s, %s (incident %d, %d report(s))",
			dsOr(e.place, "unknown place"), dsOr(e.date, "undated"), e.id, e.n)})
	}
	if len(evs) > 1 {
		var ids []string
		for i, e := range evs {
			if i == 6 {
				break
			}
			ids = append(ids, strconv.FormatInt(e.id, 10))
		}
		choices = append(choices, dsChoice{"e:" + strings.Join(ids, ","), "all of these incidents together"})
	}
	if len(choices) == 0 {
		return dsResult{err: "nothing in the library matches '" + q + "'"}, nil
	}
	return dsResult{choices: choices}, nil
}
