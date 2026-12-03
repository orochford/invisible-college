package web

// The dashboard (/) and the site-wide search (/search), ported from dixie/web_home.py. Templates are shared:
// webassets/home_index.html, home_search.html, home.css.
//
// The dashboard's counts are cached for 60 s (as in Python), so a parity check against Python compares two
// independent caches: the stats, "Needs attention" and "Recent jobs" match only when nothing was added, scored
// or run between the two fetches.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"dixie/internal/profile"
	"dixie/webassets"
)

// registerHome registers every page ported from web_home, web_whatsnew and web_library.
//
// "/" is not registered here: Server.match treats any pattern ending in "/" as a prefix, so "/" would take
// every path the Go side doesn't own. s.dashboard is ready for it once match treats "/" as exact.
func (s *Server) registerHome() {
	s.Handle("/", http.HandlerFunc(s.dashboard)) // exact path only (see Server.match)
	s.Handle("/search", http.HandlerFunc(s.searchPage))
	s.Handle("/getstarted", http.HandlerFunc(s.getStarted))
	s.registerWhatsnew()
	s.registerIncident()
	s.registerPlaceFix()
	s.registerLibrary()
}

const homeDays = 7

type homeJob struct {
	Kind, Status, Outcome string
	At                    *time.Time
}

type homeStatus struct {
	Days                              int
	Docs, Sightings, NewDocs, NewSigs int64
	Review                            int64
	LastColl                          string
	LastAt                            *time.Time
	LastN                             int64
	Multi, NewIncidents, Joined       *int64 // nil: the profile has no events tables
	NewsUnscored, NewsRelevant        *int64 // nil: no rss_items.relevance
	Jobs                              []homeJob
}

var homeCache sync.Map // *Server -> homeCached

type homeCached struct {
	at time.Time
	st *homeStatus
}

func homeRegclass(ctx context.Context, s *Server, t string) bool {
	var ok bool
	s.Pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", t).Scan(&ok)
	return ok
}

// homeStatusFor is web_home.status: counts for the stats strip and the attention list.
func (s *Server) homeStatusFor(ctx context.Context) (*homeStatus, error) {
	if v, ok := homeCache.Load(s); ok && time.Since(v.(homeCached).at) < 60*time.Second {
		return v.(homeCached).st, nil
	}
	d := homeDays
	out := &homeStatus{Days: d}
	p := s.Pool
	for _, q := range []struct {
		dst  *int64
		sql  string
		args []any
	}{
		{&out.Docs, "SELECT count(*) FROM documents", nil},
		{&out.Sightings, "SELECT count(*) FROM sightings", nil},
		{&out.NewDocs, "SELECT count(*) FROM documents WHERE created_at >= now() - make_interval(days => $1)", []any{d}},
		{&out.NewSigs, "SELECT count(*) FROM sightings WHERE created_at >= now() - make_interval(days => $1)", []any{d}},
		{&out.Review, "SELECT count(*) FROM sightings WHERE NOT quote_located AND review IS NULL", nil},
	} {
		if err := p.QueryRow(ctx, q.sql, q.args...).Scan(q.dst); err != nil {
			return nil, err
		}
	}
	var coll string
	var at time.Time
	err := p.QueryRow(ctx, `SELECT coalesce(c.name, '(no collection)') AS coll, d.created_at FROM documents d
		LEFT JOIN collections c ON c.id = d.collection_id ORDER BY d.created_at DESC NULLS LAST LIMIT 1`).Scan(&coll, &at)
	if err == nil {
		out.LastColl, out.LastAt = coll, &at
		if err := p.QueryRow(ctx, `SELECT count(*) FROM documents d LEFT JOIN collections c ON c.id = d.collection_id
			WHERE coalesce(c.name, '(no collection)') = $1 AND d.created_at >= $2::timestamptz - interval '1 day'`,
			coll, at).Scan(&out.LastN); err != nil {
			return nil, err
		}
	}
	if homeRegclass(ctx, s, "events") && homeRegclass(ctx, s, "event_sightings") {
		var m, n, j int64
		if err := p.QueryRow(ctx, "SELECT count(*) FROM events WHERE n_documents >= 2").Scan(&m); err != nil {
			return nil, err
		}
		if err := p.QueryRow(ctx, `SELECT count(*) FILTER (WHERE first >= now() - make_interval(days => $1)) AS new,
			count(*) FILTER (WHERE first < now() - make_interval(days => $1)
			AND latest >= now() - make_interval(days => $1)) AS joined FROM (
			SELECT min(s.created_at) AS first, max(s.created_at) AS latest FROM event_sightings es
			JOIN sightings s ON s.id = es.sighting_id GROUP BY es.event_id) x`, d).Scan(&n, &j); err != nil {
			return nil, err
		}
		out.Multi, out.NewIncidents, out.Joined = &m, &n, &j
	}
	if homeRegclass(ctx, s, "rss_items") {
		var has bool
		p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_name = 'rss_items' AND column_name = 'relevance')`).Scan(&has)
		if has {
			var u, r int64
			if err := p.QueryRow(ctx, `SELECT count(*) FILTER (WHERE relevance IS NULL) AS unscored, count(*) FILTER (WHERE
				relevance >= 2 AND created_at >= now() - make_interval(days => $1)) AS relevant FROM rss_items`, d).Scan(&u, &r); err != nil {
				return nil, err
			}
			out.NewsUnscored, out.NewsRelevant = &u, &r
		}
	}
	if homeRegclass(ctx, s, "jobs") {
		rows, err := p.Query(ctx, `SELECT kind, status, coalesce(finished_at, started_at, created_at) AS at,
			coalesce(result->>'summary', error, '') AS outcome FROM jobs ORDER BY id DESC LIMIT 8`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var j homeJob
			if err := rows.Scan(&j.Kind, &j.Status, &j.At, &j.Outcome); err != nil {
				rows.Close()
				return nil, err
			}
			out.Jobs = append(out.Jobs, j)
		}
		rows.Close()
		if rows.Err() != nil {
			return nil, rows.Err()
		}
	}
	homeCache.Store(s, homeCached{time.Now(), out})
	return out, nil
}

// cutRunes is Python's s[:n] on a str.
func cutRunes(s string, n int) string {
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// homeClip is web_home._clip: collapse whitespace, shorten at a word boundary with an ellipsis.
func homeClip(text string, n int) string {
	text = strings.Join(pyFields(text), " ")
	if len([]rune(text)) <= n {
		return text
	}
	t := cutRunes(text, n)
	if i := strings.LastIndex(t, " "); i >= 0 {
		t = t[:i]
	}
	return strings.TrimRight(t, ",;:.") + "…"
}

func homeN(v *int64) string {
	if v == nil {
		return "–"
	}
	return N(*v)
}

func homeAttention(s *homeStatus, t string, sightings bool) string {
	type row struct{ href, hue, txt string }
	var rows []row
	d := s.Days
	switch {
	case !sightings: // a research area without the sightings module
	case s.NewIncidents != nil:
		rows = append(rows, row{Q(t, "/whatsnew"), "1", fmt.Sprintf("<b>%s</b> new incidents and <b>%s</b> new accounts of known ones in the last %d days",
			homeN(s.NewIncidents), homeN(s.Joined), d)})
	default:
		rows = append(rows, row{Q(t, "/whatsnew"), "1", fmt.Sprintf("<b>%s</b> new sightings in the last %d days", N(s.NewSigs), d)})
	}
	if sightings {
		rows = append(rows, row{Q(t, "/review"), "4", "<b>" + N(s.Review) + "</b> sightings waiting for review (quote not found on its page)"})
	}
	if s.NewsUnscored != nil {
		rows = append(rows, row{Q(t, "/news"), "2", "<b>" + homeN(s.NewsRelevant) + "</b> relevant news items this week · <b>" +
			homeN(s.NewsUnscored) + "</b> not yet scored"})
	}
	if s.LastAt != nil {
		rows = append(rows, row{Q(t, "/library", "sort", "added"), "3", "Last added: <b>" + H(s.LastColl) + "</b>, " +
			s.LastAt.UTC().Format("2 Jan 2006") + " (" + N(s.LastN) + " documents) · " + N(s.NewDocs) + " documents added this week"})
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, `<li class="g%s"><a href="%s">%s</a></li>`, r.hue, r.href, r.txt)
	}
	return b.String()
}

var homeIcons = map[string]string{
	"docs":      `<path d="M4 19.5A2.5 2.5 0 0 1 6.5 17H20"/><path d="M6.5 2H20v20H6.5A2.5 2.5 0 0 1 4 19.5v-15A2.5 2.5 0 0 1 6.5 2z"/>`,
	"sightings": `<circle cx="12" cy="12" r="10"/><line x1="2" y1="12" x2="22" y2="12"/><path d="M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z"/>`,
	"multi":     `<polyline points="17 1 21 5 17 9"/><path d="M3 11V9a4 4 0 0 1 4-4h14"/><polyline points="7 23 3 19 7 15"/><path d="M21 13v2a4 4 0 0 1-4 4H3"/>`,
	"new":       `<polygon points="12 2 15 9 22 9 16.5 13.5 18.5 21 12 16.5 5.5 21 7.5 13.5 2 9 9 9"/>`,
	"review":    `<polyline points="9 11 12 14 22 4"/><path d="M21 12v7a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h11"/>`,
}

// homeTips are the tooltips of the stat cards, by icon.
var homeTips = map[string]string{
	"docs":      "Open the library",
	"sightings": "Show the sightings on the atlas",
	"multi":     "Show the incidents on the atlas",
	"new":       "See what arrived recently",
	"review":    "Check the doubtful sightings one at a time",
}

func homeStat(href, label string, value *int64, icon string, hue int, sub string) string {
	out := fmt.Sprintf(`<a class="stat g%d" href="%s" title="%s"><span class="lab">%s</span><span class="val"><svg viewBox="0 0 24 24" aria-hidden="true">%s</svg>%s</span>`,
		hue, href, homeTips[icon], H(label), homeIcons[icon], homeN(value))
	if sub != "" {
		out += `<span class="sub">` + H(sub) + `</span>`
	}
	return out + "</a>"
}

func homeJobs(rows []homeJob) string {
	if len(rows) == 0 {
		return `<p class="none">No background jobs yet.</p>`
	}
	var b strings.Builder
	for _, r := range rows {
		at := ""
		if r.At != nil {
			at = r.At.UTC().Format("2 Jan 15:04")
		}
		fmt.Fprintf(&b, `<tr><td class="k">%s</td><td><span class="pill %s">%s</span></td><td class="w">%s</td><td class="o">%s</td></tr>`,
			H(r.Kind), H(r.Status), H(r.Status), at, H(homeClip(r.Outcome, 110)))
	}
	return `<table class="jobs"><thead><tr><th>Job</th><th>Status</th><th>When (UTC)</th><th>Outcome</th></tr></thead>` +
		"<tbody>" + b.String() + "</tbody></table>"
}

func homeStyle() string {
	return "<style>" + webassets.Get("style.css") + webassets.Get("home.css") + "</style>"
}

// homeReplace applies Python's chained str.replace calls in order (each replaces every occurrence).
func homeReplace(s string, kv ...string) string {
	for i := 0; i+1 < len(kv); i += 2 {
		s = strings.ReplaceAll(s, kv[i], kv[i+1])
	}
	return s
}

func homeWrite(w http.ResponseWriter, page string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)))
}

// dashboard is "/" (webui.index + web_home.index_html).
func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	st, err := s.homeStatusFor(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	t := r.URL.Query().Get("t")
	sightings := s.Profile.Features.Has(profile.Sightings)
	stats := homeStat(Q(t, "/library"), "Documents", &st.Docs, "docs", 3, N(st.NewDocs)+" added this week")
	if sightings {
		stats += homeStat(Q(t, "/atlas"), "Sightings", &st.Sightings, "sightings", 2, N(st.NewSigs)+" new this week")
	}
	if sightings && st.Multi != nil {
		stats += homeStat(Q(t, "/atlas"), "Incidents in 2+ documents", st.Multi, "multi", 4, "")
	}
	if sightings && st.NewIncidents != nil {
		stats += homeStat(Q(t, "/whatsnew"), fmt.Sprintf("New incidents (%d days)", st.Days), st.NewIncidents, "new", 1,
			homeN(st.Joined)+" new accounts of known ones")
	}
	if sightings {
		stats += homeStat(Q(t, "/review"), "Waiting for review", &st.Review, "review", 1, "quote not found on its page")
	}
	nav := webassets.Get("topbar.html") + s.Nav(t, "Dashboard", "home", "")
	homeWrite(w, homeReplace(webassets.Get("home_index.html"), "__TITLE__", H(s.Title), "__T__", H(t),
		"__GETSTARTED__", s.getStartedHTML(r.Context(), r, t, st.Docs), "__STATS__", stats,
		"__ATTN__", homeAttention(st, t, sightings), "__JOBS__", homeJobs(st.Jobs), "__STYLE__", homeStyle(), "__NAV__", nav))
}

type homeDoc struct {
	ID                  int64
	Title, Author, Coll string
}

type homeIncident struct {
	ID, NDocs            int64
	Date, Place, Country *string
	Summary              string
	Sighting             *int64
}

func (s *Server) searchPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t := r.URL.Query().Get("t")
	q := cutRunes(strings.Join(pyFields(homeLastParam(r, "q")), " "), 200)
	const limit = 12
	var docs []homeDoc
	var ents []entityHit
	var incs []homeIncident
	if len([]rune(q)) >= 2 {
		rows, err := s.Pool.Query(ctx, `SELECT d.id, d.title, coalesce(d.author, ''), coalesce(c.name, '') AS coll FROM documents d
			LEFT JOIN collections c ON c.id = d.collection_id
			WHERE d.title ILIKE '%'||$1||'%' OR d.author ILIKE '%'||$1||'%'
			ORDER BY (lower(d.title) = lower($1)) DESC, length(d.title), d.id LIMIT $2`, q, limit)
		if err == nil {
			for rows.Next() {
				var d homeDoc
				if err = rows.Scan(&d.ID, &d.Title, &d.Author, &d.Coll); err != nil {
					break
				}
				docs = append(docs, d)
			}
			rows.Close()
		}
		if err == nil {
			ents, err = searchEntities(ctx, s.Pool, q, "", limit)
		}
		if err == nil && homeRegclass(ctx, s, "events") {
			rows, err = s.Pool.Query(ctx, `SELECT ev.id, ev.date, ev.place, ev.country, ev.n_documents, ev.summary,
				(SELECT min(es.sighting_id) FROM event_sightings es WHERE es.event_id = ev.id) AS sighting
				FROM events ev WHERE ev.place ILIKE '%'||$1||'%' OR ev.summary ILIKE '%'||$1||'%'
				ORDER BY ev.n_documents DESC, ev.date DESC NULLS LAST LIMIT $2`, q, limit)
			if err == nil {
				for rows.Next() {
					var i homeIncident
					if err = rows.Scan(&i.ID, &i.Date, &i.Place, &i.Country, &i.NDocs, &i.Summary, &i.Sighting); err != nil {
						break
					}
					incs = append(incs, i)
				}
				rows.Close()
			}
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	block := func(head string, rows []string, more string) string {
		body := strings.Join(rows, "")
		if body == "" {
			body = `<li class="none">nothing</li>`
		}
		return `<section><h2>` + head + `</h2><ul class="hits">` + body + `</ul>` + more + `</section>`
	}
	var dl, el, il []string
	for _, d := range docs {
		var parts []string
		for _, x := range []string{d.Author, d.Coll} {
			if x != "" {
				parts = append(parts, x)
			}
		}
		dl = append(dl, fmt.Sprintf(`<li><a href="/doc/%d?t=%s">%s</a><span>%s</span></li>`, d.ID, H(t), H(d.Title), H(strings.Join(parts, " · "))))
	}
	for _, e := range ents {
		via := ""
		if e.Via != nil && *e.Via != "" {
			via = " · alias " + H(*e.Via)
		}
		el = append(el, fmt.Sprintf(`<li><a href="/graph/entity/%d?t=%s">%s</a><span>%s · %s links%s</span></li>`,
			e.ID, H(t), H(e.Name), H(e.Type), N(e.Degree), via))
	}
	for _, i := range incs {
		sid := ""
		if i.Sighting != nil {
			sid = fmt.Sprint(*i.Sighting)
		}
		place := "(no place)"
		if i.Place != nil && *i.Place != "" {
			place = *i.Place
		}
		country := ""
		if i.Country != nil && *i.Country != "" {
			country = ", " + H(*i.Country)
		}
		date := "undated"
		if i.Date != nil && *i.Date != "" {
			date = *i.Date
		}
		plural := "s"
		if i.NDocs == 1 {
			plural = ""
		}
		sum := ""
		if i.Summary != "" {
			sum = " · " + H(homeClip(i.Summary, 120))
		}
		il = append(il, fmt.Sprintf(`<li><a href="%s">%s%s</a><span>%s · %d document%s%s</span></li>`,
			H(Q(t, "/incident", "s", sid)), H(place), country, H(date), i.NDocs, plural, sum))
	}
	body := ""
	if q != "" {
		full := `<p class="more"><a href="` + Q(t, "/library", "q", q, "in", "text") + `">Search the full text of every document for “` +
			H(q) + `” →</a></p>`
		body = block("Documents", dl, full) + block("Graph", el, `<p class="more"><a href="`+Q(t, "/graph", "q", q)+`">All graph matches →</a></p>`) +
			block("Incidents", il, "")
	}
	nav := webassets.Get("topbar.html") + s.Nav(t, "Search", "", "")
	homeWrite(w, homeReplace(webassets.Get("home_search.html"), "__TITLE__", H(s.Title), "__T__", H(t), "__Q__", H(q),
		"__BODY__", body, "__STYLE__", homeStyle(), "__NAV__", nav))
}

// homeLastParam is Starlette's query_params.get(k): the last value of a repeated key.
func homeLastParam(r *http.Request, k string) string {
	v := r.URL.Query()[k]
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}
