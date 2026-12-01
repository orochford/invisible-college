package chronicle

// One scope's day: the items that arrived (news, documents, reports), the SQL detectors, and the one model pass.

import (
	"context"
	"fmt"
	"html"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"dixie/internal/stats"
)

const (
	maxDailyEvents  = 12 // rows a scope's day may add
	modelMaxItems   = 12 // items shown to the model
	modelMinItems   = 2  // fewer: no model call
	knownTitleDays  = 14 // the recent titles shown to the model
	maxDevelopments = 4
)

// item is one thing that arrived, as evidence and as the model sees it.
type item struct {
	ev    Evidence
	text  string // what the model is shown (title and summary)
	score float64
}

// dayItems is what a scope's day brought.
type dayItems struct {
	News, Docs, Reports    []item
	NNews, NDocs, NReports int
	NFresh                 int // reports that describe the last year (not old reports imported)
	NBacklog               int // news items that arrived that day but were published more than 3 days before
	Releases               map[string][]item
	Library                map[string]*libGroup
}

type libGroup struct {
	Docs     []item
	NDocs    int
	NReports int
	MinYear  int
	MaxYear  int
}

// freshNews: a news item published at most three days before it arrived (or with no date). Older ones are a
// feed's backlog: they count in the backfill, by their own date, not as news of the day they arrived.
const freshNews = "(coalesce(i.published, i.created_at) >= i.created_at - interval '3 days')"

var tagRe = regexp.MustCompile(`<[^>]*>`)

// plain is text without HTML tags or entities, on one line.
func plain(s string) string {
	return strings.Join(strings.Fields(html.UnescapeString(tagRe.ReplaceAllString(s, " "))), " ")
}

func pint(n int) *int { return &n }

// gather reads the scope's items that arrived in [d0, d1).
func gather(ctx context.Context, q Querier, s *Scope, o Options, d0, d1 time.Time) (*dayItems, error) {
	out := &dayItems{Releases: map[string][]item{}, Library: map[string]*libGroup{}}
	a := &sqlArgs{}
	from, to := a.add(d0), a.add(d1)
	pred := s.newsPred(a)
	rows, err := q.Query(ctx, `SELECT i.id, coalesce(i.title,''), left(coalesce(i.summary,''), 1200), coalesce(f.title,''),
		coalesce(nullif(i.resolved_link,''), i.link, ''), coalesce(i.relevance, 0), coalesce(i.published, i.created_at),
		`+freshNews+`
		FROM rss_items i LEFT JOIN rss_feeds f ON f.id = i.feed_id
		WHERE i.created_at >= `+from+` AND i.created_at < `+to+` AND (i.relevance IS NULL OR i.relevance >= 2) AND `+pred+`
		ORDER BY i.relevance DESC NULLS LAST, i.id`, a.v...)
	if err != nil {
		return nil, fmt.Errorf("news: %w", err)
	}
	for rows.Next() {
		var id int64
		var title, summary, feed, link string
		var rel int
		var pub time.Time
		var fresh bool
		if err := rows.Scan(&id, &title, &summary, &feed, &link, &rel, &pub, &fresh); err != nil {
			rows.Close()
			return nil, err
		}
		if !fresh { // an old article a feed brought in late (a new subscription's backlog): not news of this day
			out.NBacklog++
			continue
		}
		out.NNews++
		title, summary = plain(title), cut(plain(summary), 300)
		text := title
		if summary != "" && !strings.HasPrefix(summary, title) {
			text += " — " + summary
		}
		if feed != "" {
			text += " (" + feed + ")"
		}
		out.News = append(out.News, item{ev: Evidence{Kind: "news", ID: id, Title: cut(title, 160), URL: link,
			Date: pub.Format(time.DateOnly)}, text: text, score: float64(rel)})
	}
	rows.Close()

	a = &sqlArgs{}
	from, to = a.add(d0), a.add(d1)
	pred = s.docPred(a)
	rows, err = q.Query(ctx, `SELECT d.id, coalesce(d.title,''), left(coalesce(d.meta->>'description',''), 600),
		coalesce(c.name, ''), coalesce(d.meta->>'release', ''),
		coalesce((SELECT coalesce(nullif(f.collection, ''), f.name) FROM feeds f WHERE f.collection IN (c.name, c.slug) OR f.name IN (c.name, c.slug) ORDER BY f.id LIMIT 1), ''),
		coalesce((SELECT coalesce(nullif(f.collection, ''), f.name) FROM feed_checks k JOIN feeds f ON f.id = k.feed_id WHERE d.id = ANY(k.document_ids) ORDER BY k.id DESC LIMIT 1), '')
		FROM documents d LEFT JOIN collections c ON c.id = d.collection_id
		WHERE d.created_at >= `+from+` AND d.created_at < `+to+` AND `+pred+` ORDER BY d.id`, a.v...)
	if err != nil {
		return nil, fmt.Errorf("documents: %w", err)
	}
	for rows.Next() {
		var id int64
		var title, desc, coll, release, feedColl, feedCheck string
		if err := rows.Scan(&id, &title, &desc, &coll, &release, &feedColl, &feedCheck); err != nil {
			rows.Close()
			return nil, err
		}
		out.NDocs++
		title, desc = plain(title), cut(plain(desc), 300)
		it := item{ev: Evidence{Kind: "doc", ID: id, Title: cut(title, 160), Page: pint(0)}, text: title}
		if desc != "" {
			it.text += " — " + desc
		}
		if coll != "" {
			it.text += " (collection " + coll + ")"
		}
		src := firstNonEmpty(feedCheck, feedColl, releaseHost(release))
		if src != "" {
			it.score = 2
			out.Releases[src] = append(out.Releases[src], it)
		} else {
			key := firstNonEmpty(coll, "no collection")
			g := out.Library[key]
			if g == nil {
				g = &libGroup{}
				out.Library[key] = g
			}
			g.NDocs++
			if len(g.Docs) < 12 {
				g.Docs = append(g.Docs, it)
			}
		}
		out.Docs = append(out.Docs, it)
	}
	rows.Close()
	sort.SliceStable(out.Docs, func(i, j int) bool { return out.Docs[i].score > out.Docs[j].score })

	if o.Sightings {
		a = &sqlArgs{}
		from, to = a.add(d0), a.add(d1)
		pred = s.reportPred(a)
		fresh := a.add(d0.Year() - 1)
		rows, err = q.Query(ctx, `SELECT s.id, s.document_id, s.page_idx, coalesce(s.date, s.year::text, ''), coalesce(s.location, ''),
			left(coalesce(s.summary, ''), 400), coalesce(s.year, 0), coalesce(c.name, '')
			FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
			WHERE s.created_at >= `+from+` AND s.created_at < `+to+` AND `+pred+`
			ORDER BY (coalesce(s.year, 0) >= `+fresh+`) DESC, s.id`, a.v...)
		if err != nil {
			return nil, fmt.Errorf("reports: %w", err)
		}
		for rows.Next() {
			var id, doc int64
			var page *int
			var date, place, summary, coll string
			var year int
			if err := rows.Scan(&id, &doc, &page, &date, &place, &summary, &year, &coll); err != nil {
				rows.Close()
				return nil, err
			}
			out.NReports++
			key := firstNonEmpty(coll, "no collection")
			g := out.Library[key]
			if g == nil {
				g = &libGroup{}
				out.Library[key] = g
			}
			g.NReports++
			if year > 0 && (g.MinYear == 0 || year < g.MinYear) {
				g.MinYear = year
			}
			if year > g.MaxYear {
				g.MaxYear = year
			}
			if year >= d0.Year()-1 {
				out.NFresh++
				if len(out.Reports) < 60 {
					summary = cut(plain(summary), 300)
					label := strings.TrimSpace(strings.Join(nonEmpty(date, place), ", "))
					out.Reports = append(out.Reports, item{ev: Evidence{Kind: "report", ID: id, Doc: doc, Page: page,
						Title: cut(label+": "+summary, 160), Date: date}, text: "Report (" + label + "): " + summary})
				}
			}
		}
		rows.Close()
	}
	return out, nil
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			return strings.TrimSpace(x)
		}
	}
	return ""
}

func nonEmpty(xs ...string) []string {
	var out []string
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			out = append(out, strings.TrimSpace(x))
		}
	}
	return out
}

// releaseHost is the site of a release page ("www.aaro.mil").
func releaseHost(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	if i := strings.IndexAny(u, "/?#"); i >= 0 {
		u = u[:i]
	}
	return u
}

func evidenceOf(items []item, n int) []Evidence {
	var out []Evidence
	for i, it := range items {
		if i == n {
			break
		}
		out = append(out, it.ev)
	}
	return out
}

// ── detectors (no model) ────────────────────────────────────────────────────────────────────────────────────

// rate is a day's count against the mean of the days before.
func rateNote(n int, mean float64) string {
	return fmt.Sprintf("%d (usual %.1f a day)", n, mean)
}

// newsSpike: the scope's news items that day against the mean of the 14 days before.
func newsSpike(ctx context.Context, q Querier, s *Scope, d0 time.Time, it *dayItems) (*Event, error) {
	n := it.NNews
	if n < 5 {
		return nil, nil
	}
	a := &sqlArgs{}
	from, to := a.add(d0.AddDate(0, 0, -14)), a.add(d0)
	var prior int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM rss_items i WHERE i.created_at >= `+from+` AND i.created_at < `+to+
		` AND (i.relevance IS NULL OR i.relevance >= 2) AND `+freshNews+` AND `+s.newsPred(a), a.v...).Scan(&prior); err != nil {
		return nil, err
	}
	mean := float64(prior) / 14
	if mean <= 0 || float64(n) < 2*mean || stats.PoissonTail(n, mean) > 0.01 {
		return nil, nil
	}
	sig := "medium"
	if float64(n) >= 3*mean {
		sig = "high"
	}
	return &Event{Type: "news_spike", Title: "News spike: " + rateNote(n, mean) + " news items",
		Description:  fmt.Sprintf("%d news items on this arrived that day; the 14 days before averaged %.1f a day.", n, mean),
		Significance: sig, Data: map[string]any{"count": n, "mean_14d": round2(mean), "p": stats.PoissonTail(n, mean)},
		Evidence: evidenceOf(it.News, 10), NItems: n, Source: "detector", dated: true}, nil
}

// reportSpike: new reports describing the last year, against the mean of the 28 days before (Poisson tail, as
// the flaps analysis tests a wave against its background rate). Imports of old reports are not counted.
func reportSpike(ctx context.Context, q Querier, s *Scope, d0 time.Time, it *dayItems) (*Event, error) {
	n := it.NFresh
	if n < 5 {
		return nil, nil
	}
	a := &sqlArgs{}
	from, to := a.add(d0.AddDate(0, 0, -28)), a.add(d0)
	var prior int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM sightings s WHERE s.created_at >= `+from+` AND s.created_at < `+to+
		` AND s.year >= extract(year FROM s.created_at)::int - 1 AND `+s.reportPred(a), a.v...).Scan(&prior); err != nil {
		return nil, err
	}
	mean := math.Max(float64(prior)/28, 0.1) // a quiet month is a rate of about none, not of nothing
	p := stats.PoissonTail(n, mean)
	if float64(n) < 3*mean || p > 0.001 {
		return nil, nil
	}
	sig := "medium"
	if float64(n) >= 6*mean && n >= 10 {
		sig = "high"
	}
	return &Event{Type: "report_spike", Title: "Report spike: " + rateNote(n, float64(prior)/28) + " new reports",
		Description: fmt.Sprintf("%d new reports of recent sightings were added that day; the 28 days before averaged %.1f a day (Poisson p %.1e).",
			n, float64(prior)/28, p),
		Significance: sig, Data: map[string]any{"count": n, "mean_28d": round2(float64(prior) / 28), "p": p},
		Evidence: evidenceOf(it.Reports, 12), NItems: n, Source: "detector", dated: true}, nil
}

// newFlaps: waves in the latest flaps run that ended within 60 days of the day, once each.
func newFlaps(ctx context.Context, q Querier, s *Scope, d0 time.Time) ([]*Event, error) {
	a := &sqlArgs{}
	since := a.add(d0.AddDate(0, 0, -60).Format(time.DateOnly))
	rows, err := q.Query(ctx, `SELECT f.id, coalesce(f.name,''), coalesce(f.start_date,''), coalesce(f.end_date,''), f.days,
		coalesce(f.place,''), coalesce(f.country,''), f.n_reports, f.n_documents, coalesce(f.ratio, 0), coalesce(f.p, 1),
		coalesce(f.lat, 0), coalesce(f.lon, 0),
		(SELECT array_agg(fr.sighting_id ORDER BY fr.sighting_id) FROM (SELECT sighting_id FROM flap_reports WHERE flap_id = f.id LIMIT 5) fr)
		FROM flaps f WHERE f.run_id = (SELECT max(id) FROM flap_runs) AND f.end_date >= `+since+` AND `+s.flapPred(a)+
		` ORDER BY f.p NULLS LAST LIMIT 5`, a.v...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		var id int64
		var name, start, end, place, country string
		var days, nrep, ndoc int
		var ratio, p, lat, lon float64
		var reps []int64
		if err := rows.Scan(&id, &name, &start, &end, &days, &place, &country, &nrep, &ndoc, &ratio, &p, &lat, &lon, &reps); err != nil {
			return nil, err
		}
		where := strings.Join(nonEmpty(place, country), ", ")
		ev := []Evidence{{Kind: "flap", ID: id, Title: name}}
		for _, r := range reps {
			ev = append(ev, Evidence{Kind: "report", ID: r})
		}
		sig := "medium"
		if p < 1e-6 {
			sig = "high"
		}
		out = append(out, &Event{Type: "flap", Title: "New flap: " + firstNonEmpty(name, where+" "+start),
			Description: fmt.Sprintf("A wave of %d reports in %d days around %s (%s to %s), %.1f times the expected rate (Poisson p %.1e), from %d documents.",
				nrep, days, firstNonEmpty(where, "one place"), start, end, ratio, p, ndoc),
			Significance: sig, Data: map[string]any{"flap": id, "start": start, "end": end, "ratio": ratio, "p": p},
			Evidence: ev, NItems: nrep, Source: "detector", noBump: true,
			hash: Hash("flap", fmt.Sprintf("%s|%.1f|%.1f", start, lat, lon), s.ID, "")})
	}
	return out, rows.Err()
}

// releases: documents that came from a watched page (a government drop), one row per source and set of files.
func releases(s *Scope, it *dayItems) []*Event {
	var keys []string
	for k := range it.Releases {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []*Event
	for _, k := range keys {
		docs := it.Releases[k]
		var ids []string
		for _, d := range docs {
			ids = append(ids, strconv.FormatInt(d.ev.ID, 10))
		}
		title := fmt.Sprintf("New release from %s: %d file(s)", k, len(docs))
		var names []string
		for i, d := range docs {
			if i == 5 {
				names = append(names, "…")
				break
			}
			names = append(names, d.ev.Title)
		}
		out = append(out, &Event{Type: "release", Title: title,
			Description:  fmt.Sprintf("%d file(s) from the watched source %s were imported: %s.", len(docs), k, strings.Join(names, "; ")),
			Significance: "high", Data: map[string]any{"source": k, "files": len(docs)}, Evidence: evidenceOf(docs, 25),
			NItems: len(docs), Source: "detector", noBump: true, hash: Hash("release", k+"|"+strings.Join(ids, ","), s.ID, "")})
	}
	return out
}

// library: what was added to each collection that day (documents and reports), apart from releases.
func library(it *dayItems) []*Event {
	if len(it.Library) > 3 {
		return []*Event{libraryAll(it)}
	}
	var keys []string
	for k := range it.Library {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []*Event
	for _, k := range keys {
		g := it.Library[k]
		var parts []string
		if g.NDocs > 0 {
			parts = append(parts, plural(g.NDocs, "document"))
		}
		if g.NReports > 0 {
			r := plural(g.NReports, "report")
			if g.MinYear > 0 {
				if g.MinYear == g.MaxYear {
					r += fmt.Sprintf(" (dated %d)", g.MinYear)
				} else {
					r += fmt.Sprintf(" (dated %d–%d)", g.MinYear, g.MaxYear)
				}
			}
			parts = append(parts, r)
		}
		if len(parts) == 0 {
			continue
		}
		out = append(out, &Event{Type: "library", Title: "Added to " + k + ": " + strings.Join(parts, ", "),
			Description:  "What was added to the library's collection " + k + " that day: " + strings.Join(parts, " and ") + ".",
			Significance: "low", Data: map[string]any{"collection": k, "documents": g.NDocs, "reports": g.NReports},
			Evidence: evidenceOf(g.Docs, 12), NItems: g.NDocs + g.NReports, Source: "detector", dated: true})
	}
	return out
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return strconv.Itoa(n) + " " + unit + "s"
}

func round2(x float64) float64 { return math.Round(x*100) / 100 }

// claimsAndDisputes: claim threads and disputes whose title the scope has not seen before. The first look records
// what is there without writing events (a baseline); the claims and disputes jobs rebuild their tables, so ids
// change but titles stay.
func claimsAndDisputes(ctx context.Context, q Querier, s *Scope) ([]*Event, error) {
	var out []*Event
	for _, k := range []struct{ kind, sql, col, noun, link string }{
		{"claim", "SELECT t.id, t.title, t.n_sources, t.n_disputes FROM claim_threads t WHERE ", "t.title", "claim thread", "claim"},
		{"dispute", "SELECT x.id, x.title, x.n_sources, x.n_positions FROM disputes x WHERE ", "x.title", "dispute", "dispute"},
	} {
		var have int
		if err := q.QueryRow(ctx, "SELECT count(*) FROM chronicle_seen WHERE scope_id=$1 AND kind=$2", s.ID, k.kind).Scan(&have); err != nil {
			return nil, err
		}
		a := &sqlArgs{}
		rows, err := q.Query(ctx, k.sql+s.titlePred(a, k.col)+" ORDER BY 3 DESC, 1", a.v...)
		if err != nil {
			return nil, err
		}
		type row struct {
			id     int64
			title  string
			n1, n2 int
		}
		var all []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.title, &r.n1, &r.n2); err != nil {
				rows.Close()
				return nil, err
			}
			all = append(all, r)
		}
		rows.Close()
		var fresh []row
		for _, r := range all {
			key := normTitle(r.title)
			if key == "" {
				continue
			}
			tag, err := q.Exec(ctx, "INSERT INTO chronicle_seen (scope_id, kind, key) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", s.ID, k.kind, key)
			if err != nil {
				return nil, err
			}
			if tag.RowsAffected() == 1 && have > 0 {
				fresh = append(fresh, r)
			}
		}
		if len(fresh) == 0 {
			continue
		}
		var ev []Evidence
		var names []string
		for i, r := range fresh {
			if i < 10 {
				ev = append(ev, Evidence{Kind: k.link, ID: r.id, Title: cut(r.title, 160)})
			}
			if i < 5 {
				names = append(names, cut(r.title, 120))
			}
		}
		title := "New " + k.noun + ": " + cut(fresh[0].title, 120)
		if len(fresh) > 1 {
			title = fmt.Sprintf("%d new %ss", len(fresh), k.noun)
		}
		out = append(out, &Event{Type: "claims", Title: title,
			Description: fmt.Sprintf("The latest %s build has %s not seen before: %s.", strings.ReplaceAll(k.noun, " thread", ""),
				plural(len(fresh), k.noun), strings.Join(names, "; ")),
			Significance: map[bool]string{true: "medium", false: "low"}[k.kind == "dispute"],
			Data:         map[string]any{"kind": k.kind, "count": len(fresh)}, Evidence: ev, NItems: len(fresh),
			Source: "detector", dated: true})
	}
	return out, nil
}

// ── the day ─────────────────────────────────────────────────────────────────────────────────────────────────

// DayResult is what a scope's day did.
type DayResult struct {
	Items, Created, Deduped int
	Model                   string
	Note                    string
	Skipped                 bool // already done
}

// Daily builds one scope's day (day: any time on it). m nil = no model pass (the detectors still run).
// useModel false skips the model on purpose (a catch-up day); the run then counts as done without it.
func Daily(ctx context.Context, q Querier, s *Scope, o Options, day time.Time, m Model, useModel bool) (DayResult, error) {
	t0 := time.Now()
	d0 := dayStart(day)
	needModel := useModel && m != nil
	if DoneFor(ctx, q, s.ID, "daily", d0, needModel) {
		return DayResult{Skipped: true}, nil
	}
	if err := s.Resolve(ctx, q, o.Workspace); err != nil {
		return DayResult{}, err
	}
	it, err := gather(ctx, q, s, o, d0, d0.AddDate(0, 0, 1))
	if err != nil {
		return DayResult{}, err
	}
	var detected []*Event
	add := func(e *Event, err2 error) error {
		if err2 != nil {
			return err2
		}
		if e != nil {
			detected = append(detected, e)
		}
		return nil
	}
	if err := add(newsSpike(ctx, q, s, d0, it)); err != nil {
		return DayResult{}, err
	}
	if o.Sightings {
		if err := add(reportSpike(ctx, q, s, d0, it)); err != nil {
			return DayResult{}, err
		}
		cd, err := claimsAndDisputes(ctx, q, s)
		if err != nil {
			return DayResult{}, err
		}
		detected = append(detected, cd...)
	}
	if o.Flaps {
		fl, err := newFlaps(ctx, q, s, d0)
		if err != nil {
			return DayResult{}, err
		}
		detected = append(detected, fl...)
	}
	detected = append(detected, releases(s, it)...)
	detected = append(detected, library(it)...)

	res := DayResult{Items: it.NNews + it.NDocs + it.NReports}
	status := "completed"
	var developments []*Event
	pool := modelItems(it)
	switch {
	case len(pool) < modelMinItems:
		res.Note = "too few items for a model pass"
	case !useModel:
		status, res.Note = "sql_only", "no model pass on a catch-up day"
	case m == nil:
		status, res.Note = "no_model", NoModelNote
	default:
		known, err := knownTitles(ctx, q, s.ID, d0)
		if err != nil {
			return DayResult{}, err
		}
		developments, err = extract(ctx, m, s.Label, d0, pool, known)
		res.Model = m.Label()
		if err != nil {
			status, res.Note = "failed", "model: "+cut(err.Error(), 200)
		}
	}
	sortBySig(detected)
	sortBySig(developments)
	all := append(detected, developments...)
	if len(all) > maxDailyEvents {
		all = all[:maxDailyEvents]
	}
	for _, e := range all {
		out, err := Upsert(ctx, q, s.ID, e, d0)
		if err != nil {
			Record(ctx, q, Run{Scope: s.ID, Type: "daily", Date: d0, Status: "failed", Items: res.Items, Note: cut(err.Error(), 300)})
			return res, err
		}
		if out == "created" {
			res.Created++
		} else {
			res.Deduped++
		}
	}
	err = Record(ctx, q, Run{Scope: s.ID, Type: "daily", Date: d0, Status: status, Items: res.Items, Created: res.Created,
		Deduped: res.Deduped, Model: res.Model, Note: res.Note, Seconds: time.Since(t0).Seconds()})
	return res, err
}

// DoneFor: the unit ran; a day run without its model pass counts only when no model pass is wanted.
func DoneFor(ctx context.Context, q Querier, scope int64, runType string, date time.Time, needModel bool) bool {
	var st string
	if q.QueryRow(ctx, "SELECT status FROM chronicle_runs WHERE scope_id=$1 AND run_type=$2 AND run_date=$3",
		scope, runType, date.Format(time.DateOnly)).Scan(&st) != nil {
		return false
	}
	switch st {
	case "completed", "skipped":
		return true
	case "sql_only", "no_model":
		return !needModel
	}
	return false
}

func sortBySig(es []*Event) {
	sort.SliceStable(es, func(i, j int) bool { return sigOrder[es[i].Significance] < sigOrder[es[j].Significance] })
}

// modelItems is what the model is shown: news first (most relevant), then documents (releases first), then
// fresh reports, at most modelMaxItems.
func modelItems(it *dayItems) []item {
	var out []item
	take := func(xs []item, n int) {
		for i := 0; i < len(xs) && i < n && len(out) < modelMaxItems; i++ {
			out = append(out, xs[i])
		}
	}
	take(it.News, 8)
	take(it.Docs, 3)
	take(it.Reports, 3)
	take(it.News[min(len(it.News), 8):], modelMaxItems)
	return out
}

func knownTitles(ctx context.Context, q Querier, scope int64, d0 time.Time) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT title FROM chronicle_events WHERE scope_id=$1 AND event_type='development' AND granularity='daily'
		AND event_date >= $2 AND NOT hidden ORDER BY coalesce(last_seen, event_date) DESC, id DESC LIMIT 40`,
		scope, d0.AddDate(0, 0, -knownTitleDays).Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

// libraryAll is the day's additions in one row, when they went to more than three collections.
func libraryAll(it *dayItems) *Event {
	type kv struct {
		k string
		g *libGroup
	}
	var gs []kv
	docs, reps := 0, 0
	for k, g := range it.Library {
		gs = append(gs, kv{k, g})
		docs += g.NDocs
		reps += g.NReports
	}
	sort.Slice(gs, func(i, j int) bool {
		a, b := gs[i].g.NDocs+gs[i].g.NReports, gs[j].g.NDocs+gs[j].g.NReports
		return a > b || a == b && gs[i].k < gs[j].k
	})
	var parts []string
	var ev []Evidence
	for _, x := range gs {
		var p []string
		if x.g.NDocs > 0 {
			p = append(p, plural(x.g.NDocs, "document"))
		}
		if x.g.NReports > 0 {
			p = append(p, plural(x.g.NReports, "report"))
		}
		parts = append(parts, x.k+" ("+strings.Join(p, ", ")+")")
		ev = append(ev, evidenceOf(x.g.Docs, 3)...)
	}
	var what []string
	if docs > 0 {
		what = append(what, plural(docs, "document"))
	}
	if reps > 0 {
		what = append(what, plural(reps, "report"))
	}
	return &Event{Type: "library", Title: fmt.Sprintf("Added to the library: %s in %d collections", strings.Join(what, ", "), len(gs)),
		Description: "What was added to the library that day: " + strings.Join(parts, "; ") + ".", Significance: "low",
		Data: map[string]any{"documents": docs, "reports": reps, "collections": len(gs)}, Evidence: ev[:min(len(ev), 20)],
		NItems: docs + reps, Source: "detector", dated: true}
}
