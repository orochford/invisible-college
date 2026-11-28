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
	"sort"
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
		webassets.Get("topbar.html") + Nav(tok, here, active, "", s.Title) + "<main>" + body + "</main>"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)))
}

// plain writes a Starlette PlainTextResponse.
func anPlain(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	w.Write([]byte(msg))
}

// toPython hands a request Go doesn't serve (a POST, a path shape the Python module doesn't route the same way)
// to the Python web UI.
func (s *Server) anToPython(w http.ResponseWriter, r *http.Request) {
	if s.proxy == nil {
		http.NotFound(w, r)
		return
	}
	s.proxy.ServeHTTP(w, r)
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
	cls, word := "muted", "fairly stable"
	if x >= .6 {
		cls, word = "ok", "robust"
	} else if x < .35 {
		cls, word = "bad", "unstable"
	}
	return `<span class="pill stab ` + cls + `" title="comes back ` + anF(100*x, 0) + `% the same when refitted with other random ` +
		`seeds (best overlap, averaged)">` + word + ` ` + anF(100*x, 0) + `%</span>`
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
		b.WriteString(`<div class="wide"><h3 class="k">Prosaic signatures (signs to check, never verdicts)</h3>`)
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
	t   string
	nbs map[int64][]famNeighbor
}

func (p *famPages) q(path string, kv ...string) string { return Q(p.t, path, kv...) }

func (p *famPages) views(on string) string {
	var b strings.Builder
	b.WriteString(`<nav class="seg" aria-label="Views">`)
	for _, v := range [][3]string{{"families", "/families", "Families"}, {"outliers", "/families/list/outliers", "Fit no family"},
		{"resembles", "/families/list/resembles", "Resemble explained"}} {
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
	var b strings.Builder
	for _, r := range rows {
		v := anTrVerdict(anTrOutcomeNorm(r.Outcome))
		flags := ""
		if r.Outlier {
			flags += `<span class="pill warn" title="far from every family centre">fits no family</span> `
		}
		if r.ResemblesExplained {
			flags += `<span class="pill info" title="unexplained, but sits deep inside a family whose adjudicated ` +
				`reports are mostly explained: worth a look, not a verdict">resembles explained</span>`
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
		b.WriteString(`<tr><td class="n sm-hide">` + wh + `</td>` +
			`<td class="sm-hide">` + place + `<span class="sub">` + H(r.Coll) + `</span></td>` +
			fam + `<td class="summary"><span class="sub sm-only" style="margin:0 0 3px">` + wh + ` · ` + place + ` · ` +
			H(r.Coll) + ` · typical ` + anF(r.Typicality, 2) + `</span>` + H(anCut(r.Summary, 320)) + `<span class="sub">` +
			`<a href="` + H(p.q("/atlas", "s", strconv.FormatInt(r.ID, 10))) + `">case card</a>` + page + ` · ` + H(v) +
			expl + `</span>` + fl + p.neighbors(r.ID) + `</td>` +
			`<td class="sm-hide">` + flags + `</td><td class="n sm-hide">` + anF(r.Typicality, 2) + `</td></tr>`)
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
		head += "<th class='sm-hide'>Family</th>"
	}
	head += "<th>Summary</th><th class='sm-hide'>Flags</th><th class='n sm-hide' title='1 = nearest the family's " +
		"centre'>Typical</th></tr></thead>"
	return "<div class='tblwrap'><table class='tbl'>" + head + "<tbody>" + p.reportRows(rows, showFamily) + "</tbody></table></div>"
}

func famMap(p *famPages, fams []famRow) string {
	if len(fams) == 0 {
		return ""
	}
	const W, Ht, M = 1100.0, 460.0, 40.0
	x0, x1, y0, y1 := fams[0].X, fams[0].X, fams[0].Y, fams[0].Y
	var big int64
	for _, f := range fams {
		x0, x1, y0, y1 = math.Min(x0, f.X), math.Max(x1, f.X), math.Min(y0, f.Y), math.Max(y1, f.Y)
		big = max(big, f.Size)
	}
	or1 := func(d float64) float64 {
		if d == 0 {
			return 1
		}
		return d
	}
	sx := func(v float64) float64 { return M + (v-x0)/or1(x1-x0)*(W-2*M) }
	sy := func(v float64) float64 { return M + (v-y0)/or1(y1-y0)*(Ht-2*M) }
	sorted := append([]famRow(nil), fams...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Size > sorted[j].Size })
	var dots, labels strings.Builder
	for _, f := range sorted {
		r := 5 + 26*math.Pow(float64(f.Size)/float64(big), .5)
		share := anJf(f.Stats.Get("explained_share"))
		adj := anJi(f.Stats.Get("adjudicated"))
		col := "#2a78d6"
		if adj >= 30 && share >= .6 {
			col = famVerdictColor["explained"]
		} else if adj >= 30 && share < .2 {
			col = famVerdictColor["unexplained"]
		}
		tip := fmt.Sprintf("%s: %s reports; %s with a verdict, %s%% of those explained", f.Name, N(f.Size), N(adj), anF(100*share, 0))
		fmt.Fprintf(&dots, `<a href="%s" aria-label="%s"><title>%s</title><circle cx="%s" cy="%s" r="%s" fill="%s" fill-opacity=".55" `+
			`stroke="var(--surface)" stroke-width="1.5"/></a>`, H(p.q(fmt.Sprintf("/families/%d", f.ID))), H(tip), H(tip),
			anF(sx(f.X), 1), anF(sy(f.Y), 1), anF(r, 1), col)
		if float64(f.Size) >= float64(big)*.25 || len(fams) <= 20 {
			fmt.Fprintf(&labels, `<text x="%s" y="%s" text-anchor="middle">%s</text>`, anF(sx(f.X), 1), anF(sy(f.Y)-r-3, 1), H(anCut(f.Name, 38)))
		}
	}
	return `<svg class="map" viewBox="0 0 1100 460" role="group" aria-label="Map of the report families">` + dots.String() + labels.String() + "</svg>"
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

func (s *Server) famIndexHTML(p *famPages, run *famRun, fams []famRow) (string, string) {
	head := "<div class='phead'><div><h1>Report families</h1><p>Reports grouped by what they describe, and the " +
		"reports that fit no group.</p></div>" + p.views("families") + "</div>"
	if run == nil {
		return "Report families", head + "<div class='card'>Not built yet. Run " +
			"<code>invisible-college families --rebuild</code> (a few minutes).</div>"
	}
	params, notes := run.Params, run.Notes
	sil := anJobj(notes.Get("silhouettes"))
	var nOut, nRes int64
	for _, f := range fams {
		nOut += anJi(f.Stats.Get("n_outliers"))
		nRes += anJi(f.Stats.Get("n_resembles"))
	}
	// the kinds, largest first (ties in ascending index: Python sorts a set of small ints)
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
		if !ok || gi.Name == "" {
			nm = fmt.Sprintf("kind %d", g+1)
		}
		nm = anCapFirst(nm)
		seen[strings.ToLower(nm)]++
		kname[g] = nm
		if c := seen[strings.ToLower(nm)]; c > 1 {
			kname[g] = fmt.Sprintf("%s (%d)", nm, c)
		}
	}
	var rows, chips strings.Builder
	for i, g := range order {
		var members []famRow
		for _, f := range fams {
			fg := int64(noGroup)
			if f.GroupIdx != nil {
				fg = *f.GroupIdx
			}
			if fg == g {
				members = append(members, f)
			}
		}
		gi, ok := run.Groups[g]
		hue := fmt.Sprintf("h%d", i%4+1)
		grouped := ok && nKinds > 0
		if grouped {
			nf := fmt.Sprintf("%d famil%s", len(members), famPlural(len(members), "y", "ies"))
			fmt.Fprintf(&chips, `<li><a class="%s" href="#kind-%d">%s <span>%s · %s reports</span></a></li>`, hue, g, H(kname[g]), nf, N(gi.Size))
			ds := ""
			if gi.Description != "" {
				ds = "<span class=ds>" + H(gi.Description) + "</span>"
			}
			fmt.Fprintf(&rows, `<tbody class="kgrp shut" id="kind-%d"><tr class="kind %s"><td colspan="6">`+
				`<button type="button" class="tog" aria-expanded="false" aria-controls="kind-%d">`+
				`<span class="nm">%s</span> <span class="k">· %s · %s reports</span></button>%s</td></tr>`,
				g, hue, g, H(kname[g]), nf, N(gi.Size), ds)
		}
		for _, f := range members {
			st := f.Stats
			terms := f.TopTerms
			if len(terms) > 8 {
				terms = terms[:8]
			}
			var notable []string
			for _, x := range anJlist(st.Get("signatures")) {
				if anJtruthy(anJobj(x).Get("notable")) {
					notable = append(notable, anPyStr(anJobj(x).Get("label")))
				}
			}
			var tl []string
			for _, t := range terms {
				tl = append(tl, "<code>"+H(famReadable(anPyStr(t)))+"</code>")
			}
			size := f.NowSize
			if size == 0 {
				size = f.Size
			}
			verdicts := anJobj(st.Get("verdicts"))
			if verdicts == nil {
				verdicts = &anObj{Vals: map[string]any{}}
			}
			rows.WriteString(`<tr><td><a href="` + H(p.q(fmt.Sprintf("/families/%d", f.ID))) + `"><b>` + H(f.Name) + `</b></a> ` + famStab(f.Stability))
			if len(notable) > 0 {
				rows.WriteString(` <span class="pill warn" title="` + H(strings.Join(notable, "; ")) + `">dates point to a known cause</span>`)
			}
			mostly := ""
			if anJtruthy(st.Get("mostly_explained")) {
				mostly = " · mostly explained"
			}
			rows.WriteString(`<div class="terms">` + strings.Join(tl, " · ") + `</div></td>` +
				`<td class="n" data-l="Reports">` + N(size) + `</td>` +
				`<td data-l="Sources">` + famBar(anJobj(st.Get("sources")), famSources, famSourceColor, "sources") + `</td>` +
				`<td data-l="Verdicts">` + famBar(verdicts, famVerdicts, famVerdictColor, "verdicts") + `<div class="k">` + N(anJi(st.Get("adjudicated"))) +
				` with a verdict` + mostly + `</div></td>` +
				`<td class="n" data-l="Fit no family">` + N(anJi(st.Get("n_outliers"))) + `</td>` +
				`<td class="n" data-l="Resemble explained">` + N(anJi(st.Get("n_resembles"))) + `</td></tr>`)
		}
		if grouped {
			rows.WriteString("</tbody>")
		}
	}
	nfam := fmt.Sprintf("%d report famil%s", len(fams), famPlural(len(fams), "y", "ies"))
	heading := nfam
	if nKinds > 0 {
		heading = fmt.Sprintf("%s, grouped under %d broad kinds of report", nfam, nKinds)
	}
	_ = heading
	atlasRes, atlasOut := H(p.q("/atlas", "fam", "", "fl", "resembles")), H(p.q("/atlas", "fam", "", "fl", "outliers"))
	stats := `<div class="statgrid">` +
		famStat("Report families", N(int64(len(fams))), "g3", "built "+anPyDate(run.CreatedAt, "02 Jan 2006"), "#families")
	if nKinds > 0 {
		stats += famStat("Broad kinds of report", strconv.Itoa(nKinds), "g2", "similar families gathered", "#families")
	}
	stats += famStat("Reports placed", N(run.NClustered), "g1", "of "+N(run.NRows), "") +
		famStat("Resemble explained ones", N(nRes), "g4", "unexplained, deep in explained families", p.q("/families/list/resembles")) +
		famStat("Fit no family well", N(nOut), "g4", "the unusual descriptions", p.q("/families/list/outliers")) +
		"</div>"
	chipsFilter, kindsBtns := "", ""
	if chips.Len() > 0 {
		chipsFilter = `<div class="filters"><ul class="kinds" aria-label="Jump to a kind">` + chips.String() + `</ul></div>`
	}
	if nKinds > 0 {
		kindsBtns = `<span class="seg push" role="group" aria-label="Kinds"><button type="button" id="k-open">Open all kinds</button><button type="button" id="k-shut">Close all</button></span>`
	}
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
		silTxt = "(silhouette " + strings.Join(parts, ", ") + ")"
	}
	kcb := ""
	if v := params.Get("k_chosen_by"); anJtruthy(v) {
		kcb = H(anPyStr(v))
	}
	body := `
` + head + `
` + stats + `
<div class="card"><h2>Two lists to review</h2>
<p class="k" style="margin:0 0 8px">Both are prompts for a closer look, never verdicts.
` + N(run.NRows-run.NClustered) + ` reports describe too little to place, including every Project Blue Book row: its
index holds only case number, place and verdict.</p>
<div class="tblwrap"><table class="tbl"><tbody>
<tr><td><a href="` + H(p.q("/families/list/resembles")) + `"><b>` + N(nRes) + ` unexplained reports resemble explained
ones</b></a><span class="sub">they sit nearer the centre of a family than half its members, in a family where at least 60%
of 30+ reports with a verdict were explained</span></td><td class="n"><a class="btn ghost" href="` + atlasRes + `">On the atlas</a></td></tr>
<tr><td><a href="` + H(p.q("/families/list/outliers")) + `"><b>` + N(nOut) + ` reports fit no family well</b></a><span class="sub">further
from their family's centre than its median distance plus three median deviations: the unusual descriptions</span></td>
<td class="n"><a class="btn ghost" href="` + atlasOut + `">On the atlas</a></td></tr></tbody></table></div></div>
<div class="card"><h2>Map of the families</h2>
<p class="k" style="margin:0 0 6px">Families placed by how similar their centres are (first two principal axes);
circle area is the number of reports. <b style="color:` + famVerdictColor["explained"] + `">Green</b>: mostly explained (60%+ of
30+ reports with a verdict); <b style="color:` + famVerdictColor["unexplained"] + `">orange</b>: under 20% explained;
<b style="color:#2a78d6">blue</b>: neither, or too few verdicts. Select a circle to open the family.</p>` + famMap(p, fams) + `</div>
<div class="phead" id="families" style="margin-top:6px"><div><h1 style="font-size:18px">` + H(heading) + `</h1>
<p>Each family is named by the model from its top terms and most typical reports.</p></div></div>
` + chipsFilter + `
<div class="filters">` + famLegend(famSources, famSourceColor) + famLegend(famVerdicts, famVerdictColor) + `
` + kindsBtns + `</div>
<div class="tblwrap"><table class="tbl fams"><thead><tr class="hd"><th>Family · top terms</th><th class="n">Reports</th>
<th>Sources</th><th>Verdicts</th><th class="n">Fit no family</th><th class="n">Resemble explained</th></tr></thead>` + rows.String() + `</table></div>
` + webassets.Get("families_kinds.js.html") + `
<details class="how card"><summary>How this works</summary>
<p>Reports are grouped by what they describe: the words of each summary, plus its shape, part of day,
duration, number of objects and sensors. Outcomes and explanations are left out of the grouping on purpose, so a
family says what was seen, not how it was judged. Similar families are gathered into broad kinds of report (named
by the model from their families' names). Reports added since the build are placed into these families without
refitting (` + N(run.AssignedLater) + ` so far; the counts include them). Stability: how much of a family comes
back when the clustering is refitted with other random seeds.</p>
<p>` + anHs(params.Get("method")) + `. k = ` + strconv.FormatInt(run.K, 10) + ` ` + kcb + `
` + silTxt + `;
seed ` + anPyStr(params.Get("seed")) + `. Low silhouettes are normal for short free-text descriptions: families overlap, and
the boundaries are soft.</p>
<p>The centres were fitted on ` + N(anJi(notes.Get("fit_rows"))) + ` reports: every non-NUFORC report plus a random
` + N(anJi(notes.Get("nuforc_in_fit"))) + ` of NUFORC's self-reports, so the 96,000 NUFORC rows don't set every centre;
then every describable report was assigned to its nearest centre. GEIPAN's French summaries are mapped onto English
terms with a fixed lexicon (words outside it are dropped), and their sentences giving GEIPAN's classification are
removed first. Kept out of the features: ` + anHs(params.Get("kept_out")) + `. Names are written by the model from each
family's top terms and ten most typical reports and say only what the reports describe; a family the model
couldn't name shows its top terms instead, marked as such.</p>
<p>Reports with fewer than ` + anPyStr(params.Get("min_tokens")) + ` descriptive words aren't placed. Rebuild with
<code>invisible-college families --rebuild</code> (k with <code>--k</code>).</p></details>`
	return "Report families", body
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
		nav = append(nav, `<a class="btn ghost" href="`+H(p.q(fmt.Sprintf("/families/%d", f.ID), "o", strconv.Itoa(max(0, offset-famPageSize))))+`">← More typical</a>`)
	}
	if int64(offset+famPageSize) < total {
		nav = append(nav, `<a class="btn ghost" href="`+H(p.q(fmt.Sprintf("/families/%d", f.ID), "o", strconv.Itoa(offset+famPageSize)))+`">Less typical →</a>`)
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
<div class="phead"><div><h1>` + H(f.Name) + ` ` + famStab(f.Stability) + `</h1><p>` + H(f.Description) + `</p></div>
<span class="filters"><a class="btn" href="` + H(p.q("/atlas", "fam", fid)) + `">All on the atlas</a>
<a class="btn ghost" href="` + H(p.q("/families")) + `">All families</a></span></div>
<div class="statgrid">
` + famStat("Reports", N(f.Size), "g3", "named by "+H(f.Named), "") + `
` + famStat("With a verdict", N(anJi(st.Get("adjudicated"))), "g2", share+"% of those explained"+mostly, "") + `
` + famStat("Fit no family", N(anJi(st.Get("n_outliers"))), "g4", "show them on the atlas", p.q("/atlas", "fam", fid, "fl", "outliers")) + `
` + famStat("Resemble explained reports", N(anJi(st.Get("n_resembles"))), "g4", "show them on the atlas",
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
<div class="filters"><b>Reports, most typical first</b><span class="k">` + N(int64(offset+1)) + `–` + N(min(total, int64(offset+famPageSize))) + ` of
` + N(total) + `. "Typical" is 1 at the family's centre and 0 at its edge.</span></div>
` + p.table(rows, false) + `<nav class="pager">` + strings.Join(nav, " ") + `</nav>`
	return body
}

func famListHTML(p *famPages, which string, total int64, rows []famMember, offset int) (string, string) {
	title := map[string]string{"outliers": "Reports that fit no family well",
		"resembles": "Unexplained reports that resemble explained ones"}[which]
	lead := map[string]string{"outliers": "Furthest from their family's centre first. An unusual description is not evidence of " +
		"anything by itself; it is where reading the source is most worthwhile.",
		"resembles": "Each was left unexplained by its source, but sits deep inside a family whose adjudicated " +
			"reports are mostly explained. That makes it worth a second look; it does not explain it."}[which]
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
	body := "<div class='phead'><div><h1>" + H(title) + "</h1><p>" + H(lead) + "</p></div>" + p.views(which) + "</div>" +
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
	s.anPyShell(w, r, title, "Report families", "families", webassets.Get("families.css"), body)
}

func (s *Server) famIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.anToPython(w, r)
		return
	}
	run, fams, err := s.famFamilies(r.Context())
	if err != nil {
		anServerErr(w, err)
		return
	}
	title, body := s.famIndexHTML(&famPages{t: r.URL.Query().Get("t")}, run, fams)
	s.famShell(w, r, title, body)
}

func (s *Server) famSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/families/")
	parts := strings.Split(rest, "/")
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || rest == "" || len(parts) > 2 || parts[len(parts)-1] == "" ||
		(len(parts) == 2 && parts[0] != "list") {
		s.anToPython(w, r)
		return
	}
	ctx := r.Context()
	off, _ := anPyInt(r, "o", 0)
	off = max(0, off)
	p := &famPages{t: r.URL.Query().Get("t")}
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
