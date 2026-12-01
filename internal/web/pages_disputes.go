package web

// Disputes (dixie/web_disputes.py, data from dixie/disputes.py): GET /disputes and /disputes/<id>. Read-only over
// the tables the disputes job builds.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"dixie/webassets"
)

// ---------------------------------------------------------------- rows as maps (SELECT * as Python reads it)

type anRow map[string]any

// anRows reads every row as column -> value, with json/jsonb decoded in key order (anObj).
func anRows(rows pgx.Rows) ([]anRow, error) {
	defer rows.Close()
	var out []anRow
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		raw := rows.RawValues()
		m := anRow{}
		for i, fd := range rows.FieldDescriptions() {
			switch fd.DataTypeOID {
			case 114, 3802: // json, jsonb
				b := raw[i]
				if b == nil {
					m[fd.Name] = nil
					continue
				}
				if fd.Format == 1 && fd.DataTypeOID == 3802 && len(b) > 0 && b[0] == 1 {
					b = b[1:]
				}
				m[fd.Name] = anJparse(b)
			default:
				m[fd.Name] = vals[i]
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (m anRow) I(k string) int64 {
	switch v := m[k].(type) {
	case int32:
		return int64(v)
	case int64:
		return v
	case int16:
		return int64(v)
	case int:
		return int64(v)
	}
	return 0
}

func (m anRow) Nil(k string) bool { return m[k] == nil }

func (m anRow) S(k string) string {
	s, _ := m[k].(string)
	return s
}

func (m anRow) B(k string) bool {
	b, _ := m[k].(bool)
	return b
}

// OrQ is `m[k] or "?"` for an integer column.
func (m anRow) OrQ(k string) string {
	if n := m.I(k); n != 0 {
		return strconv.FormatInt(n, 10)
	}
	return "?"
}

// anFirstOf is str(arr[0]) for an int array column ("" when empty or NULL).
func anFirstOf(v any) string {
	switch a := v.(type) {
	case []any:
		if len(a) > 0 {
			return fmt.Sprint(a[0])
		}
	case []int32:
		if len(a) > 0 {
			return fmt.Sprint(a[0])
		}
	case []int64:
		if len(a) > 0 {
			return fmt.Sprint(a[0])
		}
	}
	return ""
}

// pySplit is str.split() (Python's whitespace includes \x1c-\x1f).
func pySplit(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) })
}

// ---------------------------------------------------------------- data

var dpKindLabel = map[string]string{"contested": "contested claim", "rival": "rival claims", "verdicts": "verdicts disagree"}
var dpKindPill = map[string]string{"contested": "bad", "rival": "h4", "verdicts": "h1"}
var dpSideColours = []string{"var(--hue-2)", "var(--bad)", "var(--hue-4)", "var(--hue-1)", "var(--hue-3)"}

type dpFilter struct {
	q         string
	kind      string
	community *int64
	live      bool
	order     string
}

func (s *Server) dpList(ctx context.Context, f dpFilter, limit int) ([]anRow, map[int64][]anRow, error) {
	var cond []string
	var args []any
	if f.q != "" {
		args = append(args, "%"+f.q+"%")
		n := len(args)
		cond = append(cond, fmt.Sprintf("(d.title ILIKE $%d OR EXISTS (SELECT 1 FROM dispute_positions p WHERE "+
			"p.dispute_id=d.id AND p.label ILIKE $%d))", n, n))
	}
	if f.kind != "" {
		args = append(args, f.kind)
		cond = append(cond, fmt.Sprintf("d.kind = $%d", len(args)))
	}
	if f.community != nil {
		args = append(args, *f.community)
		cond = append(cond, fmt.Sprintf("d.community_cid = $%d", len(args)))
	}
	if f.live {
		args = append(args, true)
		cond = append(cond, fmt.Sprintf("d.live = $%d", len(args)))
	}
	by := map[string]string{"activity": "d.activity DESC, d.n_sources DESC", "sources": "d.n_sources DESC, d.activity DESC",
		"recent": "d.last_year DESC NULLS LAST, d.activity DESC", "oldest": "d.first_year NULLS LAST"}[f.order]
	if by == "" {
		by = "d.activity DESC"
	}
	args = append(args, limit, 0)
	where := ""
	if len(cond) > 0 {
		where = "WHERE " + strings.Join(cond, " AND ")
	}
	rows, err := s.Pool.Query(ctx, fmt.Sprintf("SELECT d.* FROM disputes d %s ORDER BY %s LIMIT $%d OFFSET $%d", where, by,
		len(args)-1, len(args)), args...)
	if err != nil {
		return nil, nil, err
	}
	out, err := anRows(rows)
	if err != nil || len(out) == 0 {
		return out, nil, err
	}
	var ids []int64
	for _, d := range out {
		ids = append(ids, d.I("id"))
	}
	prow, err := s.Pool.Query(ctx, "SELECT dispute_id, idx, stance, label, n_sources, independent FROM dispute_positions "+
		"WHERE dispute_id = ANY($1::int[]) ORDER BY dispute_id, idx", ids)
	if err != nil {
		return nil, nil, err
	}
	pos, err := anRows(prow)
	if err != nil {
		return nil, nil, err
	}
	byD := map[int64][]anRow{}
	for _, p := range pos {
		byD[p.I("dispute_id")] = append(byD[p.I("dispute_id")], p)
	}
	return out, byD, nil
}

// ---------------------------------------------------------------- rendering

func dpQ(t string, kv ...string) string { return strings.TrimPrefix(Q(t, "", kv...), "?") }

func dpViews(t string) string {
	return `<nav class="seg" aria-label="Claim views">` +
		`<a href="/claims?` + dpQ(t) + `">Claims</a>` +
		`<a class="on" aria-current="page" href="/disputes?` + dpQ(t) + `">Disputes</a>` +
		`<a href="/retellings?` + dpQ(t) + `">Retellings</a></nav>`
}

func dpKind(kind string) string {
	pill, ok := dpKindPill[kind]
	if !ok {
		pill = "muted"
	}
	label, ok := dpKindLabel[kind]
	if !ok {
		label = kind
	}
	return `<span class="pill ` + pill + `">` + clH(label) + `</span>`
}

const dpLive = `<span class="pill ok dot" title="some side has a source dated in the last ten years (as of when the list was built)">live</span>`

func dpBalance(positions []anRow) string {
	var total int64
	for _, p := range positions {
		total += p.I("n_sources")
	}
	if total == 0 {
		total = 1
	}
	var parts strings.Builder
	var words []string
	for i, p := range positions {
		n := p.I("n_sources")
		fmt.Fprintf(&parts, `<span style="width:%s%%;background:%s" title="%s: %d source(s)"></span>`,
			anF(100*float64(n)/float64(total), 1), dpSideColours[i%5], clH(anCut(p.S("label"), 80)), n)
		words = append(words, strconv.FormatInt(n, 10))
	}
	w := strings.Join(words, " vs ")
	return `<div class="bal" role="img" aria-label="sources per side: ` + w + `">` + parts.String() + `</div><span class="k">` + w + `</span>`
}

type dpComm struct {
	cid  int64
	name *string
	n    int64
}

func dpIndexHTML(t string, rows []anRow, pos map[int64][]anRow, comms []dpComm, f dpFilter, total int64, counts map[string]int64) string {
	c := ""
	if f.community != nil {
		c = strconv.FormatInt(*f.community, 10)
	}
	live := ""
	if f.live {
		live = "1"
	}
	order := f.order
	if order == "activity" {
		order = ""
	}
	keep := []string{"q", f.q, "c", c, "live", live, "order", order}
	var optsComm strings.Builder
	for _, cm := range comms {
		sel := ""
		if c != "" && c == strconv.FormatInt(cm.cid, 10) {
			sel = " selected"
		}
		name := anSp(cm.name)
		if name == "" {
			name = "community " + strconv.FormatInt(cm.cid, 10)
		}
		fmt.Fprintf(&optsComm, `<option value="%d"%s>%s (%d)</option>`, cm.cid, sel, clH(anCut(name, 60)), cm.n)
	}
	var optsOrder strings.Builder
	for _, o := range [][2]string{{"activity", "Most active"}, {"sources", "Most sources"}, {"recent", "Most recent"}, {"oldest", "Oldest"}} {
		sel := ""
		if f.order == o[0] {
			sel = " selected"
		}
		optsOrder.WriteString(`<option value="` + o[0] + `"` + sel + `>` + o[1] + `</option>`)
	}
	seg := `<span class="seg" role="group" aria-label="Kind">`
	for _, k := range [][2]string{{"", "All"}, {"contested", "Contested"}, {"rival", "Rival"}, {"verdicts", "Verdicts"}} {
		on := ""
		if f.kind == k[0] {
			on = " class=on aria-current=true"
		}
		tip := map[string]string{"": "Show every kind of dispute", "contested": "Show only claims that some sources state and others contradict",
			"rival": "Show only pairs of claims that contradict each other", "verdicts": "Show only incidents that collections judged differently"}[k[0]]
		seg += `<a href="/disputes?` + H(dpQ(t, append(append([]string(nil), keep...), "kind", k[0])...)) + `"` + on + ` title="` + tip + `">` + clH(k[1]) + `</a>`
	}
	seg += "</span>"
	body := []string{`<div class="phead"><div><h1>Disputes</h1><p>Where the sources disagree, each side with its sources and ` +
		`quotes. Nothing here says which side is right.</p></div>` + dpViews(t) + `</div>`}
	body = append(body, helpAbout("disputes", "", `<p>A <b>dispute</b> is a place where the sources disagree. The page
finds three kinds:</p><ul>
<li><span class="pill bad">contested claim</span> one claim that some sources state and others contradict or deny,
for example “the Michigan lights were swamp gas”.</li>
<li><span class="pill h4">rival claims</span> two claims that contradict each other, each stated by its own sources.</li>
<li><span class="pill h1">verdicts disagree</span> one incident that two or more collections judged differently, for
example one says explained, another unexplained.</li></ul>
<p>Each dispute lists the opposing sides. Under each side are the documents that support it, with a quote
from each.</p>
<p>For contested and rival claims, a language model can write a neutral title and a short summary of each side,
based only on the quotes. The app checks every sentence of a summary against the quotes and removes any sentence
that they do not support.</p>
<p>This page does not judge which side is right.</p>`))
	body = append(body, `<div class="statgrid">`+
		resStat("All disputes", N(counts["all"]), "", "built from claims and verdicts", "/disputes?"+H(dpQ(t)))+
		resStat("Contested claims"+helpQ("One claim that some sources state and others contradict or deny."),
			N(counts["contested"]), "bad", "stated and contradicted", "/disputes?"+H(dpQ(t, "kind", "contested")))+
		resStat("Rival claims"+helpQ("Two claims that contradict each other, each with its own sources."),
			N(counts["rival"]), "g4", "two claims that clash", "/disputes?"+H(dpQ(t, "kind", "rival")))+
		resStat("Verdicts disagree"+helpQ("One incident that different collections judged differently (explained, unexplained, not enough data)."),
			N(counts["verdicts"]), "g1", "collections differ on an incident", "/disputes?"+H(dpQ(t, "kind", "verdicts")))+
		resStat("Still live"+helpQ("Some side has a source dated in the last ten years, counted when the list was last built."),
			N(counts["live"]), "ok", "a side dated in the last ten years", "/disputes?"+H(dpQ(t, "live", "1")))+
		"</div>")
	form := `<form class="filters" method="get" action="/disputes"><input type="hidden" name="t" value="` + H(t) + `">`
	if f.kind != "" {
		form += `<input type="hidden" name="kind" value="` + H(f.kind) + `">`
	}
	form += `<input type="search" name="q" value="` + H(f.q) + `" placeholder="Search disputes" ` +
		`aria-label="Words in the dispute">` + seg
	if len(comms) > 0 {
		form += `<select name="c" aria-label="Topic" title="Show only disputes on this topic"><option value="">All topics</option>` + optsComm.String() + `</select>`
	}
	checked := ""
	if f.live {
		checked = " checked"
	}
	form += `<label class="chk" title="Show only disputes with a source on some side dated in the last ten years"><input type="checkbox" name="live" value="1"` + checked + `> Still live</label>` +
		`<select name="order" aria-label="Order" title="The order of the list">` + optsOrder.String() + `</select><button class="btn" title="Show the disputes that match the search and filters">Show</button></form>`
	body = append(body, form)
	if len(rows) == 0 {
		body = append(body, `<div class="card"><p class="k" style="margin:0">No disputes match.</p></div>`+anEmpty("disputes"))
	} else {
		var trs strings.Builder
		for _, d := range rows {
			ps := pos[d.I("id")]
			var labels []string
			for i, p := range ps {
				if i >= 3 {
					break
				}
				labels = append(labels, clH(anCut(p.S("label"), 70)))
			}
			lv := ""
			if d.B("live") {
				lv = "<br>" + dpLive
			}
			fmt.Fprintf(&trs, `<tr><td><a href="/disputes/%d?%s">%s</a><span class="sub">%s</span></td>`+
				`<td>%s%s</td><td class="sm-hide">%s</td><td class="n sm-hide">%s–%s</td><td class="k sm-hide">%s</td></tr>`,
				d.I("id"), dpQ(t), clH(d.S("title")), strings.Join(labels, " · "), dpKind(d.S("kind")), lv, dpBalance(ps),
				d.OrQ("first_year"), d.OrQ("last_year"), clH(anCut(d.S("community"), 50)))
		}
		of := ""
		if total != 0 {
			of = fmt.Sprintf(" of %d", total)
		}
		body = append(body, helpHowto(`<p>Each row is one dispute. Under its title are the sides. <b>Sources per
side:</b> each coloured part of the bar is one side, as wide as the number of documents on that side; “6 vs 1” reads
the same. The colours only tell the sides apart, except in a contested claim, where green is the side that states it
and red the side that contradicts it. <b>Years:</b> the oldest and newest dated source on any side. <b>Topic:</b> the
group of people and organisations in the graph that the dispute's people mostly belong to.</p>`)+
			`<div class="tblwrap"><table class="tbl"><thead><tr><th>Dispute</th><th>Kind`+
			helpQ("Contested claim: one claim, stated and contradicted. Rival claims: two claims that clash. Verdicts disagree: collections judged one incident differently. Live: a side has a source from the last ten years.")+`</th>`+
			`<th class="sm-hide">Sources per side</th><th class="n sm-hide">Years</th><th class="sm-hide">Topic</th>`+
			`</tr></thead><tbody>`+trs.String()+`</tbody></table></div>`+
			fmt.Sprintf(`<p class="k" style="margin:-8px 0 0">%d shown%s.</p>`, len(rows), of))
	}
	how := `<details class="how card"><summary title="Show or hide how disputes are found">How this works</summary><div class="kinds">`
	for _, k := range [][2]string{{"contested", "a claim some sources assert and others contradict"},
		{"rival", "two claims that contradict each other"},
		{"verdicts", "an incident whose official verdicts differ between collections"}} {
		how += `<span>` + dpKind(k[0]) + ` ` + clH(k[1]) + `</span>`
	}
	how += `</div><p>The bar shows how many ` +
		`sources take each side. "Independent" counts the sources that cite no other source of the same side ` +
		`(only citations the evidence shows are counted, so it is an upper bound). <b>Live</b> means some side has a source dated in the ` +
		`last ten years (as of the last build). Summaries are written by the model from the quotes ` +
		`only, and each sentence is checked against them.</p></details>`
	body = append(body, how, anBar("disputes"))
	return strings.Join(body, "")
}

func dpDocLink(t string, a anRow) string {
	if a.Nil("document_id") {
		return ""
	}
	words := pySplit(a.S("quote"))
	if len(words) > 12 {
		words = words[:12]
	}
	w := strings.Join(words, " ")
	params := "t=" + url.QueryEscape(t)
	where := ""
	if !a.Nil("page_idx") {
		params += "&p=" + strconv.FormatInt(a.I("page_idx"), 10)
		where = fmt.Sprintf(", page %d", a.I("page_idx")+1)
	}
	if w != "" {
		params += "&q=" + url.QueryEscape(w)
	}
	title := a.S("title")
	if title == "" {
		title = fmt.Sprintf("doc %d", a.I("document_id"))
	}
	return fmt.Sprintf(`<a href="/doc/%d?%s">%s%s</a>`, a.I("document_id"), H(params), clH(title), clH(where))
}

func dpActor(t string, a anRow) string {
	if a.I("actor_id") != 0 {
		return fmt.Sprintf(`<a href="/graph/entity/%d?%s">%s</a>`, a.I("actor_id"), dpQ(t), clH(a.S("actor")))
	}
	if a.S("actor") != "" {
		return clH(a.S("actor"))
	}
	return clH(a.S("author"))
}

func dpOneHTML(t string, d anRow, positions []anRow, ass map[int64][]anRow) string {
	sub := fmt.Sprintf("%d source(s) · %s–%s", d.I("n_sources"), d.OrQ("first_year"), d.OrQ("last_year"))
	if d.S("community") != "" {
		sub += " · topic: " + clH(d.S("community"))
	}
	lv := dpLive
	if !d.B("live") {
		lv = "<span class='pill muted'>quiet since " + d.OrQ("last_year") + "</span>"
	}
	head := `<div class="phead"><div><h1>` + clH(d.S("title")) + `</h1><p>` + dpKind(d.S("kind")) + ` ` + lv + ` ` + sub +
		`</p></div><span class="filters">`
	if d.I("event_id") != 0 {
		head += `<a class="btn ghost" href="/atlas?` + dpQ(t, "e", strconv.FormatInt(d.I("event_id"), 10)) + `">Incident on the atlas</a>`
	}
	head += `<a class="btn ghost" href="/disputes?` + dpQ(t) + `">All disputes</a></span></div>`
	head += helpAbout("dispute", "How to read a dispute", `<p>Each <b>side</b> (position) has a card: what it says, how
many documents take it, and the quotes. <b>Independent</b> counts the documents on that side that cite no other
document on the same side, as far as the evidence shows; for verdicts it counts collections. The summary, when there
is one, was written by a language model from the quotes alone, and each sentence was checked against them: “partly
verified” means the words were found on the cited page but not in the quote itself.</p>
<p><span class="pill ok dot">live</span> means some side has a source dated in the last ten years (as of the last
build); <i>quiet since</i> gives the newest year otherwise. The timeline at the bottom lists every statement in date
order, with a dot in its side's colour. Nothing here says which side is right.</p>`)
	head += `<div class="statgrid">`
	for i, p := range positions {
		st := resStat(fmt.Sprintf("Position %d", i+1), strconv.FormatInt(p.I("n_sources"), 10), "", "source(s) · "+clH(anCut(p.S("label"), 60)), "")
		head += strings.Replace(st, `class="stat"`, `class="stat" style="--hue:`+dpSideColours[i%5]+`"`, 1)
	}
	head += "</div>"
	stanceWord := map[string]string{"for": "asserts the claim", "against": "contradicts it", "rival": "a rival claim", "outcome": "official outcome"}
	type tlItem struct {
		year *int64
		i    int
		a    anRow
	}
	var timeline []tlItem
	var cols strings.Builder
	for i, p := range positions {
		colour := dpSideColours[i%5]
		lineage := ""
		if p.I("thread_id") != 0 {
			lineage = fmt.Sprintf(` · <a href="/claims/%d?%s">claim lineage</a>`, p.I("thread_id"), dpQ(t))
		} else if first := anFirstOf(p["claim_ids"]); first != "" {
			lineage = fmt.Sprintf(` · <a href="/claims/e/%s?%s">claim lineage</a>`, first, dpQ(t))
		}
		stance, ok := stanceWord[p.S("stance")]
		if !ok {
			stance = p.S("stance")
		}
		var summ strings.Builder
		for _, sv := range anJlist(p["summary"]) {
			sm := anJobj(sv)
			summ.WriteString("<li>" + clH(sm.Get("text")))
			if anPyStr(sm.Get("verdict")) == "partial" {
				summ.WriteString(` <span class="pv">(partly verified: on the cited pages)</span>`)
			}
			summ.WriteString("</li>")
		}
		dropped := ""
		if dl := anJlist(p["dropped"]); len(dl) > 0 {
			dropped = fmt.Sprintf("<details><summary title=\"Show or hide the sentences the summary left out\">%d sentence(s) left out: not supported by the quotes</summary><ul class=\"sum\">", len(dl))
			for _, x := range dl {
				o := anJobj(x)
				why := ""
				if anJtruthy(o.Get("why")) {
					why = clH(o.Get("why"))
				}
				dropped += "<li><s>" + clH(o.Get("text")) + `</s> <span class="pv">` + why + "</span></li>"
			}
			dropped += "</ul></details>"
		}
		as := ass[p.I("id")]
		var items strings.Builder
		for _, a := range as {
			yr := a.I("year")
			var yp *int64
			if !a.Nil("year") {
				yp = &yr
			}
			timeline = append(timeline, tlItem{yp, i, a})
			q := strings.Join(pySplit(a.S("quote")), " ")
			sep := ""
			if a.S("actor") != "" || a.S("author") != "" {
				sep = " · "
			}
			fmt.Fprintf(&items, `<li><b>[%d]</b> %s · %s%s<span class="pill muted">%s</span> %s`, a.I("n"), a.OrQ("year"), dpActor(t, a), sep,
				clH(a.S("stance")), dpDocLink(t, a))
			if q != "" {
				ell := ""
				if len([]rune(q)) > 420 {
					ell = "…"
				}
				items.WriteString("<br><q>" + clH(anCut(q, 420)) + ell + "</q>")
			}
			items.WriteString("</li>")
		}
		ind := "?"
		if !p.Nil("independent") {
			ind = strconv.FormatInt(p.I("independent"), 10)
		}
		what := "independent"
		if p.S("stance") == "outcome" {
			what = "collection(s)"
		}
		summary := `<p class="k">No checked summary for this side; read the quotes.</p>`
		if summ.Len() > 0 {
			summary = `<ul class="sum">` + summ.String() + `</ul>`
		}
		open := ""
		if len(as) <= 6 {
			open = " open"
		}
		fmt.Fprintf(&cols, `<section class="card pos" style="border-top-color:%s" aria-label="Position %d">`+
			`<div class="eyebrow">Position %d · %s</div><h3>%s</h3>`+
			`<div class="stats">%d source(s), %s %s · %s–%s%s</div>%s%s<details%s><summary title="Show or hide the quotes for this side">%d quote(s)</summary><ul class="ass">%s</ul></details></section>`,
			colour, i+1, i+1, clH(stance), clH(p.S("label")), p.I("n_sources"), ind, what, p.OrQ("first_year"), p.OrQ("last_year"),
			lineage, summary, dropped, open, len(as), items.String())
	}
	sort.SliceStable(timeline, func(x, y int) bool {
		a, b := timeline[x], timeline[y]
		if (a.year == nil) != (b.year == nil) {
			return a.year != nil
		}
		var ay, by int64
		if a.year != nil {
			ay, by = *a.year, *b.year
		}
		if ay != by {
			return ay < by
		}
		return a.i < b.i
	})
	var tl strings.Builder
	for k, it := range timeline {
		if k >= 200 {
			break
		}
		y := "?"
		if it.year != nil && *it.year != 0 {
			y = strconv.FormatInt(*it.year, 10)
		}
		who := dpActor(t, it.a)
		if who == "" {
			who = clH(it.a.S("title"))
		}
		fmt.Fprintf(&tl, `<li><span class="yr">%s</span><i style="background:%s" title="position %d"></i><span>%s `+
			`<span class="k">position %d · %s · %s</span></span></li>`, y, dpSideColours[it.i%5], it.i+1, who, it.i+1, clH(it.a.S("stance")), dpDocLink(t, it.a))
	}
	return head + `<div class="cols">` + cols.String() + `</div>` +
		`<div class="card"><h2>Timeline</h2><p class="k" style="margin-top:0">Every statement in date order ` +
		`(publication year, or the record's own date; approximate). The dot's colour is the side it belongs to.</p>` +
		`<ul class="tl">` + tl.String() + `</ul></div>`
}

// ---------------------------------------------------------------- routes

func (s *Server) registerDisputes() {
	s.Handle("/disputes", http.HandlerFunc(s.dpIndex))
	s.Handle("/disputes/", http.HandlerFunc(s.dpOne))
}

func (s *Server) dpShell(w http.ResponseWriter, r *http.Request, title, body string) {
	s.anPyShell(w, r, title, "Disputes", "disputes", webassets.Get("disputes.css")+helpCSS(), body+helpJS())
}

func (s *Server) dpIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	qp := r.URL.Query()
	f := dpFilter{q: anCut(strings.TrimSpace(qp.Get("q")), 200), live: qp.Get("live") == "1", order: qp.Get("order")}
	if _, ok := dpKindLabel[qp.Get("kind")]; ok {
		f.kind = qp.Get("kind")
	}
	if c := qp.Get("c"); c != "" && reDigits.MatchString(c) {
		if n, err := strconv.ParseInt(c, 10, 64); err == nil {
			f.community = &n
		}
	}
	switch f.order {
	case "activity", "sources", "recent", "oldest":
	default:
		f.order = "activity"
	}
	ctx := r.Context()
	rows, pos, err := s.dpList(ctx, f, 150)
	if err != nil {
		anServerErr(w, err)
		return
	}
	crows, err := s.Pool.Query(ctx, "SELECT community_cid AS cid, community AS name, count(*) n FROM disputes WHERE community_cid IS NOT NULL "+
		"GROUP BY 1, 2 ORDER BY n DESC")
	if err != nil {
		anServerErr(w, err)
		return
	}
	var comms []dpComm
	for crows.Next() {
		var c dpComm
		crows.Scan(&c.cid, &c.name, &c.n)
		comms = append(comms, c)
	}
	crows.Close()
	counts := map[string]int64{}
	krows, err := s.Pool.Query(ctx, "SELECT kind, count(*) AS n, count(*) FILTER (WHERE live) AS live FROM disputes GROUP BY kind")
	if err != nil {
		anServerErr(w, err)
		return
	}
	for krows.Next() {
		var k string
		var n, l int64
		krows.Scan(&k, &n, &l)
		counts[k] = n
		counts["all"] += n
		counts["live"] += l
	}
	krows.Close()
	s.dpShell(w, r, "Disputes", s.anMarkers(r.Context(), qp.Get("t"), "/disputes", dpIndexHTML(qp.Get("t"), rows, pos, comms, f, counts["all"], counts)))
}

func (s *Server) dpOne(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/disputes/")
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !reDigits.MatchString(rest) {
		s.notServed(w, r)
		return
	}
	id, err := strconv.ParseInt(rest, 10, 32)
	if err != nil {
		s.notServed(w, r)
		return
	}
	ctx := r.Context()
	drows, err := s.Pool.Query(ctx, "SELECT * FROM disputes WHERE id=$1", id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	ds, err := anRows(drows)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if len(ds) == 0 {
		anPlain(w, http.StatusNotFound, "no such dispute")
		return
	}
	prows, err := s.Pool.Query(ctx, "SELECT * FROM dispute_positions WHERE dispute_id=$1 ORDER BY idx", id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	positions, err := anRows(prows)
	if err != nil {
		anServerErr(w, err)
		return
	}
	arows, err := s.Pool.Query(ctx, "SELECT * FROM dispute_assertions WHERE dispute_id=$1 ORDER BY year NULLS LAST, n", id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	as, err := anRows(arows)
	if err != nil {
		anServerErr(w, err)
		return
	}
	byP := map[int64][]anRow{}
	for _, a := range as {
		byP[a.I("position_id")] = append(byP[a.I("position_id")], a)
	}
	s.dpShell(w, r, anCut(ds[0].S("title"), 80), dpOneHTML(r.URL.Query().Get("t"), ds[0], positions, byP))
}
