package web

// Phase 2 of the creature register (the creatures module): GET /creatures/report/<sighting id>, one report's
// possible misidentifications (the known-animal check: report_checks, report_candidates), the light at the time
// and the habitat at the place (report_habitat), with the sources and licences behind them; and the same in sum
// on a creature's page (crPhase2). Read-only: the commands `knownanimals` and `habitat` fill the tables. The
// list is a starting point for the naturalist, never a verdict on the report.

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"dixie/internal/creatures"
)

const crCheckCSS = `<style>
.kc td.w { width: 90px } .kc .bar { display:block; height:6px; border-radius:3px; background:var(--hue-2, var(--accent)); opacity:.75 }
.kc .sci { font-style: italic } .kc .tb { color: var(--ink-3) } .caveat { border-left: 3px solid var(--hue-4, var(--accent)) }
.hab th { width: 34% } .srcs li { margin: 2px 0 } .srcs { font-size: 12.5px; color: var(--ink-2); overflow-wrap: anywhere }
</style>`

func crNum(p *float64, prec int, unit string) string {
	if p == nil {
		return `<span class="k">not known</span>`
	}
	return H(strconv.FormatFloat(*p, 'f', prec, 64) + unit)
}

func crCandName(k creatures.Candidate) string {
	if k.Basis == "gbif" {
		out := `<span class="sci">` + H(k.Name) + `</span>`
		if k.Common != "" {
			out = H(k.Common) + ` <span class="sub sci">` + H(k.Name) + `</span>`
		}
		if k.TaxonKey != nil {
			out += ` <a class="k" href="https://www.gbif.org/species/` + strconv.FormatInt(*k.TaxonKey, 10) + `" rel="noreferrer">GBIF</a>`
		}
		return out
	}
	if k.Common != "" {
		return H(k.Common) + ` <span class="sub sci">` + H(k.Name) + `</span>`
	}
	return H(k.Name)
}

func crRecords(k creatures.Candidate) string {
	if k.Basis != "gbif" || k.RecordsAll == nil {
		if k.Kind != "" {
			return `<span class="tb">from the table (` + H(k.Kind) + `), not checked against records</span>`
		}
		return `<span class="tb">from the table, not checked against records</span>`
	}
	out := fmt.Sprintf("%d record(s) in any month within %g km", *k.RecordsAll, k.RadiusKM)
	if k.Records != nil {
		out = fmt.Sprintf("%d record(s) in season, %d in any month, within %g km", *k.Records, *k.RecordsAll, k.RadiusKM)
	}
	if k.NearestKM != nil {
		out += fmt.Sprintf("; nearest within %g km", *k.NearestKM)
	}
	if k.InRange != nil {
		if *k.InRange {
			out += "; inside its IUCN range"
		} else {
			out += "; outside its IUCN range"
		}
	}
	return H(out)
}

// crCandidateTable is a report's candidates as a table.
func crCandidateTable(cands []creatures.Candidate) string {
	if len(cands) == 0 {
		return `<p class="k">No look-alike was found for this report.</p>`
	}
	top := cands[0].Score
	var b strings.Builder
	b.WriteString(`<div class="tblwrap"><table class="tbl kc"><thead><tr><th>Possibly</th><th class="sm-hide">Why it is listed</th>` +
		`<th>Records near the place</th><th class="w sm-hide">Weight</th></tr></thead><tbody>`)
	for _, k := range cands {
		w := 0.0
		if top > 0 {
			w = 100 * k.Score / top
		}
		b.WriteString(`<tr><td>` + crCandName(k) + `<span class="sub">` + H(creatures.Label(k.Category)) + `</span></td>` +
			`<td class="sm-hide">` + H(k.Why) + `</td><td>` + crRecords(k) + `</td><td class="w sm-hide" title="` +
			H(strconv.FormatFloat(k.Score, 'f', 3, 64)) + `"><span class="bar" style="width:` + anF(w, 0) + `%"></span></td></tr>`)
	}
	b.WriteString(`</tbody></table></div>`)
	return b.String()
}

func crCheckSources(c *creatures.ReportCheck) string {
	var b strings.Builder
	if len(c.Licences) > 0 {
		var ks []string
		for k := range c.Licences {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		var parts []string
		for _, k := range ks {
			parts = append(parts, fmt.Sprintf("%s: %d record(s)", k, c.Licences[k]))
		}
		b.WriteString(`<p class="srcs">Records by licence: ` + H(strings.Join(parts, "; ")) + `.</p>`)
	}
	if len(c.Datasets) > 0 {
		b.WriteString(`<details class="srcs"><summary title="Show or hide the list of data sets">The ` + strconv.Itoa(len(c.Datasets)) + ` GBIF dataset(s) behind the counts</summary><ul>`)
		for _, d := range c.Datasets {
			title := d.Title
			if title == "" {
				title = d.Key
			}
			b.WriteString(`<li><a href="https://www.gbif.org/dataset/` + H(d.Key) + `" rel="noreferrer">` + H(title) + `</a> · ` +
				H(fmt.Sprintf("%d record(s)", d.Records)) + ` · ` + H(gbifLicence(d.License)) + `</li>`)
		}
		b.WriteString(`</ul></details>`)
	}
	if c.Citation != nil {
		b.WriteString(`<p class="srcs">Cite as: ` + H(*c.Citation) + `. GBIF counts are what has been recorded, not what lives ` +
			`there: sampling follows roads, towns and keen recorders, and an animal with no records nearby may still be present. ` +
			`For a citable record make a GBIF download (it needs an account) and cite its DOI.</p>`)
	}
	return b.String()
}

func gbifLicence(u string) string {
	l := strings.ToLower(u)
	switch {
	case strings.Contains(l, "zero"):
		return "CC0 1.0"
	case strings.Contains(l, "by-nc"):
		return "CC BY-NC 4.0"
	case strings.Contains(l, "/by/"):
		return "CC BY 4.0"
	case u == "":
		return "licence not looked up"
	}
	return u
}

func crHabitatCard(h *creatures.HabitatRow) string {
	if h == nil {
		return `<div class="card"><h2>Habitat</h2><p class="k" style="margin:0">Not sampled yet: <code>dixie -p cryptozoology job habitat</code> ` +
			`samples land cover, distance to water, tree cover, elevation and population at the report's point.</p></div>`
	}
	var b strings.Builder
	b.WriteString(`<div class="card"><h2>Habitat</h2><table class="fact hab">`)
	lc := `<span class="k">not known</span>`
	if h.LandCover != nil {
		lc = H(*h.LandCover)
	}
	b.WriteString(`<tr><th>Land cover at the point</th><td>` + lc + `</td></tr>`)
	water := `<span class="k">not known</span>`
	if h.WaterKM != nil {
		water = H(strconv.FormatFloat(*h.WaterKM, 'f', 2, 64) + " km")
	} else if h.WaterMaxKM != nil {
		water = H(fmt.Sprintf("none within %g km", *h.WaterMaxKM))
	}
	b.WriteString(`<tr><th>Open water</th><td>` + water + ` <span class="k">(lakes and wide rivers seen from space; streams narrower ` +
		`than about 10 m are missed)</span></td></tr>`)
	trees := `<span class="k">not known</span>`
	if h.TreeShare != nil {
		r := 500.0
		if h.TreeRadiusM != nil {
			r = *h.TreeRadiusM
		}
		trees = H(fmt.Sprintf("%.0f%% within %g m", 100**h.TreeShare, r))
	}
	b.WriteString(`<tr><th>Tree cover around it</th><td>` + trees + `</td></tr>`)
	b.WriteString(`<tr><th>Elevation</th><td>` + crNum(h.ElevationM, 0, " m") + `</td></tr>`)
	b.WriteString(`<tr><th>People per km²</th><td>` + crNum(h.PopulationKM2, 1, "") + ` <span class="k">(2020, not at the time of the report)</span></td></tr>`)
	prot := `<span class="k">no protected-area file (WDPA) in the geo folder</span>`
	if h.Protected != nil {
		if *h.Protected {
			prot = "yes"
			if h.ProtectedName != nil {
				prot += ": " + H(*h.ProtectedName)
			}
		} else {
			prot = "no"
		}
	}
	b.WriteString(`<tr><th>In a protected area</th><td>` + prot + `</td></tr></table>`)
	if len(h.Notes) > 0 {
		b.WriteString(`<p class="srcs">` + H(strings.Join(h.Notes, "; ")) + `</p>`)
	}
	seen := map[string]bool{}
	var keys []string
	for k := range h.Sources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString(`<ul class="srcs">`)
	for _, k := range keys {
		s := h.Sources[k]
		if seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		lic := s.Licence
		if !s.Checked {
			lic += " (licence not verified)"
		}
		line := H(s.Name) + " " + H(s.Version) + " · " + H(lic) + " · " + H(s.Attribution)
		if s.DOI != "" {
			line += ` · doi:<a href="https://doi.org/` + H(s.DOI) + `" rel="noreferrer">` + H(s.DOI) + `</a>`
		}
		b.WriteString(`<li>` + line + `</li>`)
	}
	b.WriteString(`</ul></div>`)
	return b.String()
}

func crLightCard(c *creatures.ReportCheck) string {
	if c == nil || c.Light == nil {
		return ""
	}
	return `<div class="card"><h2>Light</h2><p style="margin:0">` + H(c.Light.Summary) + `</p><p class="srcs">Sun and moon from the ` +
		`JPL DE421 ephemeris (computed, no data fetched), as context for the distance and detail a witness could see; the area ` +
		`has no sky checks.</p></div>`
}

func (s *Server) creatureReport(w http.ResponseWriter, r *http.Request, rest string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 32)
	if err != nil {
		anPlain(w, http.StatusNotFound, "no such report")
		return
	}
	ctx := r.Context()
	t := r.URL.Query().Get("t")
	var (
		docID                                        int64
		page                                         *int64
		title, summary, quote                        string
		date, place, region, country, outcome, expl  *string
		tod, creature, size, gait, dist, light, habt *string
		lat, lon                                     *float64
	)
	err = s.Pool.QueryRow(ctx, `SELECT s.document_id, s.page_idx, d.title, s.summary, s.quote, s.date, s.location, s.region, s.country,
		s.outcome, s.explanation, s.time_of_day, cr.creature, cr.size, cr.gait, cr.distance, cr.light, cr.habitat, s.lat::float8, s.lon::float8
		FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN creature_reports cr ON cr.sighting_id = s.id
		WHERE s.id = $1`, id).Scan(&docID, &page, &title, &summary, &quote, &date, &place, &region, &country, &outcome, &expl, &tod,
		&creature, &size, &gait, &dist, &light, &habt, &lat, &lon)
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			anPlain(w, http.StatusNotFound, "no such report")
			return
		}
		anServerErr(w, err)
		return
	}
	rows, err := s.Pool.Query(ctx, `SELECT c.id, c.name, cs.basis FROM creature_sightings cs JOIN creatures c ON c.id = cs.creature_id
		WHERE cs.sighting_id = $1 ORDER BY c.name`, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	var linked []string
	for rows.Next() {
		var cid int64
		var name, basis string
		if rows.Scan(&cid, &name, &basis) == nil {
			linked = append(linked, `<a href="`+H(Q(t, fmt.Sprintf("/creatures/%d", cid)))+`">`+H(name)+`</a> <span class="k">(`+H(basis)+`)</span>`)
		}
	}
	rows.Close()
	chk, err := creatures.GetCheck(ctx, s.Pool, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	hab, err := creatures.GetHabitat(ctx, s.Pool, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	var b strings.Builder
	b.WriteString(crCheckCSS)
	where := anJoinNonEmpty(", ", anSp(place), anSp(region), anSp(country))
	b.WriteString(`<div class="phead"><div><h1>Report #` + strconv.FormatInt(id, 10) + `</h1><p>` + H(anCut(summary, 400)) + `</p></div>` +
		`<span class="filters"><a class="btn" href="` + H(Q(t, "/atlas", "s", strconv.FormatInt(id, 10))) + `">Case card</a>` +
		`<a class="btn ghost" href="` + H(Q(t, fmt.Sprintf("/doc/%d", docID), "p", anI64s(page), "s", strconv.FormatInt(id, 10))) +
		`">The page</a></span></div>`)
	b.WriteString(`<div class="card"><table class="fact">`)
	fact := func(k string, v *string) {
		if v != nil && *v != "" {
			b.WriteString(`<tr><th>` + H(k) + `</th><td>` + H(*v) + `</td></tr>`)
		}
	}
	fact("Date", date)
	fact("Time", tod)
	if where != "" {
		b.WriteString(`<tr><th>Place</th><td>` + H(where))
		if lat != nil && lon != nil {
			b.WriteString(` <span class="k">` + H(fmt.Sprintf("%.4f, %.4f", *lat, *lon)) + `</span>`)
		}
		b.WriteString(`</td></tr>`)
	}
	fact("Creature as named", creature)
	fact("Size", size)
	fact("Gait", gait)
	fact("Distance", dist)
	fact("Light (as the report gives it)", light)
	fact("Habitat (as the report gives it)", habt)
	fact("Outcome", outcome)
	fact("Explanation", expl)
	if len(linked) > 0 {
		b.WriteString(`<tr><th>In the register</th><td>` + strings.Join(linked, ", ") + `</td></tr>`)
	}
	b.WriteString(`<tr><th>Source</th><td><a href="` + H(Q(t, fmt.Sprintf("/doc/%d", docID), "p", anI64s(page))) + `">` + H(anCut(title, 90)) +
		`</a></td></tr></table>`)
	if quote != "" {
		b.WriteString(`<blockquote class="k" style="margin:8px 0 0">` + H(anCut(quote, 500)) + `</blockquote>`)
	}
	b.WriteString(`</div>`)
	b.WriteString(`<div class="card caveat"><h2>Possible misidentifications</h2><p class="k" style="margin:0 0 8px">Known animals and ` +
		`other things that reports like this one are often found to be, weighted by how often they explain such reports and by ` +
		`GBIF's records near the place and in the season. A list to start from, <b>never a verdict</b>: the report's outcome stays ` +
		`as recorded, and nothing here rules a candidate in or out.</p>`)
	switch {
	case chk == nil && (lat == nil || lon == nil):
		b.WriteString(`<p class="k">The report has no place yet, so it can't be checked. Geocode it first.</p>`)
	case chk == nil:
		b.WriteString(`<p class="k">Not checked yet: <code>dixie -p cryptozoology job knownanimals</code> checks the reports that have a place.</p>`)
	case chk.Status == "no category":
		b.WriteString(`<p class="k">Not checked: the report names no animal the check can place in a category. Link it to a register ` +
			`creature (creature_link) and run the check again with <code>--redo</code>.</p>`)
	case chk.Status == "error":
		b.WriteString(`<p class="k">The check failed: ` + H(anSp(chk.Error)) + `</p>`)
	default:
		cats := strings.Join(chk.Categories, ", ")
		b.WriteString(`<p class="srcs">Category: ` + H(cats) + `. Checked ` + H(chk.ComputedAt.UTC().Format("2006-01-02")))
		if len(chk.Months) > 0 {
			b.WriteString(`; the season is months ` + H(strings.Trim(strings.Join(strings.Fields(fmt.Sprint(chk.Months)), ", "), "[]")))
		} else {
			b.WriteString(`; the report has no month, so every month counts`)
		}
		b.WriteString(`.</p>` + crCandidateTable(chk.Candidates) + crCheckSources(chk))
	}
	b.WriteString(`</div>`)
	b.WriteString(`<div class="cols2">` + crLightCard(chk) + crHabitatCard(hab) + `</div>`)
	s.crShell(w, r, fmt.Sprintf("Report #%d", id), b.String())
}

// crPhase2 is the creature page's known-animal and habitat section, over its linked reports.
func (s *Server) crPhase2(ctx context.Context, t string, c *creatures.Creature, reps []creatures.Report) string {
	if len(reps) == 0 {
		return ""
	}
	cands, checked, err := creatures.CreatureCandidates(ctx, s.Pool, c.ID, 12)
	if err != nil {
		return `<div class="card"><p class="k">Possible misidentifications: ` + H(err.Error()) + `</p></div>`
	}
	hab, err := creatures.CreatureHabitat(ctx, s.Pool, c.ID)
	if err != nil {
		return `<div class="card"><p class="k">Habitat: ` + H(err.Error()) + `</p></div>`
	}
	ids := make([]int64, len(reps))
	for i, r := range reps {
		ids[i] = r.SightingID
	}
	tops, err := creatures.TopCandidates(ctx, s.Pool, ids, 3)
	if err != nil {
		return `<div class="card"><p class="k">` + H(err.Error()) + `</p></div>`
	}
	var b strings.Builder
	b.WriteString(crCheckCSS + `<div class="card caveat"><h2>Possible misidentifications</h2>`)
	if checked == 0 {
		b.WriteString(`<p class="k" style="margin:0">None of the linked reports has been checked yet ` +
			`(<code>dixie -p cryptozoology job knownanimals</code>).</p>`)
	} else {
		b.WriteString(`<p class="k" style="margin:0 0 8px">Across ` + strconv.FormatInt(checked, 10) + ` checked report(s): the known ` +
			`animals and other things listed most often. Candidates, never a verdict; each report's page has its own list and sources.</p>`)
		b.WriteString(`<div class="tblwrap"><table class="tbl kc"><thead><tr><th>Possibly</th><th>Listed for</th><th class="sm-hide">Why</th>` +
			`</tr></thead><tbody>`)
		for _, k := range cands {
			name := crCandName(creatures.Candidate{Name: k.Name, Common: k.Common, Basis: k.Basis, TaxonKey: k.TaxonKey})
			what := fmt.Sprintf("%d report(s)", k.Reports)
			if k.Basis == "gbif" {
				what += fmt.Sprintf(", %d GBIF record(s) nearby (any month)", k.Records)
			} else {
				what += ", from the table"
			}
			b.WriteString(`<tr><td>` + name + `</td><td>` + H(what) + `</td><td class="sm-hide">` + H(k.Why) + `</td></tr>`)
		}
		b.WriteString(`</tbody></table></div>`)
	}
	b.WriteString(`</div>`)
	b.WriteString(`<div class="card"><h2>Habitat of the reports</h2>`)
	if hab.Sampled == 0 {
		b.WriteString(`<p class="k" style="margin:0">Not sampled yet (<code>dixie -p cryptozoology job habitat</code>).</p>`)
	} else {
		var lcs []string
		for k := range hab.LandCover {
			lcs = append(lcs, k)
		}
		sort.Slice(lcs, func(i, j int) bool {
			return hab.LandCover[lcs[i]] > hab.LandCover[lcs[j]] || (hab.LandCover[lcs[i]] == hab.LandCover[lcs[j]] && lcs[i] < lcs[j])
		})
		var parts []string
		for _, k := range lcs {
			parts = append(parts, fmt.Sprintf("%s %d", k, hab.LandCover[k]))
		}
		b.WriteString(`<div class="statgrid">` +
			flapStat("Sampled", strconv.FormatInt(hab.Sampled, 10), "", "reports with a place", "", false) +
			flapStat("Near water", strconv.FormatInt(hab.NearWater, 10), "", "within 1 km of open water", "", false) +
			flapStat("Median elevation", crNum(hab.MedianElevation, 0, " m"), "", "", "", false) +
			flapStat("Median people", crNum(hab.MedianPeople, 1, ""), "", "per km² (2020)", "", false))
		if hab.ProtectedKnown > 0 {
			b.WriteString(flapStat("Protected", strconv.FormatInt(hab.Protected, 10), "", fmt.Sprintf("of %d in a protected area", hab.ProtectedKnown), "", false))
		}
		b.WriteString(`</div><p class="srcs">Land cover at the points: ` + H(strings.Join(parts, ", ")) + `. Sources and licences are on each report's page.</p>`)
	}
	b.WriteString(`</div>`)
	// the reports, each with its check
	b.WriteString(`<h2 style="margin:0">Each report's check</h2><div class="tblwrap"><table class="tbl"><thead><tr><th>Report</th>` +
		`<th>Possibly</th></tr></thead><tbody>`)
	for _, r := range reps {
		var names []string
		for _, k := range tops[r.SightingID] {
			n := k.Name
			if k.Common != "" {
				n = k.Common
			}
			names = append(names, n)
		}
		poss := `<span class="k">not checked</span>`
		if len(names) > 0 {
			poss = H(strings.Join(names, "; "))
		}
		place := anJoinNonEmpty(", ", anSp(r.Location), anSp(r.Country))
		b.WriteString(`<tr><td><a href="` + H(Q(t, fmt.Sprintf("/creatures/report/%d", r.SightingID))) + `">#` +
			strconv.FormatInt(r.SightingID, 10) + `</a> ` + H(anSp(r.Date)) + ` <span class="sub">` + H(place) + `</span></td><td>` + poss + `</td></tr>`)
	}
	b.WriteString(`</tbody></table></div>`)
	return b.String()
}
