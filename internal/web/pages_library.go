package web

// The library (/library), ported from dixie/web_library.py: search (titles and authors, or full text), facets
// with counts that take the other filters into account, sort and paging. Server-rendered; the page calls no
// JSON endpoints. Template: webassets/library.html.

import (
	"context"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"dixie/webassets"
)

func (s *Server) registerLibrary() {
	s.Handle("/library", http.HandlerFunc(s.libraryPage))
}

const libPerPage = 50

var libSortKeys = []string{"title", "added", "year_new", "year_old", "pages", "sightings"}

var libSorts = map[string][2]string{
	"title":     {"Title A–Z", "lower(x.title), x.id"},
	"added":     {"Recently added", "x.created_at DESC, x.id DESC"},
	"year_new":  {"Year, newest", "x.yr DESC NULLS LAST, lower(x.title)"},
	"year_old":  {"Year, oldest", "x.yr ASC NULLS LAST, lower(x.title)"},
	"pages":     {"Most pages", "x.pages DESC, lower(x.title)"},
	"sightings": {"Most sightings", "x.sightings DESC, lower(x.title)"},
}

var libFormats = map[string]string{"pdf": "Page images (PDF)", "image": "Image", "video": "Video / audio", "text": "Text only"}

const libFormatSQL = `CASE WHEN lower(d.meta->>'original_path') ~ '\.pdf$' THEN 'pdf' ` +
	`WHEN lower(d.meta->>'original_path') ~ '\.(png|jpe?g|gif|webp|tiff?|bmp)$' THEN 'image' ` +
	`WHEN lower(d.meta->>'original_path') ~ '\.(mp4|m4v|mov|webm|mkv|avi|mp3|m4a|wav|ogg|flac)$' ` +
	`THEN 'video' ELSE 'text' END`

const libYearSQL = `NULLIF(substring(coalesce(d.published, '') from '(1[5-9][0-9][0-9]|20[0-9][0-9])'), '')::int`

const libBase = `SELECT d.id, d.title, d.kind, d.author, d.published, d.created_at, d.tags, ` +
	`coalesce(c.name, '(no collection)') AS collection, ` + libFormatSQL + ` AS fmt, ` + libYearSQL + ` AS yr, ` +
	`coalesce(pg.n, 0) AS pages, coalesce(si.n, 0) AS sightings ` +
	`FROM documents d LEFT JOIN collections c ON c.id = d.collection_id ` +
	`LEFT JOIN (SELECT document_id, count(*) n FROM doc_pages GROUP BY 1) pg ON pg.document_id = d.id ` +
	`LEFT JOIN (SELECT document_id, count(*) n FROM sightings GROUP BY 1) si ON si.document_id = d.id`

// libHue is web_library._hue: a stable colour 1..4 for a collection name.
func libHue(name string) int { return int(crc32.ChecksumIEEE([]byte(name))%4) + 1 }

// libFilter is web_library.parse's dict. Y0/Y1 are 0 when unset.
type libFilter struct {
	Q, In        string
	C, K, F, Tag []string
	S            string
	Y0, Y1       int
	Sort         string
	Page         int64
}

var libYearRe = regexp.MustCompile(`^[0-9]{4}$`)

func libParse(qv url.Values) libFilter {
	last := func(k string) string {
		if v := qv[k]; len(v) > 0 {
			return v[len(v)-1]
		}
		return ""
	}
	many := func(k string) []string {
		var out []string
		for _, v := range qv[k] {
			if v != "" {
				out = append(out, v)
			}
		}
		return out
	}
	year := func(k string) int {
		v := libStrip(last(k))
		if libYearRe.MatchString(v) {
			n, _ := strconv.Atoi(v)
			return n
		}
		return 0
	}
	f := libFilter{Q: cutRunes(libStrip(last("q")), 200), In: "title", C: many("c"), K: many("k"), Tag: many("tag"),
		Y0: year("y0"), Y1: year("y1"), Sort: "title", Page: 1}
	if last("in") == "text" {
		f.In = "text"
	}
	for _, v := range many("f") {
		if _, ok := libFormats[v]; ok {
			f.F = append(f.F, v)
		}
	}
	if s := last("s"); s == "yes" || s == "no" {
		f.S = s
	}
	if s := last("sort"); libSorts[s][0] != "" {
		f.Sort = s
	}
	if p := last("page"); p != "" {
		if n, ok := pyInt(p); ok {
			f.Page = max(1, n)
		}
	}
	return f
}

// libStrip is Python's str.strip().
func libStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return len(pyFields(string(r))) == 0 })
}

func (f libFilter) where(skip string) (string, []any) {
	var cl []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if f.Q != "" {
		if f.In == "text" {
			cl = append(cl, "x.id IN (SELECT document_id FROM chunks WHERE tsv @@ websearch_to_tsquery('english', "+arg(f.Q)+"))")
		} else {
			words := pyFields(f.Q)
			if len(words) > 8 {
				words = words[:8]
			}
			for _, w := range words {
				p := arg("%" + w + "%")
				cl = append(cl, "(x.title ILIKE "+p+" OR coalesce(x.author, '') ILIKE "+p+")")
			}
		}
	}
	if len(f.C) > 0 && skip != "c" {
		cl = append(cl, "x.collection = ANY("+arg(f.C)+"::text[])")
	}
	if len(f.K) > 0 && skip != "k" {
		cl = append(cl, "x.kind = ANY("+arg(f.K)+"::text[])")
	}
	if len(f.F) > 0 && skip != "f" {
		cl = append(cl, "x.fmt = ANY("+arg(f.F)+"::text[])")
	}
	if len(f.Tag) > 0 && skip != "tag" {
		cl = append(cl, "x.tags @> "+arg(f.Tag)+"::text[]")
	}
	if f.S != "" && skip != "s" {
		if f.S == "yes" {
			cl = append(cl, "x.sightings > 0")
		} else {
			cl = append(cl, "x.sightings = 0")
		}
	}
	if f.Y0 != 0 && skip != "y" {
		cl = append(cl, "x.yr >= "+arg(f.Y0))
	}
	if f.Y1 != 0 && skip != "y" {
		cl = append(cl, "x.yr <= "+arg(f.Y1))
	}
	if len(cl) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(cl, " AND "), args
}

type libRow struct {
	ID                int64
	Title, Kind       string
	Author, Published *string
	CreatedAt         time.Time
	Tags              []string
	Collection, Fmt   string
	Pages, Sightings  int64
}

type libFacet struct {
	V string
	N int64
}

type libData struct {
	Total, Pages, All int64
	Rows              []libRow
	C, K, F, Tag      []libFacet
	S                 map[string]int64
	YLo, YHi          *int64
	YN                int64
}

func (s *Server) libQuery(ctx context.Context, f *libFilter) (*libData, error) {
	src := "(" + libBase + ") x"
	p := s.Pool
	d := &libData{S: map[string]int64{}}
	w, a := f.where("")
	if err := p.QueryRow(ctx, "SELECT count(*) FROM "+src+w, a...).Scan(&d.Total); err != nil {
		return nil, err
	}
	d.Pages = max(1, (d.Total+libPerPage-1)/libPerPage)
	f.Page = min(f.Page, d.Pages)
	rows, err := p.Query(ctx, fmt.Sprintf("SELECT x.id, x.title, x.kind, x.author, x.published, x.created_at, x.tags, x.collection, "+
		"x.fmt, x.pages, x.sightings FROM %s%s ORDER BY %s LIMIT %d OFFSET %d", src, w, libSorts[f.Sort][1], libPerPage,
		(f.Page-1)*libPerPage), a...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r libRow
		if err := rows.Scan(&r.ID, &r.Title, &r.Kind, &r.Author, &r.Published, &r.CreatedAt, &r.Tags, &r.Collection,
			&r.Fmt, &r.Pages, &r.Sightings); err != nil {
			rows.Close()
			return nil, err
		}
		d.Rows = append(d.Rows, r)
	}
	rows.Close()
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	facet := func(sql string, a []any) ([]libFacet, error) {
		rows, err := p.Query(ctx, sql, a...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []libFacet
		for rows.Next() {
			var x libFacet
			if err := rows.Scan(&x.V, &x.N); err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, rows.Err()
	}
	for _, kc := range []struct {
		key, col string
		dst      *[]libFacet
	}{{"c", "x.collection", &d.C}, {"k", "x.kind", &d.K}, {"f", "x.fmt", &d.F}} {
		w, a := f.where(kc.key)
		if *kc.dst, err = facet("SELECT "+kc.col+" AS v, count(*) AS n FROM "+src+w+" GROUP BY 1 ORDER BY 2 DESC, 1", a); err != nil {
			return nil, err
		}
	}
	w, a = f.where("s")
	ss, err := facet("SELECT CASE WHEN x.sightings > 0 THEN 'yes' ELSE 'no' END AS v, count(*) AS n FROM "+src+w+" GROUP BY 1", a)
	if err != nil {
		return nil, err
	}
	for _, x := range ss {
		d.S[x.V] = x.N
	}
	w, a = f.where("tag")
	if d.Tag, err = facet("SELECT t AS v, count(*) AS n FROM "+src+", unnest(x.tags) t"+w+" GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 30", a); err != nil {
		return nil, err
	}
	w, a = f.where("y")
	if err := p.QueryRow(ctx, "SELECT min(x.yr) lo, max(x.yr) hi, count(x.yr) n FROM "+src+w, a...).Scan(&d.YLo, &d.YHi, &d.YN); err != nil {
		return nil, err
	}
	err = p.QueryRow(ctx, "SELECT count(*) FROM documents").Scan(&d.All)
	return d, err
}

// libPair is one (key, value) of a URL's query, in order.
type libPair struct{ k, v string }

func libURLEncode(pairs []libPair) string {
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(p.k) + "=" + url.QueryEscape(p.v))
	}
	return b.String()
}

func libItoa(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// url is web_library._url: the library URL for filter g (already changed by the caller).
func (g libFilter) url(token string) string {
	pairs := []libPair{{"t", token}}
	if g.Q != "" {
		pairs = append(pairs, libPair{"q", g.Q})
		if g.In == "text" {
			pairs = append(pairs, libPair{"in", "text"})
		}
	}
	for _, kv := range []struct {
		k  string
		vs []string
	}{{"c", g.C}, {"k", g.K}, {"f", g.F}, {"tag", g.Tag}} {
		for _, v := range kv.vs {
			pairs = append(pairs, libPair{kv.k, v})
		}
	}
	for _, kv := range []libPair{{"s", g.S}, {"y0", libItoa(g.Y0)}, {"y1", libItoa(g.Y1)}} {
		if kv.v != "" {
			pairs = append(pairs, kv)
		}
	}
	if g.Sort != "title" {
		pairs = append(pairs, libPair{"sort", g.Sort})
	}
	if g.Page > 1 {
		pairs = append(pairs, libPair{"page", strconv.FormatInt(g.Page, 10)})
	}
	return "/library?" + libURLEncode(pairs)
}

func (f libFilter) list(key string) []string {
	switch key {
	case "c":
		return f.C
	case "k":
		return f.K
	case "f":
		return f.F
	}
	return f.Tag
}

// toggle is _toggle: add or remove v from the multi-select key, back to page 1.
func (f libFilter) toggle(key, v string) libFilter {
	cur := f.list(key)
	var nl []string
	found := false
	for _, x := range cur {
		if x == v {
			found = true
		} else {
			nl = append(nl, x)
		}
	}
	if !found {
		nl = append(append([]string(nil), cur...), v)
	}
	switch key {
	case "c":
		f.C = nl
	case "k":
		f.K = nl
	case "f":
		f.F = nl
	default:
		f.Tag = nl
	}
	f.Page = 1
	return f
}

func (f libFilter) withPage(p int64) libFilter { f.Page = p; return f }

func libHas(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func libFmtBadge(fmt_ string) string {
	hue := map[string]string{"pdf": "h3", "image": "h2", "video": "h4"}[fmt_]
	if hue == "" {
		return ""
	}
	return `<span class="pill fmt ` + hue + `">` + H(libFormats[fmt_]) + `</span>`
}

func libBool(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// libFacetTip is the tooltip of a filter link: it adds the filter, or takes it off when it is on.
func libFacetTip(on bool) string {
	if on {
		return "Remove this filter"
	}
	return "Show only the documents that match this"
}

func libFacetHTML(token string, f libFilter, key, title string, items []libFacet, label func(string) string, more int, dot bool) string {
	if len(items) == 0 {
		return ""
	}
	sel := f.list(key)
	var lis strings.Builder
	hidden := 0
	for i, it := range items {
		on := libHas(sel, it.V)
		cls := ""
		if i >= more && !on {
			cls = ` class="more"`
		}
		if i >= more && !on {
			hidden++
		}
		onc, box, sw := "", "", ""
		if on {
			onc, box = " class=on", "✓"
		}
		if dot {
			sw = fmt.Sprintf(`<i class="sw h%d"></i>`, libHue(it.V))
		}
		fmt.Fprintf(&lis, `<li%s><a href="%s" aria-pressed="%s" title="%s"%s><span class="box" aria-hidden="true">%s</span><span class="lab">%s%s</span><span class="n">%s</span></a></li>`,
			cls, H(f.toggle(key, it.V).url(token)), libBool(on), libFacetTip(on), onc, box, sw, H(label(it.V)), N(it.N))
	}
	extra := ""
	if len(items) > more && hidden > 0 {
		extra = fmt.Sprintf(`<details class="morebox"><summary title="Show or hide the rest of this list">%d more</summary></details>`, len(items)-more)
	}
	return `<section class="facet"><h3>` + H(title) + `</h3><ul>` + lis.String() + `</ul>` + extra + `</section>`
}

// hidden is _hidden: the filters as (name, value) pairs for a form's hidden inputs.
func (f libFilter) hidden(token string, drop ...string) []libPair {
	dr := func(k string) bool { return libHas(drop, k) }
	var pairs []libPair
	if !dr("t") {
		pairs = append(pairs, libPair{"t", token})
	}
	if f.Q != "" && !dr("q") {
		pairs = append(pairs, libPair{"q", f.Q})
		if f.In == "text" && !dr("in") {
			pairs = append(pairs, libPair{"in", "text"})
		}
	}
	for _, k := range []string{"c", "k", "f", "tag"} {
		if !dr(k) {
			for _, v := range f.list(k) {
				pairs = append(pairs, libPair{k, v})
			}
		}
	}
	for _, kv := range []libPair{{"s", f.S}, {"y0", libItoa(f.Y0)}, {"y1", libItoa(f.Y1)}, {"sort", f.Sort}} {
		if kv.v != "" && !dr(kv.k) && !(kv.k == "sort" && kv.v == "title") {
			pairs = append(pairs, kv)
		}
	}
	return pairs
}

func libHiddenInputs(pairs []libPair) string {
	var b strings.Builder
	for _, p := range pairs {
		b.WriteString(`<input type="hidden" name="` + p.k + `" value="` + H(p.v) + `">`)
	}
	return b.String()
}

func libPager(token string, f libFilter, page, pages int64) string {
	if pages <= 1 {
		return ""
	}
	show := map[int64]bool{1: true, pages: true}
	for p := max(1, page-2); p <= min(pages, page+2); p++ {
		show[p] = true
	}
	var out strings.Builder
	prev := int64(0)
	for p := int64(1); p <= pages; p++ {
		if !show[p] {
			continue
		}
		if p-prev > 1 {
			out.WriteString(`<span class="gap">…</span>`)
		}
		if p == page {
			fmt.Fprintf(&out, `<span class="cur" aria-current="page">%d</span>`, p)
		} else {
			fmt.Fprintf(&out, `<a href="%s">%d</a>`, H(f.withPage(p).url(token)), p)
		}
		prev = p
	}
	prevA, nextA := "", ""
	if page > 1 {
		prevA = `<a href="` + H(f.withPage(page-1).url(token)) + `" rel="prev">← Previous</a>`
	}
	if page < pages {
		nextA = `<a href="` + H(f.withPage(page+1).url(token)) + `" rel="next">Next →</a>`
	}
	return `<nav class="pager" aria-label="Pages">` + prevA + out.String() + nextA + `</nav>`
}

func libEmpty(token string, f libFilter) string {
	var tips []string
	if f.Q != "" && f.In != "text" {
		g := f
		g.Page, g.In = 1, "text"
		tips = append(tips, `<a href="`+H(g.url(token))+`">search the full text for “`+H(f.Q)+`”</a>`)
	}
	if len(f.C)+len(f.K)+len(f.F)+len(f.Tag) > 0 || f.S != "" || f.Y0 != 0 || f.Y1 != 0 {
		g := f
		g.C, g.K, g.F, g.Tag, g.S, g.Y0, g.Y1, g.Page = nil, nil, nil, nil, "", 0, 0, 1
		tips = append(tips, `<a href="`+H(g.url(token))+`">keep the search, drop the filters</a>`)
	}
	tips = append(tips, `<a href="/add?t=`+H(token)+`">add documents</a>`)
	return `<tr><td colspan="6" class="empty"><b>Nothing matches.</b><br>Try: ` + strings.Join(tips, " · ") + `</td></tr>`
}

func (s *Server) libRender(f libFilter, d *libData, token string) string {
	fmtLabel := func(v string) string {
		if l, ok := libFormats[v]; ok {
			return l
		}
		return v
	}
	id := func(v string) string { return v }
	side := []string{libFacetHTML(token, f, "c", "Collection", d.C, id, 12, true),
		libFacetHTML(token, f, "k", "Type", d.K, id, 12, false),
		libFacetHTML(token, f, "f", "Format", d.F, fmtLabel, 12, false)}
	var sl strings.Builder
	for _, v := range []string{"yes", "no"} {
		n := d.S[v]
		if n == 0 {
			continue
		}
		g := f
		g.Page = 1
		if f.S == v {
			g.S = ""
		} else {
			g.S = v
		}
		onc, box := "", ""
		if f.S == v {
			onc, box = " class=on", "✓"
		}
		lab := "Without sightings"
		if v == "yes" {
			lab = "With sightings"
		}
		fmt.Fprintf(&sl, `<li><a href="%s" aria-pressed="%s" title="%s"%s><span class="box" aria-hidden="true">%s</span><span class="lab">%s</span><span class="n">%s</span></a></li>`,
			H(g.url(token)), libBool(f.S == v), libFacetTip(f.S == v), onc, box, lab, N(n))
	}
	if sl.Len() > 0 {
		side = append(side, `<section class="facet"><h3>Sightings</h3><ul>`+sl.String()+`</ul></section>`)
	}
	if d.YN != 0 {
		side = append(side, `<section class="facet"><h3>Year</h3><form method="get" action="/library" class="years">`+
			libHiddenInputs(f.hidden(token, "y0", "y1", "page"))+
			fmt.Sprintf(`<input name="y0" inputmode="numeric" pattern="\d{4}" placeholder="%d" value="%s" aria-label="From year">`, *d.YLo, H(libItoa(f.Y0)))+
			fmt.Sprintf(`<span>–</span><input name="y1" inputmode="numeric" pattern="\d{4}" placeholder="%d" value="%s" aria-label="To year">`, *d.YHi, H(libItoa(f.Y1)))+
			`<button title="Show only documents from these years">Set</button></form><p class="k">`+N(d.YN)+` with a known year</p></section>`)
	}
	side = append(side, libFacetHTML(token, f, "tag", "Tags", d.Tag, id, 10, false))

	type chip struct{ t, u string }
	var chips []chip
	if f.Q != "" {
		t := "“" + f.Q + "”"
		if f.In == "text" {
			t += " in full text"
		}
		g := f
		g.Q, g.Page = "", 1
		chips = append(chips, chip{t, g.url(token)})
	}
	for _, kn := range [][2]string{{"c", ""}, {"k", "type: "}, {"f", "format: "}, {"tag", "#"}} {
		for _, v := range f.list(kn[0]) {
			lab := v
			if kn[0] == "f" {
				lab = fmtLabel(v)
			}
			chips = append(chips, chip{kn[1] + lab, f.toggle(kn[0], v).url(token)})
		}
	}
	if f.S != "" {
		t := "without sightings"
		if f.S == "yes" {
			t = "with sightings"
		}
		g := f
		g.S, g.Page = "", 1
		chips = append(chips, chip{t, g.url(token)})
	}
	if f.Y0 != 0 || f.Y1 != 0 {
		y0, y1 := libItoa(f.Y0), libItoa(f.Y1)
		if y0 == "" {
			y0 = "…"
		}
		if y1 == "" {
			y1 = "…"
		}
		g := f
		g.Y0, g.Y1, g.Page = 0, 0, 1
		chips = append(chips, chip{"years " + y0 + "–" + y1, g.url(token)})
	}
	var ch strings.Builder
	for _, c := range chips {
		fmt.Fprintf(&ch, `<a class="chip" href="%s" title="Remove this filter" aria-label="Remove filter %s">%s <span aria-hidden="true">×</span></a>`, H(c.u), H(c.t), H(c.t))
	}
	if len(chips) > 0 {
		ch.WriteString(`<a class="clear" href="/library?t=` + H(token) + `">Clear all</a>`)
	}

	var rows strings.Builder
	for _, r := range d.Rows {
		var meta []string
		for _, x := range []*string{r.Author, r.Published} {
			if x != nil && *x != "" {
				meta = append(meta, *x)
			}
		}
		var tags []string
		for i, t := range r.Tags {
			if i == 4 {
				break
			}
			tags = append(tags, `<a class="tag" href="`+H(f.toggle("tag", t).url(token))+`">#`+H(t)+`</a>`)
		}
		sg := `<span class="zero">0</span>`
		if r.Sightings != 0 {
			sg = `<b class="sg">` + N(r.Sightings) + `</b>`
		}
		coll := fmt.Sprintf(`<span class="pill dot h%d">%s</span>`, libHue(r.Collection), H(r.Collection))
		rows.WriteString(fmt.Sprintf(`<tr><td><a class="doc" href="/doc/%d?t=%s">%s</a>`, r.ID, H(token), H(r.Title)))
		if len(meta) > 0 {
			rows.WriteString("<div class=k>" + H(strings.Join(meta, " · ")) + "</div>")
		}
		if len(tags) > 0 {
			rows.WriteString("<div>" + strings.Join(tags, " ") + "</div>")
		}
		rows.WriteString(`<span class="mob">` + coll + libFmtBadge(r.Fmt) + `</span></td>` +
			`<td>` + coll + `</td>` +
			`<td><span class="kind">` + H(r.Kind) + `</span>` + libFmtBadge(r.Fmt) + `</td>` +
			`<td class="n">` + N(r.Pages) + `</td>` +
			`<td class="n">` + sg + `</td>` +
			`<td class="n k">` + r.CreatedAt.UTC().Format("2006-01-02") + `</td></tr>`)
	}
	total, page, pages := d.Total, f.Page, d.Pages
	first := int64(0)
	if total > 0 {
		first = (page-1)*libPerPage + 1
	}
	count := "<b>" + N(total) + "</b> documents"
	if len(chips) > 0 {
		count = "<b>" + N(total) + "</b> of " + N(d.All) + " documents"
	}
	if total > libPerPage {
		count += " · showing " + N(first) + "–" + N(min(page*libPerPage, total))
	}
	var sortOpts strings.Builder
	for _, k := range libSortKeys {
		sel := ""
		if f.Sort == k {
			sel = " selected"
		}
		sortOpts.WriteString(`<option value="` + k + `"` + sel + `>` + H(libSorts[k][0]) + `</option>`)
	}
	fmts := map[string]int64{}
	for _, x := range d.F {
		fmts[x.V] = x.N
	}
	type stat struct {
		lab, v, sub, u, g string
		on                bool
	}
	sub0 := "in the library"
	if len(chips) > 0 {
		sub0 = N(total) + " match"
	}
	stats := []stat{{"Documents", N(d.All), sub0, "/library?t=" + H(token), "", false}}
	{
		g := f
		g.Page = 1
		if f.S == "yes" {
			g.S = ""
		} else {
			g.S = "yes"
		}
		stats = append(stats, stat{"With sightings", N(d.S["yes"]), "have extracted sightings", H(g.url(token)), "g1", f.S == "yes"})
	}
	for _, x := range [][3]string{{"pdf", "Page images", "g3"}, {"video", "Video / audio", "g4"}, {"image", "Images", "g2"}} {
		sub := "open beside the picture"
		if x[0] == "pdf" {
			sub = "open beside the scan"
		} else if x[0] == "video" {
			sub = "open beside the player"
		}
		stats = append(stats, stat{x[1], N(fmts[x[0]]), sub, H(f.toggle("f", x[0]).url(token)), x[2], libHas(f.F, x[0])})
	}
	var st strings.Builder
	for _, x := range stats {
		on := ""
		if x.on {
			on = " on"
		}
		fmt.Fprintf(&st, `<a class="stat %s%s" href="%s" title="%s"><span class="lab">%s</span><span class="val">%s</span><span class="sub">%s</span></a>`,
			x.g, on, x.u, libFacetTip(x.on), H(x.lab), x.v, H(x.sub))
	}
	nColl := int64(0)
	for _, c := range d.C {
		if c.V != "(no collection)" {
			nColl++
		}
	}
	sub := fmt.Sprintf("%s documents in %d collection%s: search titles or full text, filter, open beside the scan", N(d.All), nColl, wnPlural(nColl))
	inText, inTitle := "", " checked"
	if f.In == "text" {
		inText, inTitle = " checked", ""
	}
	rowsHTML := rows.String()
	if rowsHTML == "" {
		rowsHTML = libEmpty(token, f)
	}
	bar := s.Nav(token, "Library", "library", "")
	return homeReplace(webassets.Get("library.html"), "__STYLE__", webassets.Get("style.css"),
		"__TOPBAR__", webassets.Get("topbar.html")+bar, "__TITLE__", H(s.Title), "__T__", H(token),
		"__SUB__", H(sub), "__STATS__", st.String(), "__Q__", H(f.Q), "__INTEXT__", inText, "__INTITLE__", inTitle,
		"__HIDDEN__", libHiddenInputs(f.hidden(token, "q", "in", "page", "t", "sort")), "__SORTOPTS__", sortOpts.String(),
		"__SIDE__", strings.Join(side, ""), "__CHIPS__", ch.String(), "__COUNT__", count, "__PAGER__", libPager(token, f, page, pages),
		"__ROWS__", rowsHTML)
}

func (s *Server) libraryPage(w http.ResponseWriter, r *http.Request) {
	f := libParse(r.URL.Query())
	d, err := s.libQuery(r.Context(), &f)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	homeWrite(w, s.libRender(f, d, r.URL.Query().Get("t")))
}
