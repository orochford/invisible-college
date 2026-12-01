package web

// Timelines (/timelines?e=<id>&e=<id>&q=), ported from dixie/web_timelines.py and the timeline builder in
// dixie/timelines.py: each entity's dated links on one time axis, with where each date came from, and the
// warnings (out of era, after death, before birth, implausible span) that usually mean a bad merge.

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/webassets"
)

func (s *Server) registerTimelines() {
	s.Handle("/timelines", http.HandlerFunc(s.timelinesPage))
}

var (
	tlRole        = grSet("works_for", "member_of", "leads", "affiliated_with", "founded")
	tlCase        = grSet("investigated", "witnessed", "participated_in", "testified_to")
	tlPublication = grSet("authored", "published")
	tlStatement   = grSet("supports", "contradicts", "claimed", "accused", "supported")
	tlPlace       = grSet("located_in")
	tlReported    = grSet("reported", "reports")
	tlPresence    = grSet("works_for", "member_of", "leads", "affiliated_with", "founded", "located_in", "witnessed",
		"participated_in", "testified_to")
	tlCategories = []string{"role", "case", "publication", "statement", "place"}
	tlRels       = []string{"accused", "affiliated_with", "authored", "claimed", "contradicts", "founded", "investigated", "leads",
		"located_in", "member_of", "participated_in", "published", "reported", "reports", "supported", "supports",
		"testified_to", "witnessed", "works_for"}
	tlConfidence = map[string]string{"explicit": "high", "case": "medium", "quote": "medium-low", "source": "low"}
	tlColors     = grObj{{"role", "#3b6fb6"}, {"case", "#c4572e"}, {"publication", "#4f8a3c"}, {"statement", "#8a5bb0"},
		{"place", "#8c7a3a"}}
)

const (
	tlWorkingLife = 80
	tlEraGap      = 40
	tlTTL         = 300 * time.Second
)

var (
	tlLifeRe = regexp.MustCompile(`\((?:b\.\s*)?(1[5-9]\d\d|20[0-2]\d)\s*[–-]\s*(1[5-9]\d\d|20[0-2]\d)\)`)
	tlBornRe = regexp.MustCompile(`(?i)\bborn\b[^.;]{0,40}?\b(1[5-9]\d\d|20[0-2]\d)\b`)
	tlDiedRe = regexp.MustCompile(`(?i)\bdied\b[^.;]{0,40}?\b(1[5-9]\d\d|20[0-2]\d)\b`)
)

// tlYearOK: _YEAR, 1500–2039.
func tlYearOK(y string) bool {
	return (y[0] == '1' && y[1] >= '5') || (y[0] == '2' && y[1] == '0' && y[2] <= '3')
}

// tlYear is _year: the first year in str(s), or 0.
func tlYear(s string) int {
	if ys := grYears(s, tlYearOK); len(ys) > 0 {
		return ys[0]
	}
	return 0
}

func tlCategory(rel, otherType string) string {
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
		if otherType == "event" {
			return "case"
		}
		return "statement"
	}
	return ""
}

func tlCatIndex(c string) int {
	for i, x := range tlCategories {
		if x == c {
			return i
		}
	}
	return len(tlCategories)
}

// tlCounter is a Counter turned into a dict: keys in the order first counted.
type tlCounter struct {
	keys []string
	n    map[string]int
}

func (c *tlCounter) add(k string) {
	if c.n == nil {
		c.n = map[string]int{}
	}
	if _, ok := c.n[k]; !ok {
		c.keys = append(c.keys, k)
	}
	c.n[k]++
}

func (c *tlCounter) obj() grObj {
	o := grObj{}
	for _, k := range c.keys {
		o = append(o, grKV{k, c.n[k]})
	}
	return o
}

type tlFact struct {
	Category, Rel       string
	Start, End          int
	DateFrom, DateTo    *string
	Basis, Text         string
	OtherID             int64
	Other, OtherType    string
	RelationID          int64
	Quote               string
	DocumentID, PageIdx *int64
	PageLabel, DocTitle *string
	SourceYear          int
}

func (f *tlFact) obj() grObj {
	var sy any
	if f.SourceYear != 0 {
		sy = f.SourceYear
	}
	return grObj{{"category", f.Category}, {"rel", f.Rel}, {"start", f.Start}, {"end", f.End}, {"date_from", f.DateFrom},
		{"date_to", f.DateTo}, {"basis", f.Basis}, {"confidence", tlConfidence[f.Basis]}, {"text", f.Text},
		{"other_id", f.OtherID}, {"other", f.Other}, {"other_type", f.OtherType}, {"relation_id", f.RelationID},
		{"quote", f.Quote}, {"document_id", f.DocumentID}, {"page_idx", f.PageIdx}, {"page_label", f.PageLabel},
		{"doc_title", f.DocTitle}, {"source_year", sy}}
}

func tlFirm(f *tlFact) bool { return f.Basis == "explicit" || f.Basis == "case" }

type tlWarning struct {
	Kind, Detail string
	Facts        []*tlFact
}

type grTimeline struct {
	ID                      int64
	Name, Type, Description string
	Aliases                 []string
	Attrs                   grObj
	Facts                   []*tlFact
	Undated                 tlCounter
	Warnings                []tlWarning
	Counts, ByCategory      tlCounter
	Active                  []int
}

func tlFacts(fs []*tlFact) []grObj {
	out := []grObj{}
	for _, f := range fs {
		out = append(out, f.obj())
	}
	return out
}

func (t *grTimeline) obj() grObj {
	ws := []grObj{}
	for _, w := range t.Warnings {
		ws = append(ws, grObj{{"kind", w.Kind}, {"detail", w.Detail}, {"facts", tlFacts(w.Facts)}})
	}
	var active any
	if t.Active != nil {
		active = t.Active
	}
	attrs := t.Attrs
	if attrs == nil {
		attrs = grObj{}
	}
	return grObj{{"entity", grObj{{"id", t.ID}, {"name", t.Name}, {"type", t.Type}, {"aliases", t.Aliases},
		{"description", t.Description}, {"attrs", attrs}}},
		{"facts", tlFacts(t.Facts)}, {"undated", t.Undated.obj()}, {"warnings", ws}, {"counts", t.Counts.obj()},
		{"by_category", t.ByCategory.obj()}, {"active", active}}
}

type grTimelineHit struct {
	t  *grTimeline
	at time.Time
}

type grSug struct {
	ID         int64
	Name, Type string
}

type tlNoEntity struct{ id int64 }

func (e tlNoEntity) Error() string { return "no entity matches " + strconv.FormatInt(e.id, 10) }

func tlQuantile(ys []int, q float64) int {
	s := append([]int{}, ys...)
	sort.Ints(s)
	i := int(math.RoundToEven(q * float64(len(s)-1)))
	return s[min(len(s)-1, max(0, i))]
}

func tlSpanYears(fs []*tlFact) []int {
	var ys []int
	for _, f := range fs {
		ys = append(ys, f.Start, f.End)
	}
	return ys
}

func tlPresenceOf(fs []*tlFact) []*tlFact {
	var out []*tlFact
	for _, f := range fs {
		if tlPresence[f.Rel] && tlFirm(f) {
			out = append(out, f)
		}
	}
	return out
}

func tlActiveRange(fs []*tlFact) []int {
	var firm []*tlFact
	for _, f := range fs {
		if tlFirm(f) {
			firm = append(firm, f)
		}
	}
	for _, pool := range [][]*tlFact{tlPresenceOf(fs), firm, fs} {
		if len(pool) == 0 {
			continue
		}
		ys := tlSpanYears(pool)
		if len(pool) >= 5 {
			return []int{tlQuantile(ys, .05), tlQuantile(ys, .95)}
		}
		lo, hi := ys[0], ys[0]
		for _, y := range ys {
			lo, hi = min(lo, y), max(hi, y)
		}
		return []int{lo, hi}
	}
	return nil
}

// tlLifeDates is life_dates: birth and death years from attrs born/died or the description.
func tlLifeDates(attrs grObj, desc string) (int, int) {
	str := func(v any) string {
		if !grTruthy(v) {
			return ""
		}
		return grStr(v)
	}
	born, died := tlYear(str(attrs.get("born"))), tlYear(str(attrs.get("died")))
	if born == 0 || died == 0 {
		if m := tlLifeRe.FindStringSubmatch(desc); m != nil {
			b, _ := strconv.Atoi(m[1])
			d, _ := strconv.Atoi(m[2])
			if born == 0 {
				born = b
			}
			if died == 0 {
				died = d
			}
		}
	}
	if born == 0 {
		if m := tlBornRe.FindStringSubmatch(desc); m != nil {
			born, _ = strconv.Atoi(m[1])
		}
	}
	if died == 0 {
		if m := tlDiedRe.FindStringSubmatch(desc); m != nil {
			died, _ = strconv.Atoi(m[1])
		}
	}
	return born, died
}

func tlWarnings(typ string, attrs grObj, desc string, facts []*tlFact) []tlWarning {
	var out []tlWarning
	born, died := tlLifeDates(attrs, desc)
	acts := tlPresenceOf(facts)
	cap8 := func(fs []*tlFact) []*tlFact {
		if len(fs) > 8 {
			return fs[:8]
		}
		return fs
	}
	if born != 0 {
		var early []*tlFact
		for _, f := range facts {
			if (f.Basis == "explicit" || f.Basis == "case" || f.Basis == "quote") && f.End < born {
				early = append(early, f)
			}
		}
		if len(early) > 0 {
			out = append(out, tlWarning{"before birth", strconv.Itoa(len(early)) + " fact(s) dated before " + strconv.Itoa(born) +
				", the year of birth the graph has", cap8(early)})
		}
	}
	if died != 0 {
		var late []*tlFact
		for _, f := range acts {
			if f.Start > died+1 {
				late = append(late, f)
			}
		}
		if len(late) > 0 {
			out = append(out, tlWarning{"after death", strconv.Itoa(len(late)) + " act(s) dated after " + strconv.Itoa(died) +
				", the year of death the graph has", cap8(late)})
		}
	}
	if (typ == "person" || typ == "program") && len(acts) >= 5 {
		ys := tlSpanYears(acts)
		lo, hi := tlQuantile(ys, .1), tlQuantile(ys, .9)
		var odd []*tlFact
		for _, f := range acts {
			if f.End < lo-tlEraGap || f.Start > hi+tlEraGap {
				odd = append(odd, f)
			}
		}
		if len(odd) > 0 {
			out = append(out, tlWarning{"out of era", strconv.Itoa(len(odd)) + " act(s) dated more than " + strconv.Itoa(tlEraGap) +
				" years outside the bulk of this entity's dated acts (" + strconv.Itoa(lo) + "–" + strconv.Itoa(hi) +
				"): links that may belong to someone or something else", odd})
		}
	}
	if typ == "person" && len(acts) >= 4 {
		ys := tlSpanYears(acts)
		sort.Ints(ys)
		lo, hi := ys[len(ys)/20], ys[len(ys)-1-len(ys)/20]
		if hi-lo > tlWorkingLife {
			var a, b []*tlFact
			for _, f := range acts {
				if f.Start <= lo && len(a) < 4 {
					a = append(a, f)
				}
			}
			for _, f := range acts {
				if f.End >= hi && len(b) < 4 {
					b = append(b, f)
				}
			}
			out = append(out, tlWarning{"implausible span", "firmly dated acts run from " + strconv.Itoa(lo) + " to " + strconv.Itoa(hi) +
				" (" + strconv.Itoa(hi-lo) + " years): more than one person may have been merged here", append(a, b...)})
		}
	}
	return out
}

// tlRecordYears is claims.record_years: for official records, the commonest year on their first pages before
// the release date. Ties go to the year seen first, so the page order matters: Python's string_agg has no ORDER
// BY and its page order changes with the query plan (asyncpg's generic plan after five runs differs from the
// first ones), so here the pages are read in order, which is what the generic plan gives in practice.
func tlRecordYears(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, docs []int64) (map[int64]int, error) {
	rows, err := q.Query(ctx, `SELECT d.id, d.published, string_agg(p.text, ' ' ORDER BY p.idx) AS txt FROM documents d
		JOIN collections c ON c.id=d.collection_id AND c.kind='records'
		JOIN doc_pages p ON p.document_id=d.id AND p.idx < 3 WHERE d.id = ANY($1::int[]) GROUP BY d.id, d.published`, docs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	yearOf := func(y string) bool { return (y[0] == '1' && y[1] >= '6') || (y[0] == '2' && y[1] == '0') }
	recOK := func(y string) bool {
		return (y[0] == '1' && y[1] == '9' && y[2] >= '2') || (y[0] == '2' && y[1] == '0' && y[2] <= '2')
	}
	for rows.Next() {
		var id int64
		var pub, txt *string
		if err := rows.Scan(&id, &pub, &txt); err != nil {
			return nil, err
		}
		release := 2100
		if ys := grYears(grDeref(pub), yearOf); len(ys) > 0 {
			release = ys[0]
		}
		var c tlCounter
		for _, y := range grYears(grDeref(txt), recOK) {
			if y < release {
				c.add(strconv.Itoa(y))
			}
		}
		best, bn := "", 0
		for _, k := range c.keys {
			if c.n[k] > bn {
				best, bn = k, c.n[k]
			}
		}
		if best != "" {
			out[id], _ = strconv.Atoi(best)
		}
	}
	return out, rows.Err()
}

func tlCaseYear(attrDate *string, name string, aliases, dates []string) int {
	if y := tlYear(grDeref(attrDate)); y != 0 {
		return y
	}
	for _, n := range append([]string{name}, aliases...) {
		if y := tlYear(n); y != 0 {
			return y
		}
	}
	var ys []int
	for _, d := range dates {
		if y := tlYear(d); y != 0 {
			ys = append(ys, y)
		}
	}
	if len(ys) == 0 {
		return 0
	}
	var c tlCounter
	for _, y := range ys {
		c.add(strconv.Itoa(y))
	}
	keys := append([]string{}, c.keys...)
	sort.SliceStable(keys, func(i, j int) bool { return c.n[keys[i]] > c.n[keys[j]] })
	top, n, second := keys[0], c.n[keys[0]], 0
	if len(keys) > 1 {
		second = c.n[keys[1]]
	}
	if n >= 2 && n > second {
		y, _ := strconv.Atoi(top)
		return y
	}
	if len(ys) == 1 {
		return ys[0]
	}
	return 0
}

func tlQuoteYear(quote string, ceiling int) int {
	set := map[int]bool{}
	for _, y := range grYears(quote, tlYearOK) {
		if ceiling == 0 || y <= ceiling {
			set[y] = true
		}
	}
	if len(set) == 1 {
		for y := range set {
			return y
		}
	}
	return 0
}

// tlTimeline is timelines.timeline(repo, id), cached for five minutes.
func (s *Server) tlTimeline(ctx context.Context, id int64) (*grTimeline, error) {
	t := &grTimeline{}
	var attrs []byte
	err := s.Pool.QueryRow(ctx, "SELECT id, name, type, aliases, description, attrs FROM entities WHERE id=$1", id).
		Scan(&t.ID, &t.Name, &t.Type, &t.Aliases, &t.Description, &attrs)
	if err == pgx.ErrNoRows {
		return nil, tlNoEntity{id}
	}
	if err != nil {
		return nil, err
	}
	st := s.gr()
	st.mu.Lock()
	hit, ok := st.timeline[id]
	st.mu.Unlock()
	if ok && time.Since(hit.at) < tlTTL {
		return hit.t, nil
	}
	if t.Aliases == nil {
		t.Aliases = []string{}
	}
	t.Attrs = grObjOf(grDecode(attrs))
	rows, err := s.Pool.Query(ctx, `SELECT r.id, r.rel, r.src_id, r.date_from, r.date_to,
		o.id AS other_id, o.name AS other, o.type AS other_type,
		v.quote, v.document_id, v.page_idx, d.title AS doc_title, d.published, p.label AS page_label
		FROM relations r
		JOIN entities o ON o.id = CASE WHEN r.src_id = $1 THEN r.dst_id ELSE r.src_id END
		LEFT JOIN LATERAL (SELECT quote, document_id, page_idx FROM evidence WHERE relation_id = r.id
		                   ORDER BY length(quote) DESC LIMIT 1) v ON true
		LEFT JOIN documents d ON d.id = v.document_id
		LEFT JOIN collections c ON c.id = d.collection_id
		LEFT JOIN doc_pages p ON p.document_id = v.document_id AND p.idx = v.page_idx
		WHERE (r.src_id = $1 OR r.dst_id = $1) AND r.src_id <> r.dst_id AND r.rel = ANY($2::text[])`, id, tlRels)
	if err != nil {
		return nil, err
	}
	type row struct {
		id, src, other    int64
		rel, oname, otype string
		from, to          *string
		quote             *string
		doc, page         *int64
		title, pub, label *string
	}
	rs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.rel, &x.src, &x.from, &x.to, &x.other, &x.oname, &x.otype, &x.quote, &x.doc, &x.page,
			&x.title, &x.pub, &x.label)
	})
	if err != nil {
		return nil, err
	}
	var cases []int64
	docSet := map[int64]bool{}
	var docs []int64
	for _, r := range rs {
		if r.otype == "event" {
			cases = append(cases, r.other)
		}
		if r.doc != nil && !docSet[*r.doc] {
			docSet[*r.doc] = true
			docs = append(docs, *r.doc)
		}
	}
	caseYear := map[int64]int{}
	if len(cases) > 0 {
		crows, err := s.Pool.Query(ctx, `SELECT e.id, e.name, e.aliases, e.attrs->>'date' AS attr_date,
			(SELECT array_agg(coalesce(r.date_from, r.date_to)) FROM relations r
			 WHERE (r.src_id = e.id OR r.dst_id = e.id) AND coalesce(r.date_from, r.date_to) IS NOT NULL) AS dates
			FROM entities e WHERE e.id = ANY($1::int[])`, cases)
		if err != nil {
			return nil, err
		}
		for crows.Next() {
			var cid int64
			var name string
			var aliases, dates []string
			var ad *string
			if err := crows.Scan(&cid, &name, &aliases, &ad, &dates); err != nil {
				crows.Close()
				return nil, err
			}
			caseYear[cid] = tlCaseYear(ad, name, aliases, dates)
		}
		crows.Close()
		if err := crows.Err(); err != nil {
			return nil, err
		}
	}
	recYear := map[int64]int{}
	if len(docs) > 0 {
		if recYear, err = tlRecordYears(ctx, s.Pool, docs); err != nil {
			return nil, err
		}
	}
	for _, r := range rs {
		cat := tlCategory(r.rel, r.otype)
		if cat == "" {
			continue
		}
		docYear := 0
		if r.doc != nil {
			docYear = recYear[*r.doc]
		}
		if docYear == 0 {
			docYear = tlYear(grDeref(r.pub))
		}
		var start, end int
		var basis string
		yf, yt := tlYear(grDeref(r.from)), tlYear(grDeref(r.to))
		switch {
		case yf != 0 || yt != 0:
			start, end, basis = yf, yt, "explicit"
			if start == 0 {
				start = yt
			}
			if end == 0 {
				end = yf
			}
		case cat == "case" && caseYear[r.other] != 0:
			start, end, basis = caseYear[r.other], caseYear[r.other], "case"
		default:
			if y := tlQuoteYear(grDeref(r.quote), docYear); y != 0 {
				start, end, basis = y, y, "quote"
			} else if docYear != 0 {
				start, end, basis = docYear, docYear, "source"
			} else {
				t.Undated.add(cat)
				continue
			}
		}
		text := r.oname + " " + r.rel + " " + t.Name
		if r.src == t.ID {
			text = t.Name + " " + r.rel + " " + r.oname
		}
		t.Facts = append(t.Facts, &tlFact{Category: cat, Rel: r.rel, Start: min(start, end), End: max(start, end),
			DateFrom: r.from, DateTo: r.to, Basis: basis, Text: text, OtherID: r.other, Other: r.oname, OtherType: r.otype,
			RelationID: r.id, Quote: grCut(grJoinWords(grDeref(r.quote)), 400), DocumentID: r.doc, PageIdx: r.page,
			PageLabel: r.label, DocTitle: r.title, SourceYear: docYear})
	}
	sort.SliceStable(t.Facts, func(i, j int) bool {
		a, b := t.Facts[i], t.Facts[j]
		if a.Start != b.Start {
			return a.Start < b.Start
		}
		if a.End != b.End {
			return a.End < b.End
		}
		if ca, cb := tlCatIndex(a.Category), tlCatIndex(b.Category); ca != cb {
			return ca < cb
		}
		return a.Text < b.Text
	})
	t.Warnings = tlWarnings(t.Type, t.Attrs, t.Description, t.Facts)
	for _, f := range t.Facts {
		t.Counts.add(f.Basis)
	}
	for _, f := range t.Facts {
		t.ByCategory.add(f.Category)
	}
	odd := map[*tlFact]bool{}
	for _, w := range t.Warnings {
		if w.Kind == "out of era" {
			for _, f := range w.Facts {
				odd[f] = true
			}
		}
	}
	var keep []*tlFact
	for _, f := range t.Facts {
		if !odd[f] {
			keep = append(keep, f)
		}
	}
	t.Active = tlActiveRange(keep)
	st.mu.Lock()
	st.timeline[id] = grTimelineHit{t, time.Now()}
	st.mu.Unlock()
	return t, nil
}

func (s *Server) tlSuggestions(ctx context.Context) ([]grSug, error) {
	st := s.gr()
	st.mu.Lock()
	if st.sug != nil && time.Since(st.sugAt) < 600*time.Second {
		sg := st.sug
		st.mu.Unlock()
		return sg, nil
	}
	st.mu.Unlock()
	rows, err := s.Pool.Query(ctx, `SELECT e.id, e.name, e.type FROM (SELECT id, sum(n) AS n FROM (SELECT src_id AS id, count(*) AS n
		FROM relations GROUP BY 1 UNION ALL SELECT dst_id, count(*) FROM relations GROUP BY 1) u
		GROUP BY id) x JOIN entities e ON e.id = x.id WHERE e.type IN ('person','org','program')
		ORDER BY x.n DESC LIMIT 60`)
	if err != nil {
		return nil, err
	}
	sg, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grSug, error) {
		var x grSug
		return x, r.Scan(&x.ID, &x.Name, &x.Type)
	})
	if err != nil {
		return nil, err
	}
	if sg == nil {
		sg = []grSug{}
	}
	st.mu.Lock()
	st.sug, st.sugAt = sg, time.Now()
	st.mu.Unlock()
	return sg, nil
}

// tlQS is _qs: urlencode([("t", token)] + [("e", id) ...]).
func tlQS(token string, ids []int64) string {
	kv := []string{"t", token}
	for _, i := range ids {
		kv = append(kv, "e", strconv.FormatInt(i, 10))
	}
	return grEnc(kv...)
}

func tlFactRow(token string, f *tlFact) string {
	when := strconv.Itoa(f.Start)
	if f.End != f.Start {
		when += "–" + strconv.Itoa(f.End)
	}
	src := ""
	if f.DocumentID != nil {
		kv := []string{"t", token}
		if f.PageIdx != nil {
			kv = append(kv, "p", strconv.FormatInt(*f.PageIdx, 10))
		}
		if f.Quote != "" {
			ws := pyFields(f.Quote)
			if len(ws) > 12 {
				ws = ws[:12]
			}
			kv = append(kv, "q", strings.Join(ws, " "))
		}
		where := grDeref(f.PageLabel)
		if where == "" && f.PageIdx != nil {
			where = "page " + strconv.FormatInt(*f.PageIdx+1, 10)
		}
		src = `<a href="/doc/` + strconv.FormatInt(*f.DocumentID, 10) + `?` + H(grEnc(kv...)) + `">` + H(grCut(grDeref(f.DocTitle), 70))
		if where != "" {
			src += ", p. " + H(where)
		}
		src += `</a>`
	}
	other := `<a href="/graph/entity/` + strconv.FormatInt(f.OtherID, 10) + `?t=` + H(token) + `">` + H(f.Other) + `</a>`
	color := "var(--ink-2)"
	if c := tlColors.get(f.Category); c != nil {
		color = c.(string)
	}
	loose := ""
	if !tlFirm(f) {
		loose = " (loose)"
	}
	out := `<tr><td class="y">` + when + `</td><td><span class="pill" style="color:` + color + `">` + H(f.Category) +
		`</span><div class="k">` + H(f.Basis) + loose + `</div></td><td>` + H(f.Rel) + ` ` + other
	if f.Quote != "" {
		out += `<div class="k">“` + H(grCut(f.Quote, 240)) + `”</div>`
	}
	return out + `</td><td>` + src + `</td></tr>`
}

func tlSuggest(token string, ids []int64, sug []grSug) string {
	if len(sug) == 0 {
		return ""
	}
	var rows strings.Builder
	for _, g := range [][2]string{{"person", "People"}, {"org", "Organisations"}, {"program", "Programmes"}} {
		var got []grSug
		for _, m := range sug {
			if m.Type == g[0] && len(got) < 8 {
				got = append(got, m)
			}
		}
		if len(got) == 0 {
			continue
		}
		rows.WriteString(`<div class="sg"><span class="k">` + g[1] + `</span> `)
		for _, m := range got {
			rows.WriteString(`<a class="pick t-` + g[0] + `" href="/timelines?` + H(tlQS(token, append(append([]int64{}, ids...), m.ID))) + `">` + H(m.Name) + `</a>`)
		}
		rows.WriteString("</div>")
	}
	return `<div class="panel start"><h2>Start with someone</h2><p class="k" style="margin:0 0 8px;font-size:13px">The most ` +
		`connected in the graph. Add two or three to see who overlapped with whom.</p>` + rows.String() + "</div>"
}

type tlMatch struct {
	ID         int64
	Name, Type string
	N          int64
}

func (s *Server) timelinesPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	qp := r.URL.Query()
	token := qp.Get("t")
	var ids []int64
	es := qp["e"]
	if len(es) > 8 {
		es = es[:8]
	}
	for _, v := range es {
		v = grStrip(v)
		if v == "" || strings.Trim(v, "0123456789") != "" {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			continue
		}
		dup := false
		for _, i := range ids {
			dup = dup || i == n
		}
		if !dup {
			ids = append(ids, n)
		}
	}
	q := grCut(grStrip(qp.Get("q")), 200)
	var matches []tlMatch
	errText := ""
	if q != "" {
		rows, err := s.Pool.Query(ctx, `SELECT e.id, e.name, e.type, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR
			r.dst_id=e.id) AS n FROM entities e WHERE e.type IN ('person','org','program') AND
			(e.name ILIKE '%' || $1 || '%' OR EXISTS (SELECT 1 FROM unnest(e.aliases) a WHERE a ILIKE
			'%' || $1 || '%')) ORDER BY n DESC LIMIT 12`, q)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		matches, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (tlMatch, error) {
			var m tlMatch
			return m, r.Scan(&m.ID, &m.Name, &m.Type, &m.N)
		})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		second := int64(0)
		if len(matches) > 1 {
			second = matches[1].N
		}
		if len(matches) == 1 || (len(matches) > 0 && matches[0].N >= 5*max(1, second)) {
			ids = append(ids, matches[0].ID)
			matches = nil
		} else if len(matches) == 0 {
			errText = "nothing matches “" + q + "”"
		}
	}
	var sug []grSug
	if len(ids) == 0 && len(matches) == 0 {
		var err error
		if sug, err = s.tlSuggestions(ctx); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	var data []*grTimeline
	for _, i := range ids {
		t, err := s.tlTimeline(ctx, i)
		if err != nil {
			if ne, ok := err.(tlNoEntity); ok {
				errText = ne.Error()
				continue
			}
			http.Error(w, err.Error(), 500)
			return
		}
		data = append(data, t)
	}
	s.grShell(w, "Timelines", "<style>"+webassets.Get("timelines.css")+"</style>"+tlPageHTML(token, data, q, matches, errText, sug),
		token, "Timelines")
}

func tlPageHTML(token string, data []*grTimeline, q string, matches []tlMatch, errText string, sug []grSug) string {
	ids := []int64{}
	for _, t := range data {
		ids = append(ids, t.ID)
	}
	var chips strings.Builder
	for _, t := range data {
		var rest []int64
		for _, i := range ids {
			if i != t.ID {
				rest = append(rest, i)
			}
		}
		chips.WriteString(`<span class="pill info">` + H(t.Name) + `<a href="/timelines?` + H(tlQS(token, rest)) + `" ` +
			`aria-label="remove ` + H(t.Name) + `" title="Take ` + H(t.Name) + ` off the timeline">×</a></span>`)
	}
	var form strings.Builder
	form.WriteString(`<form class="tl-form filters" method="get" action="/timelines"><input type="hidden" name="t" value="` + H(token) + `">`)
	for _, i := range ids {
		form.WriteString(`<input type="hidden" name="e" value="` + strconv.FormatInt(i, 10) + `">`)
	}
	form.WriteString(`<input type="search" name="q" value="` + H(q) + `" placeholder="Add a person, organisation or programme" ` +
		`aria-label="Add an entity"><button class="btn" title="Add this entity's timeline beside the others">Add</button>`)
	if len(ids) > 0 {
		form.WriteString(`<a class="btn ghost" href="/timelines?t=` + H(token) + `" title="Remove every entity and start again">Clear</a>`)
	}
	form.WriteString(`</form>`)
	found := ""
	if len(matches) > 0 {
		var b strings.Builder
		b.WriteString(`<div class="panel"><h2>Pick one</h2><div class="tblwrap"><table><thead><tr><th>Name</th><th>Type</th>` +
			`<th class="n">Links</th></tr></thead><tbody>`)
		for _, m := range matches {
			b.WriteString(`<tr><td><a href="/timelines?` + H(tlQS(token, append(append([]int64{}, ids...), m.ID))) + `">` + H(m.Name) + `</a></td>` +
				`<td><span class="type tc-` + H(m.Type) + `">` + H(m.Type) + `</span></td><td class="n">` + N(m.N) + `</td></tr>`)
		}
		b.WriteString("</tbody></table></div></div>")
		found = b.String()
	}
	var legend strings.Builder
	legend.WriteString(`<div class="legend">`)
	for _, kv := range tlColors {
		c := kv.V.(string)
		legend.WriteString(`<span style="color:` + c + `"><i style="background:` + c + `"></i>` + kv.K + `</span>`)
	}
	legend.WriteString(`<span><i style="background:var(--ink-3)"></i>solid: the link's own date or the case's date</span>` +
		`<span><i class="hollow"></i>hollow: a year in the quote, or only the source's date</span></div>`)
	var b strings.Builder
	b.WriteString(`<div class="phead"><div><h1>Timelines</h1><p>Who was where, and when: people, organisations and programmes ` +
		`side by side on one time axis, each mark dated and linked to the page it comes from</p></div></div>`)
	if len(data) > 0 {
		nF, nFirm, nW := 0, 0, 0
		lo, hi, any := 0, 0, false
		for _, t := range data {
			nF += len(t.Facts)
			nW += len(t.Warnings)
			for _, f := range t.Facts {
				if tlFirm(f) {
					nFirm++
				}
			}
			if t.Active != nil {
				if !any {
					lo, hi, any = t.Active[0], t.Active[1], true
				}
				lo, hi = min(lo, t.Active[0]), max(hi, t.Active[1])
			}
		}
		span := "–"
		if any {
			span = strconv.Itoa(lo) + "–" + strconv.Itoa(hi)
		}
		tag, cls, end := "div", "", "div"
		if nW > 0 {
			tag, cls, end = "a href=#w0", " g1", "a"
		}
		b.WriteString(`<div class="statgrid">` +
			`<div class="stat g3"><span class="lab">On the chart</span><span class="val">` + strconv.Itoa(len(data)) + `</span>` +
			`<span class="sub">up to 8 at once</span></div>` +
			`<div class="stat"><span class="lab">Dated facts</span><span class="val">` + N(int64(nF)) + `</span>` +
			`<span class="sub">roles, cases, publications, statements</span></div>` +
			`<div class="stat g2"><span class="lab">Firmly dated</span><span class="val">` + N(int64(nFirm)) + `</span>` +
			`<span class="sub">the link's or the case's own date</span></div>` +
			`<div class="stat g4"><span class="lab">Active years</span><span class="val">` + span + `</span>` +
			`<span class="sub">middle 90% of firm dates</span></div>` +
			`<` + tag + ` class="stat` + cls + `"><span class="lab">Warnings</span><span class="val">` + strconv.Itoa(nW) + `</span>` +
			`<span class="sub">out of era, after death, implausible</span></` + end + `></div>`)
	}
	b.WriteString(form.String())
	if chips.Len() > 0 {
		b.WriteString(`<div class="chips">` + chips.String() + `</div>`)
	}
	b.WriteString(found)
	if errText != "" {
		b.WriteString(`<p class="k" style="margin:0;font-size:13px">` + H(errText) + `</p>`)
	}
	if len(data) == 0 && len(matches) == 0 {
		b.WriteString(tlSuggest(token, ids, sug))
	}
	if len(data) > 0 {
		b.WriteString(`<div class="panel"><h2>Chart</h2><div class="ctl">` +
			`<label><input type="checkbox" id="firm-only"> firmly dated only</label>` +
			`<label><input type="checkbox" id="full"> whole range (not just the active years)</label></div>` +
			legend.String() + `<div id="gantt" style="position:relative"><div id="tl-tip"></div></div>` +
			`<p class="k">Dates come from, in order of trust: the link's own date; the date of the case it ` +
			`links to; a single year written in the quote; or only the date of the source it was read in ` +
			`(for official records, the record's own date). A source date dates the telling, not the act. ` +
			`An explicit date on a case link is usually the case's date. The grey bar under each lane is the ` +
			`middle 90% of its firmly dated acts. Click a mark for its page.</p></div>`)
		wi := 0
		for _, t := range data {
			eid := strconv.FormatInt(t.ID, 10)
			var counts []string
			for _, k := range t.Counts.keys {
				counts = append(counts, k+" "+strconv.Itoa(t.Counts.n[k]))
			}
			head := `<h2><a href="/graph/entity/` + eid + `?t=` + H(token) + `" style="text-decoration:none">` + H(t.Name) + `</a> ` +
				`<span class="type tc-` + H(t.Type) + `">` + H(t.Type) + `</span>` +
				`<span class="pill muted">` + strconv.Itoa(len(t.Facts)) + ` dated facts</span>`
			if t.Active != nil {
				head += `<span class="pill h4">active ` + strconv.Itoa(t.Active[0]) + `–` + strconv.Itoa(t.Active[1]) + `</span>`
			}
			head += `</h2><div class="k" style="margin:-4px 0 10px">dates from ` + strings.Join(counts, ", ") + `</div>`
			var warn strings.Builder
			for _, wn := range t.Warnings {
				warn.WriteString(`<div class="panel warn" id="w` + strconv.Itoa(wi) + `"><b>` + H(wn.Kind) + `</b>: ` + H(wn.Detail) +
					`<div class="facts-wrap"><table class="facts">`)
				for i, f := range wn.Facts {
					if i == 20 {
						break
					}
					warn.WriteString(tlFactRow(token, f))
				}
				warn.WriteString("</table></div></div>")
				wi++
			}
			var firm []*tlFact
			for _, f := range t.Facts {
				if tlFirm(f) {
					firm = append(firm, f)
				}
			}
			shown, label := firm, "Firmly dated facts"
			if len(firm) == 0 {
				shown, label = t.Facts, "Facts"
			}
			var rows strings.Builder
			for i, f := range shown {
				if i == 300 {
					break
				}
				rows.WriteString(tlFactRow(token, f))
			}
			b.WriteString(`<div class="panel">` + head + warn.String() + `<details class="facts-d"><summary>` +
				label + ` (` + strconv.Itoa(len(shown)) + `)</summary>` +
				`<div class="tblwrap"><table class="tbl facts"><thead><tr><th>When</th><th>Kind</th><th>Fact</th>` +
				`<th>Source</th></tr></thead><tbody>` + rows.String() + `</tbody></table></div></details></div>`)
		}
	}
	objs := []grObj{}
	for _, t := range data {
		objs = append(objs, t.obj())
	}
	script := webassets.Get("timelines.js.html")
	script = strings.ReplaceAll(script, "__TOKEN__", grJS(token))
	script = strings.ReplaceAll(script, "__DATA__", grJS(objs))
	script = strings.ReplaceAll(script, "__COLORS__", grJS(tlColors))
	b.WriteString(script)
	return b.String()
}
