package web

// Report families (dixie/web_families.py, data from dixie/families.py): GET /families, /families/<id>,
// /families/list/outliers|resembles. Read-only over the tables the families job builds.
//
// This file also holds the small helpers the other ported analysis pages share (flaps, resemblance, claims,
// disputes, retellings, dossier): JSON decoded with its key order kept (Python's json.loads keeps the order
// Postgres returns, and the pages print dicts in that order), Python-style number and string formatting.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"dixie/webassets"
)

// ---------------------------------------------------------------- shared helpers

// anObj is a JSON object with its keys in document order.
type anObj struct {
	Keys []string
	Vals map[string]any
}

func (m *anObj) Get(k string) any {
	if m == nil {
		return nil
	}
	return m.Vals[k]
}

func (m *anObj) Has(k string) bool {
	if m == nil {
		return false
	}
	_, ok := m.Vals[k]
	return ok
}

func (m *anObj) Len() int {
	if m == nil {
		return 0
	}
	return len(m.Keys)
}

// jparse decodes JSON keeping object key order: objects become *anObj, numbers json.Number.
func anJparse(b []byte) any {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	v, err := anJvalue(d)
	if err != nil {
		return nil
	}
	return v
}

func anJvalue(d *json.Decoder) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t := t.(type) {
	case json.Delim:
		switch t {
		case '{':
			m := &anObj{Vals: map[string]any{}}
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, err
				}
				k, _ := kt.(string)
				v, err := anJvalue(d)
				if err != nil {
					return nil, err
				}
				if _, dup := m.Vals[k]; !dup {
					m.Keys = append(m.Keys, k)
				}
				m.Vals[k] = v
			}
			_, err := d.Token()
			return m, err
		case '[':
			out := []any{}
			for d.More() {
				v, err := anJvalue(d)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			_, err := d.Token()
			return out, err
		}
	}
	return t, nil
}

func anJobj(v any) *anObj {
	m, _ := v.(*anObj)
	return m
}

func anJlist(v any) []any {
	l, _ := v.([]any)
	return l
}

// jf is a JSON value as a number (0 when missing or not a number; bools as 0/1 like Python).
func anJf(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

func anJi(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return int64(f)
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// jtruthy is Python's bool(v) for a decoded JSON value.
func anJtruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		return anJf(x) != 0
	case []any:
		return len(x) > 0
	case *anObj:
		return x.Len() > 0
	}
	return true
}

// pyStr is Python's str(v) for a decoded JSON value (None for null).
func anPyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return x.String()
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return anPyFloat(x)
	}
	return fmt.Sprint(v)
}

// pyFloat is Python's repr of a float.
func anPyFloat(f float64) string {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return map[bool]string{true: "inf", false: "nan"}[math.IsInf(f, 1)]
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if strings.ContainsAny(s, "e") {
		// Python switches to exponent notation at 1e16 and below 1e-4, with at least two exponent digits.
		if a := math.Abs(f); a >= 1e-4 && a < 1e16 {
			s = strconv.FormatFloat(f, 'f', -1, 64)
		} else {
			mant, exp, _ := strings.Cut(s, "e")
			sign := exp[:1]
			exp = strings.TrimLeft(exp[1:], "0")
			if len(exp) < 2 {
				exp = strings.Repeat("0", 2-len(exp)) + exp
			}
			return mant + "e" + sign + exp
		}
	}
	if !strings.ContainsAny(s, ".e") {
		s += ".0"
	}
	return s
}

// hs is the pages' _h(v): html-escaped str(v), "" for None.
func anHs(v any) string {
	if v == nil {
		return ""
	}
	return H(anPyStr(v))
}

// F formats like Python's f"{x:.<p>f}".
func anF(x float64, p int) string { return strconv.FormatFloat(x, 'f', p, 64) }

// cut is Python's s[:n] (code points, not bytes).
func anCut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// sp is Python's `x or ""` for a nullable text column.
func anSp(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// joinNonEmpty is ", ".join(x for x in xs if x).
func anJoinNonEmpty(sep string, xs ...string) string {
	var out []string
	for _, x := range xs {
		if x != "" {
			out = append(out, x)
		}
	}
	return strings.Join(out, sep)
}

// pyInt is a lenient int(request.query_params.get(k, def)): def when missing or not a number.
func anPyInt(r *http.Request, k string, def int) (int, bool) {
	q := r.URL.Query()
	if !q.Has(k) {
		return def, true
	}
	n, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(q.Get(k)), "_", ""))
	if err != nil {
		return def, false
	}
	return n, true
}

// pyShell writes a ported page exactly as the Python modules' shell() does: the skeleton around
// <title>, the shared style + page CSS, the topbar CSS, the app shell and <main>body</main>.
func (s *Server) anPyShell(w http.ResponseWriter, r *http.Request, title, here, active, css, body string) {
	tok := r.URL.Query().Get("t")
	page := "<title>" + H(title) + " · " + H(s.Title) + "</title><style>" + webassets.Get("style.css") + css + "</style>" +
		webassets.Get("topbar.html") + s.Nav(tok, here, active, "") + "<main>" + body + "</main>"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)))
}

// plain writes a Starlette PlainTextResponse.
func anPlain(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	w.Write([]byte(msg))
}

func anServerErr(w http.ResponseWriter, err error) {
	http.Error(w, "database error: "+err.Error(), http.StatusInternalServerError)
}

// pyDate is Python's strftime for the few formats the pages use ("%d %b %Y" and friends).
func anPyDate(t time.Time, layout string) string { return t.UTC().Format(layout) }

// ---------------------------------------------------------------- families: data

var famSources = []string{"Project Blue Book", "GEIPAN", "Documents and books", "NUFORC (self-reported)"}
var famSourceColor = map[string]string{"Project Blue Book": "#2a78d6", "GEIPAN": "#6250d6", "Documents and books": "#e87ba4",
	"NUFORC (self-reported)": "#b9b8b1"}
var famVerdicts = []string{"explained", "insufficient data", "unexplained", "not stated"}
var famVerdictColor = map[string]string{"explained": "#1baf7a", "insufficient data": "#eda100", "unexplained": "#eb6834",
	"not stated": "#d9d8d2"}

const famPageSize = 200

type famRun struct {
	ID                int64
	CreatedAt         time.Time
	Params, Notes     *anObj
	K                 int64
	NRows, NClustered int64
	Groups            map[int64]famGroup
	AssignedLater     int64
}

type famGroup struct {
	Idx               int64
	Name, Description string
	Size              int64
}

type famRow struct {
	ID, Idx                  int64
	Name, Description, Named string
	Size, NowSize            int64
	TopTerms                 []any
	Stats                    *anObj
	X, Y                     float64
	GroupIdx                 *int64
	Stability                *float64
	Kind                     string
}

// families is dixie.families.families: the latest run and its families, largest first.
func (s *Server) famFamilies(ctx context.Context) (*famRun, []famRow, error) {
	var run famRun
	var params, notes []byte
	err := s.Pool.QueryRow(ctx, `SELECT id, created_at, params, notes, k, n_rows, n_clustered
		FROM report_family_runs ORDER BY id DESC LIMIT 1`).Scan(&run.ID, &run.CreatedAt, &params, &notes, &run.K, &run.NRows, &run.NClustered)
	if err != nil {
		if err.Error() == "no rows in result set" {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	run.Params, run.Notes = anJobj(anJparse(params)), anJobj(anJparse(notes))
	rows, err := s.Pool.Query(ctx, "SELECT id, idx, name, description, named_by, size, top_terms, stats, x, y, group_idx, "+
		"stability, (SELECT count(*) FROM sighting_family sf WHERE sf.family_id = rf.id) AS now_size "+
		"FROM report_families rf WHERE run_id=$1 ORDER BY size DESC", run.ID)
	if err != nil {
		return nil, nil, err
	}
	var fams []famRow
	for rows.Next() {
		var f famRow
		var tt, st []byte
		var x, y *float32
		var stab *float32
		if err := rows.Scan(&f.ID, &f.Idx, &f.Name, &f.Description, &f.Named, &f.Size, &tt, &st, &x, &y, &f.GroupIdx,
			&stab, &f.NowSize); err != nil {
			rows.Close()
			return nil, nil, err
		}
		f.TopTerms, f.Stats = anJlist(anJparse(tt)), anJobj(anJparse(st))
		if f.Stats == nil {
			f.Stats = &anObj{Vals: map[string]any{}}
		}
		if x != nil {
			f.X = float64(*x)
		}
		if y != nil {
			f.Y = float64(*y)
		}
		if stab != nil {
			v := float64(*stab)
			f.Stability = &v
		}
		fams = append(fams, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	run.Groups = map[int64]famGroup{}
	grows, err := s.Pool.Query(ctx, "SELECT idx, name, description, size FROM report_family_groups WHERE run_id=$1", run.ID)
	if err != nil {
		return nil, nil, err
	}
	for grows.Next() {
		var g famGroup
		if err := grows.Scan(&g.Idx, &g.Name, &g.Description, &g.Size); err != nil {
			grows.Close()
			return nil, nil, err
		}
		run.Groups[g.Idx] = g
	}
	grows.Close()
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM sighting_family WHERE assigned_later").Scan(&run.AssignedLater); err != nil {
		return nil, nil, err
	}
	for i := range fams {
		if g := fams[i].GroupIdx; g != nil {
			fams[i].Kind = run.Groups[*g].Name
		}
	}
	return &run, fams, nil
}

type famMember struct {
	ID                          int64
	Date                        *string
	Year                        *int64
	Location, Country           *string
	Summary                     string
	Outcome, Explanation        *string
	DocumentID                  int64
	PageIdx                     *int64
	Coll                        string
	Distance, Typicality        float64
	Outlier, ResemblesExplained bool
	FamilyID                    int64
	Family                      string
}

// famMembers is dixie.families.members.
func (s *Server) famMembers(ctx context.Context, fam int64, flag string, limit, offset int) (int64, []famMember, error) {
	var cond []string
	var args []any
	if fam != 0 {
		args = append(args, fam)
		cond = append(cond, fmt.Sprintf("f.family_id = $%d", len(args)))
	}
	switch flag {
	case "outliers":
		cond = append(cond, "f.outlier")
	case "resembles":
		cond = append(cond, "f.resembles_explained")
	}
	where := strings.Join(cond, " AND ")
	if where == "" {
		where = "true"
	}
	order := map[string]string{"outliers": "f.distance DESC", "resembles": "rf.size DESC, f.distance"}[flag]
	if order == "" {
		order = "f.typicality DESC"
	}
	var total int64
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM sighting_family f WHERE "+where, args...).Scan(&total); err != nil {
		return 0, nil, err
	}
	q := fmt.Sprintf(`
SELECT s.id, s.date, s.year, s.location, s.country, s.summary, s.outcome, s.explanation, s.document_id,
       s.page_idx, coalesce(c.name, '(no collection)') AS coll, f.distance, f.typicality, f.outlier,
       f.resembles_explained, f.family_id, rf.name AS family
FROM sighting_family f JOIN sightings s ON s.id = f.sighting_id JOIN documents d ON d.id = s.document_id
LEFT JOIN collections c ON c.id = d.collection_id JOIN report_families rf ON rf.id = f.family_id
WHERE %s ORDER BY %s LIMIT %d OFFSET %d`, where, order, limit, offset)
	rows, err := s.Pool.Query(ctx, q, args...)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var out []famMember
	for rows.Next() {
		var m famMember
		var dist, typ float32
		if err := rows.Scan(&m.ID, &m.Date, &m.Year, &m.Location, &m.Country, &m.Summary, &m.Outcome, &m.Explanation,
			&m.DocumentID, &m.PageIdx, &m.Coll, &dist, &typ, &m.Outlier, &m.ResemblesExplained, &m.FamilyID, &m.Family); err != nil {
			return 0, nil, err
		}
		m.Distance, m.Typicality = float64(dist), float64(typ)
		out = append(out, m)
	}
	return total, out, rows.Err()
}

type famNeighbor struct {
	ID                                      int64
	Sim                                     float64
	Date                                    *string
	Year                                    *int64
	Location, Country, Outcome, Explanation *string
	Summary                                 *string
}

// famNeighbors is dixie.families.neighbors.
func (s *Server) famNeighbors(ctx context.Context, ids []int64) (map[int64][]famNeighbor, error) {
	out := map[int64][]famNeighbor{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx,
		"SELECT n.sighting_id, n.sim, s.id, s.date, s.year, s.location, s.country, s.outcome, s.explanation, "+
			"left(s.summary, 200) AS summary FROM sighting_family_neighbors n "+
			"JOIN sightings s ON s.id = n.neighbor_id WHERE n.sighting_id = ANY($1::int[]) ORDER BY n.sighting_id, n.rank", ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid int64
		var n famNeighbor
		var sim float32
		if err := rows.Scan(&sid, &sim, &n.ID, &n.Date, &n.Year, &n.Location, &n.Country, &n.Outcome, &n.Explanation, &n.Summary); err != nil {
			return nil, err
		}
		n.Sim = float64(sim)
		out[sid] = append(out[sid], n)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- the verdict vocabulary (dixie/web_trends.py)

var anOutcomeOrder = []string{"unresolved", "insufficient data", "resolved", "hoax", "under analysis"}

func anTrOutcomeNorm(v *string) string {
	s := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(anSp(v))), "_", " ")
	if s == "" {
		return ""
	}
	for _, o := range anOutcomeOrder {
		if strings.HasPrefix(s, o) {
			return o
		}
	}
	return s
}

func anTrVerdict(outcome string) string {
	switch outcome {
	case "resolved", "hoax":
		return "explained"
	case "insufficient data":
		return "insufficient data"
	case "unresolved":
		return "unexplained"
	}
	return "not stated"
}

var anExplanations = []struct {
	fam   string
	words []string
}{
	{"hoax", []string{"hoax", "fabricat", "con artist", "forgery", "fake", "prank", "nonauthentic"}},
	{"meteor / comet", []string{"meteor", "fireball", "bolide", "comet"}},
	{"balloon / lantern", []string{"balloon", "lantern"}},
	{"satellite / rocket / debris", []string{"satellite", "rocket", "missile", "launch", "re-entry", "reentry", "debris",
		"spacecraft", "starlink", "space station"}},
	{"star / planet / moon", []string{"star", "planet", "venus", "mars", "jupiter", "moon", "sirius", "astronomical"}},
	{"aircraft / drone", []string{"aircraft", "airplane", "plane", "jet", "helicopter", "drone", "b-29", "b-52", "blimp",
		"airship", "vapor trail", "contrail", "refuel"}},
	{"flares / searchlights", []string{"flare", "searchlight", "spotlight", "beacon"}},
	{"birds / animals", []string{"bird", "insect", "spider", "geese", "animal"}},
	{"reflection / optical / sensor", []string{"reflection", "mirage", "parhelia", "sun dog", "inversion", "optical",
		"artifact", "artefact", "lens", "glare", "sensor"}},
	{"atmospheric / natural light", []string{"lightning", "aurora", "marsh gas", "atmospheric", "cloud", "plasma",
		"zodiacal", "earthquake light", "st. elmo"}},
}

func anTrExplanationFamily(v *string) string {
	s := strings.ToLower(strings.TrimSpace(anSp(v)))
	switch s {
	case "", "none", "unknown", "n/a", "unexplained", "unidentified":
		return ""
	}
	for _, e := range anExplanations {
		for _, w := range e.words {
			if strings.Contains(s, w) {
				return e.fam
			}
		}
	}
	return "other"
}

// ---------------------------------------------------------------- families: rendering

func famStat(label, val, hue, sub, href string) string {
	tag, attr := "div", ""
	if href != "" {
		tag, attr = "a", ` href="`+H(href)+`"`
	}
	cls := "stat"
	if hue != "" {
		cls += " " + hue
	}
	out := `<` + tag + ` class="` + cls + `"` + attr + `><span class="lab">` + label + `</span><span class="val">` + val + `</span>`
	if sub != "" {
		out += `<span class="sub">` + sub + `</span>`
	}
	return out + "</" + tag + ">"
}

func famBar(counts *anObj, order []string, colors map[string]string, label string) string {
	var total float64
	for _, k := range order {
		total += anJf(counts.Get(k))
	}
	if total == 0 {
		return `<span class="k">—</span>`
	}
	var segs strings.Builder
	var text []string
	for _, k := range order {
		c := anJf(counts.Get(k))
		if c == 0 {
			continue
		}
		pc := 100 * c / total
		fmt.Fprintf(&segs, `<i style="width:%s%%;background:%s" title="%s: %s (%s%%)"></i>`, anF(pc, 2), colors[k], H(k),
			N(anJi(counts.Get(k))), anF(pc, 0))
		text = append(text, k+" "+anF(pc, 0)+"%")
	}
	return `<div class="bar" role="img" aria-label="` + H(label) + `: ` + H(strings.Join(text, ", ")) + `">` + segs.String() + `</div>`
}

func famLegend(order []string, colors map[string]string) string {
	var b strings.Builder
	b.WriteString(`<div class="legend">`)
	for _, k := range order {
		b.WriteString(`<span><b style="background:` + colors[k] + `"></b>` + H(k) + `</span>`)
	}
	return b.String() + "</div>"
}

func famReadable(t string) string {
	for _, p := range [][2]string{{"shape_", "shape: "}, {"part_", "part of day: "}, {"dur_", "duration: "},
		{"obj_", "objects: "}, {"sensor_", "sensor: "}} {
		if strings.HasPrefix(t, p[0]) {
			return p[1] + strings.ReplaceAll(t[len(p[0]):], "_", " ")
		}
	}
	return t
}

func famStab(v *float64) string {
	if v == nil {
		return ""
	}
	x := *v
	cls, word := "muted", "fairly firm"
	if x >= .6 {
		cls, word = "ok", "firm"
	} else if x < .35 {
		cls, word = "bad", "loose"
	}
	return `<span class="pill stab ` + cls + `">` + word + ` grouping ` + anF(100*x, 0) + `%</span>` +
		helpQ("When the grouping is re-run from other random starting points, "+anF(100*x, 0)+"% of this family comes back "+
			"together. Under 35% means a loose family: its edges are rough.")
}

func famChart(counts *anObj, keys []int, label func(int) string, width, height int, tick func(int) string) string {
	vals := make([]int64, len(keys))
	var top, total int64
	for i, k := range keys {
		vals[i] = anJi(counts.Get(strconv.Itoa(k)))
		if vals[i] > top {
			top = vals[i]
		}
		total += vals[i]
	}
	if top == 0 {
		top = 1
	}
	n := len(keys)
	if n < 1 {
		n = 1
	}
	bw := float64(width) / float64(n)
	var bars, ticks strings.Builder
	for i, k := range keys {
		v := vals[i]
		h := float64(int64(height-16)*v) / float64(top)
		fmt.Fprintf(&bars, `<rect x="%s" y="%s" width="%s" height="%s"><title>%s: %s</title></rect>`,
			anF(float64(i)*bw+.5, 1), anF(float64(height-14)-h, 1), anF(math.Max(1, bw-1), 1), anF(h, 1), H(label(k)), N(v))
		if tick != nil {
			if t := tick(k); t != "" {
				fmt.Fprintf(&ticks, `<text x="%s" y="%d" text-anchor="middle">%s</text>`, anF(float64(i)*bw+bw/2, 1), height-2, H(t))
			}
		}
	}
	return fmt.Sprintf(`<svg class="tl" viewBox="0 0 %d %d" role="img" aria-label="%s dated reports">`, width, height, N(total)) +
		bars.String() + ticks.String() + "</svg>"
}

var anMonthAbbr = []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}

// famTimelines is web_families.timelines_html.
func famTimelines(st *anObj) string {
	years := anJobj(st.Get("years"))
	months, hours := anJobj(st.Get("months")), anJobj(st.Get("hours"))
	if years.Len() == 0 && months.Len() == 0 && hours.Len() == 0 {
		return `<p class="k">No dated reports.</p>`
	}
	var out []string
	if years.Len() > 0 {
		y0, y1 := math.MaxInt, math.MinInt
		for _, k := range years.Keys {
			y, _ := strconv.Atoi(k)
			y0, y1 = min(y0, y), max(y1, y)
		}
		y0 = max(1940, y0)
		var ks []int
		for y := y0; y <= y1; y++ {
			ks = append(ks, y)
		}
		out = append(out, "<div class='wide'><h3 class='k'>By year</h3>"+famChart(years, ks, strconv.Itoa, 560, 90,
			func(k int) string {
				if k%10 == 0 {
					return strconv.Itoa(k)
				}
				return ""
			})+"</div>")
	}
	if months.Len() > 0 {
		ks := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
		out = append(out, "<div><h3 class='k'>By month</h3>"+famChart(months, ks, func(k int) string { return anMonthAbbr[k-1] },
			280, 90, func(k int) string { return anMonthAbbr[k-1][:1] })+"</div>")
	}
	if hours.Len() > 0 {
		ks := make([]int, 24)
		for i := range ks {
			ks[i] = i
		}
		out = append(out, "<div><h3 class='k'>By hour (local time as reported)</h3>"+famChart(hours, ks,
			func(k int) string { return fmt.Sprintf("%02d:00", k) }, 280, 90, func(k int) string {
				if k%6 == 0 {
					return strconv.Itoa(k)
				}
				return ""
			})+"</div>")
	}
	if td := anJlist(st.Get("top_dates")); len(td) > 0 {
		var parts []string
		for _, x := range td {
			p := anJlist(x)
			if len(p) >= 2 {
				parts = append(parts, anHs(p[0])+" ("+anPyStr(p[1])+")")
			}
		}
		out = append(out, `<p class="k wide">Busiest dates: `+strings.Join(parts, ", ")+"</p>")
	}
	if sig := anJlist(st.Get("signatures")); len(sig) > 0 {
		var b strings.Builder
		b.WriteString(`<div class="wide"><h3 class="k">Dates that hint at an ordinary cause (signs to check, never verdicts)</h3>`)
		for _, xv := range sig {
			x := anJobj(xv)
			notable := anJtruthy(x.Get("notable"))
			cls, bo, bc := "", "", ""
			if notable {
				cls, bo, bc = " notable", "<b>", "</b>"
			}
			fmt.Fprintf(&b, `<div class="sig%s">%s%s%% of its dated reports fall %s%s <span class="k">· all reports: %s%% · ×%s</span></div>`,
				cls, bo, anF(100*anJf(x.Get("share")), 0), anHs(x.Get("label")), bc, anF(100*anJf(x.Get("baseline")), 0), anF(anJf(x.Get("ratio")), 1))
		}
		out = append(out, b.String()+"</div>")
	}
	return `<div class="tls">` + strings.Join(out, "") + "</div>"
}

type famPages struct {
	t      string
	nbs    map[int64][]famNeighbor
	list   string // "outliers" or "resembles" on those lists: their own flag goes without saying
	noAlso bool   // no row has another flag: leave the column out
}

func (p *famPages) q(path string, kv ...string) string { return Q(p.t, path, kv...) }

func (p *famPages) views(on string) string {
	var b strings.Builder
	b.WriteString(`<nav class="seg" aria-label="Views">`)
	for _, v := range [][3]string{{"families", "/families", "Families"}, {"outliers", "/families/list/outliers", "Fit no family"},
		{"resembles", "/families/list/resembles", "Look explained"}} {
		cur := ""
		if on == v[0] {
			cur = " class=on aria-current=page"
		}
		b.WriteString(`<a href="` + H(p.q(v[1])) + `"` + cur + `>` + v[2] + `</a>`)
	}
	return b.String() + "</nav>"
}

func anI64s(p *int64) string {
	if p == nil {
		return ""
	}
	return strconv.FormatInt(*p, 10)
}

// when is `date or year or "undated"`.
func anWhen(date *string, year *int64) string {
	if d := anSp(date); d != "" {
		return d
	}
	if year != nil && *year != 0 {
		return strconv.FormatInt(*year, 10)
	}
	return "undated"
}

func (p *famPages) reportRows(rows []famMember, showFamily bool) string {
	also := func(flags string) string {
		if p.noAlso {
			return ""
		}
		return `<td class="sm-hide">` + flags + `</td>`
	}
	var b strings.Builder
	for _, r := range rows {
		v := anTrVerdict(anTrOutcomeNorm(r.Outcome))
		flags := ""
		if r.Outlier && p.list != "outliers" {
			flags += `<span class="pill warn" title="far from every family centre">fits no family</span> `
		}
		if r.ResemblesExplained && p.list != "resembles" {
			flags += `<span class="pill info" title="unexplained, but sits deep inside a family whose reports with a ` +
				`verdict are mostly explained: worth a look, not a verdict">looks explained</span>`
		}
		page := ""
		if r.DocumentID != 0 {
			page = ` · <a href="` + H(p.q(fmt.Sprintf("/doc/%d", r.DocumentID), "p", anI64s(r.PageIdx), "s", strconv.FormatInt(r.ID, 10))) + `">page</a>`
		}
		fam := ""
		if showFamily {
			fam = `<td class="sm-hide"><a href="` + H(p.q(fmt.Sprintf("/families/%d", r.FamilyID))) + `">` + H(r.Family) + `</a></td>`
		}
		place := H(anJoinNonEmpty(", ", anSp(r.Location), anSp(r.Country)))
		wh := H(anWhen(r.Date, r.Year))
		expl := ""
		if anSp(r.Explanation) != "" && v == "explained" {
			expl = " (" + H(*r.Explanation) + ")"
		}
		fl := ""
		if flags != "" {
			fl = "<span class=sm-only>" + flags + "</span>"
		}
		typ, typCell := "", ""
		if !showFamily {
			typ = ` · typical ` + anF(r.Typicality, 2)
			typCell = `<td class="n sm-hide">` + anF(r.Typicality, 2) + `</td>`
		}
		famSm := ""
		if showFamily {
			famSm = `<span class="sub sm-only" style="margin:0 0 3px">family: <a href="` + H(p.q(fmt.Sprintf("/families/%d", r.FamilyID))) +
				`">` + H(r.Family) + `</a></span>`
		}
		b.WriteString(`<tr><td class="n sm-hide">` + wh + `</td>` +
			`<td class="sm-hide">` + place + `<span class="sub">` + H(r.Coll) + `</span></td>` +
			fam + `<td class="summary"><span class="sub sm-only" style="margin:0 0 3px">` + wh + ` · ` + place + ` · ` +
			H(r.Coll) + typ + `</span>` + famSm + H(anCut(r.Summary, 320)) + `<span class="sub">` +
			`<a href="` + H(p.q("/atlas", "s", strconv.FormatInt(r.ID, 10))) + `">case card</a>` + page + ` · verdict: ` + H(v) +
			expl + `</span>` + fl + p.neighbors(r.ID) + `</td>` +
			also(flags) + typCell + `</tr>`)
	}
	return b.String()
}

func (p *famPages) neighbors(sid int64) string {
	lst := p.nbs[sid]
	if len(lst) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<div class="k" style="margin-top:4px">Most like these explained reports:</div><ul class="nb">`)
	for _, n := range lst {
		ex := anTrExplanationFamily(n.Explanation)
		if ex == "" {
			ex = anSp(n.Explanation)
		}
		if ex == "" {
			ex = anSp(n.Outcome)
		}
		// the Python page doesn't escape this href
		b.WriteString(`<li><a href="` + p.q("/atlas", "s", strconv.FormatInt(n.ID, 10)) + `">` + H(anWhen(n.Date, n.Year)) + ` · ` +
			H(anCut(anJoinNonEmpty(", ", anSp(n.Location), anSp(n.Country)), 50)) + `</a> ` +
			`<span class="k">` + anF(100*n.Sim, 0) + `% alike · explained as <b>` + H(ex) + `</b></span>` +
			`<div class="k">` + H(anCut(anSp(n.Summary), 160)) + `</div></li>`)
	}
	return b.String() + "</ul>"
}

func (p *famPages) table(rows []famMember, showFamily bool) string {
	head := "<thead><tr><th class='n sm-hide'>Date</th><th class='sm-hide'>Place · source</th>"
	if showFamily {
		head += "<th class='sm-hide'>Its family</th>"
	}
	p.noAlso = true
	for _, r := range rows {
		if (r.Outlier && p.list != "outliers") || (r.ResemblesExplained && p.list != "resembles") {
			p.noAlso = false
		}
	}
	head += "<th>Report</th>"
	if !p.noAlso {
		head += "<th class='sm-hide'>Also</th>"
	}
	if !showFamily {
		head += "<th class='n sm-hide'>Typical" + helpQ("1 means the report sits at the middle of the family (a textbook example); "+
			"0 means it is the furthest from the middle.") + "</th>"
	}
	head += "</tr></thead>"
	return "<div class='tblwrap'><table class='tbl'>" + head + "<tbody>" + p.reportRows(rows, showFamily) + "</tbody></table></div>"
}

func famPlural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// capFirst is nm[:1].upper() + nm[1:].
func anCapFirst(s string) string {
	for i, r := range s {
		_ = i
		return strings.ToUpper(string(r)) + s[len(string(r)):]
	}
	return s
}

// famKV is family_html's kv(): "k v (p%)" for the first n items in stored order.
func famKV(d *anObj, n int) string {
	if d == nil {
		return "—"
	}
	var tot float64
	for _, k := range d.Keys {
		tot += anJf(d.Get(k))
	}
	if tot == 0 {
		tot = 1
	}
	var parts []string
	for i, k := range d.Keys {
		if i >= n {
			break
		}
		v := d.Get(k)
		parts = append(parts, H(k)+" "+N(anJi(v))+" ("+anF(100*anJf(v)/tot, 0)+"%)")
	}
	if len(parts) == 0 {
		return "—"
	}
	return strings.Join(parts, ", ")
}

func (s *Server) famOneHTML(p *famPages, f famRow, total int64, rows []famMember, offset int, siblings []famRow) string {
	st := f.Stats
	var nav []string
	if offset > 0 {
		nav = append(nav, `<a class="btn ghost" href="`+H(p.q(fmt.Sprintf("/families/%d", f.ID), "o", strconv.Itoa(max(0, offset-famPageSize))))+`" title="The previous page: reports closer to the family's centre">← More typical</a>`)
	}
	if int64(offset+famPageSize) < total {
		nav = append(nav, `<a class="btn ghost" href="`+H(p.q(fmt.Sprintf("/families/%d", f.ID), "o", strconv.Itoa(offset+famPageSize)))+`" title="The next page: reports further from the family's centre">Less typical →</a>`)
	}
	kind := ""
	if f.Kind != "" {
		kind = `<p class="k" style="margin:0">One of the families of the broad kind <b>` + H(f.Kind) + "</b>"
		if len(siblings) > 0 {
			var sl []string
			for _, x := range siblings {
				sl = append(sl, `<a href="`+H(p.q(fmt.Sprintf("/families/%d", x.ID)))+`">`+H(x.Name)+`</a>`)
			}
			kind += " · other families of this kind: " + strings.Join(sl, " · ")
		}
		kind += "</p>"
	}
	mostly := ""
	if anJtruthy(st.Get("mostly_explained")) {
		mostly = " (mostly explained)"
	}
	share := anF(100*anJf(st.Get("explained_share")), 0)
	var tl []string
	for _, t := range f.TopTerms {
		tl = append(tl, "<code>"+H(famReadable(anPyStr(t)))+"</code>")
	}
	fid := strconv.FormatInt(f.ID, 10)
	sources, verdicts := anJobj(st.Get("sources")), anJobj(st.Get("verdicts"))
	body := `
<div class="phead"><div><h1>` + H(anCapFirst(f.Name)) + ` ` + famStab(f.Stability) + `</h1><p>` + H(f.Description) + `</p></div>
<span class="filters"><a class="btn" href="` + H(p.q("/atlas", "fam", fid)) + `" title="Open the atlas showing only this family's reports">All on the atlas</a>
<a class="btn ghost" href="` + H(p.q("/families")) + `" title="Back to the list of report families">All families</a></span></div>
<div class="statgrid">
` + famStat("Reports", N(f.Size), "g3", "named by "+H(f.Named), "") + `
` + famStat("With a verdict"+helpQ("Reports whose source said explained, unexplained or not enough data. Explained includes hoaxes."), N(anJi(st.Get("adjudicated"))), "g2", share+"% of those explained"+mostly, "") + `
` + famStat("Fit no family well"+helpQ("Reports far from this family's middle: unusual descriptions."), N(anJi(st.Get("n_outliers"))), "g1", "show them on the atlas", p.q("/atlas", "fam", fid, "fl", "outliers")) + `
` + famStat("Look explained"+helpQ("Unexplained reports near the middle of a mostly explained family."), N(anJi(st.Get("n_resembles"))), "g4", "show them on the atlas",
		p.q("/atlas", "fam", fid, "fl", "resembles")) + `
</div>
` + kind + `
<div class="card"><table class="fact">
<tr><th>Top terms</th><td class="terms">` + strings.Join(tl, " · ") + `</td></tr>
<tr><th>Sources</th><td>` + famBar(sources, famSources, famSourceColor, "sources") + `<div class="k">` + famKV(sources, 8) + `</div></td></tr>
<tr><th>Collections</th><td class="k">` + famKV(anJobj(st.Get("collections")), 8) + `</td></tr>
<tr><th>Verdicts</th><td>` + famBar(verdicts, famVerdicts, famVerdictColor, "verdicts") + `<div class="k">` + famKV(verdicts, 8) + ` ·
` + N(anJi(st.Get("adjudicated"))) + ` with a verdict, ` + share + `% of those explained` + mostly + `</div></td></tr>
<tr><th>Explanations given</th><td class="k">` + famKV(anJobj(st.Get("explanations")), 8) + `</td></tr>
<tr><th>Decades</th><td class="k">` + famKV(anJobj(st.Get("decades")), 20) + `</td></tr>
<tr><th>Countries</th><td class="k">` + famKV(anJobj(st.Get("countries")), 8) + `</td></tr>
</table></div>
<div class="card"><h2>When</h2>` + famTimelines(st) + `</div>
` + helpHowto(`<p>The reports in this family, the most typical first. “Typical” is 1 for the report at the
family's middle and falls to 0 for the one furthest away. The top reports show best what the family is about; the
bottom ones are its odd members.</p><p><i>Fit no family</i> marks a report that is far even from this, its nearest
family. <i>Looks explained</i> marks an unexplained report near the middle of a mostly explained family.</p>`) + `
<div class="filters"><b>Reports, most typical first</b><span class="k">` + N(int64(offset+1)) + `–` + N(min(total, int64(offset+famPageSize))) + ` of
` + N(total) + `. "Typical" is 1 at the family's centre and 0 at its edge.</span></div>
` + p.table(rows, false) + `<nav class="pager">` + strings.Join(nav, " ") + `</nav>`
	return body
}

func famListHTML(p *famPages, which string, total int64, rows []famMember, offset int) (string, string) {
	p.list = which
	title := map[string]string{"outliers": "Reports that fit no family well",
		"resembles": "Unexplained reports that look like explained ones"}[which]
	lead := map[string]string{"outliers": "Unusual descriptions, the most unusual first.",
		"resembles": "Unexplained reports that sit among reports that were explained."}[which]
	about := map[string]string{
		"outliers": helpAbout("families-outliers", "", `<p>Every report is placed in the family it is most like. Some are
still far from that family's middle: their description is unusual, or mixes things that rarely go together. This list
shows those reports, the furthest from their family first.</p>
<p>An unusual description is not evidence of anything by itself. It can be a rare event, a muddled report or a
translation problem. These are simply the reports where reading the source is most worthwhile.</p>
<p><b>How to read a row:</b> date, place and source; the family it was placed in (the nearest, even if not near);
the report's summary; and links to its case card and to the page it comes from.</p>`),
		"resembles": helpAbout("families-resembles", "", `<p>Each report here was left <b>unexplained</b> by its source.
But it sits near the middle of a family in which most reports with a verdict <b>were explained</b> (at least 60% of 30
or more). So it describes much the same thing as reports that turned out to be, say, balloons or planets.</p>
<p>That makes it worth a second look. It does not explain it. Under each report are the five explained reports most
like it, with how alike they are (100% means alike in every way the computer looks at) and the explanation given.</p>
<p>The <i>Resembles explained</i> page does a similar check a different way: a trained model scores how much each
report looks like explained ones.</p>`)}[which]
	var nav []string
	if offset > 0 {
		nav = append(nav, `<a class="btn ghost" href="`+H(p.q("/families/list/"+which, "o", strconv.Itoa(max(0, offset-famPageSize))))+`">← Previous</a>`)
	}
	if int64(offset+famPageSize) < total {
		nav = append(nav, `<a class="btn ghost" href="`+H(p.q("/families/list/"+which, "o", strconv.Itoa(offset+famPageSize)))+`">Next →</a>`)
	}
	pill := "info"
	if which == "outliers" {
		pill = "warn"
	}
	first := int64(0)
	if total > 0 {
		first = int64(offset + 1)
	}
	body := "<div class='phead'><div><h1>" + H(title) + "</h1><p>" + H(lead) + "</p></div>" + p.views(which) + "</div>" + about +
		"<div class='filters'><span class='pill " + pill + " dot'>" + N(total) + " reports</span>" +
		"<span class='k'>showing " + N(first) + "–" + N(min(total, int64(offset+famPageSize))) + "</span>" +
		"<a class='btn push' href='" + H(p.q("/atlas", "fam", "", "fl", which)) + "'>All on the atlas</a></div>" +
		p.table(rows, true) + "<nav class='pager'>" + strings.Join(nav, " ") + "</nav>"
	return title, body
}

// ---------------------------------------------------------------- families: routes

func (s *Server) registerFamilies() {
	s.Handle("/families", http.HandlerFunc(s.famIndex))
	s.Handle("/families/", http.HandlerFunc(s.famSub))
}

func (s *Server) famShell(w http.ResponseWriter, r *http.Request, title, body string) {
	s.anPyShell(w, r, title, "Report families", "families", webassets.Get("families.css")+helpCSS(), body+helpJS())
}

func (s *Server) famIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	run, fams, err := s.famFamilies(r.Context())
	if err != nil {
		anServerErr(w, err)
		return
	}
	var d famIndexData
	if run != nil {
		ctx := r.Context()
		if d.examples, err = s.famExamples(ctx, fams); err != nil {
			anServerErr(w, err)
			return
		}
		if d.bg, _, err = s.famCells(ctx, 0, 2); err != nil {
			anServerErr(w, err)
			return
		}
	}
	title, body := s.famIndexHTML(&famPages{t: r.URL.Query().Get("t")}, run, fams, d)
	s.famShell(w, r, title, s.anMarkers(r.Context(), r.URL.Query().Get("t"), "/families", body))
}

func (s *Server) famSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/families/")
	parts := strings.Split(rest, "/")
	if rest == "map" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		s.famMapManyJSON(w, r)
		return
	}
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || rest == "" || len(parts) > 2 || parts[len(parts)-1] == "" ||
		(len(parts) == 2 && parts[0] != "list" && parts[0] != "map") {
		s.notServed(w, r)
		return
	}
	ctx := r.Context()
	off, _ := anPyInt(r, "o", 0)
	off = max(0, off)
	p := &famPages{t: r.URL.Query().Get("t")}
	if len(parts) == 2 && parts[0] == "map" {
		fid, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || fid <= 0 {
			anPlain(w, http.StatusNotFound, "no such family")
			return
		}
		s.famMapJSON(w, r, fid)
		return
	}
	if len(parts) == 2 {
		which := parts[1]
		if which != "outliers" && which != "resembles" {
			anPlain(w, http.StatusNotFound, "no such list")
			return
		}
		total, rows, err := s.famMembers(ctx, 0, which, famPageSize, off)
		if err != nil {
			anServerErr(w, err)
			return
		}
		if which == "resembles" {
			var ids []int64
			for _, m := range rows {
				ids = append(ids, m.ID)
			}
			if p.nbs, err = s.famNeighbors(ctx, ids); err != nil {
				anServerErr(w, err)
				return
			}
		}
		title, body := famListHTML(p, which, total, rows, off)
		s.famShell(w, r, title, body)
		return
	}
	fid, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil {
		anPlain(w, http.StatusNotFound, "no such family")
		return
	}
	_, fams, err := s.famFamilies(ctx)
	if err != nil {
		anServerErr(w, err)
		return
	}
	var f *famRow
	for i := range fams {
		if fams[i].ID == fid {
			f = &fams[i]
			break
		}
	}
	if f == nil {
		anPlain(w, http.StatusNotFound, "no such family")
		return
	}
	total, rows, err := s.famMembers(ctx, fid, "", famPageSize, off)
	if err != nil {
		anServerErr(w, err)
		return
	}
	var ids []int64
	for _, m := range rows {
		if m.ResemblesExplained {
			ids = append(ids, m.ID)
		}
	}
	if p.nbs, err = s.famNeighbors(ctx, ids); err != nil {
		anServerErr(w, err)
		return
	}
	var sib []famRow
	for _, x := range fams {
		if x.ID != fid && anEqGroup(x.GroupIdx, f.GroupIdx) {
			sib = append(sib, x)
		}
	}
	s.famShell(w, r, f.Name, s.famOneHTML(p, *f, total, rows, off, sib))
}

func anEqGroup(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
