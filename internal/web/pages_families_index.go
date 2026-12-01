package web

// The Report families index (/families): a plain intro, the summary numbers, a map that shows several families
// at once (each its own colour), and every family as one row of a list that filters, sorts and groups by broad
// kind; a family's full card shows under the map when its row is clicked. Plus /families/map?ids=..., the map
// data of several families, and /families/map/<id>, of one. Read-only over the tables the families job builds.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"dixie/webassets"
)

// famPrecise are the place precisions the map draws (as the Atlas does by default): a town or better.
const famPrecise = `s.geo_precision IN ('place','grid','coordinates')`

// famExample is a family's most typical report, shown on its card.
type famExample struct {
	Date              *string
	Year              *int64
	Location, Country *string
	Summary           string
}

// famExamples loads the most typical report of each family (the first of its stored examples).
func (s *Server) famExamples(ctx context.Context, fams []famRow) (map[int64]famExample, error) {
	ids := []int64{}
	for _, f := range fams {
		if ex := anJlist(f.Stats.Get("examples")); len(ex) > 0 {
			ids = append(ids, anJi(ex[0]))
		}
	}
	out := map[int64]famExample{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, "SELECT id, date, year, location, country, summary FROM sightings WHERE id = ANY($1::int[])", ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var e famExample
		var sum *string
		if err := rows.Scan(&id, &e.Date, &e.Year, &e.Location, &e.Country, &sum); err != nil {
			return nil, err
		}
		e.Summary = anSp(sum)
		out[id] = e
	}
	return out, rows.Err()
}

// famCells counts the placed reports per cell of deg degrees: of one family, or of every family (fam 0).
func (s *Server) famCells(ctx context.Context, fam int64, deg float64) ([][3]float64, int64, error) {
	cond, args := "", []any{deg}
	if fam != 0 {
		cond, args = " AND f.family_id = $2", append(args, fam)
	}
	rows, err := s.Pool.Query(ctx, `SELECT (floor(s.lat/$1)+0.5)*$1 AS la, (floor(s.lon/$1)+0.5)*$1 AS lo, count(*)
		FROM sighting_family f JOIN sightings s ON s.id = f.sighting_id
		WHERE s.lat IS NOT NULL AND s.lon IS NOT NULL AND `+famPrecise+cond+` GROUP BY 1, 2 ORDER BY 3 DESC`, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := [][3]float64{}
	var n int64
	for rows.Next() {
		var la, lo float64
		var c int64
		if err := rows.Scan(&la, &lo, &c); err != nil {
			return nil, 0, err
		}
		out = append(out, [3]float64{math.Round(la*100) / 100, math.Round(lo*100) / 100, float64(c)})
		n += c
	}
	return out, n, rows.Err()
}

// famMapJSON serves /families/map/<id>: {"cells": [[lat, lon, n], ...], "placed": n}.
func (s *Server) famMapJSON(w http.ResponseWriter, r *http.Request, fid int64) {
	cells, n, err := s.famCells(r.Context(), fid, 1)
	if err != nil {
		anServerErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"cells": cells, "placed": n})
}

// famMapMax is the most families one /families/map request may ask for.
const famMapMax = 500

// famMapManyJSON serves /families/map?ids=1,2,3&deg=1|2: the map data of several families at once,
// {"deg": d, "families": {"<id>": {"cells": [[lat, lon, n], ...], "placed": n}}}. A family with no placed reports
// is there with no cells; an id that is not a family is left out.
func (s *Server) famMapManyJSON(w http.ResponseWriter, r *http.Request) {
	deg := 1.0
	if r.URL.Query().Get("deg") == "2" {
		deg = 2
	}
	var ids []int64
	seen := map[int64]bool{}
	for _, x := range strings.Split(r.URL.Query().Get("ids"), ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil || id <= 0 || id > math.MaxInt32 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 || len(ids) > famMapMax {
		anPlain(w, http.StatusBadRequest, fmt.Sprintf("ids: 1 to %d family ids, comma-separated", famMapMax))
		return
	}
	type famCells struct {
		Cells  [][3]float64 `json:"cells"`
		Placed int64        `json:"placed"`
	}
	out := map[string]*famCells{}
	ctx := r.Context()
	fr, err := s.Pool.Query(ctx, "SELECT id FROM report_families WHERE id = ANY($1::int[])", ids)
	if err != nil {
		anServerErr(w, err)
		return
	}
	for fr.Next() {
		var id int64
		if err := fr.Scan(&id); err != nil {
			fr.Close()
			anServerErr(w, err)
			return
		}
		out[strconv.FormatInt(id, 10)] = &famCells{Cells: [][3]float64{}}
	}
	fr.Close()
	if err := fr.Err(); err != nil {
		anServerErr(w, err)
		return
	}
	rows, err := s.Pool.Query(ctx, `SELECT f.family_id, (floor(s.lat/$1)+0.5)*$1 AS la, (floor(s.lon/$1)+0.5)*$1 AS lo, count(*)
		FROM sighting_family f JOIN sightings s ON s.id = f.sighting_id
		WHERE s.lat IS NOT NULL AND s.lon IS NOT NULL AND `+famPrecise+` AND f.family_id = ANY($2::int[])
		GROUP BY 1, 2, 3 ORDER BY 1, 4 DESC`, deg, ids)
	if err != nil {
		anServerErr(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var fid, c int64
		var la, lo float64
		if err := rows.Scan(&fid, &la, &lo, &c); err != nil {
			anServerErr(w, err)
			return
		}
		fc := out[strconv.FormatInt(fid, 10)]
		if fc == nil {
			continue
		}
		fc.Cells = append(fc.Cells, [3]float64{math.Round(la*100) / 100, math.Round(lo*100) / 100, float64(c)})
		fc.Placed += c
	}
	if err := rows.Err(); err != nil {
		anServerErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"deg": deg, "families": out})
}

// famYears is the span holding the middle 80% of a family's dated reports, and the full span.
func famYears(st *anObj) (lo, hi, first, last int, n int64) {
	ys := anJobj(st.Get("years"))
	if ys.Len() == 0 {
		return
	}
	type yc struct {
		y int
		c int64
	}
	var xs []yc
	for _, k := range ys.Keys {
		y, err := strconv.Atoi(k)
		if err != nil {
			continue
		}
		c := anJi(ys.Get(k))
		xs = append(xs, yc{y, c})
		n += c
	}
	if n == 0 {
		return
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i].y < xs[j].y })
	first, last = xs[0].y, xs[len(xs)-1].y
	var run int64
	lo, hi = first, last
	loSet := false
	for _, x := range xs {
		run += x.c
		if !loSet && float64(run) > 0.1*float64(n) {
			lo, loSet = x.y, true
		}
		if float64(run) >= 0.9*float64(n) {
			hi = x.y
			break
		}
	}
	return
}

// famPlaces is a family's top countries as a share of all its reports ("United States 85% · Canada 4%").
func famPlaces(st *anObj, size int64, n int) string {
	c := anJobj(st.Get("countries"))
	if c.Len() == 0 || size == 0 {
		return ""
	}
	merged := map[string]int64{}
	var order []string
	for _, k := range c.Keys {
		if strings.EqualFold(k, "not stated") || strings.TrimSpace(k) == "" {
			continue
		}
		key := anCapFirst(strings.TrimSpace(k))
		for _, o := range order {
			if strings.EqualFold(o, key) {
				key = o
			}
		}
		if _, ok := merged[key]; !ok {
			order = append(order, key)
		}
		merged[key] += anJi(c.Get(k))
	}
	sort.SliceStable(order, func(i, j int) bool {
		if merged[order[i]] != merged[order[j]] {
			return merged[order[i]] > merged[order[j]]
		}
		return order[i] < order[j]
	})
	var parts []string
	for _, k := range order {
		if len(parts) == n {
			break
		}
		pc := 100 * float64(merged[k]) / float64(size)
		if pc < 1 {
			break
		}
		parts = append(parts, H(k)+" "+anF(pc, 0)+"%")
	}
	return strings.Join(parts, " · ")
}

// famTopSources is the main sources of a family as shares ("NUFORC (self-reported) 90% · Documents and books 9%").
func famTopSources(st *anObj) string {
	c := anJobj(st.Get("sources"))
	if c.Len() == 0 {
		return ""
	}
	var tot float64
	for _, k := range c.Keys {
		tot += anJf(c.Get(k))
	}
	keys := append([]string(nil), c.Keys...)
	sort.SliceStable(keys, func(i, j int) bool { return anJf(c.Get(keys[i])) > anJf(c.Get(keys[j])) })
	var parts []string
	for _, k := range keys {
		pc := 100 * anJf(c.Get(k)) / math.Max(1, tot)
		if len(parts) == 2 || pc < 3 {
			break
		}
		parts = append(parts, H(k)+" "+anF(pc, 0)+"%")
	}
	return strings.Join(parts, " · ")
}

// famIndexData is what the index page needs beyond the run and its families.
type famIndexData struct {
	examples map[int64]famExample
	bg       [][3]float64
}

// famIndexHTML is the families index: the page's title and body.
func (s *Server) famIndexHTML(p *famPages, run *famRun, fams []famRow, d famIndexData) (string, string) {
	head := "<div class='phead'><div><h1>Report families</h1><p>Reports grouped by what they describe, and the " +
		"reports that fit no group.</p></div>" + p.views("families") + "</div>"
	if run == nil {
		return "Report families", head + anEmpty("families")
	}
	params := run.Params
	minTok := anPyStr(params.Get("min_tokens"))
	if minTok == "" || minTok == "None" {
		minTok = "4"
	}
	var nOut, nRes, biggest int64
	for _, f := range fams {
		nOut += anJi(f.Stats.Get("n_outliers"))
		nRes += anJi(f.Stats.Get("n_resembles"))
		biggest = max(biggest, f.NowSize, f.Size)
	}
	// the kinds, largest first
	const noGroup = math.MinInt64
	gset := map[int64]bool{}
	for _, f := range fams {
		if f.GroupIdx != nil {
			gset[*f.GroupIdx] = true
		} else {
			gset[noGroup] = true
		}
	}
	var order []int64
	for g := range gset {
		order = append(order, g)
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	sort.SliceStable(order, func(i, j int) bool { return run.Groups[order[i]].Size > run.Groups[order[j]].Size })
	nKinds := 0
	if len(run.Groups) > 1 {
		nKinds = len(run.Groups)
	}
	seen := map[string]int{}
	kname := map[int64]string{}
	for _, g := range order {
		gi, ok := run.Groups[g]
		nm := strings.TrimSpace(gi.Name)
		if !ok || nm == "" {
			nm = "Other families"
			if ok {
				nm = fmt.Sprintf("Kind %d", g+1)
			}
		}
		nm = anCapFirst(nm)
		seen[strings.ToLower(nm)]++
		kname[g] = nm
		if c := seen[strings.ToLower(nm)]; c > 1 {
			kname[g] = fmt.Sprintf("%s (%d)", nm, c)
		}
	}
	gkey := func(f famRow) int64 {
		if f.GroupIdx != nil {
			return *f.GroupIdx
		}
		return noGroup
	}

	// ---- the list (one compact row per family, under a heading row per kind) and the full cards the focus panel shows
	var rows, cards, kindOpts strings.Builder
	decades := map[int]bool{}
	for gi, g := range order {
		var members []famRow
		var kindSize int64
		for _, f := range fams {
			if gkey(f) == g {
				members = append(members, f)
				kindSize += max(f.NowSize, f.Size)
			}
		}
		if len(members) == 0 {
			continue
		}
		gid := "kind-" + strconv.FormatInt(g, 10)
		if g == noGroup {
			gid = "kind-none"
		}
		nf := fmt.Sprintf("%d famil%s", len(members), famPlural(len(members), "y", "ies"))
		fmt.Fprintf(&kindOpts, `<option value="%s">%s (%s)</option>`, gid, H(kname[g]), nf)
		desc := ""
		if d := run.Groups[g].Description; d != "" {
			desc = `<span class="kdesc">` + H(d) + `</span>`
		}
		fmt.Fprintf(&rows, `<tbody class="kgroup" id="%s" data-kind="%s" data-ord="%d"><tr class="khead"><th colspan="6" scope="rowgroup">`+
			`<span class="kname">%s</span> <span class="k">%s · %s reports</span> <button type="button" class="linkbtn" data-kshow="%s" title="Draw every family of this kind on the map">show these on the map</button>%s</th></tr>`,
			gid, gid, gi, H(kname[g]), nf, N(kindSize), gid, desc)
		for _, f := range members {
			rows.WriteString(s.famRow(p, f, gid, kname[g], biggest, decades))
			cards.WriteString(s.famCard(p, f, gid, d.examples))
		}
		rows.WriteString(`</tbody>`)
	}
	var decOpts strings.Builder
	var decs []int
	for dd := range decades {
		decs = append(decs, dd)
	}
	sort.Ints(decs)
	for _, dd := range decs {
		fmt.Fprintf(&decOpts, `<option value="%d">%ds</option>`, dd, dd)
	}

	// ---- summary numbers
	unplaced := run.NRows - run.NClustered
	stats := `<div class="statgrid">` +
		famStat("Families"+helpQ("A group of reports that describe the same kind of thing."), N(int64(len(fams))), "g3",
			"built "+anPyDate(run.CreatedAt, "2 Jan 2006"), "#families")
	if nKinds > 0 {
		stats += famStat("Broad kinds"+helpQ("Similar families grouped under one heading, for example all the families about lights in the night sky."),
			strconv.Itoa(nKinds), "g2", "families that are alike", "#families")
	}
	stats += famStat("Reports in a family"+helpQ("A report needs at least "+minTok+" descriptive words to be placed in a family. "+
		"The others say too little to group, such as index cards that give only a place and a date."), N(run.NClustered), "",
		"of "+N(run.NRows)+"; "+N(unplaced)+" say too little", "") +
		famStat("Look like explained ones"+helpQ("Unexplained reports that closely match a family whose other reports were mostly explained. They are worth a second look, but this is not a verdict."),
			N(nRes), "g4", "unexplained, in a mostly explained family", p.q("/families/list/resembles")) +
		famStat("Fit no family well"+helpQ("Reports whose descriptions are unusual even within their own family."),
			N(nOut), "g1", "unusual descriptions", p.q("/families/list/outliers")) +
		"</div>"

	about := helpAbout("families", "", `<p>A <b>report family</b> is a group of reports that describe the same kind of thing, for example
“orange balls of light moving in a line” or “a dark triangle hovering low”. Similar families are grouped into a few
<b>broad kinds</b>.</p>
<p><b>How families are built.</b> The app compares the wording of each report's summary, together with its shape,
time of day, duration, number of objects and the sensors involved. Reports that are described in similar words end up
in the same family. The verdict plays no part, so a family shows what people saw, not how the sighting was judged. A
language model then gives each family a short name and description. Reports with fewer than `+H(minTok)+` descriptive
words are left out.</p>
<p><b>How to use this page.</b> The list shows every family. You can filter it by words, broad kind, verdicts or
decade, and sort it by any column. Tick families to show them on the map together, each in its own colour, and compare
where their reports come from. Click a family's row to bring it to the front of the map and see its details, or open
the family to read its reports, the most typical first. The lists <i>Fit no family well</i> and <i>Look like
explained ones</i> point to reports that deserve a second look. This page never decides what a report was.</p>`)

	// ---- the map
	type mapFam struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	var mf []mapFam
	for _, f := range fams {
		mf = append(mf, mapFam{f.ID, anCapFirst(f.Name), max(f.NowSize, f.Size)})
	}
	mapData, _ := json.Marshal(map[string]any{"families": mf, "bg": d.bg})
	mapCard := `<div class="card fmap" id="map"><div class="mhead"><div><h2>Where the families' reports are</h2>
<p class="k">Tick families in the list below to show them here together, each in its own colour. Only reports with a
known town or exact place are drawn. Bigger dot: more reports in that area. Box, lasso or "near here" counts each
family's reports in an area and lists them in the Atlas.</p></div>
<div class="mbtns"><button type="button" class="btn ghost" id="m-all" title="Show every family the list shows now">Show all listed</button>
<button type="button" class="btn ghost" id="m-clear" title="Take every family off the map">Clear</button></div></div>
<div class="mlegend" id="mlegend" aria-live="polite"></div>
<div class="mbox"><div id="fammap" role="group" aria-label="World map of the chosen families' reports"></div></div>
<div id="fam-sel" class="famsel" hidden></div>
<p class="k mkey"><span><i class="d all"></i>grey: all families together</span> <span id="map-note" aria-live="polite"></span></p>
<div id="ffocus" class="ffocus" hidden></div>
<script id="fam-map-data" type="application/json">` + jsonForScript(mapData) + `</script></div>`

	filters := `<div class="filters ffilters" id="families"><input type="search" id="f-q" placeholder="Filter by words, e.g. triangle" aria-label="Filter families by words">
<select id="f-kind" aria-label="Broad kind" title="List only families of one broad kind"><option value="">All broad kinds</option>` + kindOpts.String() + `</select>
<select id="f-verd" aria-label="Verdicts" title="List only families whose reports were mostly explained, mostly not, or mixed"><option value="">Any verdicts</option><option value="expl">Mostly explained</option>
<option value="mixed">Mixed</option><option value="unexpl">Mostly not explained</option><option value="few">Few verdicts (under 10)</option></select>
<select id="f-dec" aria-label="Decade" title="List only families whose main years take in the chosen decade"><option value="">Any decade</option>` + decOpts.String() + `</select>
<select id="f-sort" aria-label="Order" title="Choose the order of the list"><option value="size-desc">Largest first</option><option value="size-asc">Smallest first</option>
<option value="name-asc">Name A–Z</option><option value="when-asc">Earliest first</option><option value="when-desc">Latest first</option>
<option value="expl-desc">Most explained first</option><option value="expl-asc">Least explained first</option></select>
<label class="fgroup" title="Put families of the same broad kind together under a heading"><input type="checkbox" id="f-group" checked> Group by broad kind</label>
<span class="k" id="f-count" aria-live="polite"></span></div>`
	legend := `<div class="filters flegend"><span class="k">Verdict bar:</span>` + famLegend(famVerdicts, famVerdictColor) +
		helpQ("The share of the family's reports by the verdict their source gave. Explained includes hoaxes. Not stated: the source gave no verdict.") + `</div>`
	sortBtn := func(key, label, cls string) string {
		return `<th class="` + cls + `" data-sort="` + key + `"><button type="button" title="Sort by this column; click again to reverse">` + label + `<span class="arr" aria-hidden="true"></span></button></th>`
	}
	table := `<div class="tblwrap flistwrap"><table class="flist" id="flist"><thead><tr><th class="sel"><span class="vh">On the map</span></th>` +
		sortBtn("name", "Family", "") + sortBtn("kind", "Broad kind", "kcol") + sortBtn("size", "Reports", "n") +
		sortBtn("when", "Mostly when", "") + sortBtn("expl", "Verdicts", "") + `</tr></thead>` + rows.String() + `</table></div>`

	heading := fmt.Sprintf("%d families", len(fams))
	if nKinds > 0 {
		heading += fmt.Sprintf(" in %d broad kinds", nKinds)
	}
	body := head + about + stats + mapCard +
		`<div class="lhead"><h2>` + H(heading) + `</h2>` + helpHowto(`<p>Each row is one family. Its name and description
were written by a language model from the family's reports. Tick the box to show it on the map; click the row to see
its details under the map.</p><ul>
<li><b>Reports:</b> how many reports the family has; the bar compares it with the largest family.</li>
<li><b>Mostly when:</b> where eight in ten of its dated reports fall.</li>
<li><b>Verdicts:</b> the bar splits the reports by the verdict their source gave. The percentage is the share explained
(hoaxes count as explained) among the reports that got a verdict.</li>
<li><b>Details</b> (under the map): where and from which sources its reports come, its most typical report (the best
single example of what it describes), and how many of its reports are on the two review lists.</li></ul>`) + `</div>` +
		filters + legend + table + `<p class="k" id="f-none" hidden>No family matches.</p>` +
		`<div id="fstore" hidden>` + cards.String() + `</div>` +
		s.famHow(run) + anBar("families") +
		geoMapAssets() + webassets.Get("families_index.js.html")
	return "Report families", body
}

// famRow is one family in the index's list: data-* carry what the filters and the sort read.
func (s *Server) famRow(p *famPages, f famRow, gid, kind string, biggest int64, decades map[int]bool) string {
	st := f.Stats
	size := max(f.NowSize, f.Size)
	id := strconv.FormatInt(f.ID, 10)
	lo, hi, _, _, ny := famYears(st)
	adj := anJi(st.Get("adjudicated"))
	share := anJf(st.Get("explained_share"))
	expl, verd := "-1", "few"
	if adj >= 10 {
		expl = anF(share, 3)
		switch {
		case share >= .6:
			verd = "expl"
		case share < .3:
			verd = "unexpl"
		default:
			verd = "mixed"
		}
	}
	var terms []string
	for i, t := range f.TopTerms {
		if i == 6 {
			break
		}
		terms = append(terms, famReadable(anPyStr(t)))
	}
	text := strings.ToLower(f.Name + " " + f.Description + " " + strings.Join(terms, " ") + " " + kind)
	var decs []string
	if ny > 0 {
		for dd := lo / 10 * 10; dd <= hi; dd += 10 {
			decs = append(decs, strconv.Itoa(dd))
			decades[dd] = true
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<tr class="frow" id="fam-row-%s" data-id="%s" data-kind="%s" data-size="%d" data-expl="%s" data-verd="%s" data-y0="%d" data-y1="%d" data-dec="%s" data-name="%s" data-kname="%s" data-text="%s">`,
		id, id, gid, size, expl, verd, lo, hi, strings.Join(decs, " "), H(strings.ToLower(f.Name)), H(strings.ToLower(kind)), H(text))
	b.WriteString(`<td class="sel"><label class="fchk" title="Show or hide this family on the map"><input type="checkbox" value="` + id + `" aria-label="Show ` + H(anCapFirst(f.Name)) +
		` on the map"><i class="sw" aria-hidden="true"></i></label></td>`)
	var flags []string
	for _, x := range anJlist(st.Get("signatures")) {
		if anJtruthy(anJobj(x).Get("notable")) {
			flags = append(flags, `<span class="pill warn" title="many of its dated reports fall on dates with a known cause (fireworks, launches): a sign to check">dates hint at a known cause</span>`)
			break
		}
	}
	if f.Stability != nil && *f.Stability < .35 {
		flags = append(flags, `<span class="pill muted" title="re-running the grouping keeps under 35% of it together">loose</span>`)
	}
	b.WriteString(`<td class="fname"><a href="` + H(p.q("/families/"+id)) + `">` + H(anCapFirst(f.Name)) + `</a>` + strings.Join(flags, " "))
	if f.Description != "" {
		b.WriteString(`<span class="fd">` + H(f.Description) + `</span>`)
	}
	b.WriteString(`<span class="fk">` + H(kind) + `</span></td>`)
	b.WriteString(`<td class="kcol">` + H(kind) + `</td>`)
	pc := 100 * float64(size) / math.Max(1, float64(biggest))
	b.WriteString(`<td class="n"><span class="num">` + N(size) + `</span><span class="sbar" aria-hidden="true"><i style="width:` + anF(math.Max(2, pc), 1) + `%"></i></span></td>`)
	when := "—"
	if ny > 0 {
		when = fmt.Sprintf("%d–%d", lo, hi)
		if lo == hi {
			when = strconv.Itoa(lo)
		}
	}
	b.WriteString(`<td class="when">` + when + `</td>`)
	verdicts := anJobj(st.Get("verdicts"))
	if verdicts == nil {
		verdicts = &anObj{Vals: map[string]any{}}
	}
	vtxt := "no verdicts"
	if adj > 0 {
		vtxt = anF(100*share, 0) + "% explained"
		if adj < 10 {
			vtxt += " (of " + N(adj) + ")"
		}
	}
	b.WriteString(`<td class="verd">` + famBar(verdicts, famVerdicts, famVerdictColor, "verdicts") + `<span class="k">` + vtxt + `</span></td></tr>`)
	return b.String()
}

// jsonForScript makes JSON safe inside a <script> element.
func jsonForScript(b []byte) string {
	return strings.NewReplacer("<", `<`, ">", `>`, "&", `&`).Replace(string(b))
}

// famCard is one family on the index.
func (s *Server) famCard(p *famPages, f famRow, gid string, examples map[int64]famExample) string {
	st := f.Stats
	size := max(f.NowSize, f.Size)
	id := strconv.FormatInt(f.ID, 10)
	var b strings.Builder
	lo, hi, y0, y1, ny := famYears(st)
	adj := anJi(st.Get("adjudicated"))
	share := anJf(st.Get("explained_share"))
	expl := "-1"
	if adj >= 10 {
		expl = anF(share, 3)
	}
	var terms []string
	for i, t := range f.TopTerms {
		if i == 6 {
			break
		}
		terms = append(terms, famReadable(anPyStr(t)))
	}
	text := strings.ToLower(f.Name + " " + f.Description + " " + strings.Join(terms, " "))
	fmt.Fprintf(&b, `<article class="fcard" id="fam-%s" data-id="%s" data-kind="%s" data-size="%d" data-expl="%s" data-y0="%d" data-y1="%d" data-text="%s">`,
		id, id, gid, size, expl, lo, hi, H(text))
	b.WriteString(`<header><h4><a href="` + H(p.q("/families/"+id)) + `">` + H(anCapFirst(f.Name)) + `</a></h4><span class="fsize">` +
		N(size) + ` report` + famPlural(int(size), "", "s") + `</span></header>`)
	if f.Description != "" {
		b.WriteString(`<p class="fdesc">` + H(f.Description) + `</p>`)
	}
	b.WriteString(`<dl class="ffacts">`)
	if ny > 0 {
		when := fmt.Sprintf("mostly %d–%d", lo, hi)
		if lo == hi {
			when = fmt.Sprintf("mostly %d", lo)
		}
		b.WriteString(`<div><dt>When</dt><dd>` + when + ` <span class="k">(all: ` + strconv.Itoa(y0) + `–` + strconv.Itoa(y1) + `)</span></dd></div>`)
	}
	if pl := famPlaces(st, size, 3); pl != "" {
		b.WriteString(`<div><dt>Where</dt><dd>` + pl + `</dd></div>`)
	}
	if src := famTopSources(st); src != "" {
		b.WriteString(`<div><dt>Sources</dt><dd>` + src + `</dd></div>`)
	}
	verdicts := anJobj(st.Get("verdicts"))
	if verdicts == nil {
		verdicts = &anObj{Vals: map[string]any{}}
	}
	vtxt := "no source gave a verdict"
	if adj > 0 {
		vtxt = anF(100*share, 0) + "% explained, of " + N(adj) + " with a verdict"
	}
	b.WriteString(`<div><dt>Verdicts</dt><dd>` + famBar(verdicts, famVerdicts, famVerdictColor, "verdicts") + `<span class="k">` + vtxt + `</span></dd></div>`)
	b.WriteString(`</dl>`)
	if ex := anJlist(st.Get("examples")); len(ex) > 0 {
		if e, ok := examples[anJi(ex[0])]; ok && e.Summary != "" {
			where := anJoinNonEmpty(", ", anSp(e.Location), anSp(e.Country))
			b.WriteString(`<blockquote class="fex"><span class="k">Most typical report</span>` +
				`<p>` + H(anCut(e.Summary, 220)) + `</p><a class="k" href="` + H(p.q("/atlas", "s", strconv.FormatInt(anJi(ex[0]), 10))) + `">` +
				H(anJoinNonEmpty(" · ", anWhen(e.Date, e.Year), where)) + `</a></blockquote>`)
		}
	}
	b.WriteString(`<footer><a class="btn ghost" href="` + H(p.q("/families/"+id)) + `" title="Open the family's page, its most typical reports first">Read the reports</a>` +
		`<button type="button" class="btn ghost" data-map="` + id + `" title="Add this family to the map above">Show on map</button>`)
	var flags []string
	if n := anJi(st.Get("n_outliers")); n > 0 {
		flags = append(flags, `<a href="`+H(p.q("/atlas", "fam", id, "fl", "outliers"))+`">`+N(n)+` fit poorly</a>`)
	}
	if n := anJi(st.Get("n_resembles")); n > 0 {
		flags = append(flags, `<a href="`+H(p.q("/atlas", "fam", id, "fl", "resembles"))+`">`+N(n)+` look explained</a>`)
	}
	var notable []string
	for _, x := range anJlist(st.Get("signatures")) {
		if anJtruthy(anJobj(x).Get("notable")) {
			notable = append(notable, anPyStr(anJobj(x).Get("label")))
		}
	}
	if len(notable) > 0 {
		flags = append(flags, `<span class="pill warn">dates hint at a known cause</span>`+
			helpQ("Many of its dated reports fall "+strings.Join(notable, "; ")+", far more than for reports overall. A sign to check (for example fireworks or a launch), never a verdict."))
	}
	if stab := famStab(f.Stability); stab != "" && *f.Stability < .35 {
		flags = append(flags, stab)
	}
	if len(flags) > 0 {
		b.WriteString(`<span class="fflags k">` + strings.Join(flags, " · ") + `</span>`)
	}
	b.WriteString(`</footer></article>`)
	return b.String()
}

// famHow is the "How this works" details: the method in full, for the reader who wants it.
func (s *Server) famHow(run *famRun) string {
	params, notes := run.Params, run.Notes
	sil := anJobj(notes.Get("silhouettes"))
	silTxt := ""
	if sil.Len() > 0 {
		keys := append([]string(nil), sil.Keys...)
		sort.SliceStable(keys, func(i, j int) bool {
			a, _ := strconv.Atoi(keys[i])
			b, _ := strconv.Atoi(keys[j])
			return a < b
		})
		var parts []string
		for _, k := range keys {
			parts = append(parts, "k="+k+": "+anF(anJf(sil.Get(k)), 3))
		}
		silTxt = " (silhouette " + strings.Join(parts, ", ") + ")"
	}
	kcb := ""
	if v := params.Get("k_chosen_by"); anJtruthy(v) {
		kcb = " chosen by " + H(anPyStr(v))
	}
	return `<details class="how card"><summary>How this works, in detail</summary>
<p>Reports are grouped by what they describe: the words of each summary, plus its shape, part of day, duration, number
of objects and sensors. Outcomes and explanations are left out on purpose, so a family says what was seen, not how it
was judged. Similar families are gathered into broad kinds, named by the model from their families' names. Reports
added since the build are placed in the nearest family without regrouping (` + N(run.AssignedLater) + ` so far; the
counts include them).</p>
<p><b>Fit no family well:</b> further from the family's middle than its usual distance plus three times the usual
spread (median plus three median absolute deviations). <b>Look explained:</b> unexplained, nearer the middle than
half the family, in a family where at least 60% of 30 or more reports with a verdict were explained.
<b>Stability:</b> how much of a family comes back when the grouping is re-run with other random starting points;
families under 35% are marked “loose”.</p>
<p>Method: ` + anHs(params.Get("method")) + `. ` + strconv.FormatInt(run.K, 10) + ` families` + kcb + silTxt + `; seed ` +
		anPyStr(params.Get("seed")) + `. Low silhouettes are normal for short free-text descriptions: families overlap and
their edges are soft.</p>
<p>The family centres were fitted on ` + N(anJi(notes.Get("fit_rows"))) + ` reports: every non-NUFORC report plus a
random ` + N(anJi(notes.Get("nuforc_in_fit"))) + ` of NUFORC's self-reports, so NUFORC's many rows don't set every
centre; then every describable report was placed in its nearest family. GEIPAN's French summaries are mapped onto
English words with a fixed word list, and their sentences giving GEIPAN's classification are removed first. Kept out
of the features: ` + anHs(params.Get("kept_out")) + `. A family the model couldn't name shows its top words instead.</p>
<p>Rebuild with <code>invisible-college families --rebuild</code> (number of families with <code>--k</code>).</p></details>`
}
