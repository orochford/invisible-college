package library

// The sightings, events and sky tools (dixie/analysis_tools.py; sightings._where, query_sightings,
// sighting_stats, format_row; events.query_events, event_members).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
)

var sightingFilters = []string{"collection", "year_from", "year_to", "country", "region", "location", "shape", "color",
	"sensor", "witness_kind", "outcome", "explanation", "text", "document_id", "source_class", "corroborated"}

var groupable = []string{"year", "decade", "country", "region", "shape", "color", "witness_kind", "sensor", "outcome",
	"explanation", "collection", "document", "source_class", "geo_precision", "light"}

// filters is analysis_tools._filters: the FILTERS keys whose value is not None or "".
func filters(a *Args) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, k := range sightingFilters {
		if v, ok := a.vals[k]; ok && string(v) != "null" && string(v) != `""` {
			out[k] = v
		}
	}
	return out
}

func rawStr(raw json.RawMessage) string {
	v, err := decodeOrdered(raw)
	if err != nil {
		return string(raw)
	}
	return pyStrJSON(v)
}

// rawInt is int(v).
func rawInt(raw json.RawMessage) (int64, error) {
	v, err := decodeOrdered(raw)
	if err != nil {
		return 0, err
	}
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
		f, _ := x.Float64()
		return int64(f), nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(strings.ReplaceAll(x, "_", "")), 10, 64); err == nil {
			return i, nil
		}
		return 0, &clijobs.PyError{Type: "ValueError", Msg: "invalid literal for int() with base 10: " + pyRepr(x)}
	}
	return 0, &clijobs.PyError{Type: "TypeError", Msg: "int() argument must be a string, a bytes-like object or a real number"}
}

// sgWhere is sightings._where for the tool filters.
func sgWhere(f map[string]json.RawMessage) (string, []any, error) {
	cond := []string{"true"}
	var args []any
	add := func(sql string, v any) {
		args = append(args, v)
		cond = append(cond, strings.Replace(sql, "?", "$"+strconv.Itoa(len(args)), 1))
	}
	has := func(k string) bool { v, ok := f[k]; return ok && truthy(v) }
	if has("collection") {
		add("c.name ILIKE ?", rawStr(f["collection"]))
	}
	for _, k := range []string{"document_id", "year_from", "year_to"} {
		if has(k) {
			n, err := rawInt(f[k])
			if err != nil {
				return "", nil, err
			}
			add(map[string]string{"document_id": "s.document_id = ?", "year_from": "s.year >= ?", "year_to": "s.year <= ?"}[k], n)
		}
	}
	for _, k := range []string{"country", "region", "shape", "color", "witness_kind", "explanation", "location"} {
		if has(k) {
			add("s."+k+" ILIKE ?", "%"+rawStr(f[k])+"%")
		}
	}
	if has("outcome") {
		add("s.outcome ILIKE ?", rawStr(f["outcome"])+"%")
	}
	if has("source_class") {
		add("s.source_class ILIKE ?", rawStr(f["source_class"])+"%")
	}
	if has("corroborated") {
		n, err := rawInt(f["corroborated"])
		if err != nil {
			return "", nil, err
		}
		add("EXISTS (SELECT 1 FROM event_sightings es JOIN events e ON e.id=es.event_id WHERE es.sighting_id=s.id "+
			"AND e.n_documents >= ?)", n)
	}
	if has("sensor") {
		add("EXISTS (SELECT 1 FROM unnest(s.sensors) x WHERE x ILIKE ?)", "%"+rawStr(f["sensor"])+"%")
	}
	if has("text") {
		add("(s.summary || ' ' || coalesce(s.behavior,'') || ' ' || coalesce(s.location,'') || ' ' || "+
			"coalesce(s.witnesses,'') || ' ' || s.quote) ILIKE ?", "%"+rawStr(f["text"])+"%")
	}
	cond = append(cond, "s.review IS DISTINCT FROM 'dropped'")
	return strings.Join(cond, " AND "), args, nil
}

const sgBase = "FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id"

type sgRow struct {
	ID, DocumentID                                        int64
	PageIdx                                               *int64
	Date, Location, Country, Shape, ObjectCount, Duration *string
	Witnesses, Outcome, Explanation, SourceClass, Summary *string
	Quote                                                 string
	Sensors                                               []string
	Document, Collection, Sky                             *string
	Origin                                                *string // "manual": entered by hand (dossierchat), not extracted
}

const sgCols = "s.id, s.document_id, s.page_idx, s.date, s.location, s.country, s.shape, s.object_count, s.duration, " +
	"s.witnesses, s.outcome, s.explanation, s.source_class, s.summary, s.quote, coalesce(s.sensors, '{}'), d.title, c.name, k.summary, s.origin"

func scanSg(r pgx.CollectableRow) (sgRow, error) {
	var x sgRow
	return x, r.Scan(&x.ID, &x.DocumentID, &x.PageIdx, &x.Date, &x.Location, &x.Country, &x.Shape, &x.ObjectCount, &x.Duration,
		&x.Witnesses, &x.Outcome, &x.Explanation, &x.SourceClass, &x.Summary, &x.Quote, &x.Sensors, &x.Document, &x.Collection, &x.Sky, &x.Origin)
}

var geipanClass = regexp.MustCompile(`^(?:D[12]|[ABCD])$`)

// formatSighting is sightings.format_row.
func formatSighting(r sgRow) string {
	var bits []string
	date := deref(r.Date)
	if date == "" {
		date = "undated"
	}
	for _, b := range []string{date, deref(r.Location), deref(r.Country)} {
		if b != "" {
			bits = append(bits, b)
		}
	}
	var detail []string
	if s := deref(r.Shape); s != "" {
		detail = append(detail, "shape "+s)
	}
	if s := deref(r.ObjectCount); s != "" {
		detail = append(detail, s+" object(s)")
	}
	if s := deref(r.Duration); s != "" {
		detail = append(detail, "duration "+s)
	}
	if s := deref(r.Witnesses); s != "" {
		detail = append(detail, s)
	}
	if len(r.Sensors) > 0 {
		if s := "sensors " + strings.Join(r.Sensors, ", "); s != "" {
			detail = append(detail, s)
		}
	}
	if s := deref(r.Outcome); s != "" {
		if e := deref(r.Explanation); e != "" {
			s += " (" + e + ")"
		}
		detail = append(detail, s)
	}
	d := strings.Join(detail, "; ")
	page := ""
	if r.PageIdx != nil {
		page = fmt.Sprintf(" p.%d", *r.PageIdx+1)
	}
	if cls := deref(r.SourceClass); cls != "" {
		if geipanClass.MatchString(cls) {
			d += "; GEIPAN class " + cls
		} else {
			d += "; " + cls
		}
	}
	out := fmt.Sprintf("#%d %s\n  %s\n  %s\n  source: doc %d %s%s", r.ID, strings.Join(bits, " · "), deref(r.Summary), d,
		r.DocumentID, deref(r.Document), page)
	if r.Quote != "" {
		out += "\n  \"" + cut(r.Quote, 220) + "\""
	}
	if deref(r.Origin) == "manual" {
		out += "\n  [entered by hand by the researcher: a manual entry, not extracted from a document]"
	}
	return out
}

func init() {
	add("sighting_search", params("", "limit", "**"), sightingSearchTool)
	add("sighting_stats", params("", "group_by!", "limit", "**"), sightingStatsTool)
	add("event_search", params("", "text", "min_documents", "cross_collection", "year_from", "year_to", "limit"), eventSearchTool)
	add("event_get", params("", "event_id!"), eventGetTool)
	add("sky_check", params("", "sighting_id!"), skyCheckTool)
}

func sightingSearchTool(ctx context.Context, t *tc, a *Args) (string, error) {
	limit, err := a.Int("limit", 25)
	if err != nil {
		return "", err
	}
	where, args, err := sgWhere(filters(a))
	if err != nil {
		return "", err
	}
	rows, err := t.db().Query(ctx, "SELECT "+sgCols+" "+sgBase+" LEFT JOIN sky_checks k ON k.sighting_id = s.id "+
		"LEFT JOIN event_sightings es ON es.sighting_id = s.id LEFT JOIN events e ON e.id = es.event_id WHERE "+where+
		" ORDER BY s.year NULLS LAST, s.date NULLS LAST, s.id LIMIT "+strconv.FormatInt(min(max(1, limit), 200), 10), args...)
	if err != nil {
		return "", err
	}
	got, err := pgx.CollectRows(rows, scanSg)
	if err != nil {
		return "", err
	}
	if len(got) == 0 {
		return "no sightings match (has the collection been run through `dixie sightings`?)", nil
	}
	var total int64
	if err := t.db().QueryRow(ctx, "SELECT count(*) "+sgBase+" WHERE "+where, args...).Scan(&total); err != nil {
		return "", err
	}
	head := fmt.Sprintf("%d sighting(s) match", total)
	if total > int64(len(got)) {
		head += fmt.Sprintf("; showing the first %d", len(got))
	}
	parts := make([]string, len(got))
	for i, r := range got {
		parts[i] = formatSighting(r)
	}
	return agent.Truncate(head+"\n\n"+strings.Join(parts, "\n\n"), agent.MaxOutput), nil
}

func sightingStatsTool(ctx context.Context, t *tc, a *Args) (string, error) {
	groupBy, err := a.Str("group_by", "")
	if err != nil {
		return "", err
	}
	limit, err := a.Int("limit", 40)
	if err != nil {
		return "", err
	}
	ok := false
	for _, g := range groupable {
		ok = ok || g == groupBy
	}
	if !ok {
		return "", toolErr("group_by must be one of %s", strings.Join(groupable, ", "))
	}
	expr := map[string]string{"decade": "(s.year / 10 * 10)::text || 's'", "year": "s.year::text", "collection": "c.name",
		"document": "d.title", "sensor": "x", "source_class": "s.source_class",
		"light": "(SELECT k.data->>'light' FROM sky_checks k WHERE k.sighting_id = s.id)"}[groupBy]
	if expr == "" {
		expr = "lower(s." + groupBy + ")"
	}
	src := sgBase
	if groupBy == "sensor" {
		src += " CROSS JOIN LATERAL unnest(CASE WHEN cardinality(s.sensors)=0 THEN ARRAY['(none)'] ELSE s.sensors END) x"
	}
	where, args, err := sgWhere(filters(a))
	if err != nil {
		return "", err
	}
	order := "2 DESC, 1"
	if groupBy == "year" || groupBy == "decade" {
		order = "1"
	}
	rows, err := t.db().Query(ctx, "SELECT coalesce("+expr+", '(not stated)') k, count(*) n "+src+" WHERE "+where+
		" GROUP BY 1 ORDER BY "+order+" LIMIT "+strconv.FormatInt(min(max(1, limit), 200), 10), args...)
	if err != nil {
		return "", err
	}
	type kn struct {
		k string
		n int64
	}
	groups, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (kn, error) {
		var x kn
		return x, r.Scan(&x.k, &x.n)
	})
	if err != nil {
		return "", err
	}
	var total int64
	if err := t.db().QueryRow(ctx, "SELECT count(*) "+sgBase+" WHERE "+where, args...).Scan(&total); err != nil {
		return "", err
	}
	if total == 0 {
		return "no sightings match", nil
	}
	if len(groups) == 0 {
		return "", &clijobs.PyError{Type: "ValueError", Msg: "max() iterable argument is empty"}
	}
	width := 0
	for _, g := range groups {
		width = max(width, runeLen(g.k))
	}
	lines := make([]string, len(groups))
	for i, g := range groups {
		lines[i] = fmt.Sprintf("%-*s  %5d  %5.1f%%", width, g.k, g.n, 100*float64(g.n)/float64(total))
	}
	note := ""
	if groupBy == "sensor" {
		note = " (a sighting with several sensors counts once per sensor)"
	}
	return fmt.Sprintf("%d sighting(s) by %s%s:\n", total, groupBy, note) + strings.Join(lines, "\n"), nil
}

func eventSearchTool(ctx context.Context, t *tc, a *Args) (string, error) {
	text, err := a.StrP("text")
	if err != nil {
		return "", err
	}
	minDocs, err := a.Int("min_documents", 2)
	if err != nil {
		return "", err
	}
	cross := a.Bool("cross_collection", false)
	yearFrom, err := a.IntP("year_from")
	if err != nil {
		return "", err
	}
	yearTo, err := a.IntP("year_to")
	if err != nil {
		return "", err
	}
	limit, err := a.Int("limit", 20)
	if err != nil {
		return "", err
	}
	cond, args := []string{"n_documents >= $1"}, []any{max(1, minDocs)}
	if text != nil && *text != "" {
		args = append(args, "%"+*text+"%")
		cond = append(cond, fmt.Sprintf("(e.summary || ' ' || coalesce(e.place,'')) ILIKE $%d", len(args)))
	}
	if yearFrom != nil && *yearFrom != 0 {
		args = append(args, *yearFrom)
		cond = append(cond, fmt.Sprintf("e.year >= $%d", len(args)))
	}
	if yearTo != nil && *yearTo != 0 {
		args = append(args, *yearTo)
		cond = append(cond, fmt.Sprintf("e.year <= $%d", len(args)))
	}
	if cross {
		cond = append(cond, "e.n_collections > 1")
	}
	w := strings.Join(cond, " AND ")
	rows, err := t.db().Query(ctx, "SELECT e.id, e.date, e.place, e.n_reports, e.n_documents, e.n_collections, e.has_record, "+
		"e.outcome, e.match_basis, e.summary FROM events e LEFT JOIN documents d ON d.id=e.earliest_document_id WHERE "+w+
		" ORDER BY e.n_documents DESC, e.year NULLS LAST, e.id LIMIT "+strconv.FormatInt(min(max(1, limit), 100), 10), args...)
	if err != nil {
		return "", err
	}
	type ev struct {
		id, reports, docs, colls int64
		date, place, outcome     *string
		hasRecord                bool
		basis, summary           string
	}
	evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ev, error) {
		var x ev
		return x, r.Scan(&x.id, &x.date, &x.place, &x.reports, &x.docs, &x.colls, &x.hasRecord, &x.outcome, &x.basis, &x.summary)
	})
	if err != nil {
		return "", err
	}
	if len(evs) == 0 {
		return "no events match (has the events table been built with `events`?)", nil
	}
	var total int64
	if err := t.db().QueryRow(ctx, "SELECT count(*) FROM events e WHERE "+w, args...).Scan(&total); err != nil {
		return "", err
	}
	lines := []string{fmt.Sprintf("%d event(s) match; showing %d", total, len(evs))}
	or := func(p *string, d string) string {
		if deref(p) == "" {
			return d
		}
		return *p
	}
	for _, e := range evs {
		rec := "books only"
		if e.hasRecord {
			rec = "has a primary record"
		}
		basis := e.basis
		if basis == "" {
			basis = "single report"
		}
		lines = append(lines, fmt.Sprintf("- event %d: %s · %s · %d reports in %d documents (%d collections) · %s · outcome %s · joined by: %s\n  %s",
			e.id, or(e.date, "undated"), or(e.place, "?"), e.reports, e.docs, e.colls, rec, or(e.outcome, "?"), basis, cut(e.summary, 240)))
	}
	return agent.Truncate(strings.Join(lines, "\n"), agent.MaxOutput), nil
}

func eventGetTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("event_id", 0)
	if err != nil {
		return "", err
	}
	rows, err := t.db().Query(ctx, "SELECT "+sgCols+" FROM event_sightings es "+
		"JOIN sightings s ON s.id=es.sighting_id JOIN documents d ON d.id=s.document_id "+
		"LEFT JOIN collections c ON c.id=d.collection_id LEFT JOIN sky_checks k ON k.sighting_id=s.id "+
		"WHERE es.event_id=$1 ORDER BY s.year NULLS LAST, s.document_id", id)
	if err != nil {
		return "", err
	}
	got, err := pgx.CollectRows(rows, scanSg)
	if err != nil {
		return "", err
	}
	if len(got) == 0 {
		return "", toolErr("no event %d", id)
	}
	out := []string{fmt.Sprintf("event %d: %d report(s)", id, len(got))}
	for _, r := range got {
		page := ""
		if r.PageIdx != nil {
			page = fmt.Sprintf(" p.%d", *r.PageIdx+1)
		}
		s := fmt.Sprintf("\n[sighting %d] doc %d %s%s (%s)\n", r.ID, r.DocumentID, pyNoneStr(r.Document), page, pyNoneStr(r.Collection)) + formatSighting(r)
		if deref(r.Sky) != "" {
			s += "\n  sky: " + *r.Sky
		}
		out = append(out, s)
	}
	return agent.Truncate(strings.Join(out, "\n"), agent.MaxOutput), nil
}

func skyCheckTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("sighting_id", 0)
	if err != nil {
		return "", err
	}
	var date, tod, prec, label *string
	var lat, lon *float32
	err = t.db().QueryRow(ctx, "SELECT date, time_of_day, lat, lon, geo_precision, geo_label FROM sightings WHERE id=$1", id).
		Scan(&date, &tod, &lat, &lon, &prec, &label)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", toolErr("no sighting %d", id)
	}
	if err != nil {
		return "", err
	}
	var basis, summary, raw string
	var data map[string]any
	err = t.db().QueryRow(ctx, "SELECT time_basis, summary, data::text FROM sky_checks WHERE sighting_id=$1", id).Scan(&basis, &summary, &raw)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		var ok bool
		basis, summary, data, ok, err = clijobs.SkyCheck(id, date, tod, prec, lat, lon)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", toolErr("a sky check needs a full date (YYYY-MM-DD) and coordinates; run `geocode` first, or the date is '%s'", pyNoneStr(date))
		}
	case err != nil:
		return "", err
	default:
		if data, err = clijobs.DecodePyJSON([]byte(raw)); err != nil {
			return "", err
		}
	}
	var ls []string
	launches, _ := data["launches"].([]any)
	for i, x := range launches {
		if i == 5 {
			break
		}
		m, _ := x.(map[string]any)
		get := func(k string) (string, error) {
			v, ok := m[k]
			if !ok {
				return "", &clijobs.PyError{Type: "KeyError", Msg: "'" + k + "'"}
			}
			return clijobs.PyStr(v), nil
		}
		var parts [5]string
		for j, k := range []string{"vehicle", "payload", "site", "km", "hours_before"} {
			if parts[j], err = get(k); err != nil {
				return "", err
			}
		}
		ls = append(ls, fmt.Sprintf("%s (%s) from %s, %s km, %s h before", parts[0], parts[1], parts[2], parts[3], parts[4]))
	}
	where := deref(label)
	if where == "" {
		where = "?"
	}
	out := fmt.Sprintf("sighting %d at %s (%s); time: %s\n%s", id, where, pyNoneStr(prec), basis, summary)
	if l := strings.Join(ls, "; "); l != "" {
		out += "\nlaunches within a day: " + l
	}
	return out, nil
}
