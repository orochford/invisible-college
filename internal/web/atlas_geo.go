package web

// The Atlas's data, served in pieces instead of all at once. A compact in-memory index of every sighting (place,
// year, verdict group, collection, shape, creature type, event; no text) is built from the database at most once a
// minute; each request filters it and answers only what the view needs:
//
//	GET  /atlas/api/geo?bbox=w,s,e,n&cell=deg&<filters>   clusters (bins of cell degrees, counts per colour
//	                                                       category) or, when few enough are in view, the points;
//	                                                       with the stats, the legend's counts and reports per year
//	GET  /atlas/api/list?<filters>&area=...&n=150          the matching reports, most-reported first, with details
//	GET  /atlas/api/case/<id>                              one report's case card
//	GET  /atlas/api/export.csv?<filters>&area=...          every matching report as CSV
//	POST /atlas/api/dossier-add {sighting_ids, slug | new_title, note}   add listed reports to a dossier
//
// Filters: g (verdict groups shown, comma list), coll, light (night|twilight|day|none), corr=1 (2+ documents),
// region=1 (draw region-level places), q (words in the place, summary, document or country), y0 and y1 (years),
// cb (colour by: verdict|shape|coll|creature) with hide (categories switched off), sel (a Trends, family or flap
// selection: the /atlas page's own query), area ("r:lat,lon,km" or "p:lon,lat;lon,lat;...").

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/internal/dossierchat"
	"dixie/internal/profile"
)

var atlasGroups = []string{"unexplained", "explained", "insufficient", "unstated"}
var atlasGroupLabels = []string{"Unexplained", "Explained or hoax", "Insufficient data", "No verdict given"}

const (
	gsPrecise = iota
	gsRegion
	gsCountry
	gsNone
)

type gsRow struct {
	id       int64
	lat, lon float32
	hasLL    bool
	year     int16 // 0: no year
	grp      uint8
	prec     uint8
	light    int16 // index into gsIndex.lights; -1 none
	coll     int16 // index into colls; -1 none
	shape    int32 // index into shapes; -1 none
	crea     int16 // index into creas; -1 none
	manual   bool
	ev       int64
	evDocs   int16
}

// gsCatSet is one way of colouring the reports: the categories' keys and labels, and each row's category.
type gsCatSet struct {
	keys, labels []string
	of           func(*gsRow) int
}

type gsIndex struct {
	at     time.Time
	rows   []gsRow
	colls  []string
	shapes []string
	lights []string
	creas  []string
	cats   map[string]*gsCatSet

	mu    sync.Mutex
	texts map[string]map[int64]bool // q -> matching ids (a few kept)
	sels  map[string]map[int64]bool // sel -> ids
	label map[string]string         // sel -> its label
}

var gsCache sync.Map // *Server -> *gsHolder

type gsHolder struct {
	mu      sync.Mutex
	idx     *gsIndex
	running bool
}

// gsLoad is the index. The first request builds it (about 2 s for 120,000 reports); after that a request that
// finds it more than a minute old gets it as it is and starts a rebuild in the background, so no request waits.
func (s *Server) gsLoad(ctx context.Context) (*gsIndex, error) {
	v, _ := gsCache.LoadOrStore(s, &gsHolder{})
	h := v.(*gsHolder)
	h.mu.Lock()
	idx := h.idx
	if idx != nil {
		if time.Since(idx.at) > time.Minute && !h.running {
			h.running = true
			go func() {
				fresh, err := s.gsBuild(context.Background())
				h.mu.Lock()
				if err == nil {
					h.idx = fresh
				}
				h.running = false
				h.mu.Unlock()
			}()
		}
		h.mu.Unlock()
		return idx, nil
	}
	defer h.mu.Unlock()
	idx, err := s.gsBuild(ctx)
	if err != nil {
		return nil, err
	}
	h.idx = idx
	return idx, nil
}

func (s *Server) gsBuild(ctx context.Context) (*gsIndex, error) {
	crea := s.Profile.Features.Has(profile.Creatures)
	creaSQL, creaJoin := "NULL::text", ""
	if crea {
		creaSQL = "cr.category"
		creaJoin = " LEFT JOIN LATERAL (SELECT c2.category FROM creature_sightings cs JOIN creatures c2 ON c2.id=cs.creature_id " +
			"WHERE cs.sighting_id=s.id ORDER BY cs.created_at, cs.creature_id LIMIT 1) cr ON true"
	}
	rows, err := s.Pool.Query(ctx, "SELECT s.id, s.lat, s.lon, s.year, s.geo_precision, s.outcome, s.source_class, "+
		"k.data->>'light', es.event_id, e.n_documents, c.name, nullif(lower(btrim(s.shape)), ''), s.origin, "+creaSQL+
		" FROM sightings s JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id "+
		"LEFT JOIN sky_checks k ON k.sighting_id=s.id LEFT JOIN event_sightings es ON es.sighting_id=s.id "+
		"LEFT JOIN events e ON e.id=es.event_id"+creaJoin+" WHERE s.review IS DISTINCT FROM 'dropped' ORDER BY s.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	idx := &gsIndex{at: time.Now(), cats: map[string]*gsCatSet{}, texts: map[string]map[int64]bool{},
		sels: map[string]map[int64]bool{}, label: map[string]string{}}
	dict := func(list *[]string, m map[string]int, v *string) int {
		if v == nil || *v == "" {
			return -1
		}
		if i, ok := m[*v]; ok {
			return i
		}
		m[*v] = len(*list)
		*list = append(*list, *v)
		return m[*v]
	}
	collM, shapeM, lightM, creaM := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	var last int64 = -1
	for rows.Next() {
		var (
			id                                                 int64
			lat, lon                                           *float64
			year, ev, nDocs                                    *int64
			prec, outcome, cls, light, coll, shape, origin, cc *string
		)
		if err := rows.Scan(&id, &lat, &lon, &year, &prec, &outcome, &cls, &light, &ev, &nDocs, &coll, &shape, &origin, &cc); err != nil {
			return nil, err
		}
		if id == last { // a sighting in two events: the first
			continue
		}
		last = id
		r := gsRow{id: id, grp: uint8(gsGroupIndex(atlasGroup(outcome, cls))), manual: sp(origin) == "manual",
			light: int16(dict(&idx.lights, lightM, light)), coll: int16(dict(&idx.colls, collM, coll)),
			shape: int32(dict(&idx.shapes, shapeM, shape)), crea: int16(dict(&idx.creas, creaM, cc))}
		if lat != nil && lon != nil {
			r.lat, r.lon, r.hasLL = float32(*lat), float32(*lon), true
		}
		if year != nil && *year > 0 && *year < 32000 {
			r.year = int16(*year)
		}
		switch sp(prec) {
		case "place", "grid", "coordinates":
			r.prec = gsPrecise
		case "region":
			r.prec = gsRegion
		case "country":
			r.prec = gsCountry
		default:
			r.prec = gsNone
		}
		if ev != nil {
			r.ev = *ev
		}
		if nDocs != nil {
			r.evDocs = int16(min(*nDocs, 32000))
		}
		idx.rows = append(idx.rows, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	idx.cats["verdict"] = &gsCatSet{keys: atlasGroups, labels: atlasGroupLabels, of: func(r *gsRow) int { return int(r.grp) }}
	idx.cats["shape"] = gsTopCats(idx.rows, idx.shapes, func(r *gsRow) int { return int(r.shape) }, 9, "other shapes", "no shape stated")
	idx.cats["coll"] = gsTopCats(idx.rows, idx.colls, func(r *gsRow) int { return int(r.coll) }, 9, "other collections", "no collection")
	if crea {
		idx.cats["creature"] = gsTopCats(idx.rows, idx.creas, func(r *gsRow) int { return int(r.crea) }, 11, "other kinds", "no creature linked")
	}
	return idx, nil
}

func gsGroupIndex(g string) int {
	for i, k := range atlasGroups {
		if k == g {
			return i
		}
	}
	return 3
}

// gsTopCats colours by the n most common values of a field, the rest as "other", missing values last.
func gsTopCats(rows []gsRow, dict []string, val func(*gsRow) int, n int, other, none string) *gsCatSet {
	count := make([]int, len(dict))
	for i := range rows {
		if v := val(&rows[i]); v >= 0 {
			count[v]++
		}
	}
	order := make([]int, len(dict))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return count[order[a]] > count[order[b]] })
	top := order[:min(n, len(order))]
	cat := make([]int, len(dict))
	set := &gsCatSet{}
	for i := range cat {
		cat[i] = -2 // other
	}
	for i, v := range top {
		cat[v] = i
		set.keys = append(set.keys, dict[v])
		set.labels = append(set.labels, dict[v])
	}
	hasOther := len(order) > len(top)
	otherAt, noneAt := len(set.keys), len(set.keys)
	if hasOther {
		set.keys, set.labels = append(set.keys, "_other"), append(set.labels, other)
		noneAt++
	}
	set.keys, set.labels = append(set.keys, "_none"), append(set.labels, none)
	set.of = func(r *gsRow) int {
		v := val(r)
		if v < 0 {
			return noneAt
		}
		if c := cat[v]; c >= 0 {
			return c
		}
		return otherAt
	}
	return set
}

// ---------------------------------------------------------------- the filter

type gsFilter struct {
	groups   [4]bool
	coll     int // -1 any, -2 a name not in the index (nothing matches)
	light    string
	lightOK  []bool // per light index
	corr     bool
	region   bool
	text     map[int64]bool
	sel      map[int64]bool
	selLabel string
	y0, y1   int
	years    bool
	cats     *gsCatSet
	cbKey    string
	hidden   []bool
	area     *geoArea
	bbox     *geoBBox
}

func (s *Server) gsParse(ctx context.Context, idx *gsIndex, q url.Values) (*gsFilter, error) {
	f := &gsFilter{coll: -1}
	if g := q.Get("g"); g == "" {
		f.groups = [4]bool{true, true, true, true}
	} else {
		for _, k := range strings.Split(g, ",") {
			if i := gsGroupIndex(k); atlasGroups[i] == k {
				f.groups[i] = true
			}
		}
	}
	if c := q.Get("coll"); c != "" {
		f.coll = -2
		for i, name := range idx.colls {
			if name == c {
				f.coll = i
			}
		}
	}
	f.light = q.Get("light")
	if f.light != "" {
		f.lightOK = make([]bool, len(idx.lights))
		for i, l := range idx.lights {
			switch f.light {
			case "twilight":
				f.lightOK[i] = strings.Contains(l, "twilight")
			case "none":
				f.lightOK[i] = false
			default:
				f.lightOK[i] = l == f.light
			}
		}
	}
	f.corr, f.region = q.Get("corr") == "1", q.Get("region") == "1"
	if y0, err := strconv.Atoi(q.Get("y0")); err == nil {
		y1, err := strconv.Atoi(q.Get("y1"))
		if err != nil {
			y1 = y0
		}
		f.y0, f.y1, f.years = y0, y1, true
	}
	f.cbKey = q.Get("cb")
	if f.cats = idx.cats[f.cbKey]; f.cats == nil {
		f.cbKey, f.cats = "verdict", idx.cats["verdict"]
	}
	f.hidden = make([]bool, len(f.cats.keys))
	if h := q.Get("hide"); h != "" {
		for _, k := range strings.Split(h, ",") {
			for i, ck := range f.cats.keys {
				if ck == k {
					f.hidden[i] = true
				}
			}
		}
	}
	f.area = parseGeoArea(q.Get("area"))
	f.bbox = parseGeoBBox(q.Get("bbox"))
	var err error
	if t := strings.ToLower(strings.TrimSpace(q.Get("q"))); t != "" {
		if f.text, err = s.gsText(ctx, idx, t); err != nil {
			return nil, err
		}
	}
	if sel := q.Get("sel"); sel != "" {
		if f.sel, f.selLabel, err = s.gsSel(ctx, idx, sel); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// gsText is the ids whose place, summary, document title or country contain the words (as the old page searched).
func (s *Server) gsText(ctx context.Context, idx *gsIndex, t string) (map[int64]bool, error) {
	t = anCut(t, 200)
	idx.mu.Lock()
	hit, ok := idx.texts[t]
	idx.mu.Unlock()
	if ok {
		return hit, nil
	}
	rows, err := s.Pool.Query(ctx, "SELECT s.id FROM sightings s JOIN documents d ON d.id=s.document_id "+
		"WHERE strpos(lower(concat_ws(' ', s.location, s.summary, d.title, s.country)), $1) > 0", t)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	set := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		set[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	idx.mu.Lock()
	if len(idx.texts) > 16 {
		idx.texts = map[string]map[int64]bool{}
	}
	idx.texts[t] = set
	idx.mu.Unlock()
	return set, nil
}

// gsSel is the reports of a selection handed to the Atlas (sel is the /atlas page's query: d=1950s, flap=3, ...).
func (s *Server) gsSel(ctx context.Context, idx *gsIndex, sel string) (map[int64]bool, string, error) {
	idx.mu.Lock()
	hit, ok := idx.sels[sel]
	label := idx.label[sel]
	idx.mu.Unlock()
	if ok {
		return hit, label, nil
	}
	u, err := url.Parse("/atlas?" + sel)
	if err != nil {
		return map[int64]bool{}, "", nil
	}
	only, err := s.atlasFilter(ctx, &http.Request{Method: http.MethodGet, URL: u})
	if err != nil {
		return nil, "", err
	}
	set := map[int64]bool{}
	if only != nil {
		for _, kv := range only {
			switch kv.K {
			case "ids":
				if ids, ok := kv.V.([]int64); ok {
					for _, id := range ids {
						set[id] = true
					}
				}
			case "label":
				label, _ = kv.V.(string)
			}
		}
	} else {
		set = nil // not a selection after all: everything
	}
	idx.mu.Lock()
	if len(idx.sels) > 16 {
		idx.sels, idx.label = map[string]map[int64]bool{}, map[string]string{}
	}
	idx.sels[sel], idx.label[sel] = set, label
	idx.mu.Unlock()
	return set, label, nil
}

// match says whether a row passes every filter but the years, the colour categories, the area and the view.
func (f *gsFilter) matchBase(r *gsRow) bool {
	if !f.groups[r.grp] || (f.corr && r.evDocs < 2) {
		return false
	}
	if f.coll != -1 && int(r.coll) != f.coll {
		return false
	}
	if f.light != "" {
		if f.light == "none" {
			if r.light >= 0 {
				return false
			}
		} else if r.light < 0 || !f.lightOK[r.light] {
			return false
		}
	}
	if f.text != nil && !f.text[r.id] {
		return false
	}
	if f.sel != nil && !f.sel[r.id] {
		return false
	}
	return true
}

func (f *gsFilter) inYears(r *gsRow) bool {
	return !f.years || (r.year != 0 && int(r.year) >= f.y0 && int(r.year) <= f.y1)
}

func (f *gsFilter) placed(r *gsRow) bool {
	return r.hasLL && (r.prec == gsPrecise || (f.region && r.prec == gsRegion))
}

func (f *gsFilter) inArea(r *gsRow) bool {
	return f.area == nil || (f.placed(r) && f.area.contains(float64(r.lat), float64(r.lon)))
}

// ---------------------------------------------------------------- routes

func (s *Server) atlasAPI(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/atlas/api/")
	if rest == "dossier-add" {
		if r.Method != http.MethodPost {
			s.notServed(w, r)
			return
		}
		s.atlasDossierAdd(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	switch {
	case rest == "geo":
		s.atlasGeo(w, r)
	case rest == "list":
		s.atlasList(w, r)
	case rest == "export.csv":
		s.atlasExport(w, r)
	case strings.HasPrefix(rest, "case/"):
		s.atlasCase(w, r, strings.TrimPrefix(rest, "case/"))
	default:
		s.notServed(w, r)
	}
}

func gsJSON(w http.ResponseWriter, r *http.Request, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		anServerErr(w, err)
		return
	}
	w.Header().Set("Content-Security-Policy", pyCSP)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	pyWriteMaybeGzip(w, r, b)
}

func r4(v float64) float64 { return math.Round(v*1e4) / 1e4 }

type gsCatOut struct {
	K     string `json:"k"`
	Label string `json:"label"`
	N     int    `json:"n"`
}

// atlasGeo answers the map: points when at most max placed reports are in view, else bins of cell degrees whose
// position is the mean of their reports; and, for the whole selection (not just the view), the stats, the
// legend's counts and the reports per year (the years filter left out, so the histogram keeps its shape).
func (s *Server) atlasGeo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t0 := time.Now()
	idx, err := s.gsLoad(ctx)
	if err != nil {
		anServerErr(w, err)
		return
	}
	q := r.URL.Query()
	f, err := s.gsParse(ctx, idx, q)
	if err != nil {
		anServerErr(w, err)
		return
	}
	cell, _ := strconv.ParseFloat(q.Get("cell"), 64)
	if !(cell >= 0.005 && cell <= 20) {
		cell = 2
	}
	maxPts, _ := strconv.Atoi(q.Get("max"))
	if maxPts <= 0 || maxPts > 5000 {
		maxPts = 2500
	}
	nc := len(f.cats.keys)
	catN := make([]int, nc)
	hist := map[int]int{}
	var match, placed, unexpl, inview int
	events := map[int64]bool{}
	var view []*gsRow
	for i := range idx.rows {
		x := &idx.rows[i]
		if !f.matchBase(x) {
			continue
		}
		c := f.cats.of(x)
		if f.hidden[c] {
			continue
		}
		if x.year != 0 && f.inArea(x) {
			hist[int(x.year)]++
		}
		if !f.inYears(x) || !f.inArea(x) {
			continue
		}
		match++
		catN[c]++
		if x.grp == 0 {
			unexpl++
		}
		if x.evDocs >= 2 {
			events[x.ev] = true
		}
		if !f.placed(x) {
			continue
		}
		placed++
		if f.bbox.contains(float64(x.lat), float64(x.lon)) {
			inview++
			view = append(view, x)
		}
	}
	out := map[string]any{}
	if len(view) <= maxPts {
		pts := make([][]any, 0, len(view))
		sort.SliceStable(view, func(a, b int) bool { return view[a].evDocs < view[b].evDocs }) // corroborated on top
		for _, x := range view {
			pts = append(pts, []any{x.id, r4(float64(x.lat)), r4(float64(x.lon)), f.cats.of(x), x.evDocs, x.year, gsB(x.manual)})
		}
		out["mode"], out["points"] = "points", pts
	} else {
		type bin struct {
			la, lo float64
			n      int
			c      []int
		}
		bins := map[[2]int32]*bin{}
		for _, x := range view {
			k := [2]int32{int32(math.Floor(float64(x.lat) / cell)), int32(math.Floor(float64(x.lon) / cell))}
			b := bins[k]
			if b == nil {
				b = &bin{c: make([]int, nc)}
				bins[k] = b
			}
			b.la += float64(x.lat)
			b.lo += float64(x.lon)
			b.n++
			b.c[f.cats.of(x)]++
		}
		list := make([][]any, 0, len(bins))
		for _, b := range bins {
			list = append(list, []any{r4(b.la / float64(b.n)), r4(b.lo / float64(b.n)), b.n, b.c})
		}
		sort.Slice(list, func(a, b int) bool { return list[a][2].(int) > list[b][2].(int) })
		out["mode"], out["bins"], out["cell"] = "bins", list, cell
	}
	cats := make([]gsCatOut, nc)
	for i := range cats {
		cats[i] = gsCatOut{f.cats.keys[i], f.cats.labels[i], catN[i]}
	}
	years := make([]int, 0, len(hist))
	for y := range hist {
		years = append(years, y)
	}
	sort.Ints(years)
	h := make([][2]int, len(years))
	for i, y := range years {
		h[i] = [2]int{y, hist[y]}
	}
	cbs := []string{"verdict", "shape", "coll"}
	if idx.cats["creature"] != nil {
		cbs = append(cbs, "creature")
	}
	out["cb"], out["cbs"], out["cats"], out["hist"] = f.cbKey, cbs, cats, h
	out["stats"] = map[string]int{"match": match, "placed": placed, "incidents": len(events), "unexplained": unexpl,
		"inview": inview, "total": len(idx.rows)}
	if f.sel != nil || q.Get("sel") != "" {
		out["sel"] = map[string]any{"label": f.selLabel, "n": len(f.sel)}
	}
	out["ms"] = time.Since(t0).Milliseconds()
	gsJSON(w, r, out)
}

func gsB(b bool) int {
	if b {
		return 1
	}
	return 0
}

// gsMatching is every row passing all the filters (and the area), in the list's order: reported in the most
// documents first, then oldest.
func gsMatching(idx *gsIndex, f *gsFilter) []*gsRow {
	var out []*gsRow
	for i := range idx.rows {
		x := &idx.rows[i]
		if f.matchBase(x) && !f.hidden[f.cats.of(x)] && f.inYears(x) && f.inArea(x) {
			out = append(out, x)
		}
	}
	yr := func(x *gsRow) int {
		if x.year == 0 {
			return 9000
		}
		return int(x.year)
	}
	sort.SliceStable(out, func(a, b int) bool {
		ea, eb := max(out[a].evDocs, 1), max(out[b].evDocs, 1)
		if ea != eb {
			return ea > eb
		}
		return yr(out[a]) < yr(out[b])
	})
	return out
}

type gsListRow struct {
	ID     int64    `json:"id"`
	Date   *string  `json:"date"`
	Place  string   `json:"place"`
	Group  string   `json:"group"`
	Cat    int      `json:"cat"`
	EvDocs int      `json:"ev_docs"`
	Manual bool     `json:"manual,omitempty"`
	Lat    *float64 `json:"lat"`
	Lon    *float64 `json:"lon"`
	Shape  *string  `json:"shape"`
	Sum    string   `json:"summary"`
}

func (s *Server) atlasList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	idx, err := s.gsLoad(ctx)
	if err != nil {
		anServerErr(w, err)
		return
	}
	f, err := s.gsParse(ctx, idx, r.URL.Query())
	if err != nil {
		anServerErr(w, err)
		return
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 || n > 500 {
		n = 150
	}
	all := gsMatching(idx, f)
	top := all[:min(n, len(all))]
	ids := make([]int64, len(top))
	for i, x := range top {
		ids[i] = x.id
	}
	det := map[int64]*gsListRow{}
	if len(ids) > 0 {
		rows, err := s.Pool.Query(ctx, "SELECT s.id, s.date, coalesce(nullif(s.location, ''), nullif(s.country, ''), d.title, ''), "+
			"s.lat, s.lon, s.shape, coalesce(s.summary, '') FROM sightings s JOIN documents d ON d.id=s.document_id WHERE s.id = ANY($1)", ids)
		if err != nil {
			anServerErr(w, err)
			return
		}
		for rows.Next() {
			x := &gsListRow{}
			if err := rows.Scan(&x.ID, &x.Date, &x.Place, &x.Lat, &x.Lon, &x.Shape, &x.Sum); err != nil {
				rows.Close()
				anServerErr(w, err)
				return
			}
			x.Place, x.Sum = pyCut(x.Place, 120), pyCut(x.Sum, 220)
			det[x.ID] = x
		}
		rows.Close()
	}
	out := make([]*gsListRow, 0, len(top))
	for _, x := range top {
		d := det[x.id]
		if d == nil {
			continue
		}
		d.Group, d.Cat, d.EvDocs, d.Manual = atlasGroups[x.grp], f.cats.of(x), int(x.evDocs), x.manual
		if !f.placed(x) {
			d.Lat, d.Lon = nil, nil
		}
		out = append(out, d)
	}
	gsJSON(w, r, map[string]any{"n": len(all), "rows": out})
}

// atlasCase is one report's case card (the fields the old page carried for every report).
func (s *Server) atlasCase(w http.ResponseWriter, r *http.Request, rest string) {
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		anPlain(w, http.StatusNotFound, "no such sighting")
		return
	}
	var (
		date, prec, loc, country, outcome, expl, summary, doc, coll, sky, light, cls, shape, tod, origin *string
		geoLabel, geoSrc, region                                                                         *string
		year, page, ev, nDocs, nColls                                                                    *int64
		lat, lon                                                                                         *float64
		docID                                                                                            int64
		sensors                                                                                          []string
	)
	err = s.Pool.QueryRow(r.Context(), "SELECT s.date, s.year, s.lat, s.lon, s.geo_precision, s.location, s.country, s.outcome, "+
		"s.explanation, s.summary, d.title, s.document_id, s.page_idx, c.name, k.summary, k.data->>'light', es.event_id, "+
		"e.n_documents, e.n_collections, s.source_class, s.shape, s.sensors, s.time_of_day, s.origin, s.geo_label, s.geo_source, s.region FROM sightings s "+
		"JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id "+
		"LEFT JOIN sky_checks k ON k.sighting_id=s.id LEFT JOIN event_sightings es ON es.sighting_id=s.id "+
		"LEFT JOIN events e ON e.id=es.event_id WHERE s.id=$1 AND s.review IS DISTINCT FROM 'dropped' LIMIT 1", id).Scan(
		&date, &year, &lat, &lon, &prec, &loc, &country, &outcome, &expl, &summary, &doc, &docID, &page, &coll, &sky, &light,
		&ev, &nDocs, &nColls, &cls, &shape, &sensors, &tod, &origin, &geoLabel, &geoSrc, &region)
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			anPlain(w, http.StatusNotFound, "no such sighting")
			return
		}
		anServerErr(w, err)
		return
	}
	var pg *int64
	if page != nil {
		p := *page + 1
		pg = &p
	}
	var skyFlag any
	if pyCut(sp(sky), 420) != "" {
		skyFlag = 1
	}
	var sens any
	if j := strings.Join(sensors, ", "); j != "" {
		sens = j
	}
	gsJSON(w, r, map[string]any{"id": id, "date": date, "year": year, "lat": lat, "lon": lon, "prec": prec,
		"place": pyCut(sp(loc), 120), "country": country, "group": atlasGroup(outcome, cls), "outcome": outcome, "expl": expl,
		"summary": pyCut(sp(summary), 420), "doc": pyCut(sp(doc), 110), "doc_id": docID, "page": pg, "coll": coll,
		"sky": skyFlag, "light": light, "event": ev, "ev_docs": nDocs, "ev_colls": nColls, "cls": cls, "shape": shape,
		"sensors": sens, "time": tod, "manual": sp(origin) == "manual", "geo_label": geoLabel, "by_hand": sp(geoSrc) == "researcher",
		"region": region})
}

// atlasExport writes every matching report (the filters, years and area of the page) as CSV.
func (s *Server) atlasExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	idx, err := s.gsLoad(ctx)
	if err != nil {
		anServerErr(w, err)
		return
	}
	f, err := s.gsParse(ctx, idx, r.URL.Query())
	if err != nil {
		anServerErr(w, err)
		return
	}
	all := gsMatching(idx, f)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="atlas-`+time.Now().UTC().Format("20060102-1504")+`.csv"`)
	cw := csv.NewWriter(w)
	cw.Write([]string{"sighting_id", "date", "year", "time", "place", "country", "lat", "lon", "geo_precision", "verdict_group",
		"outcome", "explanation", "shape", "collection", "document_id", "document", "page", "event_id", "event_documents",
		"entered_by_hand", "summary"})
	for at := 0; at < len(all); at += 2000 {
		part := all[at:min(at+2000, len(all))]
		ids := make([]int64, len(part))
		for i, x := range part {
			ids[i] = x.id
		}
		rows, err := s.Pool.Query(ctx, "SELECT s.id, coalesce(s.date, ''), coalesce(s.year::text, ''), coalesce(s.time_of_day, ''), "+
			"coalesce(s.location, ''), coalesce(s.country, ''), coalesce(s.lat::text, ''), coalesce(s.lon::text, ''), "+
			"coalesce(s.geo_precision, ''), coalesce(s.outcome, ''), coalesce(s.explanation, ''), coalesce(s.shape, ''), "+
			"coalesce(c.name, ''), s.document_id::text, coalesce(d.title, ''), coalesce((s.page_idx + 1)::text, ''), "+
			"coalesce(s.summary, '') FROM sightings s JOIN documents d ON d.id=s.document_id "+
			"LEFT JOIN collections c ON c.id=d.collection_id WHERE s.id = ANY($1)", ids)
		if err != nil {
			cw.Flush()
			return
		}
		got := map[int64][]string{}
		for rows.Next() {
			var id int64
			v := make([]string, 16)
			ptr := []any{&id}
			for i := range v {
				ptr = append(ptr, &v[i])
			}
			if rows.Scan(ptr...) == nil {
				got[id] = v
			}
		}
		rows.Close()
		for _, x := range part {
			v := got[x.id]
			if v == nil {
				continue
			}
			ev, evd := "", ""
			if x.ev != 0 {
				ev, evd = strconv.FormatInt(x.ev, 10), strconv.Itoa(int(x.evDocs))
			}
			man := ""
			if x.manual {
				man = "yes"
			}
			cw.Write([]string{strconv.FormatInt(x.id, 10), v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], atlasGroups[x.grp],
				v[8], v[9], v[10], v[11], v[12], v[13], v[14], ev, evd, man, v[15]})
		}
	}
	cw.Flush()
}

// atlasDossierAdd adds the listed reports to one dossier, each as a sighting item (as the case card's "Add to
// dossier" does for one), at most 100 at a time. The answer has the shape of /dossier/items/add's, for the picker.
func (s *Server) atlasDossierAdd(w http.ResponseWriter, r *http.Request) {
	data := s.jsonPostAnyType(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, dsGuardMsg)
		return
	}
	ctx := r.Context()
	var ids []int64
	for _, v := range anJlist(data.Get("sighting_ids")) {
		if n, err := strconv.ParseInt(nwStrOf(v), 10, 64); err == nil && n > 0 {
			ids = append(ids, n)
		}
	}
	if len(ids) == 0 {
		nwBad(w, r, http.StatusBadRequest, "no reports to add")
		return
	}
	if len(ids) > 100 {
		nwBad(w, r, http.StatusBadRequest, "at most 100 reports at a time: narrow the selection")
		return
	}
	to := dossierchat.Target{Slug: dcStr(data, "slug"), NewTitle: dcStr(data, "new_title")}
	if to.Slug == "" && to.NewTitle == "" {
		nwBad(w, r, http.StatusBadRequest, "pick a dossier or give a new one a title")
		return
	}
	if to.NewTitle == "" {
		if _, ok := dossierchat.ReadDossier(s.Profile.Workspace, to.Slug); !ok {
			nwBad(w, r, http.StatusBadRequest, "no such dossier")
			return
		}
	}
	var added []any
	var res *dossierchat.Added
	created := false
	for _, id := range ids {
		it, err := dossierchat.Prepare(ctx, s.Pool, dossierchat.ItemInput{Kind: "sighting", SightingID: id, Note: dcStr(data, "note")})
		if err != nil {
			if len(added) == 0 {
				diInputErr(w, r, err)
				return
			}
			continue
		}
		rr, err := dossierchat.AddItem(ctx, s.dcEnv(), to, it, "you")
		if err != nil {
			if len(added) == 0 {
				diInputErr(w, r, err)
				return
			}
			continue
		}
		res, created = rr, created || rr.Created
		to = dossierchat.Target{Slug: rr.Slug} // a new dossier is made once
		added = append(added, it.ID)
	}
	first := added[0].(int64)
	out := grObj{{"slug", res.Slug}, {"label", res.Label}, {"created", created}, {"id", first}, {"ids", added},
		{"added", len(added)}, {"url", fmt.Sprintf("/dossier/view/%s#item-%d", res.Slug, first)}, {"anchor", fmt.Sprintf("#item-%d", first)}}
	if res.Refresh != nil {
		out = append(out, grKV{"warning", "added, but the dossier's files or library copy were not updated: " + dcErrText(res.Refresh)})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}
