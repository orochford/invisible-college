package web

// /atlas and /atlas/sky/<id>, ported from dixie/atlas.py (atlas_html, the lean web-UI page), webui.py's atlas route
// (page cached for 60 s; a Trends/families/flaps selection from ?d= ?k=&v= ?c= ?from= ... goes into the
// atlas-only slot). Its case card's /atlas/sky/<id> is ported with web_crossref in pages_reader.go. The selection itself is web_trends.atlas_filter, using the
// trends rows (pages_trends.go). The page embeds every sighting as JSON (tens of MB), so it is built once, kept
// gzipped as well, and the per-request selection is spliced into the cached bytes.

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/webassets"
)

var atlasCols = []string{"id", "date", "year", "lat", "lon", "prec", "place", "country", "group", "outcome", "expl", "summary",
	"doc", "doc_id", "page", "coll", "sky", "light", "event", "ev_docs", "ev_colls", "cls", "shape", "sensors",
	"time", "manual"}

const atlasTokenSlot = "atlas-token-slot"
const atlasOnlySlot = `<script id="atlas-only" type="application/json">null</script>`

func atlasGroup(outcome, cls *string) string {
	o := strings.ToLower(sp(outcome))
	c := sp(cls)
	switch {
	case strings.HasPrefix(c, "D") || strings.HasPrefix(o, "unresolved"):
		return "unexplained"
	case strings.HasPrefix(o, "resolved") || strings.HasPrefix(o, "hoax"):
		return "explained"
	case strings.HasPrefix(o, "insufficient") || strings.HasPrefix(o, "under analysis") || (cls != nil && c == "C"):
		return "insufficient"
	}
	return "unstated"
}

var atlasWorld struct {
	once sync.Once
	js   string
	err  error
}

// atlasWorldJSON is json.dumps(_world(), separators=(",", ":")) (ensure_ascii on), computed once.
func atlasWorldJSON() (string, error) {
	atlasWorld.once.Do(func() {
		b, err := worldJSON()
		if err != nil {
			atlasWorld.err = err
			return
		}
		atlasWorld.js = pyDumpsC(grDecode(b), true)
	})
	return atlasWorld.js, atlasWorld.err
}

func atlasOptStr(b *strings.Builder, p *string) {
	if p == nil {
		b.WriteString("null")
	} else {
		grQuote(b, *p)
	}
}

func atlasOptInt(b *strings.Builder, p *int64) {
	if p == nil {
		b.WriteString("null")
	} else {
		b.WriteString(strconv.FormatInt(*p, 10))
	}
}

// atlasHTML is atlas_html(repo, title, full=False): the page without the skeleton.
func (s *Server) atlasHTML(ctx context.Context, title string, now time.Time) (string, error) {
	rows, err := s.Pool.Query(ctx,
		"SELECT s.id, s.date, s.year, s.lat, s.lon, s.geo_precision, s.location, s.country, s.outcome, "+
			"s.explanation, s.summary, d.title AS doc, s.document_id, s.page_idx, c.name AS coll, k.summary AS sky, "+
			"k.data->>'light' AS light, es.event_id, e.n_documents, e.n_collections, s.source_class, s.shape, "+
			"s.sensors, s.time_of_day, s.origin FROM sightings s JOIN documents d ON d.id=s.document_id "+
			"LEFT JOIN collections c ON c.id=d.collection_id LEFT JOIN sky_checks k ON k.sighting_id=s.id "+
			"LEFT JOIN event_sightings es ON es.sighting_id=s.id LEFT JOIN events e ON e.id=es.event_id "+
			"WHERE s.review IS DISTINCT FROM 'dropped' "+
			"ORDER BY s.year NULLS LAST, s.date NULLS LAST, s.id")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type row struct {
		id, docID                                                   int64
		year, pageIdx, eventID, nDocs, nColls                       *int64
		lat, lon                                                    *float64
		date, prec, loc, country, outcome, expl, summary, doc, coll *string
		sky, light, cls, shape, tod, origin                         *string
		sensors                                                     []string
	}
	var all []row
	collSet := map[string]bool{}
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.id, &x.date, &x.year, &x.lat, &x.lon, &x.prec, &x.loc, &x.country, &x.outcome, &x.expl,
			&x.summary, &x.doc, &x.docID, &x.pageIdx, &x.coll, &x.sky, &x.light, &x.eventID, &x.nDocs, &x.nColls, &x.cls,
			&x.shape, &x.sensors, &x.tod, &x.origin); err != nil {
			return "", err
		}
		all = append(all, x)
		if x.coll != nil && *x.coll != "" {
			collSet[*x.coll] = true
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	colls := make([]string, 0, len(collSet))
	for c := range collSet {
		colls = append(colls, c)
	}
	sort.Strings(colls)
	cix := map[string]int{}
	for i, c := range colls {
		cix[c] = i
	}
	var b strings.Builder
	b.Grow(len(all) * 400)
	b.WriteString(`{"cols":`)
	pyDumpC(&b, atlasCols, false)
	b.WriteString(`,"rows":[`)
	docSeen := map[int64]bool{}
	var docs grObj
	optF := func(p *float64) {
		if p == nil {
			b.WriteString("null")
		} else {
			b.WriteString(grFloat(pyRound(*p, 4)))
		}
	}
	cut := func(p *string, n int) { grQuote(&b, pyCut(sp(p), n)) }
	for i, x := range all {
		if !docSeen[x.docID] {
			docSeen[x.docID] = true
			docs = append(docs, grKV{strconv.FormatInt(x.docID, 10), pyCut(sp(x.doc), 110)})
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('[')
		b.WriteString(strconv.FormatInt(x.id, 10))
		b.WriteByte(',')
		atlasOptStr(&b, x.date)
		b.WriteByte(',')
		atlasOptInt(&b, x.year)
		b.WriteByte(',')
		optF(x.lat)
		b.WriteByte(',')
		optF(x.lon)
		b.WriteByte(',')
		atlasOptStr(&b, x.prec)
		b.WriteByte(',')
		cut(x.loc, 120)
		b.WriteByte(',')
		atlasOptStr(&b, x.country)
		b.WriteByte(',')
		grQuote(&b, atlasGroup(x.outcome, x.cls))
		b.WriteByte(',')
		atlasOptStr(&b, x.outcome)
		b.WriteByte(',')
		atlasOptStr(&b, x.expl)
		b.WriteByte(',')
		cut(x.summary, 420)
		b.WriteString(",null,")
		b.WriteString(strconv.FormatInt(x.docID, 10))
		b.WriteByte(',')
		if x.pageIdx == nil {
			b.WriteString("null")
		} else {
			b.WriteString(strconv.FormatInt(*x.pageIdx+1, 10))
		}
		b.WriteByte(',')
		if ci, ok := cix[sp(x.coll)]; ok && x.coll != nil {
			b.WriteString(strconv.Itoa(ci))
		} else {
			b.WriteString("null")
		}
		b.WriteByte(',')
		if pyCut(sp(x.sky), 420) == "" { // the lean page: 1 where there is sky text, fetched on demand
			b.WriteString("null")
		} else {
			b.WriteByte('1')
		}
		b.WriteByte(',')
		atlasOptStr(&b, x.light)
		b.WriteByte(',')
		atlasOptInt(&b, x.eventID)
		b.WriteByte(',')
		atlasOptInt(&b, x.nDocs)
		b.WriteByte(',')
		atlasOptInt(&b, x.nColls)
		b.WriteByte(',')
		atlasOptStr(&b, x.cls)
		b.WriteByte(',')
		atlasOptStr(&b, x.shape)
		b.WriteByte(',')
		if j := strings.Join(x.sensors, ", "); j != "" {
			grQuote(&b, j)
		} else {
			b.WriteString("null")
		}
		b.WriteByte(',')
		atlasOptStr(&b, x.tod)
		if sp(x.origin) == "manual" { // entered by hand (dossierchat), never to be taken for an extracted report
			b.WriteString(",1]")
		} else {
			b.WriteString(",null]")
		}
	}
	b.WriteString(`],"built":`)
	grQuote(&b, now.UTC().Format("2006-01-02 15:04")+" UTC")
	b.WriteString(`,"collections":`)
	pyDumpC(&b, colls, false)
	b.WriteString(`,"docs":`)
	if docs == nil {
		docs = grObj{}
	}
	pyDumpC(&b, docs, false)
	b.WriteByte('}')
	data := strings.ReplaceAll(b.String(), "</", `<\/`)
	world, err := atlasWorldJSON()
	if err != nil {
		return "", err
	}
	site := strings.TrimSuffix(title, " Atlas")
	page := webassets.Get("atlas.html")
	page = strings.ReplaceAll(page, "__TITLE__", title)
	page = strings.ReplaceAll(page, "__TOPBAR__", webassets.Get("topbar.html")+s.Nav(atlasTokenSlot, "Atlas", "atlas", ""))
	page = strings.ReplaceAll(page, "__SITE__", strings.ReplaceAll(strings.ReplaceAll(site, "&", "&amp;"), "<", "&lt;"))
	page = strings.ReplaceAll(page, "__DATA__", data)
	page = strings.ReplaceAll(page, "__WORLD__", strings.ReplaceAll(world, "</", `<\/`))
	return page + webassets.Get("dossierpick.html"), nil
}

// ---------------------------------------------------------------- the atlas's Trends selection (atlas_filter)

type atlasQP struct{ r *http.Request }

func (q atlasQP) get(k string) string { return homeLastParam(q.r, k) }
func (q atlasQP) has(k string) bool   { _, ok := q.r.URL.Query()[k]; return ok }

func isASCIIDigits(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	return true
}

func trWantsFilter(q atlasQP) bool {
	_, rk := trRateKeys[q.get("k")]
	_, s1 := trSankeyFns[q.get("s1")]
	return q.get("d") != "" || (rk && q.get("v") != "") || q.get("c") != "" || q.get("from") != "" ||
		q.get("to") != "" || q.get("e") != "" || q.get("y") != "" || s1 || trIn(q.get("g"), trSourceGroups) ||
		isASCIIDigits(q.get("fam")) || q.get("fl") == "outliers" || q.get("fl") == "resembles" ||
		isASCIIDigits(q.get("flap"))
}

// trMatching is matching(): the report ids behind one Trends bar, and a plain description of the selection.
func trMatching(prepared []trRow, q atlasQP) ([]int64, string) {
	inc := q.get("m") == "incidents"
	coll, y0, y1 := q.get("c"), trYear(q.get("from")), trYear(q.get("to"))
	base := prepared
	if inc {
		base = trIncidents(prepared)
	}
	var rows []*trRow
	for i := range base {
		if base[i].inColl(coll) {
			rows = append(rows, &base[i])
		}
	}
	filter := func(keep func(*trRow) bool) {
		var out []*trRow
		for _, r := range rows {
			if keep(r) {
				out = append(out, r)
			}
		}
		rows = out
	}
	var parts []string
	if coll != "" {
		parts = append(parts, "collection "+coll)
	}
	if y0 != trNone || y1 != trNone {
		filter(func(r *trRow) bool { return trYearIn(r.year, y0, y1) })
		a, b := "…", "…"
		if y0 != trNone {
			a = strconv.Itoa(y0)
		}
		if y1 != trNone {
			b = strconv.Itoa(y1)
		}
		parts = append(parts, "years "+a+"–"+b)
	}
	type cond struct{ st, v string }
	var conds []cond
	for i := 1; i <= 4; i++ {
		st, vk := "s"+strconv.Itoa(i), "v"+strconv.Itoa(i)
		if _, ok := trSankeyFns[q.get(st)]; ok && q.has(vk) {
			c := cond{q.get(st), q.get(vk)}
			dup := false
			for _, x := range conds {
				dup = dup || x == c
			}
			if !dup {
				conds = append(conds, c)
			}
		}
	}
	if len(conds) > 0 { // a band or node of the flow chart
		stages := trSankeyStages(q.get("sk"))
		missing := q.get("sm") != "0"
		all := append([]string(nil), stages...)
		for _, c := range conds {
			if !trIn(c.st, all) {
				all = append(all, c.st)
			}
		}
		keep := trSankeyKeep(rows, all, trSankeyTop)
		if !missing {
			filter(func(r *trRow) bool {
				for _, st := range stages {
					if trSankeyFns[st](r) == "" {
						return false
					}
				}
				return true
			})
		}
		for _, c := range conds {
			filter(func(r *trRow) bool { v, _ := trSankeyValue(r, c.st, keep, true); return v == c.v })
			parts = append(parts, trSankeyTitles[c.st]+": "+c.v)
		}
	}
	if grp, vd := q.get("g"), q.get("o"); trIn(grp, trSourceGroups) { // one source, and one verdict
		filter(func(r *trRow) bool { return trSourceGroup(r.coll) == grp })
		parts = append(parts, grp)
		if trIn(vd, trVerdictOrder) || vd == trNotStatedV {
			filter(func(r *trRow) bool { return trVerdict(r.outcome) == vd })
			parts = append(parts, vd)
		} else if vd == "stated" {
			filter(func(r *trRow) bool { return trVerdict(r.outcome) != trNotStatedV })
			parts = append(parts, "with a verdict")
		}
	}
	dec, key, val := q.get("d"), q.get("k"), q.get("v")
	if ev := q.get("e"); isASCIIDigits(ev) {
		id, _ := strconv.ParseInt(ev, 10, 64)
		filter(func(r *trRow) bool { return r.event == id })
		parts = append(parts, "incident "+ev+": every report of it")
	}
	if yr := trYear(q.get("y")); yr != trNone {
		filter(func(r *trRow) bool { return r.year == yr })
		parts = append(parts, strconv.Itoa(yr))
	}
	if dec != "" {
		filter(func(r *trRow) bool { return r.decade == dec })
		parts = append(parts, dec)
	}
	if fn, ok := trRateKeys[key]; ok && val != "" {
		filter(func(r *trRow) bool { return r.outcome != "" && fn(r) == val })
		parts = append(parts, trRateTitles[key]+": "+val+" (with a stated outcome)")
	}
	if inc {
		parts = append(parts, N(int64(len(rows)))+" incident(s), all their reports")
	}
	ids := []int64{}
	for _, r := range rows {
		ids = append(ids, r.ids...)
	}
	label := strings.Join(parts, " · ")
	if label == "" {
		label = "all reports"
	}
	return ids, label
}

func (s *Server) atlasIDs(ctx context.Context, sql string, args ...any) ([]int64, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") { // Python creates the tables on first use: none yet
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func sortedIDs(ids []int64) []int64 {
	out := append([]int64{}, ids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// atlasFilter is atlas_filter: {ids, label, back}, or nil without a selection.
func (s *Server) atlasFilter(ctx context.Context, r *http.Request) (grObj, error) {
	q := atlasQP{r}
	if !trWantsFilter(q) {
		return nil, nil
	}
	if flap := q.get("flap"); isASCIIDigits(flap) { // one flap (flaps.py)
		fid, _ := strconv.ParseInt(flap, 10, 64)
		ids, err := s.atlasIDs(ctx, "SELECT sighting_id FROM flap_reports WHERE flap_id=$1", fid)
		if err != nil {
			return nil, err
		}
		var name *string
		s.Pool.QueryRow(ctx, "SELECT name FROM flaps WHERE id=$1", fid).Scan(&name)
		label := "flap " + strconv.FormatInt(fid, 10)
		if name != nil && *name != "" {
			label = *name
		}
		return grObj{{"ids", sortedIDs(ids)}, {"label", "flap: " + label}, {"back", grObj{}}}, nil
	}
	fam, fl := q.get("fam"), q.get("fl")
	if isASCIIDigits(fam) || fl == "outliers" || fl == "resembles" { // report families (families.py)
		cond := map[string]string{"outliers": " AND outlier", "resembles": " AND resembles_explained"}[fl]
		var fids []int64
		var err error
		fnum := int64(0)
		if isASCIIDigits(fam) {
			fnum, _ = strconv.ParseInt(fam, 10, 64)
		}
		if fnum != 0 {
			fids, err = s.atlasIDs(ctx, "SELECT sighting_id FROM sighting_family WHERE family_id=$1"+cond, fnum)
		} else {
			fids, err = s.atlasIDs(ctx, "SELECT sighting_id FROM sighting_family WHERE true"+cond)
		}
		if err != nil {
			return nil, err
		}
		set := map[int64]bool{}
		for _, id := range fids {
			set[id] = true
		}
		name := ""
		if isASCIIDigits(fam) {
			var n *string
			s.Pool.QueryRow(ctx, "SELECT name FROM report_families WHERE id=$1", fnum).Scan(&n)
			if n != nil && *n != "" {
				name = *n
			} else {
				name = "family " + fam
			}
		}
		flab := map[string]string{"outliers": "that fit no family", "resembles": "unexplained, resembling explained reports"}[fl]
		first := "report families"
		if name != "" {
			first = "report family: " + name
		}
		flabel := anJoinNonEmpty(" · ", first, flab)
		others := false
		for k, vs := range r.URL.Query() {
			if k != "fam" && k != "fl" && k != "t" && vs[len(vs)-1] != "" {
				others = true
			}
		}
		if !others {
			ids := make([]int64, 0, len(set))
			for id := range set {
				ids = append(ids, id)
			}
			return grObj{{"ids", sortedIDs(ids)}, {"label", flabel}, {"back", grObj{}}}, nil
		}
		prepared, err := s.trLoad(ctx)
		if err != nil {
			return nil, err
		}
		ids, label := trMatching(prepared, q)
		keep := []int64{}
		for _, id := range ids {
			if set[id] {
				keep = append(keep, id)
			}
		}
		return grObj{{"ids", keep}, {"label", flabel + " · " + label}, {"back", grObj{}}}, nil
	}
	prepared, err := s.trLoad(ctx)
	if err != nil {
		return nil, err
	}
	ids, label := trMatching(prepared, q)
	back := grObj{}
	for _, k := range []string{"c", "from", "to", "m", "sk", "sm"} {
		if v := q.get(k); v != "" {
			back = append(back, grKV{k, v})
		}
	}
	return grObj{{"ids", ids}, {"label", label}, {"back", back}}, nil
}

// ---------------------------------------------------------------- routes

type atlasCached struct {
	at     time.Time
	page   []byte // the whole document, without a selection
	gz     []byte // page, gzipped
	slotAt int    // byte offset of atlasOnlySlot in page (-1 when missing)
}

var atlasCache sync.Map // *Server -> *atlasState

type atlasState struct {
	mu  sync.Mutex
	hit *atlasCached
}

func (s *Server) atlasState() *atlasState {
	v, _ := atlasCache.LoadOrStore(s, &atlasState{})
	return v.(*atlasState)
}

// atlasPage is the cached document, rebuilt at most once a minute (on the request that finds it stale).
func (s *Server) atlasPage(ctx context.Context) (*atlasCached, error) {
	st := s.atlasState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.hit != nil && time.Since(st.hit.at) <= 60*time.Second {
		return st.hit, nil
	}
	page, err := s.atlasHTML(ctx, s.Title+" Atlas", time.Now())
	if err != nil {
		return nil, err
	}
	doc := []byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1))
	var gz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gz, 5)
	zw.Write(doc)
	zw.Close()
	st.hit = &atlasCached{at: time.Now(), page: doc, gz: gz.Bytes(), slotAt: bytes.Index(doc, []byte(atlasOnlySlot))}
	return st.hit, nil
}

func (s *Server) registerAtlas() {
	s.Handle("/atlas", http.HandlerFunc(s.atlasRoute))
	// /atlas/sky/<id> (web_crossref.atlas_sky) is served by pages_reader.go
}

func (s *Server) atlasRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	hit, err := s.atlasPage(r.Context())
	if err != nil {
		anServerErr(w, err)
		return
	}
	only, err := s.atlasFilter(r.Context(), r)
	if err != nil {
		anServerErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	gz := strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
	w.Header().Add("Vary", "Accept-Encoding")
	if only == nil || hit.slotAt < 0 {
		if gz {
			w.Header().Set("Content-Encoding", "gzip")
			w.Write(hit.gz)
		} else {
			w.Write(hit.page)
		}
		return
	}
	data := strings.ReplaceAll(pyDumpsC(only, false), "</", `<\/`)
	slot := strings.Replace(atlasOnlySlot, ">null<", ">"+data+"<", 1)
	parts := [][]byte{hit.page[:hit.slotAt], []byte(slot), hit.page[hit.slotAt+len(atlasOnlySlot):]}
	if !gz {
		for _, p := range parts {
			w.Write(p)
		}
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	zw, _ := gzip.NewWriterLevel(w, 1) // the selection changes per request: compress fast
	for _, p := range parts {
		zw.Write(p)
	}
	zw.Close()
}
