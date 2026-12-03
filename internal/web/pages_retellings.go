package web

// Retellings (dixie/web_retelling.py, data from dixie/retelling.py): GET /retellings and /retellings/<event>.
// Read-only over the tables the retellings job builds.

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/webassets"
)

var rtGroupColours = []string{"#3a6ea5", "#c0603a", "#4f8a4a", "#8a5aa8", "#b08d1a", "#3a8f8f", "#a5475e", "#6b6b6b"}

func rtStat(label, val, hue, sub string) string {
	cls := "stat"
	if hue != "" {
		cls += " " + hue
	}
	out := `<div class="` + cls + `"><span class="lab">` + label + `</span><span class="val">` + val + `</span>` // label: HTML
	if sub != "" {
		out += `<span class="sub">` + sub + `</span>`
	}
	return out + "</div>"
}

func rtViews(t string) string {
	return `<nav class="seg" aria-label="Claim views">` +
		`<a href="/claims?` + dpQ(t) + `">Claims</a><a href="/disputes?` + dpQ(t) + `">Disputes</a>` +
		`<a class="on" aria-current="page" href="/retellings?` + dpQ(t) + `">Retellings</a></nav>`
}

func (s *Server) rtHasTables(ctx context.Context) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, "SELECT to_regclass('incident_independence') IS NOT NULL").Scan(&ok)
	return ok, err
}

func rtIndexHTML(t string, rows []anRow, total [4]int64) string {
	body := `<div class="phead"><div><h1>Retellings</h1><p>Books and files often retell the same incident from one ` +
		`another, so five documents can be one account told five times. How many accounts are really one.</p></div>` +
		rtViews(t) + `</div>`
	body += helpAbout("retellings", "", `<p>An <b>incident</b> is one event (a date and a place) that the app has found
in several reports. Books and files often retell an incident from one another, so five documents can be one account
told five times. This page counts how many <b>independent accounts</b> are left.</p>
<p>For each incident described in two or more documents, the computer compares the text around each report. Two documents
are linked when they share a long run of the same words (copied, quoted, or both quoting a common source), or when the
later one cites the earlier (a reference like “Keyhoe, 1953”, or its title). Documents linked this way count as one
account. No language model is used.</p>
<p>Separate accounts only mean no link was found. They are not proof that the witnesses were independent.</p>`)
	method := webassets.Get("retellings_method.html")
	if len(rows) == 0 {
		return body + anEmpty("retellings") + method
	}
	body += `<div class="statgrid">` +
		rtStat("Incidents in 2+ documents"+helpQ("Incidents described in at least two documents. Only these can be compared."), N(total[0]), "", "compared for shared wording") +
		rtStat("With retellings"+helpQ("Incidents where at least two documents share wording or cite each other."), N(total[1]), "g3", "some documents repeat or cite each other") +
		rtStat("Documents telling them"+helpQ("All the documents telling the incidents that have retellings."), N(total[2]), "g1", "in those incidents") +
		rtStat("Independent accounts"+helpQ("For those same incidents: how many separate accounts are left once linked documents are joined."), N(total[3]), "g2", "what is left once retellings are joined") +
		"</div>"
	var mx int64
	for _, r := range rows {
		mx = max(mx, r.I("n_documents"))
	}
	w := func(n int64) string {
		return fmt.Sprintf("%d%%", max(3, int64(math.RoundToEven(100*float64(n)/float64(mx)))))
	}
	var trs strings.Builder
	for _, r := range rows {
		place := r.S("place")
		if place == "" {
			place = r.S("country")
		}
		shared, cites := "", ""
		if n := r.I("n_shared"); n != 0 {
			shared = fmt.Sprintf(`<span class="pill h1">%d shared</span>`, n)
		}
		if n := r.I("n_cites"); n != 0 {
			cites = fmt.Sprintf(`<span class="pill h3">%d cites</span>`, n)
		}
		date := r.S("date")
		if date == "" {
			date = "undated"
		}
		nd, ni := r.I("n_documents"), r.I("n_independent")
		fmt.Fprintf(&trs, `<tr><td><a href="/retellings/%d?%s">%s · %s</a><span class="sub">%s</span></td>`+
			`<td class="n">%d</td><td class="n ind">%d</td>`+
			`<td class="sm-hide" style="width:120px"><span class="bar" style="width:%s" title="%d documents"></span>`+
			`<span class="bar ind" style="width:%s" title="%d independent"></span></td>`+
			`<td class="sm-hide">%s %s</td><td class="n sm-hide">%s</td></tr>`,
			r.I("event_id"), dpQ(t), clH(date), clH(anCut(place, 60)), clH(anCut(r.S("summary"), 140)), nd, ni, w(nd), nd, w(ni), ni,
			shared, cites, r.OrQ("earliest_year"))
	}
	return body + `<div class="filters legend"><span><i style="background:var(--hue-1)"></i>documents telling it</span>` +
		`<span><i style="background:var(--hue-2)"></i>independent accounts left</span>` +
		`<span><span class="pill h1">shared</span> <span class="pill h3">cites</span> links found between ` +
		`its documents</span></div>` +
		`<div class="tblwrap"><table class="tbl"><thead><tr><th>Incident, most repeated first</th>` +
		`<th class="n">Docs` + helpQ("Documents that tell this incident.") + `</th><th class="n">Indep.` +
		helpQ("Independent accounts: groups of documents with no shared wording or citation between groups.") + `</th>` +
		`<th class="sm-hide"></th><th class="sm-hide">Links` + helpQ("Shared: pairs of documents with a long run of the same words. Cites: a later document names an earlier one.") + `</th>` +
		`<th class="n sm-hide">Earliest</th></tr></thead><tbody>` + trs.String() + `</tbody></table></div>` + method + anBar("retellings")
}

type rtDoc struct {
	ID         int64
	Title      string
	Collection *string
	Page       *int64
	Year       int
	DatedBy    string
}

type rtGroup struct {
	Docs     []int64
	Earliest any
}

type rtIncident struct {
	Event  anRow
	Ind    anRow
	Groups []rtGroup
	Edges  []anRow
	Docs   map[int64]*rtDoc
}

func (s *Server) rtIncident(ctx context.Context, eid int64) (*rtIncident, error) {
	if ok, err := s.rtHasTables(ctx); err != nil || !ok {
		return nil, err
	}
	q := func(sql string, args ...any) ([]anRow, error) {
		rows, err := s.Pool.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		return anRows(rows)
	}
	ind, err := q("SELECT * FROM incident_independence WHERE event_id=$1", eid)
	if err != nil {
		return nil, err
	}
	ev, err := q("SELECT * FROM events WHERE id=$1", eid)
	if err != nil || len(ind) == 0 || len(ev) == 0 {
		return nil, err
	}
	edges, err := q("SELECT * FROM retell_edges WHERE event_id=$1 ORDER BY kind, words DESC NULLS LAST", eid)
	if err != nil {
		return nil, err
	}
	out := &rtIncident{Event: ev[0], Ind: ind[0], Edges: edges, Docs: map[int64]*rtDoc{}}
	var docIDs []int64
	for _, gv := range anJlist(ind[0]["groups"]) {
		g := anJobj(gv)
		var grp rtGroup
		for _, d := range anJlist(g.Get("docs")) {
			grp.Docs = append(grp.Docs, anJi(d))
			docIDs = append(docIDs, anJi(d))
		}
		grp.Earliest = g.Get("earliest_year")
		out.Groups = append(out.Groups, grp)
	}
	rows, err := s.Pool.Query(ctx, "SELECT d.id, d.title, d.published, c.name AS collection, "+
		"(SELECT min(s.page_idx) FROM sightings s JOIN event_sightings es ON es.sighting_id=s.id "+
		" AND es.event_id=$2 WHERE s.document_id=d.id) AS page "+
		"FROM documents d LEFT JOIN collections c ON c.id=d.collection_id WHERE d.id = ANY($1::int[])", docIDs, eid)
	if err != nil {
		return nil, err
	}
	pub := map[int64]*string{}
	for rows.Next() {
		var d rtDoc
		var p *string
		if err := rows.Scan(&d.ID, &d.Title, &p, &d.Collection, &d.Page); err != nil {
			rows.Close()
			return nil, err
		}
		pub[d.ID] = p
		out.Docs[d.ID] = &d
	}
	rows.Close()
	ry, err := s.clRecordYears(ctx, docIDs)
	if err != nil {
		return nil, err
	}
	for id, d := range out.Docs {
		if y, ok := ry[id]; ok && y != 0 {
			d.Year = y
		} else if y := clYearOf(pub[id]); y != nil {
			d.Year = *y
		}
		d.DatedBy = "publication year"
		if _, ok := ry[id]; ok {
			d.DatedBy = "record's own date"
		}
	}
	return out, nil
}

func rtYear(y int, none string) string {
	if y == 0 {
		return none
	}
	return strconv.Itoa(y)
}

func rtDag(t string, data *rtIncident) string {
	var order []int64
	for _, g := range data.Groups {
		for _, d := range g.Docs {
			if data.Docs[d] != nil {
				order = append(order, d)
			}
		}
	}
	if len(order) == 0 {
		return ""
	}
	y0, y1 := 0, 1
	first := true
	for _, d := range order {
		if y := data.Docs[d].Year; y != 0 {
			if first {
				y0, y1, first = y, y, false
			}
			y0, y1 = min(y0, y), max(y1, y)
		}
	}
	const W, rowh, left, right = 900, 26, 40, 300
	Ht := 30 + rowh*len(order)
	x := func(yr int) float64 {
		if yr == 0 {
			return left
		}
		return left + (float64(yr-y0)/float64(max(1, y1-y0)))*float64(W-left-right)
	}
	colour := map[int64]string{}
	for i, g := range data.Groups {
		for _, d := range g.Docs {
			colour[d] = rtGroupColours[i%len(rtGroupColours)]
		}
	}
	type pt struct {
		x float64
		y int
	}
	pos := map[int64]pt{}
	for i, d := range order {
		pos[d] = pt{x(data.Docs[d].Year), 20 + i*rowh}
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<svg viewBox="0 0 %d %d" role="img" aria-label="documents by year, linked where they share wording or `+
		`cite each other"><defs><marker id="ar" viewBox="0 0 10 10" refX="10" refY="5" markerWidth="6" `+
		`markerHeight="6" orient="auto"><path d="M0,0 L10,5 L0,10 z" fill="currentColor"/></marker></defs>`, W, Ht)
	for _, e := range data.Edges {
		a, okA := pos[e.I("from_doc")]
		c, okB := pos[e.I("to_doc")]
		if !okA || !okB {
			continue
		}
		cls := "shared"
		if e.S("kind") == "cites" {
			cls = "cites"
		}
		mid := math.Max(a.x, c.x) + 30 + math.Abs(float64(a.y-c.y))*.4
		marker := ""
		if e.B("directed") {
			marker = ` marker-end="url(#ar)"`
		}
		fmt.Fprintf(&b, `<path class="e %s" d="M%s,%d C%s,%d %s,%d %s,%d"%s><title>%s: %s</title></path>`, cls,
			anF(a.x, 0), a.y, anF(mid, 0), a.y, anF(mid, 0), c.y, anF(c.x, 0), c.y, marker, clH(e.S("kind")), clH(e.S("how")))
	}
	for _, d := range order {
		p := pos[d]
		doc := data.Docs[d]
		fmt.Fprintf(&b, `<a href="/doc/%d?%s"><circle class="n" cx="%s" cy="%d" r="6" fill="%s"><title>%s</title></circle>`+
			`<text x="%d" y="%d">%s · %s</text></a>`, d, clQNone(t, "p", rtPage(doc.Page)), anF(p.x, 0), p.y, rtColour(colour, d),
			clH(doc.Title), W-right+12, p.y+4, rtYear(doc.Year, "?"), clH(anCut(doc.Title, 44)))
	}
	ys := []int{y0}
	if y1 != y0 {
		ys = append(ys, y1)
	}
	sort.Ints(ys)
	for _, yr := range ys {
		fmt.Fprintf(&b, `<text x="%s" y="%d" text-anchor="middle">%d</text>`, anF(x(yr), 0), Ht-2, yr)
	}
	b.WriteString("</svg>")
	return b.String()
}

func rtColour(m map[int64]string, d int64) string {
	if c, ok := m[d]; ok {
		return c
	}
	return "#888"
}

func rtPage(p *int64) string {
	if p == nil {
		return "\x00"
	}
	return strconv.FormatInt(*p, 10)
}

func rtIncidentHTML(t string, data *rtIncident) (string, string) {
	ev, ind := data.Event, data.Ind
	date := ev.S("date")
	if date == "" {
		date = "undated"
	}
	place := ev.S("place")
	if place == "" {
		place = ev.S("country")
	}
	title := date + " · " + place
	nShared := 0
	for _, e := range data.Edges {
		if e.S("kind") != "cites" {
			nShared++
		}
	}
	id := strconv.FormatInt(ev.I("id"), 10)
	body := []string{`<div class="phead"><div><h1>` + clH(title) + `</h1><p>Incident ` + id + ` · how many of its documents ` +
		`retell one another</p></div><span class="filters">` +
		`<a class="btn ghost" href="/incident/` + id + `?` + dpQ(t) + `" title="Every account of this incident, with its quote and page">Incident page</a>` +
		`<a class="btn ghost" href="/atlas?` + dpQ(t, "e", id) + `">Reports on the atlas</a>` +
		`<a class="btn ghost" href="/dossier?` + dpQ(t, "q", "e:"+id) + `">Dossier</a>` +
		`<a class="btn ghost" href="/retellings?` + dpQ(t) + `">All incidents</a></span></div>`,
		helpAbout("retelling", "How to read an incident", `<p>The documents that tell this incident, sorted into
<b>accounts</b>. Documents in one account are linked: they share a long run of the same words, or one cites the
other. Different accounts have no link between them that the computer could find, which is not proof of
independence. The drawing shows each document by year; amber lines are shared wording, blue dashed lines are
citations, and arrows run from the earlier document to the later one.</p>`),
		`<div class="statgrid">` + rtStat("Documents", strconv.FormatInt(ind.I("n_documents"), 10), "g1", "tell this incident") +
			rtStat("Independent accounts"+helpQ("Groups of documents with no shared wording or citation between the groups."),
				strconv.FormatInt(ind.I("n_independent"), 10), "g2", "once retellings are joined") +
			rtStat("Shared wording"+helpQ("Pairs of documents with at least 12 words in a row in common (or 9 when many short phrases also match)."),
				strconv.Itoa(nShared), "", "pairs of documents") +
			rtStat("Citations"+helpQ("Pairs where the later document names the earlier one: a reference with author and year, its title, or a citation link."),
				strconv.Itoa(len(data.Edges)-nShared), "g3", "later text names the earlier") +
			"</div>"}
	if s := ev.S("summary"); s != "" {
		body = append(body, `<p style="margin:0;max-width:92ch">`+clH(anCut(s, 400))+`</p>`)
	}
	var grps strings.Builder
	for i, g := range data.Groups {
		col := rtGroupColours[i%len(rtGroupColours)]
		var items strings.Builder
		for _, d := range g.Docs {
			doc := data.Docs[d]
			if doc == nil {
				continue
			}
			when := "undated"
			if doc.Year != 0 {
				when = strconv.Itoa(doc.Year) + " (" + clH(doc.DatedBy) + ")"
			}
			fmt.Fprintf(&items, `<li><a href="/doc/%d?%s">%s</a> <span class="k">%s · %s</span></li>`, d,
				clQNone(t, "p", rtPage(doc.Page)), clH(doc.Title), when, clH(anSp(doc.Collection)))
		}
		ey := ""
		if anJtruthy(g.Earliest) {
			ey = ` <span class="k">earliest ` + anPyStr(g.Earliest) + `</span>`
		}
		fmt.Fprintf(&grps, `<div class="grp" style="border-left-color:%s"><span class="pill" style="color:%s">Account %d</span>%s<ul>%s</ul></div>`,
			col, col, i+1, ey, items.String())
	}
	body = append(body, `<div class="card"><h2>Independent accounts</h2><div class="grps">`+grps.String()+"</div>"+
		`<p class="k">Documents in one account share wording or cite each other. Separate accounts mean no `+
		`such link was found, not proven independence.</p></div>`)
	body = append(body, `<div class="card" id="dag"><h2>Who repeats whom</h2>`+rtDag(t, data)+`<p class="k">Dots are `+
		`documents by year, coloured by account; amber lines are shared wording, blue dashed lines are `+
		`citations; arrows follow the dates.</p></div>`)
	if len(data.Edges) > 0 {
		var rows strings.Builder
		for _, e := range data.Edges {
			ta, ya, tb, yb := "?", "?", "?", "?"
			if a := data.Docs[e.I("from_doc")]; a != nil {
				ta, ya = a.Title, rtYear(a.Year, "?")
			}
			if b := data.Docs[e.I("to_doc")]; b != nil {
				tb, yb = b.Title, rtYear(b.Year, "?")
			}
			pill, arrow := "h1", "↔"
			if e.S("kind") == "cites" {
				pill = "h3"
			}
			if e.B("directed") {
				arrow = "→"
			}
			head := fmt.Sprintf(`<span class="pill %s">%s</span> <b>%s</b> (%s) %s <b>%s</b> (%s) <span class="k">%s</span>`,
				pill, clH(e.S("kind")), clH(anCut(ta, 70)), ya, arrow, clH(anCut(tb, 70)), yb, clH(e.S("how")))
			if e.S("kind") == "cites" {
				rows.WriteString(`<div class="edge">` + head + `<blockquote class="k">` + clH(e.S("passage_to")) + `</blockquote></div>`)
			} else {
				fp, tp := "\x00", "\x00"
				if !e.Nil("from_page") {
					fp = strconv.FormatInt(e.I("from_page"), 10)
				}
				if !e.Nil("to_page") {
					tp = strconv.FormatInt(e.I("to_page"), 10)
				}
				fmt.Fprintf(&rows, `<div class="edge">%s<div class="pair">`+
					`<blockquote>%s<div class="k"><a href="/doc/%d?%s">open the page</a></div></blockquote>`+
					`<blockquote>%s<div class="k"><a href="/doc/%d?%s">open the page</a></div></blockquote></div></div>`,
					head, clH(e.S("passage_from")), e.I("from_doc"), clQNone(t, "p", fp), clH(e.S("passage_to")), e.I("to_doc"), clQNone(t, "p", tp))
			}
		}
		body = append(body, fmt.Sprintf(`<div class="card"><h2>The links, with the shared passages <span class="k">%d</span></h2>`, len(data.Edges))+
			rows.String()+"</div>")
	} else {
		body = append(body, `<p class="k">No shared wording or citations found between these documents.</p>`)
	}
	body = append(body, webassets.Get("retellings_method.html"))
	return title, strings.Join(body, "")
}

// ---------------------------------------------------------------- routes

func (s *Server) registerRetellings() {
	s.Handle("/retellings", http.HandlerFunc(s.rtIndex))
	s.Handle("/retellings/", http.HandlerFunc(s.rtOne))
}

func (s *Server) rtShell(w http.ResponseWriter, r *http.Request, title, body string) {
	s.anPyShell(w, r, title, "Retellings", "retellings", webassets.Get("retellings.css")+helpCSS(), body+helpJS())
}

func (s *Server) rtIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	ctx := r.Context()
	ok, err := s.rtHasTables(ctx)
	var rows []anRow
	var total [4]int64
	if err == nil && ok {
		var q pgx.Rows
		q, err = s.Pool.Query(ctx,
			"SELECT i.*, e.date, e.year, e.place, e.country, e.summary, "+
				"(SELECT count(*) FROM retell_edges r WHERE r.event_id=i.event_id AND r.kind='shared wording') AS n_shared, "+
				"(SELECT count(*) FROM retell_edges r WHERE r.event_id=i.event_id AND r.kind='cites') AS n_cites "+
				"FROM incident_independence i JOIN events e ON e.id=i.event_id WHERE i.n_documents >= $2 "+
				"ORDER BY (i.n_documents - i.n_independent) DESC, i.echo DESC, i.n_documents DESC LIMIT $1", 150, 2)
		if err == nil {
			rows, err = anRows(q)
		}
		if err == nil {
			err = s.Pool.QueryRow(ctx, "SELECT count(*) n, count(*) FILTER (WHERE n_independent < n_documents) e, "+
				"coalesce(sum(n_documents) FILTER (WHERE n_independent < n_documents), 0) d, "+
				"coalesce(sum(n_independent) FILTER (WHERE n_independent < n_documents), 0) i "+
				"FROM incident_independence").Scan(&total[0], &total[1], &total[2], &total[3])
		}
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	s.rtShell(w, r, "Retellings", s.anMarkers(r.Context(), r.URL.Query().Get("t"), "/retellings", rtIndexHTML(r.URL.Query().Get("t"), rows, total)))
}

func (s *Server) rtOne(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/retellings/")
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !reDigits.MatchString(rest) {
		s.notServed(w, r)
		return
	}
	eid, err := strconv.ParseInt(rest, 10, 32)
	if err != nil {
		s.notServed(w, r)
		return
	}
	data, err := s.rtIncident(r.Context(), eid)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if data == nil {
		anPlain(w, http.StatusNotFound, fmt.Sprintf("incident %d isn't described in two or more documents, or retellings haven't "+
			"been built", eid))
		return
	}
	title, body := rtIncidentHTML(r.URL.Query().Get("t"), data)
	s.rtShell(w, r, title, body)
}
