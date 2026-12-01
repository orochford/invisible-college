package chronicle

// Weekly and monthly rollups (they absorb the dailies and the weeks), the state paragraph, and the context block
// for the chat agent.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	minForWeekly      = 3 // fewer dailies in a week: no weekly rollup (skipped)
	stateStaleDays    = 8
	staleAfterDays    = 35 // a superseded daily older than this is stale (hidden from the daily bucket)
	evidencePerRollup = 40
)

const eventCols = `id, scope_id, event_type, title, description, significance, data, entities, evidence, n_items,
	event_date::text, coalesce(end_date::text, ''), coalesce(last_seen::text, ''), occurrences, granularity, source,
	coalesce(model, ''), pinned, hidden, is_stale, superseded_by`

func scanEvent(r interface{ Scan(...any) error }) (*Event, error) {
	var e Event
	var data, ev []byte
	if err := r.Scan(&e.ID, &e.ScopeID, &e.Type, &e.Title, &e.Description, &e.Significance, &data, &e.Entities, &ev,
		&e.NItems, &e.Date, &e.EndDate, &e.LastSeen, &e.Occurrences, &e.Granularity, &e.Source, &e.Model, &e.Pinned,
		&e.Hidden, &e.Stale, &e.SupersededBy); err != nil {
		return nil, err
	}
	json.Unmarshal(data, &e.Data)
	json.Unmarshal(ev, &e.Evidence)
	if e.Evidence == nil {
		e.Evidence = []Evidence{}
	}
	if e.Entities == nil {
		e.Entities = []string{}
	}
	return &e, nil
}

// Filter selects events.
type Filter struct {
	Granularity   string   // "" = any
	Types         []string // "" = any
	Significance  []string
	From, To      string // event_date range (inclusive dates, "" = open)
	Query         string // words in the title, description or entities
	IncludeStale  bool
	IncludeHidden bool
	OnlyCurrent   bool // not superseded
	PinnedOnly    bool
	Limit, Offset int
	Oldest        bool
}

// Events lists a scope's events, newest first (most significant first within a day).
func Events(ctx context.Context, q Querier, scope int64, f Filter) ([]*Event, int, error) {
	a := &sqlArgs{}
	where := "scope_id = " + a.add(scope)
	if f.Granularity != "" {
		where += " AND granularity = " + a.add(f.Granularity)
	}
	if len(f.Types) > 0 {
		where += " AND event_type = ANY(" + a.add(f.Types) + ")"
	}
	if len(f.Significance) > 0 {
		where += " AND significance = ANY(" + a.add(f.Significance) + ")"
	}
	if f.From != "" {
		where += " AND coalesce(end_date, last_seen, event_date) >= " + a.add(f.From) + "::date"
	}
	if f.To != "" {
		where += " AND event_date <= " + a.add(f.To) + "::date"
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		p := a.add("%" + strings.ReplaceAll(strings.ReplaceAll(q, "%", ""), "_", "") + "%")
		where += " AND (title ILIKE " + p + " OR description ILIKE " + p + " OR array_to_string(entities, ' ') ILIKE " + p + ")"
	}
	if !f.IncludeHidden {
		where += " AND NOT hidden"
	}
	if !f.IncludeStale {
		where += " AND (NOT is_stale OR pinned)"
	}
	if f.OnlyCurrent {
		where += " AND (superseded_by IS NULL OR pinned)"
	}
	if f.PinnedOnly {
		where += " AND pinned"
	}
	var total int
	if err := q.QueryRow(ctx, "SELECT count(*) FROM chronicle_events WHERE "+where, a.v...).Scan(&total); err != nil {
		return nil, 0, err
	}
	order := "event_date DESC"
	if f.Oldest {
		order = "event_date"
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 200
	}
	limit = min(limit, 5000)
	rows, err := q.Query(ctx, "SELECT "+eventCols+" FROM chronicle_events WHERE "+where+" ORDER BY "+order+
		", CASE significance WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END, id DESC"+
		fmt.Sprintf(" LIMIT %d OFFSET %d", limit, max(f.Offset, 0)), a.v...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}

// GetEvent is one event (nil = none).
func GetEvent(ctx context.Context, q Querier, id int64) (*Event, error) {
	e, err := scanEvent(q.QueryRow(ctx, "SELECT "+eventCols+" FROM chronicle_events WHERE id=$1", id))
	if err != nil && strings.Contains(err.Error(), "no rows") {
		return nil, nil
	}
	return e, err
}

// SetPinned pins or unpins an event; Hide deletes it from the chronicle (kept hidden, so it is not written again).
func SetPinned(ctx context.Context, q Querier, id int64, on bool) error {
	_, err := q.Exec(ctx, "UPDATE chronicle_events SET pinned=$2 WHERE id=$1", id, on)
	return err
}

func Hide(ctx context.Context, q Querier, id int64) error {
	_, err := q.Exec(ctx, "UPDATE chronicle_events SET hidden=true, pinned=false WHERE id=$1", id)
	return err
}

// ── rollups ────────────────────────────────────────────────────────────────────────────────────────────────

type rollupReply struct {
	Title           string   `json:"title"`
	Description     string   `json:"description"`
	KeyDevelopments []string `json:"key_developments"`
	Entities        []string `json:"entities_in_focus"`
	Trend           string   `json:"overall_trend"`
}

func eventLines(es []*Event, descChars int) string {
	var b strings.Builder
	for i, e := range es {
		occ := ""
		if e.Occurrences > 1 {
			occ = fmt.Sprintf(", seen on %d days", e.Occurrences)
		}
		ents := ""
		if len(e.Entities) > 0 {
			ents = "; names: " + strings.Join(e.Entities[:min(len(e.Entities), 5)], ", ")
		}
		fmt.Fprintf(&b, "[%d] %s (%s, %s%s%s): %s\n    %s\n", i+1, e.Date, e.Type, e.Significance, occ, ents, e.Title,
			cut(e.Description, descChars))
	}
	return b.String()
}

func rollupPrompt(scope, period string, es []*Event) string {
	return fmt.Sprintf(`Summarise what happened for %q in %s, from these %d chronicle entries:

%s
Write a short factual summary of the period: plain statements of what happened.
%s

Answer with one JSON object only: {"title": "a factual headline, at most 100 characters",
"description": "two to four sentences", "key_developments": ["three to five of the entries, restated briefly"],
"entities_in_focus": ["names that appear in the entries"],
"overall_trend": "rising|steady|falling|mixed (how much was recorded compared with the entries' own pattern, not a judgement)"}`,
		scope, period, len(es), eventLines(es, 280), strings.ReplaceAll(FidelityRules, "numbered items", "entries"))
}

func unionEvidence(es []*Event, n int) []Evidence {
	var out []Evidence
	seen := map[string]bool{}
	for _, e := range es {
		for _, v := range e.Evidence {
			k := fmt.Sprintf("%s:%d", v.Kind, v.ID)
			if seen[k] || len(out) >= n {
				continue
			}
			seen[k] = true
			out = append(out, v)
		}
	}
	return out
}

func unionEntities(es []*Event, n int) []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range es {
		for _, x := range e.Entities {
			if !seen[strings.ToLower(x)] && len(out) < n {
				seen[strings.ToLower(x)] = true
				out = append(out, x)
			}
		}
	}
	return out
}

// rollup writes one rollup row from the absorbed events and supersedes them. It returns the row's id (0 = none).
func rollup(ctx context.Context, q Querier, s *Scope, m Model, gran string, start, end time.Time, period string, absorbed []*Event) (int64, error) {
	reply, err := m.Ask(ctx, rollupPrompt(s.Label, period, absorbed))
	if err != nil {
		return 0, err
	}
	var r rollupReply
	if !parseJSON(reply, &r) || strings.TrimSpace(r.Title) == "" {
		return 0, fmt.Errorf("the model's answer is not the JSON object asked for")
	}
	var src strings.Builder
	src.WriteString(period + " " + s.Label + "\n") // the period's own name and the scope may be named
	for _, e := range absorbed {
		src.WriteString(e.Title + " " + e.Description + " " + strings.Join(e.Entities, " ") + " " + e.Date + "\n")
	}
	if !grounded(r.Title+" "+r.Description, strings.ToLower(src.String()), start) {
		return 0, fmt.Errorf("the model's summary has words or numbers that are not in the entries; not stored")
	}
	data := map[string]any{"key_developments": r.KeyDevelopments, "trend": r.Trend, "absorbed": len(absorbed)}
	ev, _ := json.Marshal(unionEvidence(absorbed, evidencePerRollup))
	db, _ := json.Marshal(data)
	n := 0
	for _, e := range absorbed {
		n += e.NItems
	}
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO chronicle_events (scope_id, event_type, title, description, significance, data, entities,
		evidence, n_items, content_hash, event_date, end_date, last_seen, granularity, source, model)
		VALUES ($1, 'rollup', $2, $3, 'medium', $4, $5, $6, $7, $8, $9, $10, $10, $11, 'rollup', $12)
		ON CONFLICT (scope_id, content_hash) DO UPDATE SET title=EXCLUDED.title, description=EXCLUDED.description,
			data=EXCLUDED.data, entities=EXCLUDED.entities, evidence=EXCLUDED.evidence, n_items=EXCLUDED.n_items, model=EXCLUDED.model
		RETURNING id`, s.ID, cut(r.Title, 200), cut(r.Description, 1500), db, unionEntities(absorbed, 30), ev, n,
		Hash(gran, "", s.ID, start.Format(time.DateOnly)), start.Format(time.DateOnly), end.Format(time.DateOnly), gran, m.Label()).Scan(&id)
	if err != nil {
		return 0, err
	}
	ids := make([]int64, len(absorbed))
	for i, e := range absorbed {
		ids[i] = e.ID
	}
	if _, err := q.Exec(ctx, "UPDATE chronicle_events SET superseded_by=$1 WHERE id = ANY($2)", id, ids); err != nil {
		return 0, err
	}
	_, err = q.Exec(ctx, `UPDATE chronicle_events SET is_stale=true WHERE scope_id=$1 AND granularity='daily' AND NOT pinned
		AND superseded_by IS NOT NULL AND event_date < $2 AND NOT is_stale`, s.ID, start.AddDate(0, 0, -staleAfterDays).Format(time.DateOnly))
	return id, err
}

// WeekStart is the Monday of t's week.
func WeekStart(t time.Time) time.Time {
	d := dayStart(t)
	return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
}

// MonthStart is the first of t's month.
func MonthStart(t time.Time) time.Time {
	y, m, _ := t.Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, t.Location())
}

// Weekly absorbs the week's dailies (week: its Monday) into one row. It returns whether a row was written.
func Weekly(ctx context.Context, q Querier, s *Scope, m Model, week time.Time) (bool, error) {
	t0 := time.Now()
	start := WeekStart(week)
	if DoneFor(ctx, q, s.ID, "weekly", start, true) {
		return false, nil
	}
	end := start.AddDate(0, 0, 6)
	dailies, _, err := Events(ctx, q, s.ID, Filter{Granularity: "daily", From: start.Format(time.DateOnly),
		To: end.Format(time.DateOnly), IncludeStale: true, Limit: 300})
	if err != nil {
		return false, err
	}
	dailies = keepIn(dailies, start, end)
	run := Run{Scope: s.ID, Type: "weekly", Date: start, Items: len(dailies)}
	if len(dailies) < minForWeekly {
		run.Status, run.Note = "skipped", fmt.Sprintf("%d entries; a week needs %d", len(dailies), minForWeekly)
		return false, Record(ctx, q, run)
	}
	if m == nil {
		run.Status, run.Note = "no_model", NoModelNote
		return false, Record(ctx, q, run)
	}
	run.Model = m.Label()
	id, err := rollup(ctx, q, s, m, "weekly", start, end, "the week "+start.Format("2 Jan")+" to "+end.Format("2 Jan 2006"), dailies)
	run.Seconds = time.Since(t0).Seconds()
	if err != nil {
		run.Status, run.Note = "failed", cut(err.Error(), 300)
		return false, Record(ctx, q, run)
	}
	run.Status, run.Created = "completed", 1
	if err := Record(ctx, q, run); err != nil {
		return false, err
	}
	return id > 0, nil
}

// keepIn keeps the events whose own date is in [start, end] (the filter also takes rows that last appeared then).
func keepIn(es []*Event, start, end time.Time) []*Event {
	var out []*Event
	a, b := start.Format(time.DateOnly), end.Format(time.DateOnly)
	for _, e := range es {
		if e.Date >= a && e.Date <= b {
			out = append(out, e)
		}
	}
	return out
}

// Monthly absorbs the month's weeks (or, with fewer than two weeks, its dailies) into one row.
func Monthly(ctx context.Context, q Querier, s *Scope, m Model, month time.Time) (bool, error) {
	t0 := time.Now()
	start := MonthStart(month)
	if DoneFor(ctx, q, s.ID, "monthly", start, true) {
		return false, nil
	}
	end := start.AddDate(0, 1, -1)
	f := Filter{From: start.Format(time.DateOnly), To: end.Format(time.DateOnly), IncludeStale: true, Limit: 300}
	f.Granularity = "weekly"
	weeks, _, err := Events(ctx, q, s.ID, f)
	if err != nil {
		return false, err
	}
	absorbed := keepIn(weeks, start, end)
	if len(absorbed) < 2 {
		f.Granularity = "daily"
		dailies, _, err := Events(ctx, q, s.ID, f)
		if err != nil {
			return false, err
		}
		absorbed = keepIn(dailies, start, end)
		if len(absorbed) < minForWeekly {
			absorbed = nil
		}
	}
	run := Run{Scope: s.ID, Type: "monthly", Date: start, Items: len(absorbed)}
	if len(absorbed) == 0 {
		run.Status, run.Note = "skipped", "too little recorded this month"
		return false, Record(ctx, q, run)
	}
	if m == nil {
		run.Status, run.Note = "no_model", NoModelNote
		return false, Record(ctx, q, run)
	}
	run.Model = m.Label()
	id, err := rollup(ctx, q, s, m, "monthly", start, end, start.Format("January 2006"), absorbed)
	run.Seconds = time.Since(t0).Seconds()
	if err != nil {
		run.Status, run.Note = "failed", cut(err.Error(), 300)
		return false, Record(ctx, q, run)
	}
	run.Status, run.Created = "completed", 1
	if err := Record(ctx, q, run); err != nil {
		return false, err
	}
	return id > 0, nil
}

// ── the state paragraph ─────────────────────────────────────────────────────────────────────────────────────

// State is a scope's living summary.
type State struct {
	Summary     string    `json:"summary"`
	KeyEntities []string  `json:"key_entities"`
	Trend       string    `json:"trend"`
	Model       string    `json:"model"`
	NEvents     int       `json:"n_events"`
	Generated   time.Time `json:"generated_at"`
}

// GetState is the scope's state paragraph (nil = none yet).
func GetState(ctx context.Context, q Querier, scope int64) (*State, error) {
	var st State
	err := q.QueryRow(ctx, "SELECT summary, key_entities, coalesce(trend,''), coalesce(model,''), n_events, generated_at FROM chronicle_state WHERE scope_id=$1",
		scope).Scan(&st.Summary, &st.KeyEntities, &st.Trend, &st.Model, &st.NEvents, &st.Generated)
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return nil, nil
		}
		return nil, err
	}
	return &st, nil
}

// stateMaterial is what the state paragraph is written from: pinned rows, the latest months and weeks (the
// latest days when there are no weeks yet) and the latest backfill years.
func stateMaterial(ctx context.Context, q Querier, scope int64) ([]*Event, error) {
	var out []*Event
	for _, f := range []Filter{
		{PinnedOnly: true, Limit: 10, IncludeStale: true},
		{Granularity: "monthly", Limit: 3, IncludeStale: true},
		{Granularity: "weekly", Limit: 4},
		{Granularity: "yearly", Types: []string{"period"}, Limit: 4, IncludeStale: true},
	} {
		es, _, err := Events(ctx, q, scope, f)
		if err != nil {
			return nil, err
		}
		out = append(out, es...)
	}
	weeks := 0
	for _, e := range out {
		if e.Granularity == "weekly" || e.Granularity == "monthly" {
			weeks++
		}
	}
	if weeks == 0 {
		es, _, err := Events(ctx, q, scope, Filter{Granularity: "daily", OnlyCurrent: true, Limit: 15})
		if err != nil {
			return nil, err
		}
		out = append(out, es...)
	}
	seen := map[int64]bool{}
	var uniq []*Event
	for _, e := range out {
		if !seen[e.ID] {
			seen[e.ID] = true
			uniq = append(uniq, e)
		}
	}
	return uniq, nil
}

// RefreshState rewrites the scope's state paragraph (false = nothing to write it from).
func RefreshState(ctx context.Context, q Querier, s *Scope, m Model) (bool, error) {
	if m == nil {
		return false, nil
	}
	es, err := stateMaterial(ctx, q, s.ID)
	if err != nil || len(es) == 0 {
		return false, err
	}
	prompt := fmt.Sprintf(`Chronicle entries for %q (newest first):

%s
Write one plain paragraph (120 to 220 words) on the current state of this for a researcher seeing it for the first
time: the main lines of events, the people and organisations named, what is still open. Name the names the
entries give.
%s

Answer with one JSON object only: {"summary": "the paragraph", "key_entities": ["five to ten names from the entries"],
"trend": "rising|steady|falling|new|mixed (how much is being recorded, not a judgement)"}`,
		s.Label, eventLines(es, 400), strings.ReplaceAll(FidelityRules, "numbered items", "entries"))
	reply, err := m.Ask(ctx, prompt)
	if err != nil {
		return false, err
	}
	var r struct {
		Summary     string   `json:"summary"`
		KeyEntities []string `json:"key_entities"`
		Trend       string   `json:"trend"`
	}
	if !parseJSON(reply, &r) || strings.TrimSpace(r.Summary) == "" {
		return false, fmt.Errorf("the model's answer is not the JSON object asked for")
	}
	var n int
	q.QueryRow(ctx, "SELECT count(*) FROM chronicle_events WHERE scope_id=$1 AND NOT hidden", s.ID).Scan(&n)
	_, err = q.Exec(ctx, `INSERT INTO chronicle_state (scope_id, summary, key_entities, trend, model, n_events) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (scope_id) DO UPDATE SET summary=EXCLUDED.summary, key_entities=EXCLUDED.key_entities, trend=EXCLUDED.trend,
			model=EXCLUDED.model, n_events=EXCLUDED.n_events, generated_at=now()`,
		s.ID, cut(r.Summary, 2500), nonNilS(r.KeyEntities), cut(r.Trend, 20), m.Label(), n)
	return err == nil, err
}

// StaleStates are the scopes with events whose state paragraph is missing or older than stateStaleDays.
func StaleStates(ctx context.Context, q Querier) ([]int64, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT e.scope_id FROM chronicle_events e LEFT JOIN chronicle_state st ON st.scope_id = e.scope_id
		WHERE NOT e.hidden AND (st.scope_id IS NULL OR st.generated_at < now() - make_interval(days => $1)) ORDER BY 1`, stateStaleDays)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// ── the context block ──────────────────────────────────────────────────────────────────────────────────────

// Context is a compact text block for a model's prompt: the state paragraph, pinned rows, the latest month, four
// weeks and seven days; with since, the state paragraph, every row from that date on and the pinned rows. budget
// is in characters.
func Context(ctx context.Context, q Querier, s *Scope, since string, budget int) (string, error) {
	if budget <= 0 {
		budget = 6000
	}
	var b strings.Builder
	st, err := GetState(ctx, q, s.ID)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "[CHRONICLE: %s]\n", s.Label)
	if st != nil {
		trend := ""
		if st.Trend != "" {
			trend = " (trend: " + st.Trend + ")"
		}
		fmt.Fprintf(&b, "State as of %s%s: %s\n", st.Generated.Format(time.DateOnly), trend, st.Summary)
	}
	line := func(e *Event, desc int) { b.WriteString(FormatEvent(e, desc) + "\n") }
	seen := map[int64]bool{}
	section := func(head string, f Filter, desc int) error {
		es, _, err := Events(ctx, q, s.ID, f)
		if err != nil {
			return err
		}
		first := true
		for _, e := range es {
			if seen[e.ID] {
				continue
			}
			if first {
				b.WriteString(head + "\n")
				first = false
			}
			seen[e.ID] = true
			line(e, desc)
		}
		return nil
	}
	if since != "" {
		if err := section("Recorded since "+since+":", Filter{From: since, OnlyCurrent: false, Limit: 60}, 220); err != nil {
			return "", err
		}
	}
	parts := []struct {
		head string
		f    Filter
		desc int
	}{
		{"Pinned:", Filter{PinnedOnly: true, Limit: 10, IncludeStale: true}, 200},
		{"Latest month:", Filter{Granularity: "monthly", Limit: 1, IncludeStale: true}, 400},
		{"Latest weeks:", Filter{Granularity: "weekly", Limit: 4}, 260},
		{"Latest days:", Filter{Granularity: "daily", OnlyCurrent: true, Limit: 7}, 0},
	}
	if since != "" { // a window was asked for: the state, the pinned rows and the window only
		parts = parts[:1]
	}
	for _, x := range parts {
		if err := section(x.head, x.f, x.desc); err != nil {
			return "", err
		}
	}
	b.WriteString("[END CHRONICLE]")
	out := b.String()
	if len(out) > budget {
		out = out[:budget] + "\n…[cut]"
	}
	return out, nil
}

// evidenceRefs names a row's first items: "doc 12 p. 3, news 40".
func evidenceRefs(ev []Evidence, n int) string {
	var parts []string
	for i, v := range ev {
		if i == n {
			parts = append(parts, fmt.Sprintf("+%d more", len(ev)-n))
			break
		}
		switch v.Kind {
		case "doc":
			p := fmt.Sprintf("doc %d", v.ID)
			if v.Page != nil && *v.Page > 0 {
				p += fmt.Sprintf(" p. %d", *v.Page+1)
			}
			parts = append(parts, p)
		case "report":
			parts = append(parts, fmt.Sprintf("report %d", v.ID))
		default:
			parts = append(parts, fmt.Sprintf("%s %d", v.Kind, v.ID))
		}
	}
	return strings.Join(parts, ", ")
}

// FormatEvent is one row as a line of the context block: "- [date type] title (seen …): description {sources}".
func FormatEvent(e *Event, desc int) string {
	var b strings.Builder
	when := e.Date
	if e.EndDate != "" && e.EndDate != e.Date {
		when += " to " + e.EndDate
	}
	occ := ""
	if e.Occurrences > 1 {
		occ = fmt.Sprintf(" (seen on %d days, last %s)", e.Occurrences, e.LastSeen)
	}
	fmt.Fprintf(&b, "- [%s %s] %s%s", when, e.Type, e.Title, occ)
	if desc > 0 {
		if d := cut(e.Description, desc); d != "" {
			b.WriteString(": " + d)
		}
	}
	if refs := evidenceRefs(e.Evidence, 4); refs != "" {
		b.WriteString(" {" + refs + "}")
	}
	return b.String()
}
