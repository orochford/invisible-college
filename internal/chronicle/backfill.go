package chronicle

// The backfill: rows for the decades the library already covers. The daily pass only looks forward; the
// reports, incidents and documents go back to the 1940s and before. For each past year (or month), with no model:
// a count row (reports, incidents, documents, news dated then), a report spike against the five periods before,
// and the flaps that started then; with the model, one call over the period's main incidents, documents and news
// writes the period's summary and up to four developments, each citing its items. Newest first, capped per run,
// and resumable: a period done is not done again (a period done without the model is redone when one is there).

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"dixie/internal/stats"
)

// BackfillOptions say what to build.
type BackfillOptions struct {
	By       string // year | month
	From, To int    // years (0 = 1900, and last year for years / the last full month for months)
	Max      int    // model calls in this run (0 = 40)
	NoModel  bool   // write only what needs no model
	Estimate bool   // count only
}

// Period is one past year or month.
type Period struct {
	Start, End time.Time
	Label      string
	Gran       string // yearly | monthly
	RunType    string
}

// BackfillDefaultMax is the cap on model calls per run.
const BackfillDefaultMax = 40

const backfillMinItems = 3 // fewer items in a period: no model call

// Periods lists the periods to build, newest first: whole years up to last year and, by year, the months of this
// year that are over; by month, every month from From.
func Periods(o BackfillOptions, now time.Time) []Period {
	loc := now.Location()
	from := o.From
	if from <= 0 {
		from = 1900
	}
	var out []Period
	thisYear := now.Year()
	if o.By == "month" {
		last := MonthStart(now).AddDate(0, -1, 0)
		if o.To > 0 && o.To < thisYear {
			last = time.Date(o.To, 12, 1, 0, 0, 0, 0, loc)
		}
		for m := last; m.Year() >= from; m = m.AddDate(0, -1, 0) {
			out = append(out, Period{Start: m, End: m.AddDate(0, 1, -1), Label: m.Format("January 2006"), Gran: "monthly", RunType: "backfill_month"})
		}
		return out
	}
	to := thisYear - 1
	if o.To > 0 && o.To < to {
		to = o.To
	}
	if o.To == 0 || o.To >= thisYear {
		for m := MonthStart(now).AddDate(0, -1, 0); m.Year() == thisYear; m = m.AddDate(0, -1, 0) {
			out = append(out, Period{Start: m, End: m.AddDate(0, 1, -1), Label: m.Format("January 2006"), Gran: "monthly", RunType: "backfill_month"})
		}
	}
	for y := to; y >= from; y-- {
		s := time.Date(y, 1, 1, 0, 0, 0, 0, loc)
		out = append(out, Period{Start: s, End: time.Date(y, 12, 31, 0, 0, 0, 0, loc), Label: strconv.Itoa(y), Gran: "yearly", RunType: "backfill_year"})
	}
	return out
}

// periodKey is how a period is written in the data's text dates: "1952" or "1952-07".
func (p Period) key() string {
	if p.Gran == "yearly" {
		return p.Start.Format("2006")
	}
	return p.Start.Format("2006-01")
}

// periodCounts are the items per period key, for the estimate and the spike test.
type periodCounts struct {
	Reports, Incidents, Docs, News map[string]int
}

func (c periodCounts) items(k string) int { return c.Incidents[k] + c.Docs[k] + c.News[k] }

// counts reads per-year or per-month counts of the scope's dated items in one query per table.
func counts(ctx context.Context, q Querier, s *Scope, o Options, monthly bool) (periodCounts, error) {
	c := periodCounts{map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}}
	keyOf := func(text, year string) string {
		if monthly {
			return "CASE WHEN " + text + " ~ '^\\d{4}-\\d{2}' THEN left(" + text + ", 7) END"
		}
		return "coalesce(" + year + "::text, substring(" + text + " from '^(\\d{4})'))"
	}
	run := func(m map[string]int, sql string, a *sqlArgs) error {
		rows, err := q.Query(ctx, sql, a.v...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k *string
			var n int
			if err := rows.Scan(&k, &n); err != nil {
				return err
			}
			if k != nil {
				m[*k] += n
			}
		}
		return rows.Err()
	}
	if o.Sightings {
		a := &sqlArgs{}
		if err := run(c.Reports, "SELECT "+keyOf("s.date", "s.year")+" k, count(*) FROM sightings s WHERE "+s.reportPred(a)+" GROUP BY 1", a); err != nil {
			return c, err
		}
		a = &sqlArgs{}
		if err := run(c.Incidents, "SELECT "+keyOf("ev.date", "ev.year")+" k, count(*) FROM events ev WHERE "+s.incidentPred(a)+" GROUP BY 1", a); err != nil {
			return c, err
		}
	}
	a := &sqlArgs{}
	if err := run(c.Docs, "SELECT "+keyOf("d.published", "NULL::int")+" k, count(*) FROM documents d WHERE "+s.docPred(a)+" GROUP BY 1", a); err != nil {
		return c, err
	}
	a = &sqlArgs{}
	if err := run(c.News, "SELECT "+keyOf("to_char(i.published, 'YYYY-MM-DD')", "NULL::int")+
		" k, count(*) FROM rss_items i WHERE i.published IS NOT NULL AND (i.relevance IS NULL OR i.relevance >= 2) AND "+s.newsPred(a)+" GROUP BY 1", a); err != nil {
		return c, err
	}
	return c, nil
}

// BackfillPlan is what a backfill would do.
type BackfillPlan struct {
	Periods    int `json:"periods"`     // periods with something in them, not done yet
	ModelCalls int `json:"model_calls"` // of those, the ones with enough for a model call
	ThisRun    int `json:"this_run"`    // model calls this run would make (the cap)
	Done       int `json:"done"`
	CountsOnly int `json:"counts_only"` // of Periods, the ones built without a model so far (counts, spikes, flaps)
	From, To   string
}

// Estimate counts the periods still to build and the model calls they need.
func Estimate(ctx context.Context, q Querier, s *Scope, o Options, bo BackfillOptions, now time.Time) (BackfillPlan, error) {
	var p BackfillPlan
	if err := s.Resolve(ctx, q, o.Workspace); err != nil {
		return p, err
	}
	periods := Periods(bo, now)
	cy, err := counts(ctx, q, s, o, false)
	if err != nil {
		return p, err
	}
	cm := cy
	if bo.By == "month" || len(periods) > 0 && periods[0].Gran == "monthly" {
		if cm, err = counts(ctx, q, s, o, true); err != nil {
			return p, err
		}
	}
	done := map[string]string{}
	rows, err := q.Query(ctx, "SELECT run_type || run_date::text, status FROM chronicle_runs WHERE scope_id=$1 AND run_type LIKE 'backfill_%'", s.ID)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var k, st string
		if rows.Scan(&k, &st) == nil {
			done[k] = st
		}
	}
	rows.Close()
	maxCalls := bo.Max
	if maxCalls <= 0 {
		maxCalls = BackfillDefaultMax
	}
	for _, per := range periods {
		c := cy
		if per.Gran == "monthly" {
			c = cm
		}
		k := per.key()
		n := c.items(k) + c.Reports[k]
		if n == 0 {
			continue
		}
		st := done[per.RunType+per.Start.Format(time.DateOnly)]
		needModel := !bo.NoModel && c.items(k) >= backfillMinItems
		if st == "completed" || st == "skipped" || (st == "no_model" || st == "sql_only") && !needModel {
			p.Done++
			continue
		}
		p.Periods++
		if st == "no_model" || st == "sql_only" {
			p.CountsOnly++
		}
		if p.To == "" {
			p.To = per.Label
		}
		p.From = per.Label
		if needModel {
			p.ModelCalls++
		}
	}
	p.ThisRun = min(p.ModelCalls, maxCalls)
	if bo.NoModel {
		p.ThisRun = 0
	}
	return p, nil
}

// periodItems reads what the model is shown for a period: the incidents described in the most documents, the documents
// published then, and the news items published then.
func periodItems(ctx context.Context, q Querier, s *Scope, o Options, per Period) ([]item, error) {
	var out []item
	k := per.key()
	if o.Sightings {
		a := &sqlArgs{}
		like := a.add(k + "%")
		rows, err := q.Query(ctx, `SELECT ev.id, coalesce(ev.date, ev.year::text, ''), coalesce(ev.place, ''), coalesce(ev.country, ''),
			left(coalesce(ev.summary, ''), 500), ev.n_documents, coalesce(ev.outcome, ''),
			(SELECT min(es.sighting_id) FROM event_sightings es WHERE es.event_id = ev.id)
			FROM events ev WHERE coalesce(ev.date, ev.year::text) LIKE `+like+` AND `+s.incidentPred(a)+`
			ORDER BY ev.n_documents DESC, ev.n_reports DESC, ev.id LIMIT 8`, a.v...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var date, place, country, summary, outcome string
			var ndoc int
			var first *int64
			if err := rows.Scan(&id, &date, &place, &country, &summary, &ndoc, &outcome, &first); err != nil {
				rows.Close()
				return nil, err
			}
			where := strings.Join(nonEmpty(place, country), ", ")
			text := fmt.Sprintf("Incident %s, %s, described in %d document(s)", date, firstNonEmpty(where, "place unknown"), ndoc)
			if outcome != "" {
				text += ", outcome: " + outcome
			}
			if summary = cut(plain(summary), 400); summary != "" {
				text += ": " + summary
			}
			ev := Evidence{Kind: "incident", ID: id, Title: cut(date+" "+where, 160), Date: date}
			if first != nil {
				ev.Doc = *first // the incident's first report, for the link
			}
			out = append(out, item{ev: ev, text: text})
		}
		rows.Close()
	}
	a := &sqlArgs{}
	like := a.add(k + "%")
	rows, err := q.Query(ctx, `SELECT d.id, coalesce(d.title,''), left(coalesce(d.meta->>'description',''), 400), coalesce(d.published,'')
		FROM documents d WHERE d.published LIKE `+like+` AND `+s.docPred(a)+` ORDER BY d.id LIMIT 4`, a.v...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var title, desc, pub string
		if err := rows.Scan(&id, &title, &desc, &pub); err != nil {
			rows.Close()
			return nil, err
		}
		text := "Document published " + pub + ": " + plain(title)
		if desc = cut(plain(desc), 300); desc != "" {
			text += " — " + desc
		}
		out = append(out, item{ev: Evidence{Kind: "doc", ID: id, Title: cut(plain(title), 160), Page: pint(0), Date: pub}, text: text})
	}
	rows.Close()
	a = &sqlArgs{}
	like = a.add(k + "%")
	rows, err = q.Query(ctx, `SELECT i.id, coalesce(i.title,''), left(coalesce(i.summary,''), 800), coalesce(nullif(i.resolved_link,''), i.link, ''),
		to_char(i.published, 'YYYY-MM-DD') FROM rss_items i WHERE to_char(i.published, 'YYYY-MM-DD') LIKE `+like+`
		AND (i.relevance IS NULL OR i.relevance >= 2) AND `+s.newsPred(a)+` ORDER BY i.relevance DESC NULLS LAST, i.id LIMIT 6`, a.v...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var title, summary, link, pub string
		if err := rows.Scan(&id, &title, &summary, &link, &pub); err != nil {
			rows.Close()
			return nil, err
		}
		text := "News " + pub + ": " + plain(title)
		if summary = cut(plain(summary), 300); summary != "" {
			text += " — " + summary
		}
		out = append(out, item{ev: Evidence{Kind: "news", ID: id, Title: cut(plain(title), 160), URL: link, Date: pub}, text: text})
	}
	rows.Close()
	return out, nil
}

func periodPrompt(scope string, per Period, counts string, items []item) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are writing the chronicle of %q for %s, from the research library's own records.\n\n", scope, per.Label)
	b.WriteString("What the library holds for this period: " + counts + "\n\nItems:\n")
	for i, it := range items {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, cut(it.text, 520))
	}
	fmt.Fprintf(&b, `
Write the chronicle of this period from these items:
- title: a factual headline for the period, at most 100 characters.
- summary: two to four sentences on what the items show happened.
- developments: at most %d concrete events from the items (an incident, a release, a statement), each with
  "title", "description" (one or two sentences), "date" (YYYY-MM-DD, YYYY-MM or YYYY, as the item gives it),
  "significance" (low|medium|high) and "items" (the numbers of the items it comes from, at least one).
%s

Answer with one JSON object only: {"title": "...", "summary": "...", "items": [numbers the summary rests on],
"developments": [...]}`, maxDevelopments, FidelityRules)
	return b.String()
}

// backfillPace is the pause between model calls (tests set it to 0).
var backfillPace = 3 * time.Second

// BackfillResult counts what a run did.
type BackfillResult struct {
	Periods, Rows, ModelCalls int
	Left                      int // periods still to do after this run
	ModelFailed               int // model calls whose answer could not be used (the period keeps its counts; retried next run)
	Stopped                   string
}

// Backfill builds the periods newest first until the model-call cap; say reports progress.
func Backfill(ctx context.Context, q Querier, s *Scope, o Options, bo BackfillOptions, m Model, now time.Time, say func(string)) (BackfillResult, error) {
	var r BackfillResult
	if say == nil {
		say = func(string) {}
	}
	if err := s.Resolve(ctx, q, o.Workspace); err != nil {
		return r, err
	}
	if bo.NoModel {
		m = nil
	}
	maxCalls := bo.Max
	if maxCalls <= 0 {
		maxCalls = BackfillDefaultMax
	}
	periods := Periods(bo, now)
	cy, err := counts(ctx, q, s, o, false)
	if err != nil {
		return r, err
	}
	cm, err := counts(ctx, q, s, o, true)
	if err != nil {
		return r, err
	}
	for i, per := range periods {
		if ctx.Err() != nil {
			r.Stopped = "stopped"
			return r, nil
		}
		c := cy
		if per.Gran == "monthly" {
			c = cm
		}
		k := per.key()
		if c.items(k)+c.Reports[k] == 0 {
			continue
		}
		needModel := m != nil && c.items(k) >= backfillMinItems
		if DoneFor(ctx, q, s.ID, per.RunType, per.Start, needModel) {
			continue
		}
		if needModel && r.ModelCalls >= maxCalls {
			r.Left = len(periods) - i
			r.Stopped = fmt.Sprintf("reached the cap of %d model calls", maxCalls)
			break
		}
		if needModel && r.ModelCalls > 0 && backfillPace > 0 { // keep under the provider's rate limit
			select {
			case <-ctx.Done():
				r.Stopped = "stopped"
				return r, nil
			case <-time.After(backfillPace):
			}
		}
		n, calls, err := backfillPeriod(ctx, q, s, o, per, c, m, needModel)
		r.ModelCalls += calls
		if err != nil {
			say(fmt.Sprintf("%s: %v", per.Label, err))
			continue
		}
		r.Periods++
		r.Rows += n
		line := fmt.Sprintf("%s: %d row(s)", per.Label, n)
		if calls > 0 {
			var st, note string
			_ = q.QueryRow(ctx, "SELECT status, coalesce(note,'') FROM chronicle_runs WHERE scope_id=$1 AND run_type=$2 AND run_date=$3",
				s.ID, per.RunType, per.Start.Format(time.DateOnly)).Scan(&st, &note)
			switch {
			case st == "failed":
				r.ModelFailed++
				line += ", counts only: the model call failed (" + note + ")"
			case note != "":
				line += ", written by the model (" + note + ")"
			default:
				line += ", written by the model"
			}
		}
		say(line)
	}
	return r, nil
}

// prior is the mean count of the five periods of the same kind before per (0 = none had any).
func prior(c map[string]int, per Period) float64 {
	sum := 0
	for i := 1; i <= 5; i++ {
		var k string
		if per.Gran == "yearly" {
			k = per.Start.AddDate(-i, 0, 0).Format("2006")
		} else {
			k = per.Start.AddDate(0, -i, 0).Format("2006-01")
		}
		sum += c[k]
	}
	return float64(sum) / 5
}

func backfillPeriod(ctx context.Context, q Querier, s *Scope, o Options, per Period, c periodCounts, m Model, needModel bool) (int, int, error) {
	t0 := time.Now()
	k := per.key()
	date, end := per.Start.Format(time.DateOnly), per.End.Format(time.DateOnly)
	var parts []string
	if o.Sightings {
		parts = append(parts, plural(c.Reports[k], "report")+" dated then", plural(c.Incidents[k], "incident"))
	}
	parts = append(parts, plural(c.Docs[k], "document")+" published then", plural(c.News[k], "news item"))
	countText := strings.Join(parts, ", ")
	rows := 0
	write := func(e *Event) error {
		e.Granularity, e.EndDate = per.Gran, end
		if e.Source == "" {
			e.Source = "backfill"
		}
		day := per.Start
		if ds, ok := e.Data["date"].(string); ok { // a development with its own full date sits on that day
			if t, err := time.ParseInLocation(time.DateOnly, ds, per.Start.Location()); err == nil && !t.Before(per.Start) && !t.After(per.End) {
				day = t
			}
		}
		out, err := Upsert(ctx, q, s.ID, e, day)
		if out == "created" {
			rows++
		}
		return err
	}
	items, err := periodItems(ctx, q, s, o, per)
	if err != nil {
		return rows, 0, err
	}
	var incidents []item
	for _, it := range items {
		if it.ev.Kind == "incident" {
			incidents = append(incidents, it)
		}
	}
	// a report spike against the five periods before
	if n := c.Reports[k]; o.Sightings && n >= 20 {
		mean := prior(c.Reports, per)
		if mean > 0 && float64(n) >= 2*mean && stats.PoissonTail(n, mean) < 0.001 {
			if err := write(&Event{Type: "report_spike", Title: fmt.Sprintf("Report spike in %s: %d reports (the five %s before averaged %.0f)",
				per.Label, n, map[bool]string{true: "years", false: "months"}[per.Gran == "yearly"], mean),
				Description: fmt.Sprintf("The library holds %d reports dated %s, against an average of %.1f for each of the five %s before (Poisson p %.1e).",
					n, per.Label, mean, map[bool]string{true: "years", false: "months"}[per.Gran == "yearly"], stats.PoissonTail(n, mean)),
				Significance: map[bool]string{true: "high", false: "medium"}[float64(n) >= 4*mean], NItems: n,
				Data: map[string]any{"count": n, "mean_prior_5": round2(mean)}, Source: "backfill", noBump: true,
				Evidence: evidenceOf(incidents, 6),
				hash:     Hash("report_spike", per.RunType+"|"+k, s.ID, "")}); err != nil {
				return rows, 0, err
			}
		}
	}
	// the flaps that started in the period
	if o.Flaps {
		a := &sqlArgs{}
		like := a.add(k + "%")
		frows, err := q.Query(ctx, `SELECT f.id, coalesce(f.name,''), coalesce(f.start_date,''), coalesce(f.end_date,''), f.days,
			coalesce(f.place,''), coalesce(f.country,''), f.n_reports, f.n_documents, coalesce(f.ratio,0), coalesce(f.p,1)
			FROM flaps f WHERE f.run_id = (SELECT max(id) FROM flap_runs) AND f.start_date LIKE `+like+` AND `+s.flapPred(a)+`
			ORDER BY f.p NULLS LAST LIMIT 6`, a.v...)
		if err != nil {
			return rows, 0, err
		}
		var fl []*Event
		for frows.Next() {
			var id int64
			var name, start, fend, place, country string
			var days, nrep, ndoc int
			var ratio, p float64
			if err := frows.Scan(&id, &name, &start, &fend, &days, &place, &country, &nrep, &ndoc, &ratio, &p); err != nil {
				frows.Close()
				return rows, 0, err
			}
			where := strings.Join(nonEmpty(place, country), ", ")
			fl = append(fl, &Event{Type: "flap", Title: "Flap: " + firstNonEmpty(name, where+" "+start),
				Description: fmt.Sprintf("A wave of %d reports in %d days around %s (%s to %s), %.1f times the expected rate (Poisson p %.1e), from %d documents.",
					nrep, days, firstNonEmpty(where, "one place"), start, fend, ratio, p, ndoc),
				Significance: map[bool]string{true: "high", false: "medium"}[p < 1e-6], Evidence: []Evidence{{Kind: "flap", ID: id, Title: name}},
				NItems: nrep, Data: map[string]any{"flap": id, "start": start, "end": fend, "date": start}, noBump: true,
				hash: Hash("flap", fmt.Sprintf("backfill|%d|%s", id, start), s.ID, "")})
		}
		frows.Close()
		for _, e := range fl {
			if err := write(e); err != nil {
				return rows, 0, err
			}
		}
	}
	period := &Event{Type: "period", Title: per.Label + " in the library: " + countText,
		Description: "The library holds " + countText + " for " + per.Label + ".", Significance: "low",
		Data:     map[string]any{"reports": c.Reports[k], "incidents": c.Incidents[k], "documents": c.Docs[k], "news": c.News[k]},
		Evidence: evidenceOf(items, 8), NItems: c.Reports[k] + c.items(k), Source: "backfill"}
	calls := 0
	status, note, model := "completed", "", ""
	var devs []*Event
	if needModel {
		calls = 1
		model = m.Label()
		reply, err := m.Ask(ctx, periodPrompt(s.Label, per, countText, items))
		var got struct {
			Title        string     `json:"title"`
			Summary      string     `json:"summary"`
			Items        []any      `json:"items"`
			Developments []devReply `json:"developments"`
		}
		switch {
		case err != nil:
			status, note = "failed", "model: "+cut(err.Error(), 200)
		case !parseJSON(reply, &got):
			status, note = "failed", "the model's answer is not the JSON object asked for"
		default:
			var src strings.Builder
			for _, it := range items {
				src.WriteString(it.text + "\n")
			}
			if t := cut(strings.Join(strings.Fields(got.Title), " "), 120); t != "" &&
				grounded(t+" "+got.Summary, strings.ToLower(src.String()+" "+countText), per.Start) {
				period.Title = per.Label + ": " + strings.TrimPrefix(t, per.Label+": ")
				period.Description = cut(strings.Join(strings.Fields(got.Summary), " "), 900) + " (The library holds " + countText + ".)"
				period.Source, period.Model = "model", model
				if idx := itemIndexes(got.Items, len(items)); len(idx) > 0 {
					period.Evidence = nil
					for _, i := range idx {
						period.Evidence = append(period.Evidence, items[i].ev)
					}
				}
			} else {
				note = "the period summary used words or numbers not in its items; kept the counts only"
			}
			raw := struct {
				Developments []map[string]any `json:"developments"`
			}{}
			parseJSON(reply, &raw)
			for i, d := range got.Developments {
				if len(devs) == maxDevelopments {
					break
				}
				e := checked(d, items, nil, per.Start)
				if e == nil {
					continue
				}
				e.Model, e.Granularity = model, per.Gran
				if i < len(raw.Developments) {
					if ds, ok := raw.Developments[i]["date"].(string); ok && strings.HasPrefix(ds, per.key()) {
						e.Data = map[string]any{"date": ds}
					}
				}
				devs = append(devs, e)
			}
		}
	} else if m == nil && c.items(k) >= backfillMinItems {
		status, note = "no_model", NoModelNote
	}
	// the period row: identity-keyed, rewritten when the model later writes it
	ev, _ := json.Marshal(nonNil(period.Evidence))
	data, _ := json.Marshal(period.Data)
	tag, err := q.Exec(ctx, `INSERT INTO chronicle_events (scope_id, event_type, title, description, significance, data, evidence, n_items,
		content_hash, event_date, end_date, last_seen, granularity, source, model)
		VALUES ($1, 'period', $2, $3, 'low', $4, $5, $6, $7, $8, $9, $8, $10, $11, $12)
		ON CONFLICT (scope_id, content_hash) DO UPDATE SET title=EXCLUDED.title, description=EXCLUDED.description, data=EXCLUDED.data,
			evidence=EXCLUDED.evidence, n_items=EXCLUDED.n_items, source=EXCLUDED.source, model=EXCLUDED.model
			WHERE NOT chronicle_events.hidden AND (EXCLUDED.model IS NOT NULL OR chronicle_events.model IS NULL)`,
		s.ID, cut(period.Title, 300), cut(period.Description, 1200), data, ev, period.NItems,
		Hash("period", per.RunType+"|"+k, s.ID, ""), date, end, per.Gran, period.Source, nilIfEmpty(period.Model))
	if err != nil {
		return rows, calls, err
	}
	rows += int(tag.RowsAffected())
	sortBySig(devs)
	for _, e := range devs {
		e.Source = "model"
		if err := write(e); err != nil {
			return rows, calls, err
		}
	}
	return rows, calls, Record(ctx, q, Run{Scope: s.ID, Type: per.RunType, Date: per.Start, Status: status, Items: len(items),
		Created: rows, Model: model, Note: note, Seconds: time.Since(t0).Seconds()})
}
