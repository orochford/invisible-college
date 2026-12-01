package web

// The creature register (the creatures feature module, internal/creatures): GET /creatures (the register, with
// filters) and /creatures/<id> (one creature: names, described appearance, first record, folklore, status, the
// sighting reports linked to it on a map and a timeline, and the documents behind it). Read-only.

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"dixie/internal/creatures"
	"dixie/webassets"
)

var crStatusPill = map[string]string{"unconfirmed": "warn", "folklore": "h4", "extinct, survival claimed": "h3",
	"identified": "ok", "hoax": "bad", "confirmed": "ok"}

var crCategoryColour = map[string]string{"hominid": "#c8761b", "lake/sea monster": "#2b59c3", "flying": "#7a4cc2",
	"feline": "#d0a215", "canid": "#8a6a4a", "reptile": "#1f8a70", "other": "#888"}

func (s *Server) registerCreatures() {
	s.Handle("/creatures", http.HandlerFunc(s.creatureIndex))
	s.Handle("/creatures/", http.HandlerFunc(s.creatureOne))
	s.registerEvidence() // phase 3: /evidence (pages_evidence.go)
}

func (s *Server) crShell(w http.ResponseWriter, r *http.Request, title, body string) {
	s.anPyShell(w, r, title, "Creatures", "creatures", webassets.Get("flaps.css")+webassets.Get("creatures.css")+
		webassets.Get("evidence.css"), body)
}

func crStatus(st string) string {
	return `<span class="pill ` + crStatusPill[st] + `" title="` + H(creatures.StatusHelp[st]) + `">` + H(st) + `</span>`
}

func crCategory(c string) string {
	col := crCategoryColour[c]
	if col == "" {
		col = "#888"
	}
	return `<span class="cat" style="--hue:` + col + `"><b></b>` + H(c) + `</span>`
}

func crFirst(c *creatures.Creature) string {
	if c.FirstRecorded == nil {
		return `<span class="k">not known</span>`
	}
	out := H(*c.FirstRecorded)
	if c.FirstRecordedUncertain {
		out += ` <span class="pill muted" title="sources give it differently, or it rests on a later retelling">uncertain</span>`
	}
	return out
}

func (s *Server) creatureIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	qp := r.URL.Query()
	t := qp.Get("t")
	f := creatures.Filter{Q: anCut(strings.TrimSpace(qp.Get("q")), 100), Region: anCut(strings.TrimSpace(qp.Get("region")), 100)}
	for _, c := range creatures.Categories {
		if qp.Get("category") == c {
			f.Category = c
		}
	}
	for _, st := range creatures.Statuses {
		if qp.Get("status") == st {
			f.Status = st
		}
	}
	ctx := r.Context()
	all, err := creatures.List(ctx, s.Pool, creatures.Filter{})
	if err != nil {
		anServerErr(w, err)
		return
	}
	shown, err := creatures.List(ctx, s.Pool, f)
	if err != nil {
		anServerErr(w, err)
		return
	}
	s.crShell(w, r, "Creatures", crIndexHTML(t, all, shown, f))
}

func crIndexHTML(t string, all, shown []creatures.Creature, f creatures.Filter) string {
	q := func(kv ...string) string {
		base := map[string]string{"q": f.Q, "region": f.Region, "category": f.Category, "status": f.Status}
		for i := 0; i+1 < len(kv); i += 2 {
			base[kv[i]] = kv[i+1]
		}
		return Q(t, "/creatures", "q", base["q"], "category", base["category"], "status", base["status"], "region", base["region"])
	}
	var b strings.Builder
	b.WriteString(`<div class="phead"><div><h1>Creature register</h1><p>The animals reported, recorded and told of: ` +
		`each with its names, described appearance, first record, folklore and status, and the sighting reports linked ` +
		`to it.</p></div><nav class="seg" aria-label="Category">`)
	cats := append([]string{""}, creatures.Categories...)
	for _, c := range cats {
		on := ""
		if f.Category == c {
			on = " class=on aria-current=page"
		}
		lab := "All"
		if c != "" {
			lab = creatures.Label(c)
		}
		b.WriteString(`<a href="` + H(q("category", c)) + `"` + on + `>` + H(lab) + `</a>`)
	}
	b.WriteString(`</nav></div>`)
	if len(all) == 0 {
		b.WriteString(`<div class="card"><b>The register is empty.</b> The starter register is added when ` +
			`<code>dixie serve</code> opens this research area (not with <code>--read-only</code>); creatures can also be ` +
			`added by hand in SQL or by an agent.</div>`)
		return b.String()
	}
	byStatus := map[string]int{}
	var reports int64
	for _, c := range all {
		byStatus[c.Status]++
		reports += c.Reports
	}
	b.WriteString(`<div class="statgrid">`)
	b.WriteString(flapStat("Creatures", strconv.Itoa(len(all)), "", "in the register", q("status", ""), f.Status == ""))
	for _, st := range creatures.Statuses {
		if byStatus[st] == 0 {
			continue
		}
		b.WriteString(flapStat(creatures.Label(st), strconv.Itoa(byStatus[st]), "", creatures.StatusHelp[st], q("status", st), f.Status == st))
	}
	b.WriteString(flapStat("Linked reports", N(reports), "var(--hue-2)", "sighting reports tied to a creature", "", false))
	b.WriteString(`</div>`)
	b.WriteString(`<p class="note card">The register is a reference, not a verdict. Appearance is what reports and ` +
		`traditions describe; first records are as reference works give them, and marked <i>uncertain</i> where sources ` +
		`differ or rest on a later retelling. Status says where the evidence stands, from folklore to a described species. ` +
		`Compare with <a href="` + H(Q(t, "/creatures/rediscoveries")) + `">species declared extinct and found again</a> ` +
		`and the <a href="` + H(Q(t, "/evidence")) + `">physical evidence</a>.</p>`)
	var opts strings.Builder
	opts.WriteString(`<option value="">Any status</option>`)
	for _, st := range creatures.Statuses {
		sel := ""
		if f.Status == st {
			sel = " selected"
		}
		opts.WriteString(`<option value="` + H(st) + `"` + sel + `>` + H(creatures.Label(st)) + `</option>`)
	}
	catHidden := ""
	if f.Category != "" {
		catHidden = `<input type="hidden" name="category" value="` + H(f.Category) + `">`
	}
	b.WriteString(`<form class="filters" method="get" action="/creatures"><input type="hidden" name="t" value="` + H(t) + `">` +
		catHidden + `<input type="search" name="q" value="` + H(f.Q) + `" placeholder="Name, alias or regional name: Sasquatch, Nessie, ` +
		`orang pendek" aria-label="Search the register"><input type="text" name="region" value="` + H(f.Region) +
		`" placeholder="Region" aria-label="Region"><select name="status" aria-label="Status" title="Show only creatures with this status">` + opts.String() +
		`</select><button class="btn" title="Show the creatures that match the search and filters">Show</button></form>`)
	var rows strings.Builder
	for i := range shown {
		c := &shown[i]
		aka := ""
		if names := crAllNames(c); len(names) > 0 {
			aka = `<span class="sub">also ` + H(strings.Join(names, ", ")) + `</span>`
		}
		regions := strings.Join(c.Regions, ", ")
		fmt.Fprintf(&rows, `<tr><td><a href="%s"><b>%s</b></a>%s<span class="sub sm-only">%s · %s · %d report(s)</span>`+
			`<span class="sub summary">%s</span></td><td class="sm-hide">%s</td><td class="sm-hide">%s</td>`+
			`<td class="sm-hide k">%s</td><td>%s</td><td class="n">%s</td></tr>`,
			H(Q(t, fmt.Sprintf("/creatures/%d", c.ID))), H(c.Name), aka, H(c.Category), H(c.Status), c.Reports,
			H(anCut(c.Summary, 220)), crCategory(c.Category), crFirst(c), H(anCut(regions, 120)), crStatus(c.Status), N(c.Reports))
	}
	tbody := rows.String()
	if tbody == "" {
		tbody = `<tr><td colspan="6" class="k">No creature matches.</td></tr>`
	}
	b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th>Creature</th><th class="sm-hide">Category</th>` +
		`<th class="sm-hide">First recorded</th><th class="sm-hide">Regions</th><th>Status</th><th class="n">Reports</th>` +
		`</tr></thead><tbody>` + tbody + `</tbody></table></div>`)
	fmt.Fprintf(&b, `<p class="k" style="margin:-8px 0 0">%d of %d creatures.</p>`, len(shown), len(all))
	var help []string
	for _, st := range creatures.Statuses {
		help = append(help, "<b>"+H(st)+"</b>: "+H(creatures.StatusHelp[st]))
	}
	b.WriteString(`<details class="how card"><summary title="Show or hide how the register is built">How this works</summary><p>Each creature has a node of type ` +
		`<i>creature</i> in the graph, so documents and people link to it there. Reports reach a creature when the ` +
		`sighting extraction of this research area (which asks for creature reports: size, gait, colour, distance, light, ` +
		`habitat, witnesses, evidence left) names it, or when an agent links one with <code>creature_link</code>.</p>` +
		`<p>Status: ` + strings.Join(help, "; ") + `.</p></details>`)
	return b.String()
}

func crAllNames(c *creatures.Creature) []string {
	out := append([]string{}, c.Aliases...)
	for _, r := range c.RegionalNames {
		if !strings.EqualFold(r.Name, c.Name) {
			out = append(out, r.Name)
		}
	}
	return out
}

func (s *Server) creatureOne(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/creatures/")
	if strings.HasPrefix(rest, "report/") { // phase 2: one report's known-animal check and habitat (pages_creatures_check.go)
		s.creatureReport(w, r, strings.TrimPrefix(rest, "report/"))
		return
	}
	if rest == "rediscoveries" { // phase 3 (pages_evidence.go)
		s.rediscoveriesPage(w, r)
		return
	}
	if id, action, ok := strings.Cut(rest, "/"); ok && r.Method == http.MethodPost {
		if n, err := strconv.ParseInt(id, 10, 32); err == nil {
			s.creaturePost(w, r, n, action)
			return
		}
	}
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || rest == "" || strings.Contains(rest, "/") {
		s.notServed(w, r)
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 32)
	if err != nil {
		anPlain(w, http.StatusNotFound, "no such creature")
		return
	}
	ctx := r.Context()
	c, err := creatures.Get(ctx, s.Pool, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if c == nil {
		anPlain(w, http.StatusNotFound, "no such creature")
		return
	}
	reps, err := creatures.Reports(ctx, s.Pool, c.ID, 2000)
	if err != nil {
		anServerErr(w, err)
		return
	}
	srcs, err := creatures.Sources(ctx, s.Pool, c)
	if err != nil {
		anServerErr(w, err)
		return
	}
	more, err := s.crPhase3(ctx, r.URL.Query().Get("t"), c) // evidence, traditions, story, comparable cases
	if err != nil {
		anServerErr(w, err)
		return
	}
	more += s.crPhase2(ctx, r.URL.Query().Get("t"), c, reps) // possible misidentifications, habitat (pages_creatures_check.go)
	s.crShell(w, r, c.Name, flashHTML(r)+crOneHTML(r.URL.Query().Get("t"), c, reps, srcs)+more)
}

func crFact(label string, v *string) string {
	if v == nil || *v == "" {
		return ""
	}
	return `<tr><th>` + H(label) + `</th><td>` + H(*v) + `</td></tr>`
}

func crOneHTML(t string, c *creatures.Creature, reps []creatures.Report, srcs []creatures.Source) string {
	var b strings.Builder
	b.WriteString(`<div class="phead"><div><h1>` + H(c.Name) + ` ` + crCategory(c.Category) + `</h1><p>` + H(c.Summary) +
		`</p></div><span class="filters">`)
	if c.EntityID != nil {
		b.WriteString(`<a class="btn" href="` + H(Q(t, fmt.Sprintf("/graph/entity/%d", *c.EntityID))) + `">In the graph</a>`)
	}
	b.WriteString(`<a class="btn ghost" href="` + H(Q(t, "/creatures")) + `">All creatures</a></span></div>`)
	docs := map[int64]bool{}
	located := 0
	for _, r := range reps {
		docs[r.DocumentID] = true
		if r.Lat != nil && r.Lon != nil {
			located++
		}
	}
	first := "not known"
	if c.FirstRecordedYear != nil {
		first = crYear(*c.FirstRecordedYear)
	}
	firstSub := "first record"
	if c.FirstRecordedUncertain {
		firstSub = "first record (uncertain)"
	}
	b.WriteString(`<div class="statgrid">` +
		flapStat("Reports", strconv.Itoa(len(reps)), "var(--hue-1)", fmt.Sprintf("from %d document(s)", len(docs)), "", false) +
		flapStat("On the map", strconv.Itoa(located), "", "reports with a place found", "", false) +
		flapStat("First recorded", H(first), "", firstSub, "", false) +
		flapStat("Status", H(creatures.Label(c.Status)), "", creatures.StatusHelp[c.Status], "", false) +
		`</div>`)
	var names strings.Builder
	if len(c.Aliases) > 0 {
		names.WriteString(H(strings.Join(c.Aliases, ", ")))
	}
	for _, rn := range c.RegionalNames {
		if names.Len() > 0 {
			names.WriteString("<br>")
		}
		names.WriteString("<b>" + H(rn.Name) + "</b>")
		var where []string
		if rn.Region != "" {
			where = append(where, rn.Region)
		}
		if rn.Language != "" {
			where = append(where, rn.Language)
		}
		if len(where) > 0 {
			names.WriteString(` <span class="k">` + H(strings.Join(where, " · ")) + `</span>`)
		}
	}
	b.WriteString(`<div class="card"><table class="fact">`)
	if names.Len() > 0 {
		b.WriteString(`<tr><th>Other names</th><td>` + names.String() + `</td></tr>`)
	}
	b.WriteString(crFact("Size", c.SizeRange) + crFact("Gait", c.Gait) + crFact("Colour", c.Colour) +
		crFact("Behaviour", c.Behaviour) + crFact("Sounds", c.Sounds))
	b.WriteString(`<tr><th>First recorded</th><td>` + crFirst(c) + `</td></tr>`)
	b.WriteString(crFact("First source", c.FirstSource))
	if len(c.Regions) > 0 {
		b.WriteString(`<tr><th>Regions</th><td>` + H(strings.Join(c.Regions, ", ")) + `</td></tr>`)
	}
	b.WriteString(crFact("Folklore origin", c.FolkloreOrigin) + crFact("Tradition", c.Tradition))
	b.WriteString(`<tr><th>Status</th><td>` + crStatus(c.Status))
	if c.StatusNotes != nil && *c.StatusNotes != "" {
		b.WriteString(`<p class="k" style="margin:6px 0 0">` + H(*c.StatusNotes) + `</p>`)
	}
	b.WriteString(`</td></tr><tr><th>Entry</th><td class="k">by ` + H(c.CreatedBy) + `</td></tr></table></div>`)
	b.WriteString(`<div class="cols2"><div class="card"><h2>Where</h2><p class="k" style="margin:0">Linked reports with a ` +
		`place, coloured by the link's tier. Click a dot for the case card; box, lasso or "near here" lists reports ` +
		`to add to a dossier.</p>` + crGeo(t, c, reps) + `</div><div class="card"><h2>When</h2>` +
		`<p class="k" style="margin:0 0 8px">Linked reports per year` + crTimelineNote(c) + `.</p>` + crTimeline(c, reps) + `</div></div>`)
	var rows strings.Builder
	for _, r := range reps {
		place := H(anJoinNonEmpty(", ", anSp(r.Location), anSp(r.Region), anSp(r.Country)))
		var facts []string
		for _, kv := range []struct {
			k string
			v *string
		}{{"size", r.Size}, {"gait", r.Gait}, {"colour", r.Colour}, {"distance", r.Distance}, {"light", r.Light},
			{"habitat", r.Habitat}, {"witnesses", r.WitnessCount}, {"evidence", r.Evidence}} {
			if kv.v != nil && *kv.v != "" {
				facts = append(facts, kv.k+": "+*kv.v)
			}
		}
		factLine := ""
		if len(facts) > 0 {
			factLine = `<span class="sub">` + H(strings.Join(facts, " · ")) + `</span>`
		}
		outcome := H(anSp(r.Outcome))
		if e := anSp(r.Explanation); e != "" {
			outcome += `<span class="sub">` + H(e) + `</span>`
		}
		basis := anSp(r.Basis)
		if r.Note != "" {
			basis += ": " + r.Note
		}
		pageArgs := []string{"p", anI64s(r.PageIdx), "s", strconv.FormatInt(r.SightingID, 10)}
		rows.WriteString(`<tr><td class="n sm-hide">` + H(anSp(r.Date)) + `</td>` +
			`<td class="sm-hide">` + place + `<span class="sub">` + H(r.Collection) + `</span></td>` +
			`<td class="summary"><span class="sub sm-only" style="margin:0 0 3px">` + H(anSp(r.Date)) + ` · ` + place + `</span>` +
			H(anCut(r.Summary, 320)) + factLine + `<span class="sub"><a href="` + H(Q(t, "/atlas", "s", strconv.FormatInt(r.SightingID, 10))) +
			`">case card</a> · <a href="` + H(Q(t, fmt.Sprintf("/doc/%d", r.DocumentID), pageArgs...)) + `">page</a> · ` +
			H(anCut(r.DocTitle, 60)) + ` · linked ` + H(basis) + `</span>` + crTierForm(t, c.ID, r) + `</td>` +
			`<td class="sm-hide">` + outcome + `</td></tr>`)
	}
	tbody := rows.String()
	if tbody == "" {
		tbody = `<tr><td colspan="4" class="k">No sighting report is linked to this creature yet. Import reports into ` +
			`this research area (the sighting extraction links the creatures it names), or link one with ` +
			`<code>creature_link</code>.</td></tr>`
	}
	b.WriteString(`<h2 style="margin:0">Sighting reports</h2><div class="tblwrap"><table class="tbl"><thead><tr>` +
		`<th class="n sm-hide">Date</th><th class="sm-hide">Place · source</th><th>Report</th><th class="sm-hide">Outcome</th>` +
		`</tr></thead><tbody>` + tbody + `</tbody></table></div>`)
	b.WriteString(`<div class="card"><h2>Sources</h2>`)
	if len(srcs) == 0 {
		b.WriteString(`<p class="k" style="margin:0">No document in the library holds a linked report or a quote on this ` +
			`creature's graph node yet. The first source above is as reference works give it.</p>`)
	} else {
		b.WriteString(`<ul class="co">`)
		for _, sr := range srcs {
			var what []string
			if sr.Reports > 0 {
				what = append(what, fmt.Sprintf("%d report(s)", sr.Reports))
			}
			if sr.Quotes > 0 {
				what = append(what, fmt.Sprintf("%d quote(s) on the graph node", sr.Quotes))
			}
			coll := ""
			if sr.Collection != "" {
				coll = ` <span class="k">` + H(sr.Collection) + `</span>`
			}
			b.WriteString(`<li><a href="` + H(Q(t, fmt.Sprintf("/doc/%d", sr.DocumentID))) + `">` + H(sr.Title) + `</a>` + coll +
				` · ` + H(strings.Join(what, ", ")) + `</li>`)
		}
		b.WriteString(`</ul>`)
	}
	b.WriteString(`</div>`)
	return b.String()
}

func crYear(y int) string {
	if y < 0 {
		return strconv.Itoa(-y) + " BCE"
	}
	return strconv.Itoa(y)
}

func crTimelineNote(c *creatures.Creature) string {
	if c.FirstRecordedYear == nil {
		return ""
	}
	return "; the line marks the first record (" + H(crYear(*c.FirstRecordedYear)) + ")"
}

// crMap is the linked reports as dots on the world map, zoomed to them.
func crMap(t string, reps []creatures.Report) string {
	const W, Ht = 1100.0, 550.0
	sx := func(lon float64) float64 { return (lon + 180) / 360 * W }
	sy := func(lat float64) float64 { return (90 - lat) / 180 * Ht }
	first := true
	var lo0, lo1, la0, la1 float64
	for _, r := range reps {
		if r.Lat == nil || r.Lon == nil {
			continue
		}
		if first {
			lo0, lo1, la0, la1, first = *r.Lon, *r.Lon, *r.Lat, *r.Lat, false
		}
		lo0, lo1 = math.Min(lo0, *r.Lon), math.Max(lo1, *r.Lon)
		la0, la1 = math.Min(la0, *r.Lat), math.Max(la1, *r.Lat)
	}
	vx, vy, vw, vh := 0.0, 0.0, W, Ht
	if !first {
		const pad = 12.0
		lo0, lo1 = lo0-pad, lo1+pad
		la0, la1 = math.Max(-90, la0-pad), math.Min(90, la1+pad)
		x0, x1, y0, y1 := sx(lo0), sx(lo1), sy(la1), sy(la0)
		w, h := math.Max(x1-x0, W/4), math.Max(y1-y0, 1)
		if w/h > W/Ht {
			h = w * Ht / W
		} else {
			w = h * W / Ht
		}
		w, h = math.Min(w, W), math.Min(h, Ht)
		cx, cy := (x0+x1)/2, (y0+y1)/2
		vx, vy, vw, vh = math.Min(math.Max(0, cx-w/2), W-w), math.Min(math.Max(0, cy-h/2), Ht-h), w, h
	}
	k := vw / W
	var b strings.Builder
	for la := -60; la < 90; la += 30 {
		y := anF(sy(float64(la)), 0)
		b.WriteString(`<line class="grat" x1="0" x2="1100" y1="` + y + `" y2="` + y + `"/>`)
	}
	for lo := -150; lo < 180; lo += 30 {
		x := anF(sx(float64(lo)), 0)
		b.WriteString(`<line class="grat" y1="0" y2="550" x1="` + x + `" x2="` + x + `"/>`)
	}
	land := ""
	if d := landSVGPath(W, Ht); d != "" {
		land = `<path class="land" d="` + d + `"/>`
	}
	var dots strings.Builder
	for _, r := range reps {
		if r.Lat == nil || r.Lon == nil {
			continue
		}
		tip := anJoinNonEmpty(" · ", anSp(r.Date), anJoinNonEmpty(", ", anSp(r.Location), anSp(r.Country)), anCut(r.Summary, 120))
		fmt.Fprintf(&dots, `<a href="%s" aria-label="%s"><title>%s</title><circle cx="%s" cy="%s" r="%s" fill="var(--hue-1)" fill-opacity=".7" stroke="var(--surface)"/></a>`,
			H(Q(t, "/atlas", "s", strconv.FormatInt(r.SightingID, 10))), H(tip), H(tip), anF(sx(*r.Lon), 1), anF(sy(*r.Lat), 1), anF(5*k, 1))
	}
	empty := ""
	if first {
		empty = `<p class="k">No linked report has a place on the map yet (places are found by the geocoding step after extraction).</p>`
	}
	return empty + fmt.Sprintf(`<svg viewBox="%s %s %s %s" role="group" aria-label="Where the reports are">`, anF(vx, 0), anF(vy, 0), anF(vw, 0), anF(vh, 0)) +
		`<rect class="ocean" width="1100" height="550"/>` + b.String() + land + dots.String() + "</svg>"
}

// crTiers colour a creature's reports by the link's report tier.
var crTiers = []geoCat{{"tradition", "Tradition", "#b03ac2"}, {"historical account", "Historical account", "#d08a00"},
	{"modern sighting", "Modern sighting", "#1baf7a"}, {"_none", "Not graded", "#9aa4ab"}}

// crGeo is the linked reports on the shared map, with the server-drawn map as the fallback.
func crGeo(t string, c *creatures.Creature, reps []creatures.Report) string {
	pts := []geoPt{}
	for _, r := range reps {
		if r.Lat == nil || r.Lon == nil {
			continue
		}
		tier := "_none"
		if r.Tier != nil && *r.Tier != "" {
			tier = *r.Tier
		}
		y := 0
		if r.Year != nil {
			y = *r.Year
		}
		pts = append(pts, geoPt{ID: r.SightingID, Lat: geoR(*r.Lat), Lon: geoR(*r.Lon), Cat: tier, Y: y,
			Label: anJoinNonEmpty(" · ", anSp(r.Date), anJoinNonEmpty(", ", anSp(r.Location), anSp(r.Country))),
			Sub:   anCut(r.Summary, 140), Href: Q(t, "/atlas", "s", strconv.FormatInt(r.SightingID, 10)), Date: anSp(r.Date)})
	}
	return geoMount("crmap", map[string]any{"points": pts, "cats": crTiers, "unit": "reports", "timeline": true, "minYear": 1000,
		"timelineTitle": "Linked reports per year", "exportName": "creature-" + strconv.FormatInt(c.ID, 10), "label": "Where the reports are",
		"sightings": true, "catNoun": "tier", "empty": "No linked report has a place on the map yet (places are found by the geocoding step after extraction).",
		"csv": [][2]string{{"id", "sighting_id"}, {"date", "date"}, {"label", "place"}, {"cat", "tier"}, {"lat", "lat"}, {"lon", "lon"}, {"sub", "summary"}, {"href", "case_card"}},
	}, crMap(t, reps)) + webassets.Get("dossierpick.html")
}

// crTimeline is the linked reports per year as bars, with the first record marked when it falls in the range.
func crTimeline(c *creatures.Creature, reps []creatures.Report) string {
	per := map[int]int{}
	var years []int
	for _, r := range reps {
		if r.Year != nil {
			if per[*r.Year] == 0 {
				years = append(years, *r.Year)
			}
			per[*r.Year]++
		}
	}
	if len(years) == 0 {
		return `<p class="k">No linked report has a year yet.</p>`
	}
	sort.Ints(years)
	y0, y1 := years[0], years[len(years)-1]
	if c.FirstRecordedYear != nil && *c.FirstRecordedYear < y0 && y1-*c.FirstRecordedYear <= 400 {
		y0 = *c.FirstRecordedYear
	}
	y0 -= y0 % 10
	y1 = max(y1, y0+9)
	const W, Ht, M = 520, 150, 22
	n := y1 - y0 + 1
	bw := float64(W-2*M) / float64(n)
	top := 1
	for _, v := range per {
		top = max(top, v)
	}
	step := 10
	if n > 120 {
		step = 50
	} else if n > 60 {
		step = 20
	}
	var bars, ticks strings.Builder
	for i := 0; i < n; i++ {
		yr := y0 + i
		if v := per[yr]; v > 0 {
			h := float64((Ht-2*M)*v) / float64(top)
			fmt.Fprintf(&bars, `<rect x="%s" y="%s" width="%s" height="%s" fill="var(--hue-1)"><title>%d: %d report(s)</title></rect>`,
				anF(M+float64(i)*bw, 1), anF(float64(Ht-M)-h, 1), anF(math.Max(1, bw-1), 1), anF(h, 1), yr, v)
		}
		if yr%step == 0 {
			fmt.Fprintf(&ticks, `<text x="%s" y="%d">%d</text>`, anF(M+float64(i)*bw, 0), Ht-6, yr)
		}
	}
	mark := ""
	if fy := c.FirstRecordedYear; fy != nil && *fy >= y0 && *fy <= y1 {
		x := anF(M+float64(*fy-y0)*bw, 1)
		mark = `<line class="first" x1="` + x + `" x2="` + x + `" y1="` + strconv.Itoa(M-8) + `" y2="` + strconv.Itoa(Ht-M) +
			`"><title>first record: ` + H(crYear(*fy)) + `</title></line>`
	}
	return fmt.Sprintf(`<svg viewBox="0 0 %d %d" role="img" aria-label="Reports per year, %d–%d">`, W, Ht, y0, y1) +
		bars.String() + mark + ticks.String() + "</svg>"
}
