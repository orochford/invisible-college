package web

// One incident (/incident/<event id>, or /incident?s=<sighting id> for a link that survives the next grouping
// run): everything the library says about it. The events job groups sightings from different documents into
// incidents; this page lists each account with its quote and a link to the page it came from, sets the details
// the accounts give side by side, and links to the other pages that use the incident (Atlas, Retellings, Flaps,
// Report families, Dossier, Chat).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/webassets"
)

func (s *Server) registerIncident() {
	s.Handle("/incident", http.HandlerFunc(s.incidentPage))
	s.Handle("/incident/", http.HandlerFunc(s.incidentPage))
}

// incidentHref is the link to the incident a sighting belongs to.
func incidentHref(token string, sighting int64) string {
	return Q(token, "/incident", "s", strconv.FormatInt(sighting, 10))
}

const incMaxReports = 300

type incEvent struct {
	ID                      int64
	Date, Place, Country    *string
	Outcome                 *string
	Lat, Lon                *float64
	NReports, NDocs, NColls int64
	HasRecord               bool
	Summary, MatchBasis     string
}

type incReport struct {
	ID, Doc                                         int64
	Title, Coll, Published                          *string
	Page                                            *int64
	CaseRef, Date, Time, Location, Region, Country  *string
	Duration, Count, Shape, Color, Witnesses, WKind *string
	Sensors                                         []string
	Behavior, Outcome, Explanation                  *string
	Summary, Quote                                  string
	Located                                         bool
	Review, Origin, SourceClass, Sky                *string
	Lat, Lon                                        *float64
	GeoLabel, GeoSource                             *string
}

type incLink struct {
	ID   int64
	Name string
	N    int64
}

type incData struct {
	Ev       incEvent
	Reports  []incReport
	Total    int64
	Flaps    []incLink
	Families []incLink
	Ind      *[2]float64 // independent accounts, echo share
}

func (s *Server) incidentPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	ctx, tok := r.Context(), r.URL.Query().Get("t")
	var eid int64
	if rest := strings.TrimPrefix(r.URL.Path, "/incident"); rest != "" && rest != "/" {
		n, err := strconv.ParseInt(strings.TrimPrefix(rest, "/"), 10, 32)
		if err != nil {
			s.notServed(w, r)
			return
		}
		eid = n
	} else if sv := r.URL.Query().Get("s"); sv != "" {
		sid, err := strconv.ParseInt(sv, 10, 32)
		if err != nil {
			s.notServed(w, r)
			return
		}
		err = s.Pool.QueryRow(ctx, "SELECT event_id FROM event_sightings WHERE sighting_id=$1 LIMIT 1", sid).Scan(&eid)
		if errors.Is(err, pgx.ErrNoRows) {
			s.incShell(w, r, "Incident", `<div class="card empty"><h1>Not in an incident</h1><p>Sighting `+strconv.FormatInt(sid, 10)+
				` isn't part of any incident yet. Sightings join incidents at the next grouping run (System → Analyses → Incidents). `+
				`Catalogue rows such as NUFORC and GEIPAN stay on their own.</p><p><a class="btn ghost" href="`+
				H(Q(tok, "/atlas", "s", sv))+`" title="Open this sighting's card on the Atlas">Show it on the Atlas</a></p></div>`)
			return
		} else if err != nil {
			anServerErr(w, err)
			return
		}
	} else {
		http.Redirect(w, r, Q(tok, "/whatsnew"), http.StatusSeeOther)
		return
	}
	d, err := s.incLoad(ctx, eid)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if d == nil {
		w.WriteHeader(http.StatusNotFound)
		s.incShell(w, r, "Incident", `<div class="card empty"><h1>Incident not found</h1><p>Incident numbers change each time `+
			`incidents are regrouped, so an old link may point nowhere. Find the incident on <a href="`+H(Q(tok, "/whatsnew"))+
			`">What's new</a> or the <a href="`+H(Q(tok, "/atlas"))+`">Atlas</a>.</p></div>`)
		return
	}
	title, body := incHTML(tok, d)
	s.incShell(w, r, title, body)
}

func (s *Server) incShell(w http.ResponseWriter, r *http.Request, title, body string) {
	s.anPyShell(w, r, title, "Incident", "whatsnew", webassets.Get("incident.css")+helpCSS(), body+helpJS()+webassets.Get("dossierpick.html")+webassets.Get("placefix.html"))
}

func (s *Server) incLoad(ctx context.Context, eid int64) (*incData, error) {
	d := &incData{}
	e := &d.Ev
	err := s.Pool.QueryRow(ctx, `SELECT id, date, place, country, outcome, lat, lon, n_reports, n_documents, n_collections,
	       has_record, summary, match_basis FROM events WHERE id=$1`, eid).
		Scan(&e.ID, &e.Date, &e.Place, &e.Country, &e.Outcome, &e.Lat, &e.Lon, &e.NReports, &e.NDocs, &e.NColls,
			&e.HasRecord, &e.Summary, &e.MatchBasis)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM event_sightings WHERE event_id=$1", eid).Scan(&d.Total); err != nil {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, `
SELECT s.id, s.document_id, d.title, c.name, d.published, s.page_idx, s.case_ref, s.date, s.time_of_day, s.location,
       s.region, s.country, s.duration, s.object_count, s.shape, s.color, s.witnesses, s.witness_kind, s.sensors,
       s.behavior, s.outcome, s.explanation, s.summary, s.quote, s.quote_located, s.review, s.origin, s.source_class,
       (SELECT k.summary FROM sky_checks k WHERE k.sighting_id = s.id ORDER BY k.at DESC LIMIT 1),
       s.lat::float8, s.lon::float8, s.geo_label, s.geo_source
  FROM event_sightings es JOIN sightings s ON s.id = es.sighting_id JOIN documents d ON d.id = s.document_id
  LEFT JOIN collections c ON c.id = d.collection_id
 WHERE es.event_id = $1
 ORDER BY d.published NULLS LAST, d.id, s.page_idx NULLS LAST, s.id LIMIT $2`, eid, incMaxReports)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var x incReport
		if err := rows.Scan(&x.ID, &x.Doc, &x.Title, &x.Coll, &x.Published, &x.Page, &x.CaseRef, &x.Date, &x.Time, &x.Location,
			&x.Region, &x.Country, &x.Duration, &x.Count, &x.Shape, &x.Color, &x.Witnesses, &x.WKind, &x.Sensors,
			&x.Behavior, &x.Outcome, &x.Explanation, &x.Summary, &x.Quote, &x.Located, &x.Review, &x.Origin, &x.SourceClass,
			&x.Sky, &x.Lat, &x.Lon, &x.GeoLabel, &x.GeoSource); err != nil {
			rows.Close()
			return nil, err
		}
		d.Reports = append(d.Reports, x)
		ids = append(ids, x.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	links := func(sql string) ([]incLink, error) {
		rows, err := s.Pool.Query(ctx, sql, ids)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []incLink
		for rows.Next() {
			var l incLink
			if err := rows.Scan(&l.ID, &l.Name, &l.N); err != nil {
				return nil, err
			}
			out = append(out, l)
		}
		return out, rows.Err()
	}
	if d.Flaps, err = links(`
SELECT f.id, coalesce(nullif(f.name, ''), f.place || ', ' || f.start_date || ' to ' || f.end_date), count(*)
  FROM flap_reports fr JOIN flaps f ON f.id = fr.flap_id
 WHERE fr.sighting_id = ANY($1) AND f.run_id = (SELECT max(id) FROM flap_runs)
 GROUP BY f.id ORDER BY 3 DESC, 1`); err != nil {
		return nil, err
	}
	if d.Families, err = links(`
SELECT rf.id, coalesce(nullif(rf.name, ''), 'Family ' || rf.idx), count(*)
  FROM sighting_family sf JOIN report_families rf ON rf.id = sf.family_id
 WHERE sf.sighting_id = ANY($1) AND rf.run_id = (SELECT max(run_id) FROM report_families)
 GROUP BY rf.id ORDER BY 3 DESC, 1`); err != nil {
		return nil, err
	}
	var ind, echo float64
	err = s.Pool.QueryRow(ctx, "SELECT n_independent, echo FROM incident_independence WHERE event_id=$1", eid).Scan(&ind, &echo)
	if err == nil {
		d.Ind = &[2]float64{ind, echo}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return d, nil
}

func incStr(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func incPlural(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return N(n) + " " + many
}

// incWhere is the incident's place line: "Rendlesham Forest, United Kingdom".
func incWhere(e incEvent) string {
	place, country := incStr(e.Place), incStr(e.Country)
	switch {
	case place == "" && country == "":
		return "place unknown"
	case country == "" || strings.Contains(strings.ToLower(place), strings.ToLower(country)):
		return place
	case place == "":
		return country
	}
	return place + ", " + country
}

// incFacts sets the details the accounts give side by side: for each field, its values and how many accounts give
// each, most common first. Values are compared without case.
func incFacts(reps []incReport) [][2]string {
	fields := []struct {
		label string
		get   func(incReport) []string
	}{
		{"Date", func(x incReport) []string { return []string{incStr(x.Date)} }},
		{"Time", func(x incReport) []string { return []string{incStr(x.Time)} }},
		{"Place", func(x incReport) []string { return []string{incStr(x.Location)} }},
		{"Shape", func(x incReport) []string { return []string{incStr(x.Shape)} }},
		{"Colour", func(x incReport) []string { return []string{incStr(x.Color)} }},
		{"Objects", func(x incReport) []string { return []string{incStr(x.Count)} }},
		{"Duration", func(x incReport) []string { return []string{incStr(x.Duration)} }},
		{"Witnesses", func(x incReport) []string { return []string{incStr(x.Witnesses)} }},
		{"Sensors", func(x incReport) []string { return x.Sensors }},
		{"Explanation", func(x incReport) []string { return []string{incStr(x.Explanation)} }},
		{"Outcome", func(x incReport) []string { return []string{incStr(x.Outcome)} }},
	}
	var out [][2]string
	for _, f := range fields {
		count, first := map[string]int{}, map[string]string{}
		var order []string
		for _, x := range reps {
			for _, v := range f.get(x) {
				v = strings.TrimSpace(v)
				if v == "" {
					continue
				}
				k := strings.ToLower(v)
				if _, ok := count[k]; !ok {
					first[k] = v
					order = append(order, k)
				}
				count[k]++
			}
		}
		if len(order) == 0 {
			continue
		}
		sort.SliceStable(order, func(i, j int) bool { return count[order[i]] > count[order[j]] })
		var parts []string
		for i, k := range order {
			if i == 8 {
				parts = append(parts, fmt.Sprintf(`<span class="more">and %d more</span>`, len(order)-8))
				break
			}
			v := H(cutRunes(first[k], 90))
			if len(reps) > 1 {
				v += ` <span class="n" title="Accounts that say this">×` + strconv.Itoa(count[k]) + `</span>`
			}
			parts = append(parts, `<span class="v">`+v+`</span>`)
		}
		out = append(out, [2]string{f.label, strings.Join(parts, "")})
	}
	return out
}

func incHTML(tok string, d *incData) (string, string) {
	e := d.Ev
	date := incStr(e.Date)
	if date == "" {
		date = "Undated"
	}
	where := incWhere(e)
	title := date + " · " + where
	var b strings.Builder
	first := int64(0)
	if len(d.Reports) > 0 {
		first = d.Reports[0].ID
		for _, x := range d.Reports {
			first = min(first, x.ID)
		}
	}

	// Heading and the counts.
	sub := incPlural(e.NReports, "account", "accounts") + " in " + incPlural(e.NDocs, "document", "documents")
	if e.NColls > 1 {
		sub += " from " + N(e.NColls) + " collections"
	}
	b.WriteString(`<div class="phead"><div><p class="kicker">Incident</p><h1>` + H(date) + ` · ` + H(where) + `</h1><p>` + sub + `</p></div></div>`)
	b.WriteString(helpAbout("incident", "", `<p>An incident is one event as the library records it. The grouping job puts `+
		`sightings from different documents together when they share a case number, or a date and a place within 75 km, `+
		`or when the AI model judged them to be the same event. Each account below links to the page it was read from.</p>`+
		`<p>Incident numbers change each time incidents are regrouped. Links from other pages use a sighting number, `+
		`so they keep working.</p>`))

	// Actions.
	b.WriteString(`<div class="acts">`)
	if first != 0 {
		fs := strconv.FormatInt(first, 10)
		b.WriteString(`<a class="btn ghost" href="` + H(Q(tok, "/atlas", "s", fs)) + `" title="Open this incident on the map">Show on the Atlas</a>`)
	}
	if d.Ind != nil {
		b.WriteString(`<a class="btn ghost" href="` + H(Q(tok, fmt.Sprintf("/retellings/%d", e.ID))) +
			`" title="Which accounts are independent and which repeat an earlier one">Retellings</a>`)
	}
	b.WriteString(`<a class="btn ghost" href="` + H(Q(tok, "/dossier", "q", fmt.Sprintf("e:%d", e.ID))) +
		`" title="Build a dossier that gathers everything on this incident">Dossier on this incident</a>`)
	if first != 0 {
		b.WriteString(`<button type="button" class="btn ghost" id="inc-add" title="Add the accounts of this incident to one of your dossiers">Add to dossier…</button>`)
	}
	ask := "Tell me about the incident on " + date + " at " + where + ". What do the accounts agree on, where do they differ, and what explanations have been offered?"
	b.WriteString(`<a class="btn ghost" href="` + H(Q(tok, "/chat", "c", "new", "ask", ask)) + `" title="Start a chat about this incident">Chat about this</a>`)
	b.WriteString(`</div>`)

	// Overview: summary, the badges and where it shows up elsewhere.
	b.WriteString(`<div class="grid2"><section class="card"><h2>Summary</h2>`)
	if s := strings.TrimSpace(e.Summary); s != "" {
		b.WriteString(`<p class="sum">` + H(s) + `</p>`)
	} else {
		b.WriteString(`<p class="k">No summary yet.</p>`)
	}
	b.WriteString(`<p class="badges">`)
	if e.HasRecord {
		b.WriteString(`<span class="pill info" title="At least one account comes from an official record, such as a Blue Book case file">official record</span>`)
	}
	if o := incStr(e.Outcome); o != "" {
		b.WriteString(`<span class="pill muted" title="The outcome the records give">outcome: ` + H(o) + `</span>`)
	}
	if e.MatchBasis != "" {
		b.WriteString(`<span class="pill muted" title="Why these accounts were put together">grouped by: ` + H(e.MatchBasis) + `</span>`)
	}
	if e.Lat != nil && e.Lon != nil {
		b.WriteString(fmt.Sprintf(`<span class="pill muted" title="The incident's position">%.3f, %.3f</span>`, *e.Lat, *e.Lon))
	}
	b.WriteString(`</p></section><section class="card"><h2>Elsewhere in the app</h2><ul class="links">`)
	if d.Ind != nil {
		fmt.Fprintf(&b, `<li><a href="%s">Retellings</a>: %s of %s %s independent; the rest repeat an earlier one.</li>`,
			H(Q(tok, fmt.Sprintf("/retellings/%d", e.ID))), N(int64(d.Ind[0])), N(e.NDocs),
			map[bool]string{true: "is", false: "are"}[int64(d.Ind[0]) == 1])
	}
	for _, f := range d.Flaps {
		fmt.Fprintf(&b, `<li>Part of the flap <a href="%s">%s</a> (%s).</li>`, H(Q(tok, fmt.Sprintf("/flaps/%d", f.ID))),
			H(f.Name), incPlural(f.N, "account", "accounts"))
	}
	for i, f := range d.Families {
		if i == 4 {
			break
		}
		fmt.Fprintf(&b, `<li>In the report family <a href="%s">%s</a> (%s).</li>`, H(Q(tok, fmt.Sprintf("/families/%d", f.ID))),
			H(f.Name), incPlural(f.N, "account", "accounts"))
	}
	if d.Ind == nil && len(d.Flaps) == 0 && len(d.Families) == 0 {
		b.WriteString(`<li class="k">Not on the Retellings, Flaps or Report families pages yet.</li>`)
	}
	b.WriteString(`</ul></section></div>`)

	// The details side by side.
	if facts := incFacts(d.Reports); len(facts) > 0 {
		h := "What the accounts say"
		if len(d.Reports) == 1 {
			h = "What the account says"
		}
		b.WriteString(`<section class="card"><h2>` + h + `</h2>`)
		if len(d.Reports) > 1 {
			b.WriteString(helpHowto(`<p>Each row lists the values the accounts give, the most common first. ×3 means three accounts give ` +
				`that value. Where accounts disagree, open them below to see which document says what.</p>`))
		}
		b.WriteString(`<dl class="facts">`)
		for _, f := range facts {
			b.WriteString(`<dt>` + f[0] + `</dt><dd>` + f[1] + `</dd>`)
		}
		b.WriteString(`</dl></section>`)
	}

	// The accounts, by document.
	b.WriteString(`<section class="card"><h2>Accounts <span class="k">` + N(d.Total) + `, earliest document first</span></h2>`)
	if d.Total > int64(len(d.Reports)) {
		b.WriteString(`<p class="k">Showing the first ` + N(int64(len(d.Reports))) + `.</p>`)
	}
	for _, x := range d.Reports {
		b.WriteString(incReportHTML(tok, x))
	}
	b.WriteString(`</section>`)

	var ids []string
	for _, x := range d.Reports {
		ids = append(ids, strconv.FormatInt(x.ID, 10))
	}
	b.WriteString(`<script>(() => {
const ids = [` + strings.Join(ids, ",") + `];
const add = document.getElementById("inc-add");
if (add && window.dossierPick) add.onclick = () => window.dossierPick({heading: "Add this incident to a dossier",
  sub: "References to its accounts, with a copy of each summary as it is now and a link back.",
  what: {title: ` + jsStr(title) + `, meta: ids.length + (ids.length === 1 ? " account" : " accounts")},
  path: "/atlas/api/dossier-add", busy: "Adding the accounts…", body: {sighting_ids: ids.slice(0, 100)}, done: j => j.added + " account(s) added"});
document.querySelectorAll("[data-fix-place]").forEach(el => el.onclick = () => window.placeFix && window.placeFix({
  id: +el.dataset.fixPlace, title: el.dataset.title, query: el.dataset.query,
  current: {lat: el.dataset.lat === undefined ? null : +el.dataset.lat, lon: +el.dataset.lon, label: el.dataset.label},
  done: () => setTimeout(() => location.reload(), 1200)}));
document.querySelectorAll("[data-add-one]").forEach(el => el.onclick = () => window.dossierPick && window.dossierPick({
  heading: "Add this account to a dossier", sub: "A reference to the sighting, with a copy of its summary and a link back.",
  what: {title: el.dataset.title}, body: {kind: "sighting", sighting_id: +el.dataset.addOne}, done: () => "Added"}));
})();</script>`)
	return title, b.String()
}

func incReportHTML(tok string, x incReport) string {
	var b strings.Builder
	docTitle := incStr(x.Title)
	if docTitle == "" {
		docTitle = fmt.Sprintf("Document %d", x.Doc)
	}
	kv := []string{"s", strconv.FormatInt(x.ID, 10)}
	if x.Page != nil {
		kv = append(kv, "p", strconv.FormatInt(*x.Page, 10))
	}
	href := Q(tok, fmt.Sprintf("/doc/%d", x.Doc), kv...)
	b.WriteString(`<article class="acc" id="s` + strconv.FormatInt(x.ID, 10) + `"><header><a class="doc" href="` + H(href) +
		`" title="Open the document at this account">` + H(cutRunes(docTitle, 140)) + `</a><span class="meta">`)
	var meta []string
	if c := incStr(x.Coll); c != "" {
		meta = append(meta, H(c))
	}
	if p := incStr(x.Published); p != "" {
		meta = append(meta, H(cutRunes(p, 10)))
	}
	if x.Page != nil {
		meta = append(meta, fmt.Sprintf("page %d", *x.Page+1))
	}
	if c := incStr(x.CaseRef); c != "" {
		meta = append(meta, "case "+H(c))
	}
	b.WriteString(strings.Join(meta, " · ") + `</span>`)
	if sc := incStr(x.SourceClass); sc != "" {
		b.WriteString(` <span class="pill muted" title="The kind of source">` + H(sc) + `</span>`)
	}
	if incStr(x.Origin) == "manual" {
		b.WriteString(` <span class="pill h4" title="Entered by hand in a dossier">by hand</span>`)
	}
	if incStr(x.GeoSource) == "researcher" {
		b.WriteString(` <span class="pill h3" title="Its place was set by hand; place lookups don't change it">place set by hand</span>`)
	}
	if incStr(x.Review) == "ok" {
		b.WriteString(` <span class="pill ok" title="A person checked this account against its page">checked</span>`)
	}
	b.WriteString(`</header>`)
	if s := strings.TrimSpace(x.Summary); s != "" {
		b.WriteString(`<p class="sum">` + H(s) + `</p>`)
	}
	if q := strings.TrimSpace(x.Quote); q != "" {
		b.WriteString(`<blockquote>` + H(cutRunes(q, 900)) + `</blockquote>`)
		if !x.Located && incStr(x.Origin) != "manual" {
			b.WriteString(`<p class="warn">This quote wasn't found on the page. Check it in the <a href="` + H(Q(tok, "/review")) +
				`">review queue</a> before you rely on it.</p>`)
		}
	}
	var dl []string
	add := func(k string, v *string) {
		if s := incStr(v); s != "" {
			dl = append(dl, `<dt>`+k+`</dt><dd>`+H(cutRunes(s, 300))+`</dd>`)
		}
	}
	add("When", x.Date)
	add("Time", x.Time)
	loc := incStr(x.Location)
	for _, p := range []*string{x.Region, x.Country} {
		if s := incStr(p); s != "" && !strings.Contains(strings.ToLower(loc), strings.ToLower(s)) {
			if loc != "" {
				loc += ", "
			}
			loc += s
		}
	}
	add("Where", &loc)
	add("Shape", x.Shape)
	add("Colour", x.Color)
	add("Objects", x.Count)
	add("Duration", x.Duration)
	w := incStr(x.Witnesses)
	if k := incStr(x.WKind); k != "" {
		if w != "" {
			w += " (" + k + ")"
		} else {
			w = k
		}
	}
	add("Witnesses", &w)
	if len(x.Sensors) > 0 {
		sn := strings.Join(x.Sensors, ", ")
		add("Sensors", &sn)
	}
	add("Behaviour", x.Behavior)
	add("Explanation", x.Explanation)
	add("Outcome", x.Outcome)
	add("Sky check", x.Sky)
	placed := "not on the map"
	if x.Lat != nil && x.Lon != nil {
		placed = fmt.Sprintf("%s (%.3f, %.3f)", cutRunes(incStr(x.GeoLabel), 120), *x.Lat, *x.Lon)
	}
	add("Placed at", &placed)
	if len(dl) > 0 {
		b.WriteString(`<dl class="kv">` + strings.Join(dl, "") + `</dl>`)
	}
	b.WriteString(`<p class="row"><a href="` + H(href) + `" title="Open the page this account was read from">Open the page</a>` +
		`<a href="` + H(Q(tok, "/atlas", "s", strconv.FormatInt(x.ID, 10))) + `" title="Open this account's card on the Atlas">On the Atlas</a>` +
		`<button type="button" class="linkbtn" data-add-one="` + strconv.FormatInt(x.ID, 10) + `" data-title="` +
		H(cutRunes(docTitle, 120)) + `" title="Add this account to one of your dossiers">Add to dossier…</button>` +
		`<button type="button" class="linkbtn" data-fix-place="` + strconv.FormatInt(x.ID, 10) + `" data-title="` +
		H(cutRunes(docTitle, 120)) + `" data-query="` + H(incJoin(", ", incStr(x.Location), incStr(x.Region), incStr(x.Country))) + `"` +
		incGeoAttrs(x) + ` title="Correct where this account is on the map">Fix the place…</button></p></article>`)
	return b.String()
}

func incJoin(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" && !strings.Contains(strings.ToLower(strings.Join(out, sep)), strings.ToLower(p)) {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

func incGeoAttrs(x incReport) string {
	if x.Lat == nil || x.Lon == nil {
		return ""
	}
	return fmt.Sprintf(` data-lat="%f" data-lon="%f" data-label="%s"`, *x.Lat, *x.Lon, H(incStr(x.GeoLabel)))
}
