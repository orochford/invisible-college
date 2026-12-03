package clijobs

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// dixie events (dixie/events.py): group sightings that describe the same incident into events, replacing the
// events table; --show N lists the best-corroborated. --review (a model checks near-miss pairs, eventsreview.go).

func init() {
	register(&Command{
		Name:   "events",
		Opts:   []Opt{Int("--show", nil), Bool("--cross"), Bool("--review"), Int("--max-pairs", 1500)},
		Run:    runEvents,
	})
}

func runEvents(ctx context.Context, env *Env, a Args) (any, error) {
	if a.Bool("review") {
		return reviewNearMisses(ctx, env, a.Int("max_pairs"))
	}
	if a.Int("show") == 0 {
		return buildEvents(ctx, env)
	}
	return showEvents(ctx, env, a.Int("show"), a.Bool("cross"))
}

var precise = map[string]bool{"place": true, "grid": true, "coordinates": true}

type sighting struct {
	id, documentID                       int
	caseRef, date, location, region      *string
	country, geoPrecision, outcome       *string
	collection, collectionKind, published *string
	year                                  *int
	lat, lon                              *float64
	summary                               *string
	day                                   time.Time
	hasDay                                bool
}

type unionFind struct {
	p   map[int]int
	why map[int]map[string]bool
}

func (u *unionFind) find(x int) int {
	if _, ok := u.p[x]; !ok {
		u.p[x] = x
	}
	for u.p[x] != x {
		u.p[x] = u.p[u.p[x]]
		x = u.p[x]
	}
	return x
}

func (u *unionFind) union(a, b int, why string) {
	ra, rb := u.find(a), u.find(b)
	if ra != rb {
		u.p[rb] = ra
		w := u.why[ra]
		if w == nil {
			w = map[string]bool{}
			u.why[ra] = w
		}
		for k := range u.why[rb] {
			w[k] = true
		}
		delete(u.why, rb)
	}
	if u.why[ra] == nil {
		u.why[ra] = map[string]bool{}
	}
	u.why[ra][why] = true
}

var piF = math.Pi

func radians(x float64) float64 { return x * (piF / 180.0) }

func kmBetween(lat1, lon1, lat2, lon2 float64) float64 {
	p1, p2 := radians(lat1), radians(lat2)
	dp, dl := p2-p1, radians(lon2-lon1)
	h := math.Pow(math.Sin(dp/2), 2) + math.Cos(p1)*math.Cos(p2)*math.Pow(math.Sin(dl/2), 2)
	return 6371 * 2 * math.Asin(math.Sqrt(h))
}

var (
	reLocalRef = pyre(`^(?:case|caseno|incident|item|sighting|report|no|number|ref|serial|enclosure|tab|` +
		`annex|exhibit|page|para|paragraph|attachment|appendix)?\d{1,4}[a-z]?$`)
	reRefSep    = pyre(`[\s\-_./#:]+`)
	reRefPrefix = pyre(`^(case|caseno|no|number|ref)`)
	reDigit     = pyre(`\d`)
	reRefShape  = pyre(`[a-z]|\d{5,}`)
	reWord3     = pyre(`[a-z]{3,}`)
	reFullDate  = pyre(`^(\d{4})-(\d{2})-(\d{2})$`)
	rePubYear   = pyre(`\b(1[6-9]\d\d|20\d\d)\b`)
)

// caseKey is events.case_key: a reference that means the same case in any document, or "" for numbering local
// to one document ("Incident 4").
func caseKey(ref *string) string {
	if ref == nil || *ref == "" {
		return ""
	}
	k := reRefSep.ReplaceAllLiteralString(PyLower(*ref), "")
	if reLocalRef.MatchString(k) {
		return ""
	}
	k = subFirst(reRefPrefix, k)
	if runeLen(k) >= 5 && reDigit.MatchString(k) && reRefShape.MatchString(k) {
		return k
	}
	return ""
}

var broadWords = []string{"area", "state", "county", "province", "region", "country", "the", "and", "near", "over", "sky", "unknown"}

// placeKey is events.place_key: the first words of a specific place name, "" when it is only a region or country.
func placeKey(r *sighting) string {
	p := PyLower(cleanPlace(strp(r.location)))
	broad := map[string]bool{}
	for _, w := range reWord3.FindAllString(PyLower(strp(r.region)+" "+strp(r.country)), -1) {
		broad[w] = true
	}
	for _, w := range broadWords {
		broad[w] = true
	}
	var words []string
	for _, w := range reWord3.FindAllString(p, -1) {
		if !broad[w] {
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		return ""
	}
	if len(words) > 2 {
		words = words[:2]
	}
	return strings.Join(words, " ") + "|" + PyLower(strp(r.country))
}

func compatibleDates(a, b *string) bool {
	x, y := PyStrip(strp(a)), PyStrip(strp(b))
	return x == "" || y == "" || strings.HasPrefix(x, y) || strings.HasPrefix(y, x)
}

// fullDate is events._full_date: a valid YYYY-MM-DD.
func fullDate(s *string) (time.Time, bool) {
	m := reFullDate.FindStringSubmatch(PyStrip(strp(s)))
	if m == nil {
		return time.Time{}, false
	}
	y, mo, d := atoiPy(m[1]), atoiPy(m[2]), atoiPy(m[3])
	if y < 1 || mo < 1 || mo > 12 || d < 1 {
		return time.Time{}, false
	}
	t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d || int(t.Month()) != mo {
		return time.Time{}, false
	}
	return t, true
}

type cluster struct {
	members []*sighting
	why     map[string]bool
}

// groupSightings is events.group: clusters of sighting rows (in the order Python builds them).
func groupSightings(rows []*sighting, joins [][2]int) []cluster {
	uf := &unionFind{p: map[int]int{}, why: map[int]map[string]bool{}}
	have := map[int]bool{}
	for _, r := range rows {
		uf.find(r.id)
		have[r.id] = true
	}
	for _, j := range joins {
		if have[j[0]] && have[j[1]] {
			uf.union(j[0], j[1], "model-confirmed same incident")
		}
	}
	var caseOrder []string
	byCase := map[string][]*sighting{}
	var dayOrder []time.Time
	byDay := map[time.Time][]*sighting{}
	for _, r := range rows {
		if k := caseKey(r.caseRef); k != "" {
			if _, ok := byCase[k]; !ok {
				caseOrder = append(caseOrder, k)
			}
			byCase[k] = append(byCase[k], r)
		}
		if d, ok := fullDate(r.date); ok {
			r.day, r.hasDay = d, true
			if _, ok := byDay[d]; !ok {
				dayOrder = append(dayOrder, d)
			}
			byDay[d] = append(byDay[d], r)
		}
	}
	for _, k := range caseOrder {
		rs := byCase[k]
		var datedOrder []time.Time
		dated := map[time.Time][]*sighting{}
		var vague []*sighting
		for _, r := range rs {
			if d, ok := fullDate(r.date); ok {
				if _, ok := dated[d]; !ok {
					datedOrder = append(datedOrder, d)
				}
				dated[d] = append(dated[d], r)
			} else {
				vague = append(vague, r)
			}
		}
		for _, d := range datedOrder {
			g := dated[d]
			for _, r := range g[1:] {
				uf.union(g[0].id, r.id, "same case reference")
			}
		}
		if len(dated) <= 1 {
			var anchor *sighting
			if len(datedOrder) > 0 {
				anchor = dated[datedOrder[0]][0]
			} else if len(vague) > 0 {
				anchor = vague[0]
			}
			for _, r := range vague {
				if anchor != nil && r != anchor && compatibleDates(anchor.date, r.date) {
					uf.union(anchor.id, r.id, "same case reference")
				}
			}
		}
	}
	for _, d := range dayOrder {
		rs := byDay[d]
		keys := make([]string, len(rs))
		done := make([]bool, len(rs))
		key := func(i int) string {
			if !done[i] {
				keys[i], done[i] = placeKey(rs[i]), true
			}
			return keys[i]
		}
		for i, a := range rs {
			for j := i + 1; j < len(rs); j++ {
				b := rs[j]
				if a.lat != nil && a.lon != nil && b.lat != nil && b.lon != nil &&
					precise[strp(a.geoPrecision)] && precise[strp(b.geoPrecision)] {
					if kmBetween(*a.lat, *a.lon, *b.lat, *b.lon) <= 75 {
						uf.union(a.id, b.id, "same date, within 75 km")
					}
				} else if pa := key(i); pa != "" && pa == key(j) {
					uf.union(a.id, b.id, "same date and place name")
				}
			}
		}
	}
	var order []int
	byRoot := map[int]*cluster{}
	for _, r := range rows {
		root := uf.find(r.id)
		c := byRoot[root]
		if c == nil {
			c = &cluster{}
			byRoot[root] = c
			order = append(order, root)
		}
		c.members = append(c.members, r)
	}
	out := make([]cluster, len(order))
	for i, root := range order {
		out[i] = *byRoot[root]
		out[i].why = uf.why[root]
	}
	return out
}

// counter is collections.Counter in insertion order, with most_common's tie order (first seen first).
type counter struct {
	keys []string
	n    map[string]int
}

func newCounter() *counter { return &counter{n: map[string]int{}} }

func (c *counter) add(k string) {
	if _, ok := c.n[k]; !ok {
		c.keys = append(c.keys, k)
	}
	c.n[k]++
}

func (c *counter) mostCommon() []string {
	out := append([]string(nil), c.keys...)
	sort.SliceStable(out, func(i, j int) bool { return c.n[out[i]] > c.n[out[j]] })
	return out
}

type eventRow struct {
	date, place, country, outcome *string
	year, earliest                *int
	lat, lon                      *float64
	nReports, nDocs, nColls       int
	hasRecord                     bool
	summary                       string
}

func pubYear(p *string) int {
	if m := rePubYear.FindStringSubmatch(strp(p)); m != nil {
		return atoiPy(m[1])
	}
	return 0
}

func orStr(ps ...*string) *string {
	for _, p := range ps {
		if p != nil && *p != "" {
			return p
		}
	}
	return nil
}

func summarise(members []*sighting) eventRow {
	var records []*sighting
	for _, m := range members {
		if strp(m.collectionKind) != "books" || m.collectionKind == nil {
			records = append(records, m)
		}
	}
	pool := records
	if len(pool) == 0 {
		pool = members
	}
	lead := pool[0]
	better := func(m, l *sighting) bool { // key (precise, len(summary)) strictly greater
		pm, pl := precise[strp(m.geoPrecision)], precise[strp(l.geoPrecision)]
		if pm != pl {
			return pm
		}
		return runeLen(strp(m.summary)) > runeLen(strp(l.summary))
	}
	for _, m := range pool[1:] {
		if better(m, lead) {
			lead = m
		}
	}
	dates := newCounter()
	outcomes := newCounter()
	for _, m := range members {
		if strp(m.date) != "" {
			dates.add(*m.date)
		}
		if strp(m.outcome) != "" {
			outcomes.add(*m.outcome)
		}
	}
	var placed, prec []*sighting
	for _, m := range members {
		if m.lat != nil && m.lon != nil {
			placed = append(placed, m)
			if precise[strp(m.geoPrecision)] {
				prec = append(prec, m)
			}
		}
	}
	latPool := prec
	if len(latPool) == 0 {
		latPool = placed
	}
	var e eventRow
	if len(outcomes.keys) > 1 {
		var parts []string
		for _, k := range outcomes.mostCommon() {
			parts = append(parts, fmt.Sprintf("%s %d", k, outcomes.n[k]))
		}
		s := "mixed: " + strings.Join(parts, ", ")
		e.outcome = &s
	} else if len(outcomes.keys) == 1 {
		s := outcomes.keys[0]
		e.outcome = &s
	}
	var earliest *sighting
	if len(records) > 0 {
		key := func(m *sighting) int {
			if m.year != nil && *m.year != 0 {
				return *m.year
			}
			return 9999
		}
		earliest = records[0]
		for _, m := range records[1:] {
			if k, ke := key(m), key(earliest); k < ke || k == ke && m.documentID < earliest.documentID {
				earliest = m
			}
		}
	} else {
		key := func(m *sighting) int {
			if y := pubYear(m.published); y != 0 {
				return y
			}
			return 9999
		}
		earliest = members[0]
		for _, m := range members[1:] {
			if k, ke := key(m), key(earliest); k < ke || k == ke && m.documentID < earliest.documentID {
				earliest = m
			}
		}
	}
	if len(dates.keys) > 0 {
		s := dates.mostCommon()[0]
		e.date = &s
	}
	for _, m := range members {
		if m.year != nil && *m.year != 0 {
			y := *m.year
			e.year = &y
			break
		}
	}
	e.place = orStr(lead.location, lead.region, lead.country)
	e.country = lead.country
	if la, lo, ok := eventCentre(latPool); ok {
		e.lat, e.lon = &la, &lo
	}
	docs, colls := map[int]bool{}, map[string]bool{}
	for _, m := range members {
		docs[m.documentID] = true
		if m.collection == nil {
			colls["\x00none"] = true
		} else {
			colls[*m.collection] = true
		}
	}
	e.nReports, e.nDocs, e.nColls = len(members), len(docs), len(colls)
	e.hasRecord = len(records) > 0
	ed := earliest.documentID
	e.earliest = &ed
	e.summary = strp(lead.summary)
	return e
}

func buildEvents(ctx context.Context, env *Env) (any, error) {
	rs, err := env.Pool.Query(ctx, `SELECT s.id, s.document_id, s.case_ref, s.date, s.year, s.location, s.region,
		s.country, s.lat, s.lon, s.geo_precision, s.summary, s.outcome, c.name AS collection, c.kind AS collection_kind,
		d.published FROM sightings s JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id
		WHERE s.review IS DISTINCT FROM 'dropped'`)
	if err != nil {
		return nil, err
	}
	var rows []*sighting
	for rs.Next() {
		s := &sighting{}
		var lat, lon *float32
		if err := rs.Scan(&s.id, &s.documentID, &s.caseRef, &s.date, &s.year, &s.location, &s.region, &s.country,
			&lat, &lon, &s.geoPrecision, &s.summary, &s.outcome, &s.collection, &s.collectionKind, &s.published); err != nil {
			rs.Close()
			return nil, err
		}
		if lat != nil {
			v := float64(*lat)
			s.lat = &v
		}
		if lon != nil {
			v := float64(*lon)
			s.lon = &v
		}
		rows = append(rows, s)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	var joins [][2]int
	jr, err := env.Pool.Query(ctx, "SELECT a, b FROM event_reviews WHERE same")
	if err != nil {
		return nil, err
	}
	for jr.Next() {
		var a, b int
		if err := jr.Scan(&a, &b); err != nil {
			jr.Close()
			return nil, err
		}
		joins = append(joins, [2]int{a, b})
	}
	jr.Close()
	clusters := groupSightings(rows, joins)
	err = pgx.BeginFunc(ctx, env.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM events"); err != nil {
			return err
		}
		const chunk = 2000
		for start := 0; start < len(clusters); start += chunk {
			end := min(start+chunk, len(clusters))
			b := &pgx.Batch{}
			for _, cl := range clusters[start:end] {
				e := summarise(cl.members)
				b.Queue(`INSERT INTO events(date,year,place,country,lat,lon,n_reports,n_documents,n_collections,
					has_record,earliest_document_id,outcome,summary,match_basis) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,
					$10,$11,$12,$13,$14) RETURNING id`, e.date, e.year, e.place, e.country, e.lat, e.lon, e.nReports,
					e.nDocs, e.nColls, e.hasRecord, e.earliest, e.outcome, e.summary, strings.Join(sortedKeys(cl.why), "; "))
			}
			br := tx.SendBatch(ctx, b)
			var links [][]any
			for _, cl := range clusters[start:end] {
				var id int
				if err := br.QueryRow().Scan(&id); err != nil {
					br.Close()
					return err
				}
				for _, m := range cl.members {
					links = append(links, []any{id, m.id})
				}
			}
			if err := br.Close(); err != nil {
				return err
			}
			if _, err := tx.CopyFrom(ctx, pgx.Identifier{"event_sightings"}, []string{"event_id", "sighting_id"},
				pgx.CopyFromRows(links)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	multi, cross := 0, 0
	for _, cl := range clusters {
		docs, colls := map[int]bool{}, map[string]bool{}
		for _, m := range cl.members {
			docs[m.documentID] = true
			if m.collection == nil {
				colls["\x00none"] = true
			} else {
				colls[*m.collection] = true
			}
		}
		if len(docs) > 1 {
			multi++
			if len(colls) > 1 {
				cross++
			}
		}
	}
	res := map[string]any{"sightings": len(rows), "events": len(clusters), "multi_document": multi, "cross_collection": cross}
	env.Sayf("%d events from %d sightings; %d reported in more than one document, %d across collections",
		len(clusters), len(rows), multi, cross)
	return res, nil
}

// showEvents is `events --show N` (events.query_events with min_documents=2).
func showEvents(ctx context.Context, env *Env, limit int, crossColl bool) (any, error) {
	cond := "n_documents >= $1"
	if crossColl {
		cond += " AND e.n_collections > 1"
	}
	rs, err := env.Pool.Query(ctx, fmt.Sprintf(`SELECT e.id, e.date, e.place, e.n_reports, e.n_documents,
		e.n_collections, e.match_basis FROM events e LEFT JOIN documents d ON d.id=e.earliest_document_id
		WHERE %s ORDER BY e.n_documents DESC, e.year NULLS LAST, e.id LIMIT %d`, cond, limit), 2)
	if err != nil {
		return nil, err
	}
	type ev struct {
		id, nr, nd, nc int
		date, place    *string
		basis          string
	}
	var evs []ev
	for rs.Next() {
		var e ev
		if err := rs.Scan(&e.id, &e.date, &e.place, &e.nr, &e.nd, &e.nc, &e.basis); err != nil {
			rs.Close()
			return nil, err
		}
		evs = append(evs, e)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	total := 0
	if len(evs) > 0 {
		if err := env.Pool.QueryRow(ctx, "SELECT count(*) FROM events e WHERE "+cond, 2).Scan(&total); err != nil {
			return nil, err
		}
	}
	head := fmt.Sprintf("%d event(s) reported in 2+ documents", total)
	if crossColl {
		head += " across collections"
	}
	env.Say(head)
	for _, e := range evs {
		date := strp(e.date)
		if date == "" {
			date = "?"
		}
		env.Say(fmt.Sprintf("  event %s · %s · %s · %d reports in %d docs / %d collections · %s",
			Rjust(fmt.Sprint(e.id), 5), Ljust(date, 10), Ljust(Trunc(strp(e.place), 40), 40), e.nr, e.nd, e.nc, e.basis))
	}
	return len(evs), nil
}

// eventCentre is where most of the placed reports agree: the report with the most others within 75 km (the first
// such report on a tie), and the mean of it and those neighbours. A plain mean let one bad geocode (a "Washington"
// that became Washington DC) pull the incident hundreds of kilometres away, sometimes into another state.
func eventCentre(pool []*sighting) (float64, float64, bool) {
	if len(pool) == 0 {
		return 0, 0, false
	}
	best, bestN := 0, -1
	for i, a := range pool {
		n := 0
		for _, b := range pool {
			if kmBetween(*a.lat, *a.lon, *b.lat, *b.lon) <= 75 {
				n++
			}
		}
		if n > bestN {
			best, bestN = i, n
		}
	}
	c := pool[best]
	var sl, so float64
	k := 0
	for _, m := range pool {
		if kmBetween(*c.lat, *c.lon, *m.lat, *m.lon) <= 75 {
			sl += *m.lat
			so += *m.lon
			k++
		}
	}
	return sl / float64(k), so / float64(k), true
}
