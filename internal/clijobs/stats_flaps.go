package clijobs

// flaps in Go (dixie/flaps.py), for comparison only: not registered as a command. Flaps computes what build()
// would store (the scan, the sensitivity counts and each flap's description and coincidences) from a read of
// the sightings table, and returns it; nothing is written. The naming step doesn't ask a model: a flap takes the
// name of the stored flap it matches (same reports), or "unnamed (comparison)".

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/stats"
)

const (
	flEpsKM      = 50.0
	flEpsDays    = 3
	flMinReports = 5
	flRatio      = 4.0
	flAlpha      = 1e-5
	flBaseYears  = 3
	flGapDays    = 30
)

var flPrecise = []string{"place", "coordinates", "grid"}

const flSQL = `
SELECT s.id, s.date, s.lat, s.lon, s.location, s.region, s.country, s.shape, s.outcome, s.explanation,
       s.summary, s.document_id, coalesce(c.name, '(no collection)') AS coll,
       (d.source LIKE 'catalog://%' OR d.source LIKE 'geipan://%') AS catalogue,
       (SELECT min(es.event_id) FROM event_sightings es WHERE es.sighting_id = s.id) AS event_id
FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
WHERE s.review IS DISTINCT FROM 'dropped' AND s.lat IS NOT NULL AND s.lon IS NOT NULL
  AND s.date ~ '^\d{4}-\d{2}-\d{2}$' AND s.geo_precision = ANY($1::text[])`

// FlRow is one report the scan sees.
type FlRow struct {
	ID                                                    int64
	Date                                                  string
	Lat, Lon                                              float64
	Location, Region, Country, Shape, Outcome, Expl, Summ string
	DocumentID                                            int64
	Coll                                                  string
	Catalogue                                             bool
	EventID                                               *int64
	Day                                                   int // date.toordinal()
	cell                                                  [2]int
}

// pyOrdinal is date.toordinal() for a valid ISO date, or false (date.fromisoformat's ValueError).
func pyOrdinal(s string) (int, bool) {
	t, err := time.Parse("2006-01-02", s)
	if err != nil || t.Year() < 1 {
		return 0, false
	}
	return int(t.Unix()/86400) + 719163, true
}

func pyFromOrdinal(d int) time.Time { return time.Unix(int64(d-719163)*86400, 0).UTC() }

func flLoad(ctx context.Context, pool *pgxpool.Pool) ([]*FlRow, error) {
	rs, err := pool.Query(ctx, flSQL, flPrecise)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []*FlRow
	for rs.Next() {
		var r FlRow
		var loc, reg, cty, sh, oc, ex, su *string
		var cat *bool
		if err := rs.Scan(&r.ID, &r.Date, &r.Lat, &r.Lon, &loc, &reg, &cty, &sh, &oc, &ex, &su, &r.DocumentID, &r.Coll,
			&cat, &r.EventID); err != nil {
			return nil, err
		}
		s := func(p *string) string {
			if p == nil {
				return ""
			}
			return *p
		}
		r.Location, r.Region, r.Country, r.Shape, r.Outcome, r.Expl, r.Summ = s(loc), s(reg), s(cty), s(sh), s(oc), s(ex), s(su)
		r.Catalogue = cat != nil && *cat
		d, ok := pyOrdinal(r.Date)
		if !ok {
			continue
		}
		r.Day = d
		if -90 <= r.Lat && r.Lat <= 90 && -180 <= r.Lon && r.Lon <= 180 {
			out = append(out, &r)
		}
	}
	return out, rs.Err()
}

func pyFloorInt(x float64) int { return int(math.Floor(x)) }

func flCell(lat, lon, size float64) [2]int {
	i := pyFloorInt(lat / size)
	rowLat := (float64(i) + 0.5) * size
	width := size / math.Max(0.1, math.Cos(rowLat*math.Pi/180))
	return [2]int{i, pyFloorInt(lon / width)}
}

func flNeighbours(c [2]int) [][2]int {
	out := make([][2]int, 0, 9)
	for di := -1; di <= 1; di++ {
		for dj := -1; dj <= 1; dj++ {
			out = append(out, [2]int{c[0] + di, c[1] + dj})
		}
	}
	return out
}

// flKM is flaps.km.
func flKM(lat1, lon1, lat2, lon2 float64) float64 {
	rad := math.Pi / 180
	p1, p2 := lat1*rad, lat2*rad
	a := math.Pow(math.Sin((p2-p1)/2), 2) + math.Cos(p1)*math.Cos(p2)*math.Pow(math.Sin((lon2-lon1)*rad/2), 2)
	return 6371 * 2 * math.Asin(math.Min(1.0, math.Sqrt(a)))
}

type flKey struct {
	cell [2]int
	day  int
}

// FlFlap is one flap as scan() returns it.
type FlFlap struct {
	Members  []*FlRow
	Core     []flKey
	Expected float64
	Ratio    float64
	P        float64
	D0, D1   int
}

// FlScan is scan()'s result.
type FlScan struct {
	Flaps        []*FlFlap
	NPoints      int
	NCellDays    int
	NSignificant int
	Params       map[string]any
	sourceDays   map[string]map[int]int
}

// flScan is flaps.scan.
func flScan(rows []*FlRow, epsKM float64, epsDays int) *FlScan {
	size := epsKM / 111.0
	span := map[string][2]int{}
	for _, r := range rows {
		a, ok := span[r.Coll]
		if !ok {
			a = [2]int{r.Day, r.Day}
		}
		span[r.Coll] = [2]int{min(a[0], r.Day), max(a[1], r.Day)}
	}
	byCell := map[[2]int]map[string][]int{}
	members := map[flKey][]int{}
	var memberOrder []flKey
	for k, r := range rows {
		r.cell = flCell(r.Lat, r.Lon, size)
		m := byCell[r.cell]
		if m == nil {
			m = map[string][]int{}
			byCell[r.cell] = m
		}
		m[r.Coll] = append(m[r.Coll], r.Day)
		key := flKey{r.cell, r.Day}
		if _, ok := members[key]; !ok {
			memberOrder = append(memberOrder, key)
		}
		members[key] = append(members[key], k)
	}
	for _, cs := range byCell {
		for _, days := range cs {
			sort.Ints(days)
		}
	}
	count := func(cell [2]int, coll string, lo, hi int) int {
		days := byCell[cell][coll]
		if len(days) == 0 {
			return 0
		}
		return sort.SearchInts(days, hi+1) - sort.SearchInts(days, lo)
	}
	baseDays := flBaseYears * 365
	type sigv struct {
		local    int
		expected float64
		p        float64
	}
	sig := map[flKey]sigv{}
	for _, key := range memberOrder {
		cell, day := key.cell, key.day
		block := flNeighbours(cell)
		colls := map[string]bool{}
		for _, nb := range block {
			for c := range byCell[nb] {
				colls[c] = true
			}
		}
		local := 0
		var present []string
		for c := range colls {
			n := 0
			for _, nb := range block {
				n += count(nb, c, day-epsDays, day+epsDays)
			}
			local += n
			if n > 0 {
				present = append(present, c)
			}
		}
		if local < flMinReports {
			continue
		}
		lo, hi := day-baseDays, day+baseDays
		mn, mx := math.MaxInt, math.MinInt
		for _, c := range present {
			mn, mx = min(mn, span[c][0]), max(mx, span[c][1])
		}
		covLo, covHi := max(lo, mn), min(hi, mx)
		nDays := max(0, covHi-covLo+1) - max(0, min(covHi, day+flGapDays)-max(covLo, day-flGapDays)+1)
		if nDays < 365 {
			continue
		}
		base := 0
		for _, nb := range block {
			for _, c := range present {
				base += count(nb, c, covLo, covHi) - count(nb, c, max(covLo, day-flGapDays), min(covHi, day+flGapDays))
			}
		}
		expected := float64(base) / float64(nDays) * float64(2*epsDays+1)
		p := stats.PoissonTail(local, expected)
		if float64(local) >= flRatio*math.Max(expected, 0.25) && p < flAlpha {
			sig[key] = sigv{local, expected, p}
		}
	}
	// join significant cell-days that touch: keys sorted by (day, cell), union-find as Python's
	keys := make([]flKey, 0, len(sig))
	for k := range sig {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.day != b.day {
			return a.day < b.day
		}
		if a.cell[0] != b.cell[0] {
			return a.cell[0] < b.cell[0]
		}
		return a.cell[1] < b.cell[1]
	})
	parent := map[flKey]flKey{}
	for _, k := range keys {
		parent[k] = k
	}
	find := func(k flKey) flKey {
		for parent[k] != k {
			parent[k] = parent[parent[k]]
			k = parent[k]
		}
		return k
	}
	byDay := map[int][]flKey{}
	for _, k := range keys {
		byDay[k.day] = append(byDay[k.day], k)
	}
	for _, k := range keys {
		for d := k.day - epsDays; d <= k.day; d++ {
			for _, o := range byDay[d] {
				if o != k && absInt(o.cell[0]-k.cell[0]) <= 1 && absInt(o.cell[1]-k.cell[1]) <= 1 {
					parent[find(o)] = find(k)
				}
			}
		}
	}
	groups := map[flKey][]flKey{}
	var groupOrder []flKey
	for _, k := range keys {
		r := find(k)
		if _, ok := groups[r]; !ok {
			groupOrder = append(groupOrder, r)
		}
		groups[r] = append(groups[r], k)
	}
	res := &FlScan{NPoints: len(rows), NCellDays: len(members), NSignificant: len(sig)}
	for _, g := range groupOrder {
		core := groups[g]
		idx := map[int]bool{}
		for _, ck := range core {
			for _, nb := range flNeighbours(ck.cell) {
				for d := ck.day - epsDays; d <= ck.day+epsDays; d++ {
					for _, i := range members[flKey{nb, d}] {
						idx[i] = true
					}
				}
			}
		}
		ids := make([]int, 0, len(idx))
		for i := range idx {
			ids = append(ids, i)
		}
		sort.Ints(ids)
		if len(ids) < flMinReports {
			continue
		}
		mem := make([]*FlRow, len(ids))
		for i, j := range ids {
			mem[i] = rows[j]
		}
		cells := map[[2]int]bool{}
		for _, ck := range core {
			for _, nb := range flNeighbours(ck.cell) {
				cells[nb] = true
			}
		}
		d0, d1 := mem[0].Day, mem[0].Day
		colls := map[string]bool{}
		for _, r := range mem {
			d0, d1 = min(d0, r.Day), max(d1, r.Day)
			colls[r.Coll] = true
		}
		lo, hi := d0-baseDays, d1+baseDays
		mn, mx := math.MaxInt, math.MinInt
		for c := range colls {
			mn, mx = min(mn, span[c][0]), max(mx, span[c][1])
		}
		covLo, covHi := max(lo, mn), min(hi, mx)
		nDays := max(1, (covHi-covLo+1)-(min(covHi, d1+flGapDays)-max(covLo, d0-flGapDays)+1))
		base := 0
		for nb := range cells {
			for c := range colls {
				base += count(nb, c, covLo, covHi) - count(nb, c, max(covLo, d0-flGapDays), min(covHi, d1+flGapDays))
			}
		}
		exp := float64(base) / float64(nDays) * float64(d1-d0+1)
		res.Flaps = append(res.Flaps, &FlFlap{Members: mem, Core: core, Expected: exp,
			Ratio: float64(len(mem)) / math.Max(exp, 0.25), P: stats.PoissonTail(len(mem), exp), D0: d0, D1: d1})
	}
	sort.SliceStable(res.Flaps, func(i, j int) bool { return len(res.Flaps[i].Members) > len(res.Flaps[j].Members) })
	res.Params = map[string]any{"eps_km": epsKM, "eps_days": epsDays, "min_reports": flMinReports, "ratio": flRatio,
		"alpha": flAlpha, "base_years": flBaseYears, "gap_days": flGapDays, "precision": flPrecise}
	res.sourceDays = map[string]map[int]int{}
	for _, r := range rows {
		m := res.sourceDays[r.Coll]
		if m == nil {
			m = map[int]int{}
			res.sourceDays[r.Coll] = m
		}
		m[r.Day]++
	}
	return res
}

// flSourceWide is flaps.source_wide.
func flSourceWide(sd map[string]map[int]int, coll string, d0, d1 int) *float64 {
	days := sd[coll]
	inside, around := 0, 0
	for d := d0; d <= d1; d++ {
		inside += days[d]
	}
	for d, n := range days {
		if d0-365 <= d && d <= d1+365 && !(d0-flGapDays <= d && d <= d1+flGapDays) {
			around += n
		}
	}
	nDays := 730 + (d1 - d0 + 1) - (d1 - d0 + 1 + 2*flGapDays)
	if around == 0 || nDays <= 0 {
		return nil
	}
	v := float64(inside) / (float64(around) / float64(nDays) * float64(d1-d0+1))
	return &v
}

// pyCounter is collections.Counter with most_common's order (count, then first seen).
type pyCounter struct {
	keys []string
	n    map[string]int
}

func newPyCounter() *pyCounter { return &pyCounter{n: map[string]int{}} }
func (c *pyCounter) add(k string) {
	if _, ok := c.n[k]; !ok {
		c.keys = append(c.keys, k)
	}
	c.n[k]++
}
func (c *pyCounter) mostCommon(k int) [][2]any {
	ks := append([]string(nil), c.keys...)
	sort.SliceStable(ks, func(i, j int) bool { return c.n[ks[i]] > c.n[ks[j]] })
	if k >= 0 && len(ks) > k {
		ks = ks[:k]
	}
	out := make([][2]any, len(ks))
	for i, s := range ks {
		out[i] = [2]any{s, c.n[s]}
	}
	return out
}

var flUS = set_("usa", "us", "united states", "united states of america", "u.s.", "u.s.a.")

// flCoincidences is flaps.coincidences.
func flCoincidences(lat, lon float64, d0, d1 int, country string) []map[string]any {
	out := []map[string]any{}
	start, end := pyFromOrdinal(d0), pyFromOrdinal(d1)
	if ls, sites, err := launches(); err != nil {
		out = append(out, map[string]any{"kind": "not checked", "what": "launch log unavailable: " + errType(err)})
	} else {
		t0 := start.Add(-24 * time.Hour)
		t1 := end.Add(23*time.Hour + 59*time.Minute)
		lo := sort.Search(len(ls), func(i int) bool { return !ls[i].when.Before(t0.Add(-48 * time.Hour)) })
		hi := sort.Search(len(ls), func(i int) bool {
			return ls[i].when.After(t1) || (ls[i].when.Equal(t1) && ls[i].vehicle >= "~")
		})
		for _, l := range ls[lo:max(lo, hi)] {
			starlink := strings.Contains(PyLower(l.payload+" "+l.vehicle), "starlink")
			pos, ok := sites[l.site]
			var dist *float64
			if ok {
				d := flKM(lat, lon, pos[0], pos[1])
				dist = &d
			}
			when := l.when.Format("2006-01-02T15:04")
			if !l.when.Before(t0) && dist != nil && *dist <= 1500 {
				what := l.vehicle
				if what == "" {
					what = l.payload
				}
				out = append(out, map[string]any{"kind": "rocket launch", "what": what + " from " + l.site,
					"km": pyRoundInt(*dist), "when": when})
			} else if starlink {
				var km any
				if dist != nil && *dist != 0 {
					km = pyRoundInt(*dist)
				}
				out = append(out, map[string]any{"kind": "Starlink launch", "what": fmt.Sprintf("%s (%s)", l.payload, l.vehicle),
					"km": km, "when": when, "note": "satellite trains are visible widely for days"})
			}
		}
	}
	if !start.Before(time.Date(1988, 4, 15, 0, 0, 0, 0, time.UTC)) {
		if fbs, err := fireballs(); err != nil {
			out = append(out, map[string]any{"kind": "not checked", "what": "fireball data unavailable: " + errType(err)})
		} else {
			for _, f := range fbs {
				day := time.Date(f.utc.Year(), f.utc.Month(), f.utc.Day(), 0, 0, 0, 0, time.UTC)
				if !day.Before(start.Add(-24*time.Hour)) && !day.After(end) && flKM(lat, lon, f.lat, f.lon) <= 1000 {
					e := "?"
					if f.energy != nil && *f.energy != 0 {
						e = PyFloatRepr(*f.energy)
					}
					out = append(out, map[string]any{"kind": "fireball", "what": "CNEOS bolide, " + e + "×10¹⁰ J radiated",
						"km": pyRoundInt(flKM(lat, lon, f.lat, f.lon)), "when": f.utc.Format("2006-01-02T15:04")})
				}
			}
		}
	}
	seen := map[string]bool{}
	for d := d0; d <= d1; d++ {
		for _, x := range showersOn(pyFromOrdinal(d)) {
			s := x.(map[string]any)
			name := s["name"].(string)
			if absInt(s["days_from_peak"].(int)) <= 2 && s["zhr"].(int) >= 20 && !seen[name] {
				seen[name] = true
				out = append(out, map[string]any{"kind": "meteor shower peak", "what": fmt.Sprintf("%s (ZHR %d)", name, s["zhr"]),
					"when": s["peak"]})
			}
		}
	}
	c := PyLower(PyStrip(country))
	if flUS[c] || strings.ToUpper(PyStrip(country)) == "USA" {
		for d := d0; d <= d1; d++ {
			dd := pyFromOrdinal(d)
			md := [2]int{int(dd.Month()), dd.Day()}
			if md == [2]int{7, 3} || md == [2]int{7, 4} || md == [2]int{7, 5} {
				out = append(out, map[string]any{"kind": "holiday", "what": "4 July (fireworks, sky lanterns)", "when": PyDate(dd)})
				break
			}
			if md == [2]int{12, 31} || md == [2]int{1, 1} {
				out = append(out, map[string]any{"kind": "holiday", "what": "New Year (fireworks, sky lanterns)", "when": PyDate(dd)})
				break
			}
		}
	}
	if len(out) > 30 {
		out = out[:30]
	}
	return out
}

var flSpaceRe = pyre(`\s+`)

// flDescribe is flaps.describe.
func flDescribe(f *FlFlap, sd map[string]map[int]int) map[string]any {
	mem := f.Members
	n := float64(len(mem))
	lats, lons := make([]float64, len(mem)), make([]float64, len(mem))
	for i, r := range mem {
		lats[i], lons[i] = r.Lat, r.Lon
	}
	lat, lon := stats.PySum(lats)/n, stats.PySum(lons)/n
	mid := float64(f.D0+f.D1) / 2
	dists := make([]float64, len(mem))
	for i, r := range mem {
		dists[i] = flKM(lat, lon, r.Lat, r.Lon)
	}
	sort.Float64s(dists)
	radius := dists[int(0.9*float64(len(dists)-1))]
	srcs, places, countries, shapes, outcomes, expls := newPyCounter(), newPyCounter(), newPyCounter(), newPyCounter(), newPyCounter(), newPyCounter()
	docs := map[int64]bool{}
	incidents := map[string]bool{}
	catalogue := true
	for _, r := range mem {
		srcs.add(r.Coll)
		docs[r.DocumentID] = true
		if r.EventID != nil {
			incidents[fmt.Sprintf("e%d", *r.EventID)] = true
		} else {
			incidents[fmt.Sprintf("s%d", r.ID)] = true
		}
		if r.Location != "" {
			var parts []string
			for _, x := range []string{r.Location, r.Region} {
				if x != "" {
					parts = append(parts, x)
				}
			}
			places.add(strings.Join(parts, ", "))
		}
		if r.Country != "" {
			countries.add(r.Country)
		}
		catalogue = catalogue && r.Catalogue
		if r.Shape != "" {
			shapes.add(PyLower(r.Shape))
		}
		o := r.Outcome
		if o == "" {
			o = "not stated"
		}
		outcomes.add(o)
		if r.Expl != "" {
			expls.add(r.Expl)
		}
	}
	var country any
	cty := ""
	if mc := countries.mostCommon(1); len(mc) > 0 {
		cty = mc[0][0].(string)
		country = cty
	}
	kind := "single source"
	if len(srcs.keys) > 1 {
		kind = "multi-source"
	} else if len(docs) == 1 && !catalogue {
		kind = "one document"
	}
	var wide any
	if len(srcs.keys) == 1 {
		if w := flSourceWide(sd, srcs.keys[0], f.D0, f.D1); w != nil {
			wide = *w
		}
	}
	typ := func(r *FlRow) float64 {
		return math.Hypot(flKM(lat, lon, r.Lat, r.Lon)/flEpsKM, (float64(r.Day)-mid)/float64(max(1, flEpsDays)))
	}
	ranked := append([]*FlRow(nil), mem...)
	sort.SliceStable(ranked, func(i, j int) bool { return typ(ranked[i]) < typ(ranked[j]) })
	var typical []int64
	for _, r := range ranked[:min(10, len(ranked))] {
		typical = append(typical, r.ID)
	}
	typicality := map[int64]float64{}
	for _, r := range mem {
		typicality[r.ID] = pyRound(1/(1+typ(r)), 4)
	}
	var examples []string
	for _, r := range ranked[:min(6, len(ranked))] {
		s := []rune(flSpaceRe.ReplaceAllString(r.Summ, " "))
		examples = append(examples, string(s[:min(220, len(s))]))
	}
	place := ""
	if mc := places.mostCommon(1); len(mc) > 0 {
		place = mc[0][0].(string)
	}
	return map[string]any{"lat": lat, "lon": lon, "radius_km": radius, "start": PyDate(pyFromOrdinal(f.D0)),
		"end": PyDate(pyFromOrdinal(f.D1)), "days": f.D1 - f.D0 + 1, "place": place, "places": places.mostCommon(5),
		"country": country, "n_reports": len(mem), "n_incidents": len(incidents), "n_documents": len(docs),
		"sources": srcs.mostCommon(-1), "kind": kind, "source_wide": wide, "shapes": shapes.mostCommon(6),
		"outcomes": outcomes.mostCommon(-1), "explanations": expls.mostCommon(5), "typical": typical,
		"typicality": typicality, "examples": examples, "coincidences": flCoincidences(lat, lon, f.D0, f.D1, cty)}
}

// FlResult is what flaps --rebuild would store.
type FlResult struct {
	Scan        *FlScan
	Rows        []*FlRow
	Described   []map[string]any
	Sensitivity map[string]int
	Seconds     map[string]float64
}

// Flaps computes flaps.build's run without storing it (and without a model: see flReuseNames).
func Flaps(ctx context.Context, pool *pgxpool.Pool) (*FlResult, error) {
	t := time.Now()
	rows, err := flLoad(ctx, pool)
	if err != nil {
		return nil, err
	}
	out := &FlResult{Rows: rows, Seconds: map[string]float64{"load": time.Since(t).Seconds()}}
	t = time.Now()
	out.Scan = flScan(rows, flEpsKM, flEpsDays)
	out.Seconds["scan"] = time.Since(t).Seconds()
	out.Sensitivity = map[string]int{"50 km / 3 d": len(out.Scan.Flaps)}
	for _, p := range []struct {
		km   float64
		days int
	}{{25, 1}, {100, 7}} {
		out.Sensitivity[fmt.Sprintf("%g km / %d d", p.km, p.days)] = len(flScan(rows, p.km, p.days).Flaps)
	}
	// the sensitivity scans moved the rows' cells; the main scan's members keep theirs only through the rows
	t = time.Now()
	for _, f := range out.Scan.Flaps {
		out.Described = append(out.Described, flDescribe(f, out.Scan.sourceDays))
	}
	out.Seconds["describe"] = time.Since(t).Seconds()
	if err := flReuseNames(ctx, pool, out.Described); err != nil {
		return nil, err
	}
	return out, nil
}

// flReuseNames stands in for name_flaps: each flap takes the name of the stored flap (newest run) that shares
// the most of its reports, when the overlap (Jaccard) is at least 0.5; otherwise "unnamed (comparison)".
func flReuseNames(ctx context.Context, pool *pgxpool.Pool, described []map[string]any) error {
	var run *int64
	if err := pool.QueryRow(ctx, "SELECT max(id) FROM flap_runs").Scan(&run); err != nil || run == nil {
		return err
	}
	rs, err := pool.Query(ctx, "SELECT f.id, f.name, f.description, fr.sighting_id FROM flaps f JOIN flap_reports fr "+
		"ON fr.flap_id=f.id WHERE f.run_id=$1 ORDER BY f.id, fr.sighting_id", *run)
	if err != nil {
		return err
	}
	type sf struct {
		name, desc string
		ids        []int64
	}
	byID := map[int64]*sf{}
	var order []int64
	for rs.Next() {
		var id, sid int64
		var name, desc *string
		rs.Scan(&id, &name, &desc, &sid)
		s := byID[id]
		if s == nil {
			s = &sf{}
			if name != nil {
				s.name = *name
			}
			if desc != nil {
				s.desc = *desc
			}
			byID[id] = s
			order = append(order, id)
		}
		s.ids = append(s.ids, sid)
	}
	rs.Close()
	parts := make([][]int64, len(order))
	for i, id := range order {
		parts[i] = byID[id].ids
	}
	labels := stats.Memberships(parts)
	for _, d := range described {
		var ids []int64
		for id := range d["typicality"].(map[int64]float64) {
			ids = append(ids, id)
		}
		m := stats.BestMatchOverlapping(ids, parts, labels)
		d["name"], d["description"], d["named_by"] = gaUnnamed, "", "no stored flap shares its reports"
		if m.Index >= 0 && m.Jaccard >= gaReuseMinJaccard {
			s := byID[order[m.Index]]
			d["name"], d["description"] = s.name, s.desc
			d["named_by"] = fmt.Sprintf("reused from run %d, flap %d (Jaccard %.2f)", *run, order[m.Index], m.Jaccard)
		} else if m.Index >= 0 {
			d["named_by"] = fmt.Sprintf("best stored flap %q overlaps only %.2f", byID[order[m.Index]].name, m.Jaccard)
		}
	}
	return nil
}
