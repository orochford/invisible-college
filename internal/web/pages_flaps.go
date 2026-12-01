package web

// Flaps (dixie/web_flaps.py, data from dixie/flaps.py): GET /flaps and /flaps/<id>. Read-only over the tables
// the flaps job builds.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/webassets"
)

var flapKinds = []string{"multi-source", "single source", "one document"}
var flapKindColor = map[string]string{"multi-source": "#1baf7a", "single source": "#2a78d6", "one document": "#b9b8b1"}
var flapKindHelp = map[string]string{"multi-source": "reports from two or more collections",
	"single source": "one collection of separate reports (e.g. NUFORC, GEIPAN)",
	"one document":  "one book's or file's account or list"}
var flapOrders = [][2]string{{"size", "Largest first"}, {"excess", "Highest excess"}, {"newest", "Newest first"}, {"oldest", "Oldest first"}}

type flapRun struct {
	ID            int64
	CreatedAt     time.Time
	Params, Notes *anObj
	NPoints       int64
}

type flapRow struct {
	ID                                         int64
	Name, Description, NamedBy                 string
	StartDate, EndDate                         string
	Days                                       int64
	Lat, Lon                                   *float64
	RadiusKm                                   float64
	Place                                      string
	Country                                    *string
	NReports, NIncidents, NDocuments, NSources int64
	Kind                                       string
	Expected, Ratio, P, SourceWide             float64
	Stats                                      *anObj
}

const flapCols = `id, name, description, named_by, start_date, end_date, days, lat, lon, radius_km, place, country,
	n_reports, n_incidents, n_documents, n_sources, kind, expected, ratio, p, source_wide, stats`

func scanFlap(row pgx.Row) (flapRow, error) {
	var f flapRow
	var radius, exp, ratio, p, sw *float32
	var st []byte
	err := row.Scan(&f.ID, &f.Name, &f.Description, &f.NamedBy, &f.StartDate, &f.EndDate, &f.Days, &f.Lat, &f.Lon, &radius,
		&f.Place, &f.Country, &f.NReports, &f.NIncidents, &f.NDocuments, &f.NSources, &f.Kind, &exp, &ratio, &p, &sw, &st)
	r32 := func(v *float32) float64 {
		if v == nil {
			return 0
		}
		return float64(*v)
	}
	f.RadiusKm, f.Expected, f.Ratio, f.P, f.SourceWide = r32(radius), r32(exp), r32(ratio), r32(p), r32(sw)
	if f.Stats = anJobj(anJparse(st)); f.Stats == nil {
		f.Stats = &anObj{Vals: map[string]any{}}
	}
	return f, err
}

// flapLatest is dixie.flaps.latest: the latest run and its flaps, largest first.
func (s *Server) flapLatest(ctx context.Context) (*flapRun, []flapRow, error) {
	var run flapRun
	var params, notes []byte
	err := s.Pool.QueryRow(ctx, "SELECT id, created_at, params, notes, n_points FROM flap_runs ORDER BY id DESC LIMIT 1").
		Scan(&run.ID, &run.CreatedAt, &params, &notes, &run.NPoints)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	run.Params, run.Notes = anJobj(anJparse(params)), anJobj(anJparse(notes))
	rows, err := s.Pool.Query(ctx, "SELECT "+flapCols+" FROM flaps WHERE run_id=$1 ORDER BY n_reports DESC", run.ID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []flapRow
	for rows.Next() {
		f, err := scanFlap(rows)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, f)
	}
	return &run, out, rows.Err()
}

// ---------------------------------------------------------------- land outlines (dixie/atlas.py land_svg_path)

var landCache sync.Map // "WxH" -> string

// worldJSON is Natural Earth's 1:110m country outlines (world-atlas TopoJSON), shipped in the binary
// (webassets/geo): no map waits on, or leaks to, the network.
func worldJSON() ([]byte, error) {
	return webassets.Geo.ReadFile("geo/world-110m.json")
}

// landSVGPath is Natural Earth 1:110m country outlines as one SVG path in an equirectangular projection of
// width x height, byte for byte as dixie.atlas.land_svg_path draws it; "" when the outlines can't be had.
func landSVGPath(width, height float64) string {
	key := fmt.Sprint(width, "x", height)
	if v, ok := landCache.Load(key); ok {
		return v.(string)
	}
	b, err := worldJSON()
	if err != nil {
		return ""
	}
	var w struct {
		Transform struct{ Scale, Translate [2]float64 }
		Arcs      [][][2]float64
		Objects   struct {
			Countries struct {
				Geometries []struct {
					Type string
					Arcs json.RawMessage
				}
			}
		}
	}
	if json.Unmarshal(b, &w) != nil {
		return ""
	}
	kx, ky, tx, ty := w.Transform.Scale[0], w.Transform.Scale[1], w.Transform.Translate[0], w.Transform.Translate[1]
	type pt struct{ x, y float64 }
	arcs := make([][]pt, len(w.Arcs))
	for i, arc := range w.Arcs {
		var x, y float64
		for _, d := range arc {
			x += d[0]
			y += d[1]
			lon, lat := x*kx+tx, y*ky+ty
			arcs[i] = append(arcs[i], pt{(lon + 180) / 360 * width, (90 - lat) / 180 * height})
		}
	}
	ring := func(idx []int) string {
		var pts []pt
		for _, i := range idx {
			var a []pt
			if i >= 0 {
				a = arcs[i]
			} else {
				src := arcs[^i]
				for j := len(src) - 1; j >= 0; j-- {
					a = append(a, src[j])
				}
			}
			if len(pts) == 0 {
				pts = append(pts, a...)
			} else if len(a) > 1 {
				pts = append(pts, a[1:]...)
			}
		}
		if len(pts) < 3 {
			return ""
		}
		un := []pt{pts[0]}
		for _, p := range pts[1:] {
			x, px := p.x, un[len(un)-1].x
			for x-px > width/2 {
				x -= width
			}
			for px-x > width/2 {
				x += width
			}
			un = append(un, pt{x, p.y})
		}
		lo, hi := un[0].x, un[0].x
		for _, p := range un {
			lo, hi = math.Min(lo, p.x), math.Max(hi, p.x)
		}
		shifts := []float64{0}
		if lo < 0 {
			shifts = append(shifts, width)
		}
		if hi > width {
			shifts = append(shifts, -width)
		}
		var sb strings.Builder
		for _, d := range shifts {
			sb.WriteString("M")
			for j, p := range un {
				if j > 0 {
					sb.WriteString("L")
				}
				sb.WriteString(anF(p.x+d, 1) + "," + anF(p.y, 1))
			}
			sb.WriteString("Z")
		}
		return sb.String()
	}
	var out strings.Builder
	for _, g := range w.Objects.Countries.Geometries {
		var polys [][][]int
		if g.Type == "Polygon" {
			var rings [][]int
			json.Unmarshal(g.Arcs, &rings)
			polys = [][][]int{rings}
		} else {
			json.Unmarshal(g.Arcs, &polys)
		}
		for _, poly := range polys {
			for _, r := range poly {
				out.WriteString(ring(r))
			}
		}
	}
	landCache.Store(key, out.String())
	return out.String()
}

// ---------------------------------------------------------------- rendering

func flapStat(label, val, colour, sub, href string, on bool) string {
	tag, attr := "div", ""
	if href != "" {
		tag, attr = "a", ` href="`+H(href)+`"`
	}
	style := ""
	if colour != "" {
		style = "--hue:" + colour + ";"
	}
	if on {
		style += "border-color:var(--hue,var(--accent));"
	}
	out := "<" + tag + ` class="stat"` + attr
	if style != "" {
		out += ` style="` + style + `"`
	}
	if on {
		out += " aria-current=true"
	}
	out += `><span class="lab">` + H(label) + `</span><span class="val">` + val + `</span>`
	if sub != "" {
		out += `<span class="sub">` + sub + `</span>`
	}
	return out + "</" + tag + ">"
}

func flapKind(k string) string {
	c, ok := flapKindColor[k]
	if !ok {
		c = "#888"
	}
	return `<span class="pill dot kind" style="color:` + c + `" title="` + H(flapKindHelp[k]) + `">` +
		`<span style="color:var(--ink)">` + H(k) + `</span></span>`
}

func flapLegend() string {
	var b strings.Builder
	b.WriteString(`<div class="legend">`)
	for _, k := range flapKinds {
		b.WriteString(`<span><b style="background:` + flapKindColor[k] + `"></b>` + H(k) + `: ` + H(flapKindHelp[k]) + `</span>`)
	}
	return b.String() + "</div>"
}

func flapView(flaps []flapRow, W, Ht, pad float64) (float64, float64, float64, float64) {
	first := true
	var lo0, lo1, la0, la1 float64
	for _, f := range flaps {
		if f.Lat == nil || f.Lon == nil {
			continue
		}
		if first {
			lo0, lo1, la0, la1, first = *f.Lon, *f.Lon, *f.Lat, *f.Lat, false
		}
		lo0, lo1 = math.Min(lo0, *f.Lon), math.Max(lo1, *f.Lon)
		la0, la1 = math.Min(la0, *f.Lat), math.Max(la1, *f.Lat)
	}
	if first {
		return 0, 0, W, Ht
	}
	lo0, lo1 = lo0-pad, lo1+pad
	la0, la1 = math.Max(-90, la0-pad), math.Min(90, la1+pad)
	x0, x1 := (lo0+180)/360*W, (lo1+180)/360*W
	y0, y1 := (90-la1)/180*Ht, (90-la0)/180*Ht
	w, h := math.Max(x1-x0, W/4), math.Max(y1-y0, 1)
	if w/h > W/Ht {
		h = w * Ht / W
	} else {
		w = h * W / Ht
	}
	w, h = math.Min(w, W), math.Min(h, Ht)
	cx, cy := (x0+x1)/2, (y0+y1)/2
	return math.Min(math.Max(0, cx-w/2), W-w), math.Min(math.Max(0, cy-h/2), Ht-h), w, h
}

func flapMap(t string, flaps []flapRow) string {
	const W, Ht = 1100.0, 550.0
	sx := func(lon float64) float64 { return (lon + 180) / 360 * W }
	sy := func(lat float64) float64 { return (90 - lat) / 180 * Ht }
	vx, vy, vw, vh := flapView(flaps, W, Ht, 12)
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
	grat := b.String()
	big := int64(1)
	if len(flaps) > 0 {
		big = flaps[0].NReports
		for _, f := range flaps {
			big = max(big, f.NReports)
		}
	}
	sorted := append([]flapRow(nil), flaps...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].NReports > sorted[j].NReports })
	var dots strings.Builder
	for _, f := range sorted {
		if f.Lat == nil {
			continue
		}
		lon := 0.0
		if f.Lon != nil {
			lon = *f.Lon
		}
		r := (2.5 + 14*math.Pow(float64(f.NReports)/float64(big), .5)) * k
		tip := fmt.Sprintf("%s: %d reports, %s", f.Name, f.NReports, f.StartDate)
		c, ok := flapKindColor[f.Kind]
		if !ok {
			c = "#888"
		}
		// the Python page doesn't escape this href
		fmt.Fprintf(&dots, `<a href="%s" aria-label="%s"><title>%s</title><circle cx="%s" cy="%s" r="%s" fill="%s" fill-opacity=".6" stroke="var(--surface)"/></a>`,
			Q(t, fmt.Sprintf("/flaps/%d", f.ID)), H(tip), H(tip), anF(sx(lon), 1), anF(sy(*f.Lat), 1), anF(r, 1), c)
	}
	land := ""
	if d := landSVGPath(W, Ht); d != "" {
		land = `<path class="land" d="` + d + `"/>`
	}
	return fmt.Sprintf(`<svg viewBox="%s %s %s %s" role="group" aria-label="Where the flaps are">`, anF(vx, 0), anF(vy, 0), anF(vw, 0), anF(vh, 0)) +
		`<rect class="ocean" width="1100" height="550"/>` + grat + land + dots.String() + "</svg>"
}

// flapGeo is the flaps on the shared map (sized by reports, coloured by kind, a time strip of start years), with
// the server-drawn map as the fallback.
func flapGeo(t string, flaps []flapRow) string {
	pts := []geoPt{}
	for _, f := range flaps {
		if f.Lat == nil || f.Lon == nil {
			continue
		}
		y, _ := strconv.Atoi(anCut(f.StartDate, 4))
		pts = append(pts, geoPt{ID: f.ID, Lat: geoR(*f.Lat), Lon: geoR(*f.Lon), Cat: f.Kind, W: f.NReports, Y: y, Label: f.Name,
			Sub:  fmt.Sprintf("%s · %d reports · ×%s the usual · %s", f.StartDate, f.NReports, anF(f.Ratio, 0), f.Kind),
			Href: Q(t, fmt.Sprintf("/flaps/%d", f.ID)), Date: f.StartDate})
	}
	cats := []geoCat{}
	for _, k := range flapKinds {
		cats = append(cats, geoCat{k, k, flapKindColor[k]})
	}
	return geoMount("flapmap", map[string]any{"points": pts, "cats": cats, "unit": "flaps", "sizeBy": "w", "timeline": true,
		"timelineTitle": "Flaps by start year", "minYear": 1900, "cluster": false, "exportName": "flaps", "label": "Where the flaps are",
		"dotNote": "dot area: reports in the flap", "catNoun": "kind",
		"csv": [][2]string{{"id", "flap_id"}, {"label", "name"}, {"date", "start_date"}, {"w", "reports"}, {"cat", "kind"}, {"lat", "lat"}, {"lon", "lon"}, {"href", "link"}},
	}, flapLegend()+flapMap(t, flaps))
}

func flapTimeline(flaps []flapRow) string {
	type yk struct {
		y int
		k string
	}
	years := map[yk]int{}
	perYear := map[int]int{}
	y0, y1 := math.MaxInt, math.MinInt
	for _, f := range flaps {
		y, _ := strconv.Atoi(anCut(f.StartDate, 4))
		years[yk{y, f.Kind}]++
		perYear[y]++
		y0, y1 = min(y0, y), max(y1, y)
	}
	if len(years) == 0 {
		return ""
	}
	const W, Ht, M = 1100, 170, 26
	n := y1 - y0 + 1
	bw := float64(W-2*M) / float64(n)
	top := 0
	for yr := y0; yr <= y1; yr++ {
		top = max(top, perYear[yr])
	}
	var bars, ticks strings.Builder
	for i := 0; i < n; i++ {
		yr := y0 + i
		yAcc := float64(Ht - M)
		for _, k := range flapKinds {
			v := years[yk{yr, k}]
			if v == 0 {
				continue
			}
			h := float64((Ht-2*M)*v) / float64(top)
			yAcc -= h
			fmt.Fprintf(&bars, `<rect x="%s" y="%s" width="%s" height="%s" fill="%s"><title>%d: %d %s flap(s)</title></rect>`,
				anF(M+float64(i)*bw, 1), anF(yAcc, 1), anF(math.Max(1, bw-1), 1), anF(h, 1), flapKindColor[k], yr, v, H(k))
		}
		if yr%10 == 0 {
			fmt.Fprintf(&ticks, `<text x="%s" y="%d">%d</text>`, anF(M+float64(yr-y0)*bw, 0), Ht-8, yr)
		}
	}
	return fmt.Sprintf(`<svg viewBox="0 0 %d %d" role="img" aria-label="Flaps per year, %d–%d">`, W, Ht, y0, y1) +
		bars.String() + ticks.String() + "</svg>"
}

func flapCo(items []any, limit int) string {
	var real []*anObj
	for _, c := range items {
		if o := anJobj(c); o != nil && anPyStr(o.Get("kind")) != "not checked" {
			real = append(real, o)
		}
	}
	if len(real) == 0 {
		return `<span class="k">none found</span>`
	}
	var parts []string
	for i, c := range real {
		if i >= limit {
			break
		}
		parts = append(parts, anHs(c.Get("kind"))+": "+anHs(c.Get("what")))
	}
	out := strings.Join(parts, "; ")
	if len(real) > limit {
		out += fmt.Sprintf(" (+%d)", len(real)-limit)
	}
	return out
}

// anG is Python's format(x, "g").
func anG(v any) string {
	if n, ok := v.(json.Number); ok {
		if i, err := n.Int64(); err == nil {
			return strconv.FormatInt(i, 10)
		}
	}
	x := anJf(v)
	s := strconv.FormatFloat(x, 'g', 6, 64)
	if mant, exp, ok := strings.Cut(s, "e"); ok {
		sign := exp[:1]
		exp = strings.TrimLeft(exp[1:], "0")
		if len(exp) < 2 {
			exp = strings.Repeat("0", 2-len(exp)) + exp
		}
		return mant + "e" + sign + exp
	}
	return s
}

// anE1 is Python's f"{x:.1e}".
func anE1(x float64) string {
	s := strconv.FormatFloat(x, 'e', 1, 64)
	mant, exp, _ := strings.Cut(s, "e")
	sign := exp[:1]
	exp = strings.TrimLeft(exp[1:], "0")
	if len(exp) < 2 {
		exp = strings.Repeat("0", 2-len(exp)) + exp
	}
	return mant + "e" + sign + exp
}

func (s *Server) flapIndexHTML(t string, run *flapRun, flaps []flapRow, kind, q, order string) string {
	head := func(views string) string {
		return "<div class='phead'><div><h1>Flaps</h1><p>Bursts of reports close together in place and time, each compared with " +
			"the usual number of reports for that place.</p></div>" + views + "</div>"
	}
	if run == nil {
		return head("") + anEmpty("flaps")
	}
	params, notes := run.Params, run.Notes
	kinds := map[string]int{}
	for _, f := range flaps {
		kinds[f.Kind]++
	}
	keepOrder := order
	if order == "size" {
		keepOrder = ""
	}
	qf := func(kindV string) string { return Q(t, "/flaps", "q", q, "order", keepOrder, "kind", kindV) }
	var vb strings.Builder
	vb.WriteString(`<nav class="seg" aria-label="Kind of flap">`)
	for _, v := range [][2]string{{"", "All"}, {"multi-source", "Multi-source"}, {"single source", "Single source"}, {"one document", "One document"}} {
		on := ""
		if kind == v[0] {
			on = " class=on aria-current=page"
		}
		vb.WriteString(`<a href="` + H(qf(v[0])) + `"` + on + `>` + v[1] + `</a>`)
	}
	vb.WriteString("</nav>")
	var shown []flapRow
	ql := strings.ToLower(q)
	for _, f := range flaps {
		if kind != "" && f.Kind != kind {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(f.Name+" "+f.Place+" "+anSp(f.Country)), ql) {
			continue
		}
		shown = append(shown, f)
	}
	switch order {
	case "excess":
		sort.SliceStable(shown, func(i, j int) bool { return -shown[i].Ratio < -shown[j].Ratio })
	case "newest":
		sort.SliceStable(shown, func(i, j int) bool { return shown[i].StartDate > shown[j].StartDate })
	case "oldest":
		sort.SliceStable(shown, func(i, j int) bool { return shown[i].StartDate < shown[j].StartDate })
	}
	var rows strings.Builder
	for _, f := range shown {
		st := f.Stats
		var srcs []string
		for i, pr := range anJlist(st.Get("sources")) {
			if i >= 3 {
				break
			}
			if l := anJlist(pr); len(l) >= 2 {
				srcs = append(srcs, anHs(l[0])+" "+anPyStr(l[1]))
			}
		}
		wide := ""
		if f.SourceWide != 0 && f.SourceWide >= 3 {
			wide = `<span class="sub" title="the source's own total, everywhere, over these days, against its usual ` +
				`rate">source-wide ×` + anF(f.SourceWide, 1) + `</span>`
		}
		place := H(f.Place)
		if c := anSp(f.Country); c != "" && !strings.Contains(f.Place, c) {
			place += ", " + H(c)
		}
		fmt.Fprintf(&rows, `<tr><td><a href="%s"><b>%s</b></a><span class="sub">%s</span>`+
			`<span class="sub sm-only">%s · %d day(s) · %d reports · ×%s</span></td>`+
			`<td class="n sm-hide">%s<span class="sub">%d day(s)</span></td>`+
			`<td class="n sm-hide">%d<span class="sub">%d incident(s)</span></td>`+
			`<td>%s<span class="sub sm-hide">%s</span>%s</td>`+
			`<td class="n x sm-hide" title="reports against the expected count for this place and these days">×%s`+
			`<span class="sub">exp. %s</span></td>`+
			`<td class="k sm-hide">%s</td></tr>`,
			H(Q(t, fmt.Sprintf("/flaps/%d", f.ID))), H(f.Name), place, H(f.StartDate), f.Days, f.NReports, anF(f.Ratio, 0),
			H(f.StartDate), f.Days, f.NReports, f.NIncidents, flapKind(f.Kind), strings.Join(srcs, ", "), wide,
			anF(f.Ratio, 0), anF(f.Expected, 1), flapCo(anJlist(st.Get("coincidences")), 4))
	}
	sens := anJobj(notes.Get("sensitivity"))
	var opts strings.Builder
	for _, o := range flapOrders {
		sel := ""
		if order == o[0] {
			sel = " selected"
		}
		opts.WriteString(`<option value="` + o[0] + `"` + sel + `>` + o[1] + `</option>`)
	}
	stats := `<div class="statgrid">` +
		flapStat("Flaps", strconv.Itoa(len(flaps)), "", "built "+anPyDate(run.CreatedAt, "02 Jan 2006"), qf(""), kind == "") +
		flapStat("Multi-source", strconv.Itoa(kinds["multi-source"]), flapKindColor["multi-source"], flapKindHelp["multi-source"],
			qf("multi-source"), kind == "multi-source") +
		flapStat("Single source", strconv.Itoa(kinds["single source"]), flapKindColor["single source"], "one collection of separate reports",
			qf("single source"), kind == "single source") +
		flapStat("One document", strconv.Itoa(kinds["one document"]), "var(--ink-3)", flapKindHelp["one document"],
			qf("one document"), kind == "one document") +
		flapStat("Reports scanned", N(run.NPoints), "", "with a full date and a precise place", "", false) +
		"</div>"
	kindHidden := ""
	if kind != "" {
		kindHidden = `<input type="hidden" name="kind" value="` + H(kind) + `">`
	}
	tbody := rows.String()
	if tbody == "" {
		tbody = `<tr><td colspan="6" class="k">No flaps match.</td></tr>`
	}
	var sensParts []string
	for _, k := range sens.keys() {
		sensParts = append(sensParts, k+": "+anPyStr(sens.Get(k)))
	}
	sensTxt := H(strings.Join(sensParts, ", "))
	if sensTxt == "" {
		sensTxt = "not run"
	}
	var kh []string
	for _, k := range flapKinds {
		kh = append(kh, k+" = "+flapKindHelp[k])
	}
	orQ := func(k string) string {
		if !notes.Has(k) {
			return "?"
		}
		return anPyStr(notes.Get(k))
	}
	return `
` + head(vb.String()) + `
` + stats + `
<p class="note card">Most of these reports were submitted to NUFORC (US, 1974–2023), so most flaps are American
and come from a single source. A single-source flap can be a real local burst, or a change in how many reports that
source received. A high "source-wide" figure means the source received many more reports everywhere on those days,
which usually points to something visible from far away, such as a launch or a fireball, or to a change in how the
source collected reports. Coincidences are listed for you to check; they are not offered as explanations.</p>
<div class="cols2"><div class="card"><h2>Where</h2><p class="k" style="margin:0">The larger the dot, the more reports
in the flap. Click a dot to open the flap. Box, lasso or "near here" lists the flaps in an area, and the strip under
the map selects years.</p>` +
		flapGeo(t, shown) + `</div>
<div class="card"><h2>When</h2><p class="k" style="margin:0 0 8px">Flaps per year, by kind. The rise after
1995 reflects how many reports NUFORC received, not necessarily what was in the sky.</p>` + flapTimeline(shown) + `</div></div>
<form class="filters" method="get" action="/flaps"><input type="hidden" name="t" value="` + H(t) + `">
` + kindHidden + `
<input type="search" name="q" value="` + H(q) + `" placeholder="Search flaps by name or place" aria-label="Search flaps">
<select name="order" aria-label="Order" title="Choose the order of the list">` + opts.String() + `</select><button class="btn" title="Search and sort the list below">Show</button></form>
<div class="tblwrap"><table class="tbl"><thead><tr><th>Flap</th><th class="n sm-hide">Start</th><th class="n sm-hide">Reports</th>
<th>Kind · sources</th><th class="n sm-hide" title="reports against the expected count for this place and these days">Excess</th>
<th class="sm-hide">Coincides with</th></tr></thead><tbody>` + tbody + `</tbody></table></div>
<p class="k" style="margin:-8px 0 0">` + strconv.Itoa(len(shown)) + ` of ` + strconv.Itoa(len(flaps)) + ` flaps. A language model names each flap from its places, dates and reports.
<b>Excess</b> is how many times more reports there were than usual for that place and those days.</p>
<details class="how card"><summary>How this works</summary>
<p>Only reports with a full date and a precise place (a town, a site, a grid square or coordinates) are used. The map
is divided into grid cells about ` + anG(params.Get("eps_km")) + ` km across, and each report is placed in a cell on its day.
For each cell and day, the app counts the reports in that cell and the eight cells around it, within
±` + anPyStr(params.Get("eps_days")) + ` day(s). It compares this with the usual count for the same cells over
±` + anPyStr(params.Get("base_years")) + ` years, leaving out ±` + anPyStr(params.Get("gap_days")) + ` days around the date and counting only the
sources that were collecting reports at the time. Because each place is compared with itself, differences in
population and in how many reports each source receives are taken into account.</p>
<p>A cell and day count as unusual when they have at least ` + anPyStr(params.Get("min_reports")) + ` reports, at least
` + anG(params.Get("ratio")) + ` times the usual number, and a Poisson probability below ` + anG(params.Get("alpha")) + `. Unusual cells and days
that touch each other form one flap. In this run, ` + orQ("significant_cell_days") + ` of ` + orQ("cell_days") + ` cell-days with
reports were unusual.</p>
<p>Sensitivity (number of flaps): ` + sensTxt + `.</p>
<p>"Incidents" counts a flap's reports by incident, so several reports of the same incident count once.
Kinds: ` + H(strings.Join(kh, "; ")) + `.</p>
<p>The coincidences checked are: orbital launches within 1,500 km, from the day before; Starlink launches up to three
days before, because their trains of satellites are visible over a wide area; CNEOS fireballs within 1,000 km (records
start in April 1988); peaks of meteor showers with a rate of 20 or more an hour, within two days; and 4 July and New
Year in the US. A language model names each flap from its places, dates, shapes and most typical reports.</p>
<p>To rebuild the flaps, run <b>Flaps</b> in System → Analyses.</p></details>`
}

// keys is the object's keys in order (nil-safe).
func (m *anObj) keys() []string {
	if m == nil {
		return nil
	}
	return m.Keys
}

type flapReport struct {
	ID                                     int64
	Date, Location, Region, Shape, Outcome *string
	Summary                                string
	DocumentID                             int64
	PageIdx                                *int64
	Coll                                   string
	Lat, Lon                               *float64 // for the map
	Cls                                    *string
}

// flapKV is flap_html's kv(): pairs [[k, v], ...].
func flapKV(pairs []any, n int) string {
	var tot float64
	for _, p := range pairs {
		if l := anJlist(p); len(l) >= 2 {
			tot += anJf(l[1])
		}
	}
	if tot == 0 {
		tot = 1
	}
	var parts []string
	for i, p := range pairs {
		if i >= n {
			break
		}
		if l := anJlist(p); len(l) >= 2 {
			parts = append(parts, anHs(l[0])+" "+N(anJi(l[1]))+" ("+anF(100*anJf(l[1])/tot, 0)+"%)")
		}
	}
	if len(parts) == 0 {
		return "—"
	}
	return strings.Join(parts, ", ")
}

func (s *Server) flapOneHTML(t string, f flapRow, reports []flapReport) string {
	st := f.Stats
	typical := map[int64]bool{}
	for _, v := range anJlist(st.Get("typical")) {
		typical[anJi(v)] = true
	}
	var rows strings.Builder
	for _, r := range reports {
		v := anTrVerdict(anTrOutcomeNorm(r.Outcome))
		place := H(anJoinNonEmpty(", ", anSp(r.Location), anSp(r.Region)))
		tp, tp2 := "", ""
		if typical[r.ID] {
			tp, tp2 = "<span class=sub><span class='pill info'>typical</span></span>", " · typical"
		}
		rows.WriteString(`<tr><td class="n sm-hide">` + H(anSp(r.Date)) + tp + `</td>` +
			`<td class="sm-hide">` + place + `<span class="sub">` + H(r.Coll) + `</span></td>` +
			`<td class="summary"><span class="sub sm-only" style="margin:0 0 3px">` + H(anSp(r.Date)) + ` · ` + place + ` · ` +
			H(r.Coll) + tp2 + `</span>` + H(anCut(r.Summary, 320)) + `<span class="sub">` +
			`<a href="` + H(Q(t, "/atlas", "s", strconv.FormatInt(r.ID, 10))) + `">case card</a> · ` +
			`<a href="` + H(Q(t, fmt.Sprintf("/doc/%d", r.DocumentID), "p", anI64s(r.PageIdx), "s", strconv.FormatInt(r.ID, 10))) + `">page</a> · ` + H(v) + `</span></td>` +
			`<td class="sm-hide">` + H(anSp(r.Shape)) + `</td></tr>`)
	}
	co := anJlist(st.Get("coincidences"))
	coHTML := "<p class='k'>None found among the checks listed in the method.</p>"
	if len(co) > 0 {
		var b strings.Builder
		b.WriteString("<ul class='co'>")
		for _, cv := range co {
			c := anJobj(cv)
			b.WriteString("<li><span class='pill h4'>" + anHs(c.Get("kind")) + "</span> " + anHs(c.Get("what")))
			if c.Get("km") != nil {
				b.WriteString(" · " + anHs(c.Get("km")) + " km away")
			}
			if anJtruthy(c.Get("when")) {
				b.WriteString(" · " + anHs(c.Get("when")))
			}
			if anJtruthy(c.Get("note")) {
				b.WriteString(" · " + anHs(c.Get("note")))
			}
			b.WriteString("</li>")
		}
		coHTML = b.String() + "</ul>"
	}
	wide := ""
	if f.SourceWide != 0 {
		wide = "; the source's whole intake over these days was " + anF(f.SourceWide, 1) + "× its usual rate"
	}
	id := strconv.FormatInt(f.ID, 10)
	return `
<div class="phead"><div><h1>` + H(f.Name) + `</h1><p>` + H(f.Description) + `</p></div>
<span class="filters"><a class="btn" href="` + H(Q(t, "/atlas", "flap", id)) + `" title="Open the atlas showing only this flap's reports">Show on the atlas</a>
<a class="btn ghost" href="` + H(Q(t, "/flaps")) + `" title="Back to the list of flaps">All flaps</a></span></div>
<div class="statgrid">
` + flapStat("Reports", strconv.FormatInt(f.NReports, 10), "var(--hue-1)", fmt.Sprintf("from %d document(s)", f.NDocuments), "", false) + `
` + flapStat("Distinct incidents", strconv.FormatInt(f.NIncidents, 10), "", "retellings counted once", "", false) + `
` + flapStat("Excess", "×"+anF(f.Ratio, 0), "var(--hue-3)", anF(f.Expected, 1)+" would be usual", "", false) + `
` + flapStat("Days", strconv.FormatInt(f.Days, 10), "", H(f.StartDate)+" to "+H(f.EndDate), "", false) + `
` + flapStat("Radius", anF(f.RadiusKm, 0)+" km", "", "90% of reports, around "+H(f.Place), "", false) + `
</div>
<p class="k" style="margin:0">` + flapKind(f.Kind) + ` · named by ` + H(f.NamedBy) + ` · on the atlas, press play with window
"1 year" to watch it unfold.</p>
<div class="card"><table class="fact">
<tr><th>Reports</th><td>` + fmt.Sprintf("%d reports from %d document(s); %d distinct", f.NReports, f.NDocuments, f.NIncidents) + `
incident(s) once retellings of the same incident are counted once</td></tr>
<tr><th>Against the baseline</th><td>` + fmt.Sprintf("%d reports where %s would be usual for this place", f.NReports, anF(f.Expected, 1)) + `
and these days (×` + anF(f.Ratio, 0) + `; Poisson p ` + anE1(f.P) + `)` + wide + `</td></tr>
<tr><th>Sources</th><td class="k">` + flapKV(anJlist(st.Get("sources")), 8) + `</td></tr>
<tr><th>Places</th><td class="k">` + flapKV(anJlist(st.Get("places")), 8) + `</td></tr>
<tr><th>Shapes</th><td class="k">` + flapKV(anJlist(st.Get("shapes")), 8) + `</td></tr>
<tr><th>Outcomes</th><td class="k">` + flapKV(anJlist(st.Get("outcomes")), 8) + `</td></tr>
<tr><th>Explanations given</th><td class="k">` + flapKV(anJlist(st.Get("explanations")), 8) + `</td></tr>
</table></div>
<div class="card"><h2>Coincides with</h2><p class="k" style="margin:0">Listed because they happened near this
place and time. A coincidence is not an explanation; read the reports.</p>` + coHTML + `</div>
<div class="card"><h2>Where its reports are</h2><p class="k" style="margin:0">The dashed circle holds 90% of the
reports around the flap's centre. Click a dot for its case card; box, lasso or "near here" lists reports to add to a
dossier.</p>` + flapOneGeo(t, f, reports) + `</div>
<p class="k" style="margin:0 0 -8px">` + strconv.Itoa(len(reports)) + ` report(s); the ten most typical (nearest the flap's centre in place and time) are marked.</p>
<div class="tblwrap"><table class="tbl"><thead><tr><th class="n sm-hide">Date</th><th class="sm-hide">Place · source</th>
<th>Report</th>
<th class="sm-hide">Shape</th></tr></thead><tbody>` + rows.String() + `</tbody></table></div>`
}

// flapOneGeo is a flap's reports on the shared map, coloured by verdict, with the flap's circle.
func flapOneGeo(t string, f flapRow, reports []flapReport) string {
	pts := []geoPt{}
	for _, r := range reports {
		if r.Lat == nil || r.Lon == nil {
			continue
		}
		pts = append(pts, geoPt{ID: r.ID, Lat: geoR(*r.Lat), Lon: geoR(*r.Lon), Cat: atlasGroup(r.Outcome, r.Cls), Label: anJoinNonEmpty(" · ", anSp(r.Date), anSp(r.Location)),
			Sub: anCut(r.Summary, 140), Href: Q(t, "/atlas", "s", strconv.FormatInt(r.ID, 10)), Date: anSp(r.Date)})
	}
	var extra []map[string]any
	if f.Lat != nil && f.Lon != nil {
		extra = append(extra, map[string]any{"lat": *f.Lat, "lon": *f.Lon, "km": f.RadiusKm, "label": "the flap's centre; 90% of reports within " + anF(f.RadiusKm, 0) + " km"})
	}
	return geoMount("flapone", map[string]any{"points": pts, "cats": geoVerdictCats, "unit": "reports", "extra": extra, "cluster": false,
		"exportName": fmt.Sprintf("flap-%d", f.ID), "label": "Where the flap's reports are", "sightings": true, "maxFitZoom": 80,
		"empty": "None of these reports has a precise place.",
		"csv":   [][2]string{{"id", "sighting_id"}, {"date", "date"}, {"label", "place"}, {"cat", "verdict_group"}, {"lat", "lat"}, {"lon", "lon"}, {"sub", "summary"}, {"href", "case_card"}},
	}, "") + webassets.Get("dossierpick.html")
}

// ---------------------------------------------------------------- routes

func (s *Server) registerFlaps() {
	s.Handle("/flaps", http.HandlerFunc(s.flapIndex))
	s.Handle("/flaps/", http.HandlerFunc(s.flapOne))
}

func (s *Server) flapShell(w http.ResponseWriter, r *http.Request, title, body string) {
	s.anPyShell(w, r, title, "Flaps", "flaps", webassets.Get("flaps.css"), body)
}

func (s *Server) flapIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	run, flaps, err := s.flapLatest(r.Context())
	if err != nil {
		anServerErr(w, err)
		return
	}
	qp := r.URL.Query()
	kind := qp.Get("kind")
	if _, ok := flapKindColor[kind]; !ok {
		kind = ""
	}
	order := qp.Get("order")
	ok := false
	for _, o := range flapOrders {
		ok = ok || o[0] == order
	}
	if !ok {
		order = "size"
	}
	q := anCut(strings.TrimSpace(qp.Get("q")), 100)
	s.flapShell(w, r, "Flaps", s.anMarkers(r.Context(), qp.Get("t"), "/flaps", s.flapIndexHTML(qp.Get("t"), run, flaps, kind, q, order)))
}

func (s *Server) flapOne(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/flaps/")
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || rest == "" || strings.Contains(rest, "/") {
		s.notServed(w, r)
		return
	}
	fid, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 32)
	if err != nil {
		anPlain(w, http.StatusNotFound, "no such flap")
		return
	}
	ctx := r.Context()
	f, err := scanFlap(s.Pool.QueryRow(ctx, "SELECT "+flapCols+" FROM flaps WHERE id=$1", fid))
	if errors.Is(err, pgx.ErrNoRows) {
		anPlain(w, http.StatusNotFound, "no such flap")
		return
	} else if err != nil {
		anServerErr(w, err)
		return
	}
	rows, err := s.Pool.Query(ctx, `
SELECT s.id, s.date, s.location, s.region, s.shape, s.outcome, s.summary, s.document_id, s.page_idx,
       coalesce(c.name, '') AS coll, s.lat, s.lon, s.source_class
FROM flap_reports fr JOIN sightings s ON s.id = fr.sighting_id JOIN documents d ON d.id = s.document_id
LEFT JOIN collections c ON c.id = d.collection_id WHERE fr.flap_id = $1 ORDER BY s.date, s.id LIMIT 2000`, fid)
	if err != nil {
		anServerErr(w, err)
		return
	}
	var reports []flapReport
	for rows.Next() {
		var x flapReport
		if err := rows.Scan(&x.ID, &x.Date, &x.Location, &x.Region, &x.Shape, &x.Outcome, &x.Summary, &x.DocumentID, &x.PageIdx, &x.Coll, &x.Lat, &x.Lon, &x.Cls); err != nil {
			rows.Close()
			anServerErr(w, err)
			return
		}
		reports = append(reports, x)
	}
	rows.Close()
	s.flapShell(w, r, f.Name, s.flapOneHTML(r.URL.Query().Get("t"), f, reports))
}
