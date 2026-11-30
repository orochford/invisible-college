package clijobs

// dixie dossier and job dossier.build (dixie/dossier.py): resolve the incident, gather its reports, have the model
// write the summary and open questions, check every summary sentence against the reports it cites (the source
// checker's text matcher, internal/sourcecheck), render and keep the dossier (files in <workspace>/dossiers and a
// library document in the "Dossiers" collection).

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"dixie/internal/dossierchat"
	"dixie/internal/extract"
	"dixie/internal/jobs"
	"dixie/internal/sourcecheck"
)

func init() {
	register(&Command{
		Name: "dossier",
		Opts: []Opt{Str("--model", "small")},
		Pos:  []Pos{{Dest: "incident", Rest: true}},
		Run:  runDossier,
	})
}

const (
	dosMaxReports = 120
	dosMaxPrompt  = 40
	dosCollection = "Dossiers"
	dosCaveat     = "These are coincidences in time and place, computed for every report the same way. A bright planet up, " +
		"a balloon launch nearby or an overcast sky is context, not an explanation."
)

var dosMonthNames = []string{"january", "february", "march", "april", "may", "june", "july", "august", "september", "october",
	"november", "december"}

// ---------------------------------------------------------------- gathering

const dosReportSQL = `
SELECT s.*, d.title AS doc_title, d.author AS doc_author, d.published AS doc_published, d.url AS doc_url,
       c.name AS collection, p.label AS page_label, k.summary AS sky, k.data AS sky_data,
       (SELECT min(es.event_id) FROM event_sightings es WHERE es.sighting_id=s.id) AS event_id
FROM sightings s JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id
LEFT JOIN doc_pages p ON p.document_id=s.document_id AND p.idx=s.page_idx
LEFT JOIN sky_checks k ON k.sighting_id=s.id
WHERE s.id = ANY($1::int[]) AND s.review IS DISTINCT FROM 'dropped'
ORDER BY s.date NULLS LAST, d.published NULLS LAST, s.id`

type dosPageKey struct{ doc, page int64 }

type dosData struct {
	subject   *dsSubject
	entityID  int64 // 0: none
	reports   []map[string]any
	people    []map[string]any
	disagree  []dosDisagreement
	pages     map[dosPageKey]string
	truncated bool
}

type dosValue struct {
	value   string
	reports []int
}

type dosDisagreement struct {
	what   string
	values []dosValue
}

func dosRS(r map[string]any, k string) string {
	if s, ok := r[k].(string); ok {
		return s
	}
	return ""
}

func dosRI(r map[string]any, k string) int64 {
	v, _ := r[k].(int64)
	return v
}

// dosSourceKind is dossier.source_kind.
func dosSourceKind(r map[string]any) string {
	switch dosRS(r, "model") {
	case "catalog: bluebook":
		return "Project Blue Book"
	case "geipan csv":
		return "GEIPAN"
	case "catalog: nuforc":
		return "NUFORC (self-reported)"
	}
	return "book or document"
}

var dosAFVerdictRe = pyre(`Air Force verdict: "([^"]+)"\s*\(([^)]*)\)`)

// dosVerdictOf is dossier.verdict_of: (verdict as recorded, how it was obtained).
func dosVerdictOf(r map[string]any) (string, string) {
	switch kind := dosSourceKind(r); {
	case kind == "Project Blue Book":
		if m := dosAFVerdictRe.FindStringSubmatch(dosRS(r, "summary")); m != nil {
			return m[1], m[2]
		}
		return "not read yet", "the case's record card hasn't been read"
	case kind == "GEIPAN":
		grade := orQ(r["source_class"], "?")
		v := "class " + grade
		if pyTruthy(r["explanation"]) {
			v += ": " + pyStr(r["explanation"])
		}
		return v, "GEIPAN case base grade"
	case strings.HasPrefix(kind, "NUFORC"):
		return "none", "NUFORC doesn't adjudicate reports"
	}
	v := orQ(r["outcome"], "not stated")
	if pyTruthy(r["explanation"]) {
		v += " (" + pyStr(r["explanation"]) + ")"
	}
	if pyTruthy(r["quote_located"]) {
		return v, "as the document states it (extracted by the model, quote located on the page)"
	}
	return v, "as the document states it (extracted by the model)"
}

// dosQuotePlus is urllib.parse.quote_plus.
func dosQuotePlus(s string) string {
	const safe = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.-~"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ':
			b.WriteByte('+')
		case c < utf8.RuneSelf && strings.IndexByte(safe, c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// dosDocLink is dossier.doc_link.
func dosDocLink(r map[string]any) string {
	var q []string
	if r["page_idx"] != nil {
		q = append(q, "p="+dosQuotePlus(pyStr(r["page_idx"])))
	}
	if pyTruthy(r["quote"]) {
		q = append(q, "q="+dosQuotePlus(Trunc(strings.Join(PyFields(dosRS(r, "quote")), " "), 160)))
	}
	out := fmt.Sprintf("/doc/%d", dosRI(r, "document_id"))
	if len(q) > 0 {
		out += "?" + strings.Join(q, "&")
	}
	return out
}

func dosRF(r map[string]any, k string) (float64, bool) {
	switch x := r[k].(type) {
	case PyFloat:
		return float64(x), true
	case float64:
		return x, true
	case int64:
		return float64(x), true
	}
	return 0, false
}

func dosKm(la1, lo1, la2, lo2 float64) float64 {
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	a1, o1, a2, o2 := rad(la1), rad(lo1), rad(la2), rad(lo2)
	h := math.Pow(math.Sin((a2-a1)/2), 2) + math.Cos(a1)*math.Cos(a2)*math.Pow(math.Sin((o2-o1)/2), 2)
	return 6371 * 2 * math.Asin(math.Min(1, math.Sqrt(h)))
}

// dosGroupOrder is a dict of value -> report numbers in insertion order.
type dosGroupOrder struct {
	keys []string
	ns   map[string][]int
}

func (g *dosGroupOrder) add(k string, n int) {
	if g.ns == nil {
		g.ns = map[string][]int{}
	}
	if _, ok := g.ns[k]; !ok {
		g.keys = append(g.keys, k)
	}
	g.ns[k] = append(g.ns[k], n)
}

func (g *dosGroupOrder) values() []dosValue {
	var out []dosValue
	for _, k := range g.keys {
		out = append(out, dosValue{k, g.ns[k]})
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].reports) > len(out[j].reports) })
	return out
}

// dosCommaF0 is f"{d:,.0f}".
func dosCommaF0(d float64) string {
	s := strconv.FormatFloat(d, 'f', 0, 64)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// dosDisagreements is dossier.disagreements.
func dosDisagreements(reports []map[string]any) []dosDisagreement {
	var out []dosDisagreement
	keyFns := []struct {
		what string
		key  func(r map[string]any) any
	}{
		{"full date", func(r map[string]any) any {
			if d := dosRS(r, "date"); d != "" && utf8.RuneCountInString(d) == 10 {
				return d
			}
			return nil
		}},
		{"year", func(r map[string]any) any { return r["year"] }},
		{"number of objects", func(r map[string]any) any { return r["object_count"] }},
		{"country", func(r map[string]any) any { return r["country"] }},
	}
	for _, kf := range keyFns {
		var g dosGroupOrder
		for _, r := range reports {
			if v := kf.key(r); pyTruthy(v) {
				g.add(pyStr(v), int(dosRI(r, "n")))
			}
		}
		if len(g.keys) > 1 {
			out = append(out, dosDisagreement{kf.what, g.values()})
		}
	}
	type placed struct {
		r        map[string]any
		lat, lon float64
	}
	var ps []placed
	for _, r := range reports {
		la, ok1 := dosRF(r, "lat")
		lo, ok2 := dosRF(r, "lon")
		if ok1 && ok2 && r["lat"] != nil && r["lon"] != nil {
			if gp := dosRS(r, "geo_precision"); gp != "country" && gp != "region" {
				ps = append(ps, placed{r, la, lo})
			}
		}
	}
	if len(ps) >= 2 {
		lats, lons := make([]float64, len(ps)), make([]float64, len(ps))
		for i, p := range ps {
			lats[i], lons[i] = p.lat, p.lon
		}
		sort.Float64s(lats)
		sort.Float64s(lons)
		mlat, mlon := lats[len(ps)/2], lons[len(ps)/2]
		type far struct {
			r map[string]any
			d float64
		}
		var fs []far
		for _, p := range ps {
			if d := dosKm(p.lat, p.lon, mlat, mlon); d > 50 {
				fs = append(fs, far{p.r, d})
			}
		}
		if len(fs) > 0 {
			sort.SliceStable(fs, func(i, j int) bool { return fs[i].d > fs[j].d })
			if len(fs) > 12 {
				fs = fs[:12]
			}
			var vals []dosValue
			for _, f := range fs {
				where := f.r["location"]
				if !pyTruthy(where) {
					where = f.r["geo_label"]
				}
				vals = append(vals, dosValue{pyStr(where) + ": " + dosCommaF0(f.d) + " km", []int{int(dosRI(f.r, "n"))}})
			}
			out = append(out, dosDisagreement{"place (more than 50 km from the middle of the reports)", vals})
		}
	}
	var g dosGroupOrder
	for _, r := range reports {
		v, _ := dosVerdictOf(r)
		if dosSourceKind(r) != "NUFORC (self-reported)" && v != "not stated" && v != "not read yet" {
			g.add(v, int(dosRI(r, "n")))
		}
	}
	if len(g.keys) > 1 {
		out = append(out, dosDisagreement{"verdict", g.values()})
	}
	return out
}

func (e *Env) dosPeople(ctx context.Context, reports []map[string]any) ([]map[string]any, error) {
	seen := map[dosPageKey]bool{}
	var docs, pages []int64
	for _, r := range reports {
		if r["page_idx"] == nil {
			continue
		}
		k := dosPageKey{dosRI(r, "document_id"), dosRI(r, "page_idx")}
		if !seen[k] {
			seen[k] = true
			docs, pages = append(docs, k.doc), append(pages, k.page)
		}
	}
	if len(docs) == 0 {
		return nil, nil
	}
	return queryDicts(ctx, e.Pool, `WITH pg AS (SELECT * FROM unnest($1::int[], $2::int[]) AS t(d, p)),
		hits AS (SELECT x.eid, v.document_id d, v.page_idx p, r.rel, r.src_id, r.dst_id FROM evidence v
		JOIN pg ON pg.d=v.document_id AND pg.p=v.page_idx LEFT JOIN relations r ON r.id=v.relation_id
		CROSS JOIN LATERAL unnest(CASE WHEN v.entity_id IS NOT NULL THEN ARRAY[v.entity_id]
		ELSE ARRAY[r.src_id, r.dst_id] END) AS x(eid))
		SELECT e.id, e.name, e.type, count(DISTINCT (h.d, h.p)) AS pages,
		(array_agg(DISTINCT h.rel) FILTER (WHERE h.rel IS NOT NULL))[1:4] AS rels
		FROM hits h JOIN entities e ON e.id=h.eid WHERE e.type IN ('person','org','program')
		GROUP BY e.id, e.name, e.type ORDER BY pages DESC, e.name LIMIT $3`, docs, pages, 30)
}

func (e *Env) dosGather(ctx context.Context, subj *dsSubject) (*dosData, error) {
	rows, err := queryDicts(ctx, e.Pool, dosReportSQL, subj.sightings)
	if err != nil {
		return nil, err
	}
	if len(rows) > dosMaxReports {
		rows = rows[:dosMaxReports]
	}
	for i, r := range rows {
		r["n"] = int64(i + 1)
		if s, ok := r["sky_data"].(string); ok {
			if v, err := pyLoads(s); err == nil {
				r["sky_data"] = v
			}
		}
	}
	who, err := e.dosPeople(ctx, rows)
	if err != nil {
		return nil, err
	}
	pages := map[dosPageKey]string{}
	for _, r := range rows {
		if r["page_idx"] == nil {
			continue
		}
		k := dosPageKey{dosRI(r, "document_id"), dosRI(r, "page_idx")}
		if _, ok := pages[k]; ok {
			continue
		}
		var t *string
		e.Pool.QueryRow(ctx, "SELECT text FROM doc_pages WHERE document_id=$1 AND idx=$2", k.doc, k.page).Scan(&t)
		pages[k] = scDerefS(t)
	}
	return &dosData{subject: subj, reports: rows, people: who, disagree: dosDisagreements(rows), pages: pages,
		truncated: len(subj.sightings) > dosMaxReports}, nil
}

func scDerefS(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ---------------------------------------------------------------- writing

const dosPrompt = `You are writing the summary of a case dossier about one UAP incident for a careful researcher.
Below are the numbered reports the library holds about it (from books, government documents and case catalogues).
Write:
1. "summary": 4 to 8 short sentences on what was reported, by whom, when and where, and how sources judged it.
   Every sentence must end with the report number(s) it rests on, like [3] or [2, 5]. Use only facts written in
   the cited reports, with the same names, numbers and dates. Where reports disagree, say so neutrally and cite
   both. No speculation, no outside knowledge, no adjectives such as "famous" or "compelling".
2. "questions": 3 to 6 open questions a researcher could pursue, each with what would settle it (a document,
   a measurement, a witness to find). These are suggestions; do not state new facts in them.

Reports:
{reports}

Reply with JSON only: {"summary": ["sentence [1]", ...], "questions": ["question — what would settle it", ...]}`

func dosReportLine(r map[string]any) string {
	v, _ := dosVerdictOf(r)
	first := fmt.Sprintf("[%d] %s: %s", dosRI(r, "n"), dosSourceKind(r), pyStr(r["doc_title"]))
	if pyTruthy(r["doc_author"]) {
		first += " by " + pyStr(r["doc_author"])
	}
	date := "date " + orQ(r["date"], "not given")
	if pyTruthy(r["time_of_day"]) {
		date += ", time " + pyStr(r["time_of_day"])
	}
	place := "place " + orQ(r["location"], "?")
	if pyTruthy(r["country"]) {
		place += ", " + pyStr(r["country"])
	}
	opt := func(label, k string) string {
		if pyTruthy(r[k]) {
			return label + jStr(r[k])
		}
		return ""
	}
	bits := []string{first, date, place, opt("witnesses: ", "witnesses"), opt("objects: ", "object_count"), opt("shape: ", "shape"),
		opt("duration: ", "duration"), "verdict: " + v, "summary: " + Trunc(strings.Join(PyFields(dosRS(r, "summary")), " "), 500)}
	if pyTruthy(r["quote"]) {
		bits = append(bits, `quote: "`+Trunc(strings.Join(PyFields(dosRS(r, "quote")), " "), 300)+`"`)
	}
	var keep []string
	for _, b := range bits {
		if b != "" {
			keep = append(keep, b)
		}
	}
	return strings.Join(keep, "\n   ")
}

type dosWritten struct{ summary, questions []string }

func (e *Env) dosWrite(ctx context.Context, data *dosData, model string) (dosWritten, error) {
	reports := data.reports
	if len(reports) > dosMaxPrompt {
		reports = reports[:dosMaxPrompt]
	}
	if len(reports) == 0 {
		return dosWritten{}, nil
	}
	ref, err := e.resolve(ctx, model)
	if err != nil {
		return dosWritten{}, err
	}
	var lines []string
	for _, r := range reports {
		lines = append(lines, dosReportLine(r))
	}
	prompt := strings.Replace(dosPrompt, "{reports}", strings.Join(lines, "\n\n"), 1)
	raw, err := retry(ctx, 3, 10, func() (string, error) {
		return e.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 12000, Kind: "dossier"})
	})
	if err != nil {
		return dosWritten{}, err
	}
	if PyStrip(raw) == "" {
		return dosWritten{}, &PyError{"RuntimeError", "the model returned no text for the dossier summary"}
	}
	ans, err := jsonObject(raw)
	if err != nil {
		return dosWritten{}, err
	}
	strs := func(k string) []string {
		var out []string
		v, _ := ans.get(k)
		l, _ := v.([]any)
		if !jTruthy(v) {
			return nil
		}
		for _, x := range l {
			if s := PyStrip(jStr(x)); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return dosWritten{strs("summary"), strs("questions")}, nil
}

// ---------------------------------------------------------------- checking

var (
	dosCiteMarksRe = pyre(`\[([\d,\s]+)\]`)
	dosDigitsRe    = pyre(`\d+`)
	dosCiteSubRe   = pyre(`\[[\d,\s]+\]`)
	dosNumsRe      = pyre(`\d[\d,.:]*\d|\d`)
	dosPossRe      = pyre(`([\w])['’]s`)
	dosCapRe       = pyre(`[A-ZÀ-Þ][\w'’-]{2,}`)
)

var dosCommon = map[string]bool{"The": true, "This": true, "That": true, "These": true, "Those": true, "Both": true, "Air": true,
	"Force": true, "Project": true, "Report": true, "Reports": true, "Sources": true, "Some": true, "Several": true,
	"According": true, "Officer": true, "Police": true, "One": true, "Two": true, "Three": true, "Its": true, "Their": true,
	"His": true, "Her": true, "They": true, "While": true, "Although": true, "However": true, "Other": true, "Another": true}

func dosIsWordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// dosSpecifics is dossier.specifics: the numbers and the capitalised words not opening the sentence.
func dosSpecifics(sentence string) []string {
	body := dosCiteSubRe.ReplaceAllString(sentence, " ")
	// re.sub(r"(\w)['’]s\b", r"\1", body), \b being Unicode
	var b strings.Builder
	last := 0
	for pos := 0; pos < len(body); {
		loc := dosPossRe.FindStringSubmatchIndex(body[pos:])
		if loc == nil {
			break
		}
		s, e := pos+loc[0], pos+loc[1]
		if r, _ := utf8.DecodeRuneInString(body[e:]); e < len(body) && dosIsWordRune(r) {
			_, n := utf8.DecodeRuneInString(body[s:])
			pos = s + n
			continue
		}
		b.WriteString(body[last:s])
		b.WriteString(body[pos+loc[2] : pos+loc[3]])
		last, pos = e, e
	}
	b.WriteString(body[last:])
	body = b.String()
	var out []string
	for _, n := range dosNumsRe.FindAllString(body, -1) {
		out = append(out, strings.Trim(n, ".,:"))
	}
	// re.findall(r"(?<![.!?]\s)(?<!^)\b([A-ZÀ-Þ][\w'’-]{2,})", body)
	for pos := 0; pos < len(body); {
		loc := dosCapRe.FindStringIndex(body[pos:])
		if loc == nil {
			break
		}
		s, e := pos+loc[0], pos+loc[1]
		ok := s > 0
		if ok {
			prev, pn := utf8.DecodeLastRuneInString(body[:s])
			first, _ := utf8.DecodeRuneInString(body[s:])
			ok = dosIsWordRune(prev) != dosIsWordRune(first) // \b
			if ok && scIsSpace(prev) && s-pn > 0 {
				pp, _ := utf8.DecodeLastRuneInString(body[:s-pn])
				ok = !strings.ContainsRune(".!?", pp)
			}
		}
		if !ok {
			_, n := utf8.DecodeRuneInString(body[s:])
			pos = s + n
			continue
		}
		if w := body[s:e]; !dosCommon[w] {
			out = append(out, w)
		}
		pos = e
	}
	return out
}

func scIsSpace(r rune) bool { return PyStrip(string(r)) == "" }

// dosCheck is one sentence's verdict: {verdict, why, cites}.
type dosCheck struct {
	text, verdict, why string
	cites              []int
}

var dosFieldKeys = []string{"date", "year", "time_of_day", "location", "region", "country", "witnesses", "object_count", "shape", "color",
	"duration", "sensors", "behavior", "outcome", "explanation", "summary", "quote", "doc_title", "doc_author",
	"collection", "case_ref", "source_class"}

// dosPage is pages.get((document_id, page_idx)): "" and false when there is none.
func dosPage(pages map[dosPageKey]string, r map[string]any) (string, bool) {
	if r["page_idx"] == nil {
		return "", false
	}
	t, ok := pages[dosPageKey{dosRI(r, "document_id"), dosRI(r, "page_idx")}]
	return t, ok
}

// CheckSentence is dossier.check_sentence: verified when every specific is in the cited reports (and their quotes
// were found on their pages), partial when on the cited pages only, unsupported otherwise.
func dosCheckSentence(sentence string, reports map[int]map[string]any, pages map[dosPageKey]string) dosCheck {
	var nums []int
	for _, g := range dosCiteMarksRe.FindAllStringSubmatch(sentence, -1) {
		for _, d := range dosDigitsRe.FindAllString(g[1], -1) {
			n, _ := pyInt(d)
			nums = append(nums, n)
		}
	}
	if nums == nil {
		nums = []int{}
	}
	var cited []map[string]any
	for _, n := range nums {
		if r, ok := reports[n]; ok {
			cited = append(cited, r)
		}
	}
	if len(cited) == 0 {
		return dosCheck{verdict: "unsupported", why: "no citation to a numbered report", cites: nums}
	}
	var parts []string
	months := map[string]bool{}
	var pageTexts []string
	for _, r := range cited {
		var fs []string
		for _, k := range dosFieldKeys {
			v := r[k]
			if pyTruthy(v) {
				fs = append(fs, jStr(v))
			} else {
				fs = append(fs, "")
			}
		}
		v, _ := dosVerdictOf(r)
		parts = append(parts, strings.Join(fs, " ")+" "+v)
		if d := dosRS(r, "date"); utf8.RuneCountInString(d) >= 7 {
			if m := runeSlice(d, 5, 7); scIsDigits(m) {
				if n, _ := pyInt(m); n >= 1 && n <= 12 {
					months[dosMonthNames[n-1]] = true
				}
			}
		}
		t, _ := dosPage(pages, r)
		pageTexts = append(pageTexts, t)
	}
	near := sourcecheck.Fold(strings.Join(parts, " "))
	page := sourcecheck.Fold(strings.Join(pageTexts, " "))
	var missing, onPage []string
	for _, s := range dosSpecifics(sentence) {
		f := sourcecheck.Fold(s)
		if months[PyLower(s)] || strings.Contains(near, f) {
			continue
		}
		if scIsDigits(f) && utf8.RuneCountInString(f) == 2 {
			skip := false
			for _, r := range cited {
				if strings.HasSuffix(dosRS(r, "date"), "-"+f) {
					skip = true
				}
			}
			if skip {
				continue
			}
		}
		if f != "" && strings.Contains(page, f) {
			onPage = append(onPage, s)
		} else {
			missing = append(missing, s)
		}
	}
	located := true
	for _, r := range cited {
		if !pyTruthy(r["quote"]) {
			continue
		}
		t, _ := dosPage(pages, r)
		if !(pyTruthy(r["quote_located"]) || sourcecheck.FindPassage(t, dosRS(r, "quote"), nil) != nil) {
			located = false
			break
		}
	}
	first6 := func(xs []string) string { return strings.Join(xs[:min(6, len(xs))], ", ") }
	if len(missing) > 0 {
		return dosCheck{verdict: "unsupported", why: "not in the cited reports or their pages: " + first6(missing), cites: nums}
	}
	if len(onPage) > 0 || !located {
		why := "a cited report's quote wasn't found on its page"
		if len(onPage) > 0 {
			why = "found on the cited pages, not in the reports themselves: " + first6(onPage)
		}
		return dosCheck{verdict: "partial", why: why, cites: nums}
	}
	return dosCheck{verdict: "verified", why: "", cites: nums}
}

// scIsDigits is str.isdigit().
func scIsDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

type dosChecked struct {
	kept, dropped []dosCheck
	counts        jdict // verdict -> n, in first-seen order
}

func dosCheckAll(w dosWritten, data *dosData) dosChecked {
	by := map[int]map[string]any{}
	for _, r := range data.reports {
		by[int(dosRI(r, "n"))] = r
	}
	var c dosChecked
	for _, s := range w.summary {
		res := dosCheckSentence(s, by, data.pages)
		res.text = s
		if res.verdict == "unsupported" {
			c.dropped = append(c.dropped, res)
		} else {
			c.kept = append(c.kept, res)
		}
	}
	idx := map[string]int{}
	for _, x := range append(append([]dosCheck{}, c.kept...), c.dropped...) {
		if i, ok := idx[x.verdict]; ok {
			c.counts[i].V = c.counts[i].V.(int64) + 1
		} else {
			idx[x.verdict] = len(c.counts)
			c.counts = append(c.counts, jkv{x.verdict, int64(1)})
		}
	}
	if c.counts == nil {
		c.counts = jdict{}
	}
	return c
}

func (c dosChecked) count(v string) int64 {
	x, _ := c.counts.get(v)
	n, _ := x.(int64)
	return n
}

// ---------------------------------------------------------------- rendering

func dosMdCell(v any) string {
	s := ""
	if pyTruthy(v) {
		s = jStr(v)
	}
	return strings.ReplaceAll(strings.Join(PyFields(s), " "), "|", `\|`)
}

var dosCitesRe = pyre(`\[([\d,\s]+)\]`)

func dosCites(text string) string {
	return dosCitesRe.ReplaceAllStringFunc(text, func(m string) string {
		inner := dosCitesRe.FindStringSubmatch(m)[1]
		var out []string
		for _, n := range strings.Split(inner, ",") {
			if n = PyStrip(n); n != "" {
				out = append(out, fmt.Sprintf("[[%s]](#r%s)", n, n))
			}
		}
		return strings.Join(out, " ")
	})
}

// dosCounter is collections.Counter(...).most_common(): by count, ties in first-seen order.
func dosCounter(items []string) []jkv {
	var out []jkv
	idx := map[string]int{}
	for _, s := range items {
		if i, ok := idx[s]; ok {
			out[i].V = out[i].V.(int) + 1
		} else {
			idx[s] = len(out)
			out = append(out, jkv{s, 1})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].V.(int) > out[j].V.(int) })
	return out
}

func dosPlural(n int, word string) string {
	if n > 1 {
		return word + "s"
	}
	return word
}

func dosRefList(ns []int, limit int) string {
	var parts []string
	for i, n := range ns {
		if i == limit {
			break
		}
		parts = append(parts, fmt.Sprintf("[%d](#r%d)", n, n))
	}
	s := strings.Join(parts, ", ")
	if len(ns) > limit {
		s += " …"
	}
	return s
}

func dosRenderMarkdown(data *dosData, w dosWritten, c dosChecked, made, model string) string {
	subj := data.subject
	reps := data.reports
	var kinds []string
	var docOrder []int64
	docs := map[int64]map[string]any{}
	for _, r := range reps {
		kinds = append(kinds, dosSourceKind(r))
		d := dosRI(r, "document_id")
		if _, ok := docs[d]; !ok {
			docOrder = append(docOrder, d)
		}
		docs[d] = r
	}
	var kc []string
	for _, kv := range dosCounter(kinds) {
		kc = append(kc, fmt.Sprintf("%s %d", kv.K, kv.V))
	}
	head := fmt.Sprintf("_Built %s from the Invisible College library · %d report(s) in %d source document(s) (%s)", made, len(reps),
		len(docs), strings.Join(kc, ", "))
	if subj.note != "" {
		head += " · " + subj.note
	}
	if data.truncated {
		head += fmt.Sprintf(" · showing the first %d reports", dosMaxReports)
	}
	L := []string{"# Dossier: " + subj.label, "", head + "_", ""}
	if len(subj.events) > 0 {
		var es []string
		for _, e := range subj.events {
			es = append(es, fmt.Sprintf("[%d](/atlas?e=%d)", e, e))
		}
		L = append(L, "Incident(s): "+strings.Join(es, ", "), "")
	}
	if data.entityID != 0 {
		L = append(L, fmt.Sprintf("Graph entity: [%s](/graph/entity/%d)", subj.label, data.entityID), "")
	}
	L = append(L, "## 1. Summary", "",
		fmt.Sprintf("_Written by the model (%s) from the numbered reports below, then checked: each sentence's names, "+
			"numbers and dates must appear in the reports it cites. %d verified, %d partly verified (found on the cited page), "+
			"%d left out._", model, c.count("verified"), c.count("partial"), len(c.dropped)), "")
	for _, s := range c.kept {
		mark := ""
		if s.verdict != "verified" {
			mark = " _(partly verified: " + s.why + ")_"
		}
		L = append(L, "- "+dosCites(s.text)+mark)
	}
	if len(c.kept) == 0 {
		L = append(L, "- (no sentence passed the check)")
	}
	if len(c.dropped) > 0 {
		L = append(L, "", "Left out by the check:")
		for _, s := range c.dropped {
			L = append(L, "- ~~"+dosMdCell(s.text)+"~~ — "+s.why)
		}
	}
	L = append(L, "", "## 2. Reports", "", "| # | Source | Date · time | Place | Witnesses | Description | Verdict | Links |",
		"|---|---|---|---|---|---|---|---|")
	for _, r := range reps {
		v, _ := dosVerdictOf(r)
		src := dosSourceKind(r) + ": " + pyStr(r["doc_title"])
		if pyTruthy(r["doc_author"]) {
			src += " (" + pyStr(r["doc_author"]) + ")"
		}
		if pyTruthy(r["page_label"]) {
			src += ", p. " + pyStr(r["page_label"])
		}
		date := dosMdCell(dosOrAny(r["date"], "undated"))
		if pyTruthy(r["time_of_day"]) {
			date += " · " + dosMdCell(r["time_of_day"])
		}
		var place []string
		for _, k := range []string{"location", "country"} {
			if pyTruthy(r[k]) {
				place = append(place, pyStr(r[k]))
			}
		}
		L = append(L, fmt.Sprintf("| <a id=\"r%d\"></a>%d | %s | %s | %s | %s | %s | %s | [page](%s) · [atlas](/atlas?s=%d) |",
			dosRI(r, "n"), dosRI(r, "n"), dosMdCell(src), date, dosMdCell(strings.Join(place, ", ")), Trunc(dosMdCell(r["witnesses"]), 160),
			Trunc(dosMdCell(r["summary"]), 300), dosMdCell(v), dosDocLink(r), dosRI(r, "id")))
	}
	L = append(L, "", "## 3. Official verdicts", "")
	var off, stated []map[string]any
	nuf := 0
	for _, r := range reps {
		k := dosSourceKind(r)
		if k == "Project Blue Book" || k == "GEIPAN" {
			off = append(off, r)
		}
		if k == "book or document" && pyTruthy(r["outcome"]) {
			stated = append(stated, r)
		}
		if strings.HasPrefix(k, "NUFORC") {
			nuf++
		}
	}
	if len(off) > 0 {
		L = append(L, "| Source | Case | Verdict | How it was obtained |", "|---|---|---|---|")
		for _, r := range off {
			v, how := dosVerdictOf(r)
			L = append(L, fmt.Sprintf("| %s | [%s](%s) | %s | %s |", dosSourceKind(r), dosMdCell(r["case_ref"]), dosDocLink(r), dosMdCell(v), dosMdCell(how)))
		}
	} else {
		L = append(L, "No case catalogue (Project Blue Book, GEIPAN) holds this incident in the library.")
	}
	if len(stated) > 0 {
		var vs []string
		for _, r := range stated {
			v, _ := dosVerdictOf(r)
			vs = append(vs, v)
		}
		var parts []string
		for _, kv := range dosCounter(vs) {
			n := kv.V.(int)
			parts = append(parts, fmt.Sprintf("%s (%d %s)", kv.K, n, dosPlural(n, "report")))
		}
		L = append(L, "", "What the documents state: "+strings.Join(parts, "; ")+".")
	}
	if nuf > 0 {
		L = append(L, "", fmt.Sprintf("%d NUFORC report(s): self-reported, never adjudicated.", nuf))
	}
	L = append(L, "", "## 4. Sky, weather and other context", "", "_"+dosCaveat+"_", "")
	var checked, timed []map[string]any
	for _, r := range reps {
		if !pyTruthy(r["sky"]) {
			continue
		}
		checked = append(checked, r)
		basis := "None"
		if d, ok := r["sky_data"].(jdict); ok {
			if b, ok := d.get("basis"); ok {
				basis = jStr(b)
			} else {
				basis = ""
			}
		} else {
			basis = ""
		}
		if !strings.HasPrefix(basis, "date only") && !strings.HasPrefix(basis, "approximate:") {
			timed = append(timed, r)
		}
	}
	shown := timed
	if len(shown) == 0 {
		shown = checked
	}
	skipped := len(checked) - len(shown)
	var skyOrder []string
	groups := map[string][]map[string]any{}
	for _, r := range shown {
		k := pyStr(r["sky"])
		if _, ok := groups[k]; !ok {
			skyOrder = append(skyOrder, k)
		}
		groups[k] = append(groups[k], r)
	}
	for _, sky := range skyOrder {
		rs := groups[sky]
		d, _ := rs[0]["sky_data"].(jdict)
		var extra []string
		for _, kl := range [][2]string{{"weather", "weather"}, {"radiosondes", "weather balloons"}, {"fireballs", "fireballs"}} {
			sub, _ := d.get(kl[0])
			if sd, ok := sub.(jdict); ok {
				if st, ok := sd.get("status"); ok && jTruthy(st) && jStr(st) != "checked" {
					extra = append(extra, kl[1]+": "+jStr(st))
				}
			}
		}
		var ns []int
		for _, r := range rs {
			ns = append(ns, int(dosRI(r, "n")))
		}
		basis, _ := d.get("basis")
		line := fmt.Sprintf("- %s %s (%s; time basis: %s): %s", dosPlural(len(rs), "Report"), dosRefList(ns, 12), dosMdCell(rs[0]["date"]),
			dosMdCell(dosOrAny(basis, "?")), dosMdCell(sky))
		if len(extra) > 0 {
			line += " _(" + strings.Join(extra, "; ") + ")_"
		}
		L = append(L, line)
	}
	if skipped > 0 {
		L = append(L, fmt.Sprintf("- _%d more report(s) give no clock time; their checks used an assumed hour and are left "+
			"out here because reports with a stated time exist._", skipped))
	}
	if len(checked) == 0 {
		L = append(L, "No report of this incident has a sky check (they need a full date and a place on the map).")
	}
	L = append(L, "", "## 5. People, organisations and programmes", "")
	if len(data.people) > 0 {
		L = append(L, "Cited on the same pages as the reports (most pages first). Being cited on a page doesn't make "+
			"someone a witness; follow the link for their links and quotes.", "")
		for _, p := range data.people {
			var rels []string
			if l, ok := p["rels"].([]any); ok {
				for _, x := range l {
					if pyTruthy(x) {
						rels = append(rels, pyStr(x))
					}
				}
			}
			line := fmt.Sprintf("- [%s](/graph/entity/%d) (%s) · %d page(s)", dosMdCell(p["name"]), dosRI(p, "id"), pyStr(p["type"]), dosRI(p, "pages"))
			if len(rels) > 0 {
				line += " · e.g. " + strings.Join(rels, ", ")
			}
			L = append(L, line)
		}
	} else {
		L = append(L, "No people or organisations from the graph are cited on these pages.")
	}
	L = append(L, "", "## 6. Where the sources disagree", "")
	if len(data.disagree) > 0 {
		for _, d := range data.disagree {
			var vals []string
			for i, v := range d.values {
				if i == 10 {
					break
				}
				vals = append(vals, fmt.Sprintf("%s (%s %s)", dosMdCell(v.value), dosPlural(len(v.reports), "report"), dosRefList(v.reports, 12)))
			}
			L = append(L, "- **"+d.what+"**: "+strings.Join(vals, "; "))
		}
	} else {
		L = append(L, "No differences in date, place, number of objects or verdict among the reports.")
	}
	L = append(L, "", "## 7. Open questions", "", "_Suggestions from the model, not findings._", "")
	if len(w.questions) == 0 {
		L = append(L, "- (none suggested)")
	}
	for _, q := range w.questions {
		L = append(L, "- "+dosMdCell(q))
	}
	L = append(L, "", "## 8. Sources", "")
	ds := make([]map[string]any, 0, len(docOrder))
	for _, d := range docOrder {
		ds = append(ds, docs[d])
	}
	sort.SliceStable(ds, func(i, j int) bool {
		pi, pj := dosOrAny(ds[i]["doc_published"], "9999"), dosOrAny(ds[j]["doc_published"], "9999")
		if pyStr(pi) != pyStr(pj) {
			return pyStr(pi) < pyStr(pj)
		}
		return pyStr(ds[i]["doc_title"]) < pyStr(ds[j]["doc_title"])
	})
	for _, d := range ds {
		line := fmt.Sprintf("- [%s](/doc/%d)", dosMdCell(d["doc_title"]), dosRI(d, "document_id"))
		if pyTruthy(d["doc_author"]) {
			line += ", " + dosMdCell(d["doc_author"])
		}
		if pyTruthy(d["doc_published"]) {
			line += ", " + dosMdCell(d["doc_published"])
		}
		if pyTruthy(d["collection"]) {
			line += " · collection: " + dosMdCell(d["collection"])
		}
		if pyTruthy(d["doc_url"]) {
			line += " · <" + pyStr(d["doc_url"]) + ">"
		}
		L = append(L, line)
	}
	return strings.Join(L, "\n") + "\n"
}

func dosOrAny(v any, def string) any {
	if pyTruthy(v) {
		return v
	}
	return def
}

const dosHTMLPage = `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{title}</title><style>
body { font: 15px/1.55 Georgia, "Times New Roman", serif; max-width: 980px; margin: 0 auto; padding: 24px 16px 60px;
  color: #1d1d1b; background: #fbfaf7 }
h1 { font: 700 26px/1.2 "Helvetica Neue", Arial, sans-serif } h2 { font: 700 17px "Helvetica Neue", Arial, sans-serif;
  margin-top: 28px; border-bottom: 1px solid #ddd; padding-bottom: 4px }
table { border-collapse: collapse; width: 100%; font-size: 13px } th, td { border-bottom: 1px solid #e3e1da;
  padding: 4px 6px; text-align: left; vertical-align: top } a { color: #1f5f8f } del { color: #8a8a85 }
a.cite { font-size: 12px; text-decoration: none }
@media (prefers-color-scheme: dark) { body { background: #161615; color: #e8e6e0 } a { color: #8cbce6 }
  th, td { border-color: #333 } }
</style>{body}`

var dosSlugRe1, dosSlugRe2 = regexp.MustCompile(`[^a-z0-9]+`), regexp.MustCompile(`-+`)

// dosSlugify is dossier.slugify.
func dosSlugify(s string) string {
	out := Trunc(strings.Trim(dosSlugRe2.ReplaceAllString(dosSlugRe1.ReplaceAllString(PyLower(s), "-"), "-"), "-"), 60)
	if out == "" {
		return "dossier"
	}
	return out
}

// dosHTMLEscape is html.escape(s) (quote=True).
func dosHTMLEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#x27;").Replace(s)
}

// dosASCIIJSON escapes what json.dumps(ensure_ascii=True) escapes in text pyDumpIndent wrote (non-ASCII only
// occurs inside strings).
func dosASCIIJSON(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x7f {
			b.WriteRune(r)
			continue
		}
		if r > 0xffff {
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			continue
		}
		fmt.Fprintf(&b, `\u%04x`, r)
	}
	return b.String()
}

func scInt64sAny(xs []int64) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

// dosResult is build()'s answer: a dossier, or choices, or an error.
type dosResult struct {
	choices []dsChoice
	errMsg  string
	slug    string
	label   string
	path    string
	html    string
	docID   *int64
	reports int
	check   jdict
	dropped []string
	md      string
}

func (r dosResult) value() any {
	if r.errMsg != "" {
		return jdict{{"error", r.errMsg}}
	}
	if r.choices != nil {
		var cs []any
		for _, c := range r.choices {
			cs = append(cs, jdict{{"query", c.query}, {"label", c.label}})
		}
		return jdict{{"choices", cs}}
	}
	var doc any
	if r.docID != nil {
		doc = *r.docID
	}
	dropped := []any{}
	for _, d := range r.dropped {
		dropped = append(dropped, d)
	}
	return jdict{{"slug", r.slug}, {"label", r.label}, {"path", r.path}, {"html", r.html}, {"doc_id", doc},
		{"reports", int64(r.reports)}, {"check", r.check}, {"dropped", dropped}, {"markdown", r.md}}
}

// dosNow is the build's clock; tests fix it.
var dosNow = time.Now

// dosBuild is dossier.build.
func (e *Env) dosBuild(ctx context.Context, query, model, createdBy string) (dosResult, error) {
	res, err := dsResolver{e.Pool}.dsResolve(ctx, query)
	if err != nil {
		return dosResult{}, err
	}
	if res.subject == nil {
		if res.err != "" {
			return dosResult{errMsg: res.err}, nil
		}
		return dosResult{choices: res.choices}, nil
	}
	subj := res.subject
	e.Say("gathering the reports for " + subj.label + "…")
	data, err := e.dosGather(ctx, subj)
	if err != nil {
		return dosResult{}, err
	}
	data.entityID = subj.entity
	if len(data.reports) == 0 {
		return dosResult{errMsg: "no reports found for " + subj.label}, nil
	}
	e.Sayf("%d report(s); writing the summary with %s…", len(data.reports), model)
	written, err := e.dosWrite(ctx, data, model)
	if err != nil {
		return dosResult{}, err
	}
	checked := dosCheckAll(written, data)
	made := dosNow().Format("2006-01-02 15:04")
	md := dosRenderMarkdown(data, written, checked, made, model)
	slug := dosSlugify(strings.SplitN(subj.label, ";", 2)[0])
	// what was added by hand and the answers filed from the chat outlive a rebuild: their sections are appended
	// again (dossier_chats.go)
	extra, items, chats, err := dossierchat.Appendix(ctx, e.Pool, slug)
	if err != nil {
		return dosResult{}, err
	}
	md += extra
	out := filepath.Join(e.Workspace, "dossiers")
	if err := os.MkdirAll(out, 0o755); err != nil {
		return dosResult{}, err
	}
	mdPath, htmlPath := filepath.Join(out, slug+".md"), filepath.Join(out, slug+".html")
	if err := os.WriteFile(mdPath, []byte(md), 0o644); err != nil {
		return dosResult{}, err
	}
	if err := os.WriteFile(htmlPath, []byte(dosHTMLFile(subj.label, md)), 0o644); err != nil {
		return dosResult{}, err
	}
	var entity any
	if data.entityID != 0 {
		entity = data.entityID
	}
	meta := jdict{{"query", query}, {"label", subj.label}, {"kind", subj.kind}, {"event_ids", scInt64sAny(subj.events)},
		{"entity_id", entity}, {"reports", int64(len(data.reports))}, {"made", made}, {"model", model}, {"check", checked.counts},
		{"dropped", int64(len(checked.dropped))}}
	meta = dosWithChats(meta, chats, items...)
	if err := os.WriteFile(filepath.Join(out, slug+".json"), []byte(dosASCIIJSON(pyDumpIndent(meta, 1))), 0o644); err != nil {
		return dosResult{}, err
	}
	coll, err := e.dosEnsureCollection(ctx)
	if err != nil {
		return dosResult{}, err
	}
	checkMap := map[string]any{}
	for _, kv := range checked.counts {
		checkMap[kv.K] = kv.V
	}
	src := &extract.Source{Title: "Dossier: " + subj.label, Kind: "report", Pages: []extract.Page{{Label: "dossier", Text: md}},
		Published: dosNow().Format(time.DateOnly), Meta: map[string]any{"dossier": slug, "query": query,
			"event_ids": scInt64sAny(subj.events), "check": checkMap}}
	id, _, err := e.ingestSource(ctx, src, "dossier:"+slug, []string{"dossier"}, createdBy, &coll)
	if err != nil {
		return dosResult{}, err
	}
	var docID *int64
	if id != 0 {
		docID = &id
	}
	e.Say("dossier saved: " + mdPath)
	var dropped []string
	for _, d := range checked.dropped {
		dropped = append(dropped, d.text)
	}
	return dosResult{slug: slug, label: subj.label, path: mdPath, html: htmlPath, docID: docID, reports: len(data.reports),
		check: checked.counts, dropped: dropped, md: md}, nil
}

// dosEnsureCollection is repo.ensure_collection("Dossiers", "reports", description=...): kind "reports" is not a
// collection kind, so a new one is "records", as in Python.
func (e *Env) dosEnsureCollection(ctx context.Context) (int64, error) {
	c, err := e.getCollection(ctx, dosCollection)
	if err != nil {
		return 0, err
	}
	if c == nil {
		if _, err := e.Pool.Exec(ctx, "INSERT INTO collections(name, slug, kind, description, source_url, settings) "+
			"VALUES($1,$2,$3,$4,$5,$6::jsonb) ON CONFLICT (slug) DO NOTHING", dosCollection, slugify(dosCollection, 60), "records",
			"Case dossiers: everything the library holds on one incident, cited and checked.", nil, "{}"); err != nil {
			return 0, err
		}
		if c, err = e.getCollection(ctx, dosCollection); err != nil || c == nil {
			return 0, err
		}
	}
	return c.ID, nil
}

// runDossier is cli.job_dossier.
func runDossier(ctx context.Context, env *Env, a Args) (any, error) {
	inc := a.Strs("incident")
	if len(inc) == 0 {
		return nil, &ArgError{"dixie dossier", "the following arguments are required: incident"}
	}
	model := a.Str("model")
	res, err := env.dosBuild(ctx, strings.Join(inc, " "), model, "cli")
	if err != nil {
		return nil, err
	}
	switch {
	case res.choices != nil:
		env.Say("several incidents match; run again with one of these:")
		for _, c := range res.choices {
			env.Say("  dossier " + c.query + "   " + c.label)
		}
	case res.errMsg != "":
		env.Say(res.errMsg)
	default:
		doc := "None"
		if res.docID != nil {
			doc = strconv.FormatInt(*res.docID, 10)
		}
		env.Say(fmt.Sprintf("%d report(s) · summary check: %d verified, %d partly, %d left out · library doc %s\n%s\n%s", res.reports,
			dosChecked{counts: res.check}.count("verified"), dosChecked{counts: res.check}.count("partial"), len(res.dropped), doc,
			res.path, res.html))
	}
	return res.value(), nil
}

// DossierBuildJob is job kind dossier.build (queued by the Dossiers page): jobs_runner.run_dossier_build. Its lines
// go into the job's progress as Python's _progress_lines writes them; an ambiguous or unknown incident fails the
// job with the reason.
func DossierBuildJob(s Setup) jobs.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			Query     any    `json:"query"`
			CreatedBy string `json:"created_by"`
		}
		json.Unmarshal(raw, &args)
		if err := s.refuse([]string{"dossier"}); err != nil {
			return nil, err
		}
		cur, _ := jobs.CurrentJob(ctx)
		out := &output{q: cur.Queue, id: cur.ID, me: cur.Me}
		env := s.env()
		env.say = out.say
		by := args.CreatedBy
		if by == "" {
			by = "web"
		}
		q := ""
		if args.Query != nil {
			q = jStr(args.Query)
		}
		res, err := env.dosBuild(context.WithoutCancel(ctx), q, "small", by)
		out.flush()
		if err != nil {
			return nil, err
		}
		if res.errMsg != "" || res.choices != nil {
			msg := res.errMsg
			if msg == "" {
				msg = "the incident is ambiguous; pick one first"
			}
			return nil, &PyError{"ValueError", msg}
		}
		var doc any
		if res.docID != nil {
			doc = *res.docID
		}
		return map[string]any{"summary": fmt.Sprintf("dossier %s: %d report(s)", res.label, res.reports), "slug": res.slug,
			"label": res.label, "check": res.check, "dropped": len(res.dropped), "reports": res.reports, "doc_id": doc,
			"path": res.path}, nil
	}
}
