package web

// What's new (/whatsnew?days=N), ported from dixie/web_whatsnew.py: a digest of what arrived in the last N
// days. CSS is shared (webassets/whatsnew.css). Python first runs news_intel/news_sightings.ensure_tables (DDL
// for the rss_items columns); here the columns come from the migrations, so the Go side only reads.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"dixie/webassets"
)

func (s *Server) registerWhatsnew() {
	s.Handle("/whatsnew", http.HandlerFunc(s.whatsnewPage))
}

const wnShow, wnCap = 8, 500

const wnNewIncidents = `
SELECT ev.id, ev.date, ev.place, ev.country, ev.summary, ev.n_documents,
       min(s.id) AS sighting, array_agg(DISTINCT d.title) AS titles
  FROM events ev JOIN event_sightings es ON es.event_id = ev.id JOIN sightings s ON s.id = es.sighting_id
  JOIN documents d ON d.id = s.document_id
 GROUP BY ev.id
HAVING min(s.created_at) >= now() - make_interval(days => $1)
 ORDER BY ev.n_documents DESC, ev.date DESC NULLS LAST LIMIT 500`

const wnJoined = `
SELECT ev.id, ev.date, ev.place, ev.country, ev.n_documents,
       min(s.id) FILTER (WHERE s.created_at >= now() - make_interval(days => $1)) AS sighting,
       array_agg(DISTINCT d.title) FILTER (WHERE s.created_at >= now() - make_interval(days => $1)) AS new_titles,
       array_agg(DISTINCT d.title) FILTER (WHERE s.created_at < now() - make_interval(days => $1)) AS old_titles
  FROM events ev JOIN event_sightings es ON es.event_id = ev.id JOIN sightings s ON s.id = es.sighting_id
  JOIN documents d ON d.id = s.document_id
 GROUP BY ev.id
HAVING min(s.created_at) < now() - make_interval(days => $1)
   AND max(s.created_at) >= now() - make_interval(days => $1)
 ORDER BY ev.n_documents DESC LIMIT 500`

type wnIncident struct {
	Date, Place, Country, Summary *string
	NDocs                         int64
	Sighting                      *int64
	Titles, NewTitles, OldTitles  []*string
}

type wnDocs struct {
	Coll   string
	N      int64
	IDs    []int64
	Titles []*string
}

type wnSights struct {
	Coll, Model  string
	N, Ungrouped int64
}

type wnNews struct {
	Title, Link, Resolved, Kind, Why *string
	Relevance                        *int64
	Rows, Doc                        *int64
	Feed                             string
}

type wnDigest struct {
	Days     int
	Built    *time.Time
	Docs     []wnDocs
	Sights   []wnSights
	New      []wnIncident
	Joined   []wnIncident
	News     []wnNews
	Unscored int64
}

func (s *Server) whatsnewDigest(ctx context.Context, days int) (*wnDigest, error) {
	p := s.Pool
	d := &wnDigest{Days: days}
	if err := p.QueryRow(ctx, "SELECT max(built_at) FROM events").Scan(&d.Built); err != nil {
		return nil, err
	}
	rows, err := p.Query(ctx, `SELECT coalesce(c.name, '(no collection)') AS coll, count(*) AS n,
		(array_agg(d.id ORDER BY d.id DESC))[1:12] AS ids, (array_agg(d.title ORDER BY d.id DESC))[1:12] AS titles
		FROM documents d LEFT JOIN collections c ON c.id = d.collection_id
		WHERE d.created_at >= now() - make_interval(days => $1) GROUP BY 1 ORDER BY 2 DESC`, days)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r wnDocs
		if err := rows.Scan(&r.Coll, &r.N, &r.IDs, &r.Titles); err != nil {
			rows.Close()
			return nil, err
		}
		d.Docs = append(d.Docs, r)
	}
	rows.Close()
	rows, err = p.Query(ctx, `SELECT coalesce(c.name, '(no collection)') AS coll, coalesce(split_part(s.model, '→', 1), '?') AS model,
		count(*) AS n, count(*) FILTER (WHERE es.sighting_id IS NULL) AS ungrouped
		FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
		LEFT JOIN (SELECT DISTINCT sighting_id FROM event_sightings) es ON es.sighting_id = s.id
		WHERE s.created_at >= now() - make_interval(days => $1) GROUP BY 1, 2 ORDER BY 3 DESC`, days)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r wnSights
		if err := rows.Scan(&r.Coll, &r.Model, &r.N, &r.Ungrouped); err != nil {
			rows.Close()
			return nil, err
		}
		d.Sights = append(d.Sights, r)
	}
	rows.Close()
	rows, err = p.Query(ctx, wnNewIncidents, days)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r wnIncident
		var id int64
		if err := rows.Scan(&id, &r.Date, &r.Place, &r.Country, &r.Summary, &r.NDocs, &r.Sighting, &r.Titles); err != nil {
			rows.Close()
			return nil, err
		}
		d.New = append(d.New, r)
	}
	rows.Close()
	rows, err = p.Query(ctx, wnJoined, days)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r wnIncident
		var id int64
		if err := rows.Scan(&id, &r.Date, &r.Place, &r.Country, &r.NDocs, &r.Sighting, &r.NewTitles, &r.OldTitles); err != nil {
			rows.Close()
			return nil, err
		}
		d.Joined = append(d.Joined, r)
	}
	rows.Close()
	if !homeRegclass(ctx, s, "rss_items") {
		return d, nil
	}
	rows, err = p.Query(ctx, `SELECT i.title, i.link, i.resolved_link, i.relevance, i.sighting_kind, i.sighting_why,
		i.sightings_rows, i.sightings_doc, f.title AS feed FROM rss_items i JOIN rss_feeds f ON f.id = i.feed_id
		WHERE i.created_at >= now() - make_interval(days => $1) AND i.relevance >= 2
		ORDER BY (i.sighting_kind IN ('new', 'retelling')) DESC NULLS LAST, i.published DESC NULLS LAST LIMIT 80`, days)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r wnNews
		if err := rows.Scan(&r.Title, &r.Link, &r.Resolved, &r.Relevance, &r.Kind, &r.Why, &r.Rows, &r.Doc, &r.Feed); err != nil {
			rows.Close()
			return nil, err
		}
		d.News = append(d.News, r)
	}
	rows.Close()
	err = p.QueryRow(ctx, `SELECT count(*) FROM rss_items WHERE relevance IS NULL
		AND created_at >= now() - make_interval(days => $1)`, days).Scan(&d.Unscored)
	return d, err
}

// wnStr is Python's `x or ""` for a nullable text column.
func wnStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func wnCount(n int) string {
	if n >= wnCap {
		return N(int64(n)) + "+"
	}
	return N(int64(n))
}

func wnTitles(ts []*string) string {
	var keep []string
	for _, t := range ts {
		if t != nil && *t != "" {
			keep = append(keep, *t)
		}
	}
	return H(cutRunes(strings.Join(keep, "; "), 200))
}

func wnSection(anchor, hue, title, count, head string, rows []string, sub, before, cls string) string {
	top := `<div class="sechead"><h2>` + H(title) + `</h2><span class="pill ` + hue + `">` + count + `</span>`
	if sub != "" {
		top += `<span class="sub">` + sub + `</span>`
	}
	top += "</div>"
	var body strings.Builder
	for i, r := range rows {
		if i >= wnShow {
			r = strings.Replace(r, "<tr>", `<tr class="more">`, 1)
		}
		body.WriteString(r)
	}
	more := ""
	if len(rows) > wnShow {
		more = `<details class="more"><summary title="Show or hide the rest of the list"><span class="o">Show all ` + N(int64(len(rows))) +
			`</span><span class="c">Show fewer</span></summary></details>`
	}
	return `<section class="sec" id="` + anchor + `">` + top + before + `<div class="tblwrap"><table class="tbl ` + cls +
		`"><thead><tr>` + head + `</tr></thead><tbody>` + body.String() + `</tbody></table></div>` + more + `</section>`
}

func wnPlural(n int64) string {
	if n != 1 {
		return "s"
	}
	return ""
}

func (s *Server) whatsnewHTML(token string, d *wnDigest) string {
	days := d.Days
	tq := "t=" + url.QueryEscape(token) // _q(token)
	var nDocs, nS, ungrouped int64
	for _, r := range d.Docs {
		nDocs += r.N
	}
	for _, r := range d.Sights {
		nS += r.N
		ungrouped += r.Ungrouped
	}
	nReport := 0
	for _, r := range d.News {
		if k := wnStr(r.Kind); k == "new" || k == "retelling" {
			nReport++
		}
	}
	period := "the last 24 hours"
	if days != 1 {
		period = fmt.Sprintf("the last %d days", days)
	}
	var sel strings.Builder
	for _, o := range []struct {
		n   int
		lab string
	}{{1, "24 h"}, {7, "7 days"}, {30, "30 days"}, {90, "90 days"}, {365, "year"}} {
		on := ""
		if o.n == days {
			on = " class=on"
		}
		tip := "Show what arrived in the last " + o.lab
		if o.n == 1 {
			tip = "Show what arrived in the last 24 hours"
		}
		fmt.Fprintf(&sel, `<a href="%s" title="%s"%s>%s</a>`, Q(token, "/whatsnew", "days", strconv.Itoa(o.n)), tip, on, o.lab)
	}
	out := []string{`<div class="phead"><div><h1>What's new</h1><p>Arrived in ` + period + `: new incidents, new accounts of old ones, ` +
		`documents and news</p></div><nav class="seg" aria-label="Period">` + sel.String() + `</nav></div>`}
	stat := func(anchor, hue, n, label, sub string) string {
		return `<a class="stat ` + hue + `" href="#` + anchor + `"><span class="lab">` + label + `</span><span class="val">` + n +
			`</span><span class="sub">` + sub + `</span></a>`
	}
	out = append(out, `<div class="statgrid">`+stat("new", "g1", wnCount(len(d.New)), "New incidents", "every report is new")+
		stat("joined", "g2", wnCount(len(d.Joined)), "New accounts", "of older incidents")+
		stat("docs", "g3", N(nDocs), "Documents added", fmt.Sprintf("in %d collection%s", len(d.Docs), wnPlural(int64(len(d.Docs)))))+
		stat("sightings", "g3", N(nS), "Sightings extracted", N(ungrouped)+" in no incident yet")+
		stat("news", "g4", N(int64(len(d.News))), "Relevant news", fmt.Sprintf("%d report a sighting", nReport))+
		"</div>")
	built := "never"
	if d.Built != nil {
		built = d.Built.UTC().Format("02 Jan 2006 15:04")
	}
	note := "Incidents are as of the last grouping run (" + built + ")."
	if ungrouped != 0 {
		note += " " + N(ungrouped) + " of the new sightings aren't in any incident yet: catalogue rows (NUFORC, GEIPAN) never " +
			"are, and the rest join at the next events run (<code>invisible-college events</code>, also run after a " +
			"release import)."
	}
	out = append(out, `<p class="note">`+note+`</p>`)
	incHead := func(r wnIncident) string {
		where := wnStr(r.Place)
		if where == "" {
			where = wnStr(r.Country)
		}
		if where == "" {
			where = "place unknown"
		}
		link := "#"
		if r.Sighting != nil && *r.Sighting != 0 {
			link = fmt.Sprintf("/atlas?%s&s=%d", tq, *r.Sighting)
		}
		date := wnStr(r.Date)
		if date == "" {
			date = "undated"
		}
		return `<div class="t"><a href="` + link + `">` + H(date) + ` · ` + H(cutRunes(where, 70)) + `</a></div>`
	}
	docsCell := func(r wnIncident) string { return fmt.Sprintf(`<td class="r"><b>%d</b></td>`, r.NDocs) }
	if len(d.New) > 0 {
		var rows []string
		for _, r := range d.New {
			rows = append(rows, `<tr><td>`+incHead(r)+`<div class="d">`+H(cutRunes(wnStr(r.Summary), 220))+`</div>`+
				`<div class="k"><b>in</b> `+wnTitles(r.Titles)+`</div></td>`+docsCell(r)+`</tr>`)
		}
		out = append(out, wnSection("new", "h1", "New incidents", wnCount(len(d.New)), `<th>Incident</th><th class="r">Docs</th>`,
			rows, "every report of them arrived in this period", "", ""))
	}
	if len(d.Joined) > 0 {
		var rows []string
		for _, r := range d.Joined {
			rows = append(rows, `<tr><td>`+incHead(r)+`<div class="k"><b>new:</b> `+wnTitles(r.NewTitles)+`</div>`+
				`<div class="k"><b>already in:</b> `+wnTitles(r.OldTitles)+`</div></td>`+docsCell(r)+`</tr>`)
		}
		out = append(out, wnSection("joined", "h2", "Older incidents with new accounts", wnCount(len(d.Joined)),
			`<th>Incident</th><th class="r">Docs</th>`, rows, "a new document reports an incident we already had", "", ""))
	}
	var side []string
	if len(d.Docs) > 0 {
		var items []string
		for _, r := range d.Docs {
			var titles strings.Builder
			for i, id := range r.IDs {
				var t string
				if i < len(r.Titles) {
					t = wnStr(r.Titles[i])
				}
				u := t
				if u == "" {
					u = "untitled"
				}
				fmt.Fprintf(&titles, `<li><a href="/doc/%d?%s" title="%s">%s</a></li>`, id, tq, H(t), H(u))
			}
			more := ""
			if r.N > int64(len(r.IDs)) {
				more = `<li class="k">and ` + N(r.N-int64(len(r.IDs))) + ` more (newest shown)</li>`
			}
			items = append(items, fmt.Sprintf(`<tr><td><span class="pill dot h%d">%s</span><ul class="titles">%s%s</ul></td><td class="r"><b>%s</b></td></tr>`,
				libHue(r.Coll), H(r.Coll), titles.String(), more, N(r.N)))
		}
		side = append(side, wnSection("docs", "h3", "Documents added", N(nDocs), `<th>Collection</th><th class="r">Added</th>`,
			items, "by collection", "", ""))
	}
	if len(d.Sights) > 0 {
		var rows []string
		for _, r := range d.Sights {
			warn := ""
			if r.Ungrouped != 0 {
				warn = " warn"
			}
			rows = append(rows, `<tr><td>`+H(r.Coll)+`</td><td class="k">`+H(r.Model)+`</td><td class="r">`+N(r.N)+`</td>`+
				`<td class="r`+warn+`">`+N(r.Ungrouped)+`</td></tr>`)
		}
		side = append(side, wnSection("sightings", "h3", "Sightings extracted", N(nS),
			`<th>Collection</th><th>Model</th><th class="r">Rows</th><th class="r">In no incident</th>`, rows, "by collection and model", "", ""))
	}
	if len(side) > 0 {
		out = append(out, `<div class="two">`+strings.Join(side, "")+"</div>")
	}
	if len(d.News) > 0 || d.Unscored != 0 {
		var items []string
		pill := map[string]string{"new": "ok", "retelling": "warn", "none": "muted"}
		labels := map[string]string{"new": "new sighting", "retelling": "retelling", "none": "no sighting"}
		for _, r := range d.News {
			kind := wnStr(r.Kind)
			if kind == "" {
				kind = "unsorted"
			}
			label := kind
			if l, ok := labels[kind]; ok {
				label = l
			}
			pc := "muted"
			if c, ok := pill[kind]; ok {
				pc = c
			}
			link := wnStr(r.Resolved)
			if link == "" {
				link = wnStr(r.Link)
			}
			got := ""
			if r.Doc != nil && *r.Doc != 0 && r.Rows != nil && *r.Rows != 0 {
				got = fmt.Sprintf(` · <a href="/doc/%d?%s">%d sighting%s extracted</a>`, *r.Doc, tq, *r.Rows, wnPlural(*r.Rows))
			}
			pl := `<span class="pill dot ` + pc + `">` + H(label) + `</span>`
			why := ""
			if wnStr(r.Why) != "" {
				why = `<div class="d">` + H(*r.Why) + `</div>`
			}
			rel := ""
			if r.Relevance != nil && *r.Relevance != 0 {
				rel = strconv.FormatInt(*r.Relevance, 10)
			}
			items = append(items, `<tr><td class="kind">`+pl+`</td>`+
				`<td><div class="mobk">`+pl+`</div><div class="t"><a href="`+H(link)+`" rel="noreferrer">`+H(cutRunes(wnStr(r.Title), 140))+`</a></div>`+
				`<div class="k">`+H(r.Feed)+got+`</div>`+why+
				`</td><td class="r" title="relevance (2-3)"><span class="rel">`+rel+`</span></td></tr>`)
		}
		extra := ""
		if d.Unscored != 0 {
			extra = `<p class="note">` + N(d.Unscored) + ` news item(s) in this period aren't scored for relevance yet.</p>`
		}
		out = append(out, wnSection("news", "h4", "News", strconv.Itoa(len(d.News)), `<th>Kind</th><th>Item</th><th class="r">Rel.</th>`,
			items, "relevant items; those reporting a sighting first", extra, "news"))
	}
	if len(d.New) == 0 && len(d.Joined) == 0 && len(side) == 0 && len(d.News) == 0 && d.Unscored == 0 {
		out = append(out, `<p class="empty">Nothing arrived in `+period+`. Try a longer period.</p>`)
	}
	return "<title>What's new · " + H(s.Title) + "</title><style>" + webassets.Get("style.css") + webassets.Get("whatsnew.css") +
		"</style>" + webassets.Get("topbar.html") + s.Nav(token, "What's new", "whatsnew", "") +
		"<main>" + strings.Join(out, "") + "</main>"
}

var pyIntRe = regexp.MustCompile(`^[+-]?[0-9]+(_[0-9]+)*$`)

// pyInt is Python's int(str) for plain decimal input: surrounding whitespace, a sign and digit underscores are
// allowed; values beyond int64 saturate (callers clamp them anyway).
func pyInt(v string) (int64, bool) {
	v = strings.Join(pyFields(v), " ")
	if !pyIntRe.MatchString(v) {
		return 0, false
	}
	v = strings.ReplaceAll(v, "_", "")
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil { // out of range
		if strings.HasPrefix(v, "-") {
			return -1 << 63, true
		}
		return 1<<63 - 1, true
	}
	return n, true
}

func (s *Server) whatsnewPage(w http.ResponseWriter, r *http.Request) {
	days := int64(7)
	raw := "7"
	if vs, ok := r.URL.Query()["days"]; ok {
		raw = vs[len(vs)-1]
	}
	if n, ok := pyInt(raw); ok {
		days = max(1, min(365, n))
	}
	d, err := s.whatsnewDigest(r.Context(), int(days))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	homeWrite(w, s.whatsnewHTML(r.URL.Query().Get("t"), d))
}
