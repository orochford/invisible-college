package clijobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// dixie timeline (dixie/timelines.py): an entity's dated facts (roles, cases, publications, statements, places)
// with where each date came from, and warnings about impossible timelines. Read-only.

func init() {
	register(&Command{
		Name: "timeline",
		Opts: []Opt{Str("--with", nil).To("others"), Int("--limit", 60)},
		Pos:  []Pos{{Dest: "entity"}},
		Run:  runTimeline,
	})
}

var (
	tlRole        = set_("works_for", "member_of", "leads", "affiliated_with", "founded")
	tlCase        = set_("investigated", "witnessed", "participated_in", "testified_to")
	tlPublication = set_("authored", "published")
	tlStatement   = set_("supports", "contradicts", "claimed", "accused", "supported")
	tlPlace       = set_("located_in")
	tlReported    = set_("reported", "reports")
	tlCategories  = []string{"role", "case", "publication", "statement", "place"}
	tlConfOrder   = []string{"explicit", "case", "quote", "source"}
	tlConfidence  = map[string]string{"explicit": "high", "case": "medium", "quote": "medium-low", "source": "low"}
	tlPresence    = union_(union_(tlRole, tlPlace), set_("witnessed", "participated_in", "testified_to"))

	reTLYear  = pyre(`\b(1[5-9]\d\d|20[0-3]\d)\b`)
	reLife    = pyre(`\((?:b\.\s*)?(1[5-9]\d\d|20[0-2]\d)\s*[–-]\s*(1[5-9]\d\d|20[0-2]\d)\)`)
	reBorn    = pyre(`(?i)\bborn\b[^.;]{0,40}?\b(1[5-9]\d\d|20[0-2]\d)\b`)
	reDied    = pyre(`(?i)\bdied\b[^.;]{0,40}?\b(1[5-9]\d\d|20[0-2]\d)\b`)
)

const (
	workingLife = 80
	eraGap      = 40
)

func tlYear(s string) int {
	if m := reTLYear.FindStringSubmatch(s); m != nil {
		return atoiPy(m[1])
	}
	return 0
}

func indexOf(xs []string, s string) int {
	for i, x := range xs {
		if x == s {
			return i
		}
	}
	return -1
}

func tlCategory(rel string, otherType *string) string {
	switch {
	case tlRole[rel]:
		return "role"
	case tlCase[rel]:
		return "case"
	case tlPublication[rel]:
		return "publication"
	case tlStatement[rel]:
		return "statement"
	case tlPlace[rel]:
		return "place"
	case tlReported[rel]:
		if strp(otherType) == "event" {
			return "case"
		}
		return "statement"
	}
	return ""
}

// pyStrJSON is str(v or "") for a value decoded from JSON.
func pyStrJSON(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return ""
	case json.Number:
		if f, err := x.Float64(); err == nil && f == 0 {
			return ""
		}
		if _, err := x.Int64(); err == nil {
			return x.String()
		}
		f, _ := x.Float64()
		return PyFloatRepr(f)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

type tlEntity struct {
	ID          int             `json:"id"`
	Name        string          `json:"name"`
	Type        string          `json:"type"`
	Aliases     []string        `json:"aliases"`
	Description string          `json:"description"`
	Attrs       json.RawMessage `json:"attrs"`
}

func lifeDates(e tlEntity) (int, int) {
	var attrs map[string]any
	d := json.NewDecoder(bytes.NewReader(e.Attrs))
	d.UseNumber()
	d.Decode(&attrs)
	born, died := tlYear(pyStrJSON(attrs["born"])), tlYear(pyStrJSON(attrs["died"]))
	text := e.Description
	if born == 0 || died == 0 {
		if m := reLife.FindStringSubmatch(text); m != nil {
			if born == 0 {
				born = atoiPy(m[1])
			}
			if died == 0 {
				died = atoiPy(m[2])
			}
		}
	}
	if born == 0 {
		if m := reBorn.FindStringSubmatch(text); m != nil {
			born = atoiPy(m[1])
		}
	}
	if died == 0 {
		if m := reDied.FindStringSubmatch(text); m != nil {
			died = atoiPy(m[1])
		}
	}
	return born, died
}

type fact struct {
	Category   string  `json:"category"`
	Rel        string  `json:"rel"`
	Start      int     `json:"start"`
	End        int     `json:"end"`
	DateFrom   *string `json:"date_from"`
	DateTo     *string `json:"date_to"`
	Basis      string  `json:"basis"`
	Confidence string  `json:"confidence"`
	Text       string  `json:"text"`
	OtherID    int     `json:"other_id"`
	Other      string  `json:"other"`
	OtherType  *string `json:"other_type"`
	RelationID int     `json:"relation_id"`
	Quote      string  `json:"quote"`
	DocumentID *int    `json:"document_id"`
	PageIdx    *int    `json:"page_idx"`
	PageLabel  *string `json:"page_label"`
	DocTitle   *string `json:"doc_title"`
	SourceYear *int    `json:"source_year"`
}

type tlWarning struct {
	Kind   string  `json:"kind"`
	Detail string  `json:"detail"`
	Facts  []*fact `json:"facts"`
}

type timelineOut struct {
	Entity     tlEntity       `json:"entity"`
	Facts      []*fact        `json:"facts"`
	Undated    map[string]int `json:"undated"`
	Warnings   []tlWarning    `json:"warnings"`
	Counts     map[string]int `json:"counts"`
	ByCategory map[string]int `json:"by_category"`
	Active     []int          `json:"active"`
}

const entityCols = `e.id, e.name, e.type, e.aliases, e.description, e.attrs::text`

func scanEntity(row pgx.Row) (*tlEntity, error) {
	var e tlEntity
	var attrs string
	if err := row.Scan(&e.ID, &e.Name, &e.Type, &e.Aliases, &e.Description, &attrs); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if e.Aliases == nil {
		e.Aliases = []string{}
	}
	e.Attrs = json.RawMessage(attrs)
	return &e, nil
}

func isDigits(s string) bool { // str.isdigit
	if s == "" {
		return false
	}
	for _, r := range s {
		if _, ok := digitValue(r); !ok {
			return false
		}
	}
	return true
}

// resolveEntity is timelines.resolve: GraphStore.resolve (id, or exact name/alias, then the letters-and-digits
// key), else the most linked person/org/programme whose name contains the text.
func resolveEntity(ctx context.Context, env *Env, ref string) (*tlEntity, error) {
	var e *tlEntity
	var err error
	if s := PyStrip(ref); isDigits(s) {
		e, err = scanEntity(env.Pool.QueryRow(ctx, "SELECT "+entityCols+" FROM entities e WHERE e.id=$1", atoiPy(s)))
	} else {
		name := strings.Join(PyFields(ref), " ")
		e, err = scanEntity(env.Pool.QueryRow(ctx, "SELECT "+entityCols+` FROM entities e WHERE
			(lower(e.name)=lower($1) OR lower($1) = ANY(SELECT lower(a) FROM unnest(e.aliases) a))
			ORDER BY (lower(e.name)=lower($1)) DESC, e.id LIMIT 1`, name))
		if err == nil && e == nil {
			if key := entityKey(name); runeLen(key) >= 4 {
				e, err = scanEntity(env.Pool.QueryRow(ctx, "SELECT "+entityCols+` FROM entities e WHERE
					lower(regexp_replace(e.name, '[^a-zA-Z0-9]', '', 'g'))=$1 ORDER BY e.id LIMIT 1`, key))
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if e == nil {
		var id int
		err := env.Pool.QueryRow(ctx, `SELECT e.id FROM entities e WHERE e.name ILIKE '%' || $1 || '%' AND e.type IN
			('person','org','program') ORDER BY (SELECT count(*) FROM relations r WHERE r.src_id=e.id
			OR r.dst_id=e.id) DESC LIMIT 1`, PyStrip(ref)).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			if e, err = scanEntity(env.Pool.QueryRow(ctx, "SELECT "+entityCols+" FROM entities e WHERE e.id=$1", id)); err != nil {
				return nil, err
			}
		}
	}
	if e == nil {
		return nil, valueError("no entity matches %s", PyRepr(ref))
	}
	return e, nil
}

var reNotAZ09 = pyre(`[^a-z0-9]`)

// entityKey is graph.entity_key.
func entityKey(name string) string { return reNotAZ09.ReplaceAllLiteralString(PyLower(name), "") }

func caseYear(attrDate *string, name string, aliases []string, dates []*string) int {
	if y := tlYear(strp(attrDate)); y != 0 {
		return y
	}
	for _, n := range append([]string{name}, aliases...) {
		if y := tlYear(n); y != 0 {
			return y
		}
	}
	c := newCounter()
	n := 0
	for _, d := range dates {
		if y := tlYear(strp(d)); y != 0 {
			c.add(strconv.Itoa(y))
			n++
		}
	}
	if n > 0 {
		mc := c.mostCommon()
		top, second := c.n[mc[0]], 0
		if len(mc) > 1 {
			second = c.n[mc[1]]
		}
		if top >= 2 && top > second {
			return atoiPy(mc[0])
		}
		if n == 1 {
			return atoiPy(mc[0])
		}
	}
	return 0
}

func quoteYear(q string, ceiling int) int {
	ys := map[int]bool{}
	for _, m := range reTLYear.FindAllStringSubmatch(q, -1) {
		y := atoiPy(m[1])
		if ceiling == 0 || y <= ceiling {
			ys[y] = true
		}
	}
	if len(ys) == 1 {
		for y := range ys {
			return y
		}
	}
	return 0
}

func intp(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

func timeline(ctx context.Context, env *Env, ref string) (*timelineOut, error) {
	e, err := resolveEntity(ctx, env, ref)
	if err != nil {
		return nil, err
	}
	rels := sortedKeys(union_(union_(union_(tlRole, tlCase), union_(tlPublication, tlStatement)), union_(tlPlace, tlReported)))
	rs, err := env.Pool.Query(ctx, `
SELECT r.id, r.rel, r.src_id, r.dst_id, r.date_from, r.date_to,
       o.id AS other_id, o.name AS other, o.type AS other_type,
       v.quote, v.document_id, v.page_idx, d.title AS doc_title, d.published, c.kind AS coll_kind, p.label AS page_label
FROM relations r
JOIN entities o ON o.id = CASE WHEN r.src_id = $1 THEN r.dst_id ELSE r.src_id END
LEFT JOIN LATERAL (SELECT quote, document_id, page_idx FROM evidence WHERE relation_id = r.id
                   ORDER BY length(quote) DESC LIMIT 1) v ON true
LEFT JOIN documents d ON d.id = v.document_id
LEFT JOIN collections c ON c.id = d.collection_id
LEFT JOIN doc_pages p ON p.document_id = v.document_id AND p.idx = v.page_idx
WHERE (r.src_id = $1 OR r.dst_id = $1) AND r.src_id <> r.dst_id AND r.rel = ANY($2::text[])`, e.ID, rels)
	if err != nil {
		return nil, err
	}
	type frow struct {
		id, src, dst, otherID          int
		rel, other                     string
		dateFrom, dateTo, otherType    *string
		quote, docTitle, pub, collKind *string
		pageLabel                      *string
		docID, pageIdx                 *int
	}
	var rows []frow
	for rs.Next() {
		var r frow
		if err := rs.Scan(&r.id, &r.rel, &r.src, &r.dst, &r.dateFrom, &r.dateTo, &r.otherID, &r.other, &r.otherType,
			&r.quote, &r.docID, &r.pageIdx, &r.docTitle, &r.pub, &r.collKind, &r.pageLabel); err != nil {
			rs.Close()
			return nil, err
		}
		rows = append(rows, r)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	var cases []int
	docSet := map[int]bool{}
	for _, r := range rows {
		if strp(r.otherType) == "event" {
			cases = append(cases, r.otherID)
		}
		if r.docID != nil {
			docSet[*r.docID] = true
		}
	}
	cyear := map[int]int{}
	if len(cases) > 0 {
		cr, err := env.Pool.Query(ctx, `
SELECT e.id, e.name, e.aliases, e.attrs->>'date' AS attr_date,
       (SELECT array_agg(coalesce(r.date_from, r.date_to)) FROM relations r
        WHERE (r.src_id = e.id OR r.dst_id = e.id) AND coalesce(r.date_from, r.date_to) IS NOT NULL) AS dates
FROM entities e WHERE e.id = ANY($1::int[])`, cases)
		if err != nil {
			return nil, err
		}
		for cr.Next() {
			var id int
			var name string
			var aliases []string
			var ad *string
			var dates []*string
			if err := cr.Scan(&id, &name, &aliases, &ad, &dates); err != nil {
				cr.Close()
				return nil, err
			}
			cyear[id] = caseYear(ad, name, aliases, dates)
		}
		cr.Close()
	}
	rec := map[int]int{}
	if len(docSet) > 0 {
		if rec, err = recordYears(ctx, env.Pool, sortedInts(docSet)); err != nil {
			return nil, err
		}
	}
	out := &timelineOut{Entity: *e, Facts: []*fact{}, Undated: map[string]int{}, Counts: map[string]int{},
		ByCategory: map[string]int{}, Warnings: []tlWarning{}}
	for _, r := range rows {
		cat := tlCategory(r.rel, r.otherType)
		if cat == "" {
			continue
		}
		docYear := 0
		if r.docID != nil {
			docYear = rec[*r.docID]
		}
		if docYear == 0 {
			docYear = tlYear(strp(r.pub))
		}
		var start, end int
		var basis string
		yf, yt := tlYear(strp(r.dateFrom)), tlYear(strp(r.dateTo))
		switch {
		case yf != 0 || yt != 0:
			start, end, basis = yf, yt, "explicit"
			if start == 0 {
				start = yt
			}
			if end == 0 {
				end = yf
			}
		case cat == "case" && cyear[r.otherID] != 0:
			start, end, basis = cyear[r.otherID], cyear[r.otherID], "case"
		default:
			if y := quoteYear(strp(r.quote), docYear); y != 0 {
				start, end, basis = y, y, "quote"
			} else if docYear != 0 {
				start, end, basis = docYear, docYear, "source"
			} else {
				out.Undated[cat]++
				continue
			}
		}
		text := fmt.Sprintf("%s %s %s", r.other, r.rel, e.Name)
		if r.src == e.ID {
			text = fmt.Sprintf("%s %s %s", e.Name, r.rel, r.other)
		}
		out.Facts = append(out.Facts, &fact{Category: cat, Rel: r.rel, Start: min(start, end), End: max(start, end),
			DateFrom: r.dateFrom, DateTo: r.dateTo, Basis: basis, Confidence: tlConfidence[basis], Text: text,
			OtherID: r.otherID, Other: r.other, OtherType: r.otherType, RelationID: r.id,
			Quote: Trunc(strings.Join(PyFields(strp(r.quote)), " "), 400), DocumentID: r.docID, PageIdx: r.pageIdx,
			PageLabel: r.pageLabel, DocTitle: r.docTitle, SourceYear: intp(docYear)})
	}
	sort.SliceStable(out.Facts, func(i, j int) bool {
		a, b := out.Facts[i], out.Facts[j]
		if a.Start != b.Start {
			return a.Start < b.Start
		}
		if a.End != b.End {
			return a.End < b.End
		}
		if ca, cb := indexOf(tlCategories, a.Category), indexOf(tlCategories, b.Category); ca != cb {
			return ca < cb
		}
		return a.Text < b.Text
	})
	for _, f := range out.Facts {
		out.Counts[f.Basis]++
		out.ByCategory[f.Category]++
	}
	out.Warnings = tlWarnings(*e, out.Facts)
	odd := map[*fact]bool{}
	for _, w := range out.Warnings {
		if w.Kind == "out of era" {
			for _, f := range w.Facts {
				odd[f] = true
			}
		}
	}
	var keep []*fact
	for _, f := range out.Facts {
		if !odd[f] {
			keep = append(keep, f)
		}
	}
	out.Active = activeRange(keep)
	return out, nil
}

func presence(facts []*fact) []*fact {
	var out []*fact
	for _, f := range facts {
		if tlPresence[f.Rel] && (f.Basis == "explicit" || f.Basis == "case") {
			out = append(out, f)
		}
	}
	return out
}

func quantile(ys []int, q float64) int {
	s := append([]int(nil), ys...)
	sort.Ints(s)
	i := int(math.RoundToEven(q * float64(len(s)-1)))
	return s[min(len(s)-1, max(0, i))]
}

func years(pool []*fact) []int {
	var ys []int
	for _, f := range pool {
		ys = append(ys, f.Start, f.End)
	}
	return ys
}

func activeRange(facts []*fact) []int {
	var firm []*fact
	for _, f := range facts {
		if f.Basis == "explicit" || f.Basis == "case" {
			firm = append(firm, f)
		}
	}
	for _, pool := range [][]*fact{presence(facts), firm, facts} {
		if len(pool) == 0 {
			continue
		}
		ys := years(pool)
		if len(pool) >= 5 {
			return []int{quantile(ys, .05), quantile(ys, .95)}
		}
		lo, hi := ys[0], ys[0]
		for _, y := range ys {
			lo, hi = min(lo, y), max(hi, y)
		}
		return []int{lo, hi}
	}
	return nil
}

func firstN(fs []*fact, n int) []*fact {
	if len(fs) > n {
		return fs[:n]
	}
	if fs == nil {
		return []*fact{}
	}
	return fs
}

func tlWarnings(e tlEntity, facts []*fact) []tlWarning {
	out := []tlWarning{}
	born, died := lifeDates(e)
	acts := presence(facts)
	if born != 0 {
		var early []*fact
		for _, f := range facts {
			if (f.Basis == "explicit" || f.Basis == "case" || f.Basis == "quote") && f.End < born {
				early = append(early, f)
			}
		}
		if len(early) > 0 {
			out = append(out, tlWarning{"before birth", fmt.Sprintf("%d fact(s) dated before %d, the year of birth the graph has", len(early), born), firstN(early, 8)})
		}
	}
	if died != 0 {
		var late []*fact
		for _, f := range acts {
			if f.Start > died+1 {
				late = append(late, f)
			}
		}
		if len(late) > 0 {
			out = append(out, tlWarning{"after death", fmt.Sprintf("%d act(s) dated after %d, the year of death the graph has", len(late), died), firstN(late, 8)})
		}
	}
	if (e.Type == "person" || e.Type == "program") && len(acts) >= 5 {
		ys := years(acts)
		lo, hi := quantile(ys, .1), quantile(ys, .9)
		var odd []*fact
		for _, f := range acts {
			if f.End < lo-eraGap || f.Start > hi+eraGap {
				odd = append(odd, f)
			}
		}
		if len(odd) > 0 {
			out = append(out, tlWarning{"out of era", fmt.Sprintf("%d act(s) dated more than %d years outside the bulk of this "+
				"entity's dated acts (%d–%d): links that may belong to someone or something else", len(odd), eraGap, lo, hi), odd})
		}
	}
	if e.Type == "person" && len(acts) >= 4 {
		ys := years(acts)
		sort.Ints(ys)
		lo, hi := ys[len(ys)/20], ys[len(ys)-1-len(ys)/20]
		if hi-lo > workingLife {
			var a, b []*fact
			for _, f := range acts {
				if f.Start <= lo {
					a = append(a, f)
				}
				if f.End >= hi {
					b = append(b, f)
				}
			}
			fs := append(append([]*fact{}, firstN(a, 4)...), firstN(b, 4)...)
			out = append(out, tlWarning{"implausible span", fmt.Sprintf("firmly dated acts run from %d to %d (%d years): more than one "+
				"person may have been merged here", lo, hi, hi-lo), fs})
		}
	}
	return out
}

func floorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

func describeTimeline(t *timelineOut, limit int) string {
	e := t.Entity
	head := fmt.Sprintf("%s [%s] (entity %d): %d dated fact(s)", e.Name, e.Type, e.ID, len(t.Facts))
	if len(t.Active) > 0 {
		head += fmt.Sprintf(", active %d–%d", t.Active[0], t.Active[1])
	}
	if len(t.Undated) > 0 {
		n := 0
		for _, v := range t.Undated {
			n += v
		}
		head += fmt.Sprintf("; %d link(s) with no date found", n)
	}
	lines := []string{head}
	if len(t.Counts) > 0 {
		var parts []string
		for _, k := range tlConfOrder {
			if v, ok := t.Counts[k]; ok {
				parts = append(parts, fmt.Sprintf("%s %d", k, v))
			}
		}
		lines = append(lines, "dates from: "+strings.Join(parts, ", "))
	}
	for _, w := range t.Warnings {
		lines = append(lines, fmt.Sprintf("WARNING %s: %s", w.Kind, w.Detail))
		for _, f := range firstN(w.Facts, 4) {
			lines = append(lines, fmt.Sprintf("    %d  %s", f.Start, f.Text))
		}
	}
	facts := t.Facts
	if len(facts) > limit {
		var firm []*fact
		for _, f := range facts {
			if f.Basis == "explicit" || f.Basis == "case" {
				firm = append(firm, f)
			}
		}
		if len(firm) >= floorDiv(limit, 2) {
			facts = firm
		}
		facts = pySlice(facts, limit)
		all := len(facts) > 0
		for _, f := range facts {
			if f.Basis != "explicit" && f.Basis != "case" {
				all = false
			}
		}
		note := ""
		if all {
			note = ", firmly dated only"
		}
		lines = append(lines, fmt.Sprintf("(first %d shown%s)", len(facts), note))
	}
	for _, f := range facts {
		when := strconv.Itoa(f.Start)
		if f.End != f.Start {
			when += fmt.Sprintf("–%d", f.End)
		}
		src := ""
		if f.DocTitle != nil && *f.DocTitle != "" {
			page := "None"
			if f.PageLabel != nil && *f.PageLabel != "" {
				page = *f.PageLabel
			} else if f.PageIdx != nil {
				page = strconv.Itoa(*f.PageIdx)
			}
			src = fmt.Sprintf(" — %s, p.%s", Trunc(*f.DocTitle, 50), page)
		}
		lines = append(lines, fmt.Sprintf("%s  [%s, %s] %s%s", Rjust(when, 9), f.Category, f.Basis, Trunc(f.Text, 110), src))
	}
	return strings.Join(lines, "\n")
}

// pySlice is xs[:n] with Python's negative n.
func pySlice[T any](xs []T, n int) []T {
	if n < 0 {
		n = max(0, len(xs)+n)
	}
	return xs[:min(n, len(xs))]
}

func runTimeline(ctx context.Context, env *Env, a Args) (any, error) {
	refs := []string{a.Str("entity")}
	for _, x := range strings.Split(a.Str("others"), ",") {
		if x = PyStrip(x); x != "" {
			refs = append(refs, x)
		}
	}
	out := []*timelineOut{}
	for _, r := range refs {
		t, err := timeline(ctx, env, r)
		if err != nil {
			return nil, err
		}
		env.Say(describeTimeline(t, a.Int("limit")))
		out = append(out, t)
	}
	return out, nil
}
