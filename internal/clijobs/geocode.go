package clijobs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// dixie geocode (dixie/geocode.py): sightings' place text to coordinates, with the precision and source on each
// row. Grid references and coordinates written in the text are converted here; places are looked up on
// OpenStreetMap Nominatim (one request every 1.1 s at most, an identifying User-Agent, every query cached in
// geocache, so a place is looked up once), as Python does.

var nominatimURL = "https://nominatim.openstreetmap.org/search"

func init() {
	register(&Command{
		Name: "geocode",
		Opts: []Opt{Str("--collection", nil).S("-c"), Bool("--redo"), Bool("--recheck"), Int("--refresh-kinds", 300)},
		Run:  runGeocode,
	})
}

var (
	reMGRS = pyre(`\b(\d{1,2}[C-HJ-NP-X])\s?([A-HJ-NP-Z]{2})\s?(\d{2,10})(?:\s?(\d{1,5}))?\b`)
	reDeg  = pyre(`(\d{1,2}(?:\.\d+)?)\s*°?\s*(?:(\d{1,2})\s*['′]\s*)?([NS])[\s,/]+(\d{1,3}(?:\.\d+)?)\s*°?\s*` +
		`(?:(\d{1,2})\s*['′]\s*)?([EW])\b`)
	reNowhere  = pyre(`(?i)\b(in orbit|orbit|spaceship|spacecraft|capsule|unknown|not stated|unspecified)\b`)
	reAddressy = pyre(`(?i)\d|\b(street|st\.|avenue|ave\.?|road|rd\.|boulevard|blvd|drive|dr\.|lane|ln\.|` +
		`court|place|way|highway|route|hwy)\b`)
	rePOILabel = pyre(`(?i)^[^,]*\b(street|avenue|road|drive|lane|way|court|boulevard|embassy|lodge|hotel|motel|` +
		`restaurant|school|church|store|shop|bar|cafe|clinic|hospital|apartments?|office)\b`)
	reNotAZ = regexp.MustCompile(`[^a-z ]`)
	// re.fullmatch(r"[\d\W]+", piece): only digits and non-word characters (Python's Unicode \w)
	reDigitsOrPunct = regexp.MustCompile(`^[^\p{L}\p{Nl}\p{No}_]+$`)
	reDCish         = pyre(`d\.?\s?c\b|district`)
)

var usStates = toSet("alabama", "alaska", "arizona", "arkansas", "california", "colorado", "connecticut", "delaware",
	"florida", "georgia", "hawaii", "idaho", "illinois", "indiana", "iowa", "kansas", "kentucky",
	"louisiana", "maine", "maryland", "massachusetts", "michigan", "minnesota", "mississippi", "missouri",
	"montana", "nebraska", "nevada", "new hampshire", "new jersey", "new mexico", "new york",
	"north carolina", "north dakota", "ohio", "oklahoma", "oregon", "pennsylvania", "rhode island",
	"south carolina", "south dakota", "tennessee", "texas", "utah", "vermont", "virginia", "washington",
	"west virginia", "wisconsin", "wyoming")

var countryAliases = map[string]string{"usa": "united states", "us": "united states", "u.s.": "united states",
	"u.s.a.": "united states", "america": "united states", "united states of america": "united states",
	"uk": "united kingdom", "u.k.": "united kingdom", "england": "united kingdom",
	"scotland": "united kingdom", "wales": "united kingdom", "great britain": "united kingdom",
	"britain": "united kingdom", "ussr": "russia", "soviet union": "russia"}

var addressOnly = toSet("highway", "building", "amenity", "shop", "office", "tourism", "leisure", "craft", "healthcare",
	"club", "emergency")

func toSet(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// sameCountry: a match is in the sighting's country (when that's known).
func sameCountry(label string, country *string) bool {
	c := strings.TrimRight(PyLower(PyStrip(strp(country))), ".")
	if c == "" || c == "unknown" || c == "not stated" || c == "international waters" || strings.Contains(c, "ocean") ||
		strings.Contains(c, "sea") {
		return true
	}
	if a, ok := countryAliases[c]; ok {
		c = a
	}
	return strings.Contains(PyLower(label), c)
}

type geoHit struct {
	lat, lon                 float64
	label, precision, source string
	category                 *string
}

func acceptable(h *geoHit, q string, country *string) bool {
	if !sameCountry(h.label, country) {
		return false
	}
	if strings.HasPrefix(PyLower(h.label), "washington, district of columbia") && !reDCish.MatchString(PyLower(q)) {
		return false // "Washington" meant the state; Nominatim answers with the capital
	}
	cat := PyLower(strp(h.category))
	first, _, _ := strings.Cut(q, ",")
	return !(addressOnly[cat] && !reAddressy.MatchString(first) && !namedIn(h.label, first))
}

func geocodeUserAgent() string {
	ua := "Dixie-InvisibleCollege/1.0 (research workbench"
	if c := PyStrip(os.Getenv("DIXIE_CONTACT")); c != "" {
		ua += "; " + c
	}
	return ua + ")"
}

// asciiDigits maps Unicode decimal digits to ASCII (Python's float() and int() accept them).
func asciiDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if r > 127 {
			if d, ok := digitValue(r); ok {
				return rune('0' + d)
			}
		}
		return r
	}, s)
}

func pyParseFloat(s string) float64 {
	f, _ := strconv.ParseFloat(asciiDigits(s), 64)
	return f
}

// fromText: coordinates written in the text (lat, lon, label, precision).
func fromText(text string) (*geoHit, bool) {
	if text == "" {
		return nil, false
	}
	if m := reMGRS.FindStringSubmatch(strings.ToUpper(text)); m != nil {
		digits := m[3] + m[4]
		if n := runeLen(digits); n%2 == 0 && n >= 2 && n <= 10 {
			if lat, lon, err := mgrsToLatLon(m[1] + m[2] + digits); err == nil {
				return &geoHit{lat: lat, lon: lon, label: fmt.Sprintf("MGRS %s%s %s", m[1], m[2], digits), precision: "grid",
					source: "text"}, true
			}
		}
	}
	if m := reDeg.FindStringSubmatch(text); m != nil {
		lat, lon := pyParseFloat(m[1]), pyParseFloat(m[4])
		if m[2] != "" {
			lat += pyParseFloat(m[2]) / 60
		}
		if m[5] != "" {
			lon += pyParseFloat(m[5]) / 60
		}
		if m[3] == "S" {
			lat = -lat
		}
		if m[6] == "W" {
			lon = -lon
		}
		if lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180 {
			return &geoHit{lat: lat, lon: lon, label: m[0], precision: "coordinates", source: "text"}, true
		}
	}
	return nil, false
}

type geoQuery struct{ q, precision string }

// geoQueries: (query, precision) to try, most specific first.
func geoQueries(location, regionP, countryP *string) []geoQuery {
	place := cleanPlace(strp(location))
	region, country := PyStrip(strp(regionP)), PyStrip(strp(countryP))
	var out []geoQuery
	if reNowhere.MatchString(strp(location) + " " + region) {
		return nil
	}
	if place != "" && runeLen(place) <= 160 {
		var tail []string
		for _, x := range []string{region, country} {
			if x != "" && !strings.Contains(PyLower(place), PyLower(x)) {
				tail = append(tail, x)
			}
		}
		var segs []string
		for _, x := range strings.Split(place, ",") {
			if s := PyStrip(x); s != "" {
				segs = append(segs, s)
			}
		}
		for k := range segs {
			piece := strings.Join(segs[k:], ", ")
			head := PyStrip(reNotAZ.ReplaceAllString(PyLower(segs[k]), ""))
			if usStates[head] || (region != "" && head == PyLower(region)) || (country != "" && head == PyLower(country)) {
				continue
			}
			if runeLen(piece) >= 3 && !reDigitsOrPunct.MatchString(piece) {
				parts := []string{piece}
				for _, x := range tail {
					if !strings.Contains(PyLower(piece), PyLower(x)) {
						parts = append(parts, x)
					}
				}
				out = append(out, geoQuery{strings.Join(parts, ", "), "place"})
			}
		}
	}
	if st := usState(region); st != "" && (country == "" || PyLower(countryAliasOf(country)) == "united states") {
		// A structured lookup: "Washington, United States" as free text finds Washington DC, and "New York" the city.
		out = append(out, geoQuery{"state:" + st, "region"})
	} else if region != "" && !reNowhere.MatchString(region) {
		q := region
		if country != "" && !strings.Contains(PyLower(region), PyLower(country)) {
			q += ", " + country
		}
		out = append(out, geoQuery{q, "region"})
	}
	if country != "" && !reNowhere.MatchString(country) {
		out = append(out, geoQuery{country, "country"})
	}
	seen := map[string]bool{}
	var uniq []geoQuery
	for _, g := range out {
		if k := PyLower(g.q); !seen[k] {
			seen[k] = true
			uniq = append(uniq, g)
		}
	}
	return uniq
}

// the Nominatim pacing is per process, as Python's module-level _last_call
var (
	nomMu       sync.Mutex
	nomLastCall time.Time
	sleep       = time.Sleep
)

type nominatimHit struct {
	Lat         string          `json:"lat"`
	Lon         string          `json:"lon"`
	DisplayName *string         `json:"display_name"`
	PlaceRank   json.RawMessage `json:"place_rank"`
	Category    *string         `json:"category"`
	Class       *string         `json:"class"`
}

// nominatim returns the first hit, an empty hit (no match), or nil (a network or server problem).
func nominatim(env *Env, q string) (*nominatimHit, bool, error) {
	nomMu.Lock()
	defer nomMu.Unlock()
	if wait := 1100*time.Millisecond - time.Since(nomLastCall); wait > 0 {
		sleep(wait)
	}
	vals := url.Values{"q": {q}, "format": {"jsonv2"}, "limit": {"1"}, "accept-language": {"en"}}
	if st, ok := strings.CutPrefix(q, "state:"); ok {
		vals = url.Values{"state": {st}, "country": {"United States"}, "format": {"jsonv2"}, "limit": {"1"}, "accept-language": {"en"}}
	}
	for attempt := 0; attempt < 3; attempt++ {
		nomLastCall = time.Now()
		req, _ := http.NewRequest("GET", nominatimURL+"?"+vals.Encode(), nil)
		req.Header.Set("User-Agent", geocodeUserAgent())
		client := env.HTTP
		if client == nil {
			client = &http.Client{Timeout: 30 * time.Second}
		}
		resp, err := client.Do(req)
		if err != nil {
			sleep(time.Duration(5*(1<<attempt)) * time.Second)
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			sleep(time.Duration(5*(1<<attempt)) * time.Second)
			continue
		}
		switch resp.StatusCode {
		case 200:
			var hits []nominatimHit
			if err := json.Unmarshal(body, &hits); err != nil {
				return nil, false, &PyError{"JSONDecodeError", err.Error()}
			}
			if len(hits) == 0 {
				return &nominatimHit{}, true, nil
			}
			return &hits[0], false, nil
		case 429, 503:
			sleep(time.Duration(30*(attempt+1)) * time.Second)
			continue
		}
		return nil, false, nil
	}
	return nil, false, nil
}

func rankPrecision(h *nominatimHit, wanted string) string {
	rank := 0
	if len(h.PlaceRank) > 0 {
		var f float64
		if json.Unmarshal(h.PlaceRank, &f) == nil {
			rank = int(f)
		}
	}
	got := "country"
	if rank >= 13 {
		got = "place"
	} else if rank >= 5 {
		got = "region"
	}
	order := map[string]int{"country": 0, "region": 1, "place": 2}
	if order[wanted] < order[got] {
		return wanted
	}
	return got
}

// lookup is the cached Nominatim lookup; nil for no match or one that fails acceptable().
func lookup(ctx context.Context, env *Env, q, precision string, country *string) (*geoHit, error) {
	key := PyLower(q)
	var lat, lon *float64
	var label, prec, source, cat *string
	err := env.Pool.QueryRow(ctx, "SELECT lat, lon, label, precision, source, category FROM geocache WHERE query=$1", key).
		Scan(&lat, &lon, &label, &prec, &source, &cat)
	var row *geoHit
	if err == nil {
		if lat != nil {
			row = &geoHit{lat: *lat, lon: derefF(lon), label: strp(label), precision: strp(prec), source: strp(source), category: cat}
		}
	} else {
		res, empty, err := nominatim(env, q)
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, nil // don't cache: try again next run
		}
		var vals []any
		if !empty {
			c := res.Category
			if c == nil || *c == "" {
				c = res.Class
			}
			row = &geoHit{lat: pyParseFloat(res.Lat), lon: pyParseFloat(res.Lon), label: Trunc(strp(res.DisplayName), 300),
				precision: rankPrecision(res, precision), source: "nominatim", category: c}
			vals = []any{key, row.lat, row.lon, row.label, row.precision, "nominatim", row.category}
		} else {
			vals = []any{key, nil, nil, nil, nil, "nominatim", nil}
		}
		if _, err := env.Pool.Exec(ctx, `INSERT INTO geocache(query,lat,lon,label,precision,source,category)
			VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(query) DO NOTHING`, vals...); err != nil {
			return nil, err
		}
	}
	if row != nil && !acceptable(row, q, country) {
		return nil, nil
	}
	return row, nil
}

func derefF(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func runGeocode(ctx context.Context, env *Env, a Args) (any, error) {
	if a.Bool("recheck") {
		if n := a.Int("refresh_kinds"); n > 0 {
			done, err := refreshKinds(ctx, env, n)
			if err != nil {
				return nil, err
			}
			if done > 0 {
				env.Sayf("recheck: looked up %d older matches again to learn what kind of place each is", done)
			}
		}
		dropped, reset, err := recheckCache(ctx, env)
		if err != nil {
			return nil, err
		}
		env.Sayf("recheck: %d cached lookups dropped, %d sightings to redo", dropped, reset)
	}
	return geocodeSightings(ctx, env, a.Str("collection"), a.Bool("redo"))
}

func geocodeSightings(ctx context.Context, env *Env, collection string, redo bool) (any, error) {
	where := "s.geo_precision IS NULL"
	if redo {
		where = "true"
	}
	where += " AND s.geo_source IS DISTINCT FROM 'researcher'" // coordinates typed in with a manual sighting are kept
	var args []any
	if collection != "" {
		args = append(args, collection)
		where += " AND c.name ILIKE $1"
	}
	rs, err := env.Pool.Query(ctx, `SELECT s.id, s.location, s.region, s.country FROM sightings s
		JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id
		WHERE `+where+` ORDER BY s.id`, args...)
	if err != nil {
		return nil, err
	}
	type row struct {
		id                        int
		location, region, country *string
	}
	var rows []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.id, &r.location, &r.region, &r.country); err != nil {
			rs.Close()
			return nil, err
		}
		rows = append(rows, r)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	keys := []string{"rows", "grid", "coordinates", "place", "region", "country", "none", "lookups", "failed"}
	counts := map[string]int{"rows": len(rows)}
	for i, r := range rows {
		if env.Stopped() {
			break
		}
		got, direct := fromText(strp(r.location))
		if !direct {
			got = nil
			for _, g := range geoQueries(r.location, r.region, r.country) {
				var one int
				if err := env.Pool.QueryRow(ctx, "SELECT 1 FROM geocache WHERE query=$1", PyLower(g.q)).Scan(&one); err != nil {
					counts["lookups"]++
				}
				hit, err := lookup(ctx, env, g.q, g.precision, r.country)
				if err != nil {
					return nil, err
				}
				if hit != nil && !inState(hit.label, r.location, r.region, r.country) {
					hit = nil // in another state: try the next, less specific query
				}
				if hit != nil {
					got = hit
					break
				}
			}
		}
		if got != nil {
			_, err = env.Pool.Exec(ctx, `UPDATE sightings SET lat=$2, lon=$3, geo_label=$4, geo_precision=$5, geo_source=$6
				WHERE id=$1`, r.id, got.lat, got.lon, got.label, got.precision, got.source)
			counts[got.precision]++
		} else {
			_, err = env.Pool.Exec(ctx, `UPDATE sightings SET lat=NULL, lon=NULL, geo_label=NULL, geo_precision='none',
				geo_source=NULL WHERE id=$1`, r.id)
			counts["none"]++
		}
		if err != nil {
			return nil, err
		}
		if i%50 == 0 || i == len(rows)-1 {
			env.Sayf("[%d/%d] %d place, %d region, %d country, %d from coordinates, %d not placed · %d lookups", i+1, len(rows),
				counts["place"], counts["region"], counts["country"], counts["grid"]+counts["coordinates"], counts["none"],
				counts["lookups"])
		}
	}
	out := map[string]any{}
	for _, k := range keys {
		out[k] = counts[k]
	}
	for k, v := range counts { // a cached precision outside the usual ones (Python counts it under its own key)
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	return out, nil
}

// recheckCache drops cached matches that look like a street or business found for a plain place name, and
// resets the sightings placed with them or with a bare state name, so the next run redoes them.
func recheckCache(ctx context.Context, env *Env) (int, int, error) {
	rs, err := env.Pool.Query(ctx, "SELECT query, label FROM geocache WHERE lat IS NOT NULL AND category IS NULL")
	if err != nil {
		return 0, 0, err
	}
	var stale []string
	for rs.Next() {
		var q string
		var label *string
		if err := rs.Scan(&q, &label); err != nil {
			rs.Close()
			return 0, 0, err
		}
		first, _, _ := strings.Cut(q, ",")
		if strp(label) != "" && rePOILabel.MatchString(*label) && !reAddressy.MatchString(first) {
			stale = append(stale, q)
		}
	}
	rs.Close()
	if len(stale) > 0 {
		if _, err := env.Pool.Exec(ctx, "DELETE FROM geocache WHERE query = ANY($1::text[])", stale); err != nil {
			return 0, 0, err
		}
	}
	cached := map[string]bool{}
	cr, err := env.Pool.Query(ctx, "SELECT DISTINCT label FROM geocache WHERE lat IS NOT NULL AND label IS NOT NULL")
	if err != nil {
		return 0, 0, err
	}
	for cr.Next() {
		var l string
		if err := cr.Scan(&l); err != nil {
			cr.Close()
			return 0, 0, err
		}
		cached[l] = true
	}
	cr.Close()
	addrLabels := map[string]bool{} // labels of matches that are a business, building or road
	ar, err := env.Pool.Query(ctx, "SELECT DISTINCT label FROM geocache WHERE lat IS NOT NULL AND label IS NOT NULL AND category = ANY($1::text[])",
		setKeys(addressOnly))
	if err != nil {
		return 0, 0, err
	}
	for ar.Next() {
		var l string
		if err := ar.Scan(&l); err != nil {
			ar.Close()
			return 0, 0, err
		}
		addrLabels[l] = true
	}
	ar.Close()
	rs, err = env.Pool.Query(ctx, `SELECT id, location, region, country, geo_label, coalesce(geo_precision, '') FROM sightings
		WHERE geo_source='nominatim' AND geo_label IS NOT NULL`)
	if err != nil {
		return 0, 0, err
	}
	var reset []int
	for rs.Next() {
		var id int
		var loc, region, country *string
		var label, prec string
		if err := rs.Scan(&id, &loc, &region, &country, &label, &prec); err != nil {
			rs.Close()
			return 0, 0, err
		}
		first, _, _ := strings.Cut(label, ",")
		first = PyLower(PyStrip(first))
		l := PyLower(strp(loc))
		switch {
		case !sameCountry(label, country):
			reset = append(reset, id)
		case rePOILabel.MatchString(label) && !reAddressy.MatchString(l):
			reset = append(reset, id)
		case !cached[label]: // its match was dropped from the cache: look it up again
			reset = append(reset, id)
		case addrLabels[label] && !reAddressy.MatchString(strings.SplitN(l, ",", 2)[0]) && !namedIn(label, l): // a business or road for a place name
			reset = append(reset, id)
		case !inState(label, loc, region, country): // placed in a state other than the one the report names
			reset = append(reset, id)
		case usStates[first] && prec == "place", // a bare state name taken for a town
			first == "washington" && strings.Contains(PyLower(label), "district of columbia") && !reDCish.MatchString(l):
			reset = append(reset, id)
		}
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return 0, 0, err
	}
	if len(reset) > 0 {
		if _, err := env.Pool.Exec(ctx, `UPDATE sightings SET lat=NULL, lon=NULL, geo_label=NULL, geo_precision=NULL,
			geo_source=NULL WHERE id = ANY($1::int[])`, reset); err != nil {
			return 0, 0, err
		}
		if _, err := env.Pool.Exec(ctx, "DELETE FROM sky_checks WHERE sighting_id = ANY($1::int[])", reset); err != nil {
			return 0, 0, err
		}
	}
	return len(stale), len(reset), nil
}

// usState is region as a US state name ("Washington", "State of Washington", "Washington State"), or "".
func usState(region string) string {
	r := PyLower(PyStrip(region))
	r = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(r, "state of "), " state"))
	if !usStates[r] {
		return ""
	}
	words := strings.Fields(r)
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

func countryAliasOf(c string) string {
	k := strings.TrimRight(PyLower(PyStrip(c)), ".")
	if a, ok := countryAliases[k]; ok {
		return a
	}
	return k
}

// inState: a US report that names its state (as its region, or as a part of its place: "Boise, Idaho") is placed
// only in that state. Without it any US match passed, so a fragment of the place ("2020 Boyd St", "house
// driveway", "baseball stadium") could land in another state. Reports outside the US, or naming no state, pass.
func inState(label string, location, region, country *string) bool {
	if c := countryAliasOf(strp(country)); c != "" && c != "united states" {
		return true
	}
	l := PyLower(label)
	if !strings.Contains(l, "united states") || l == "united states" {
		return true // sameCountry has the final word on the country
	}
	var want []string
	if st := usState(strp(region)); st != "" {
		want = append(want, PyLower(st))
	} else {
		for _, seg := range strings.Split(strp(location), ",") {
			seg, _, _ = strings.Cut(seg, "(")
			if st := usState(seg); st != "" {
				want = append(want, PyLower(st))
			}
		}
	}
	if len(want) == 0 {
		return true
	}
	parts := strings.Split(l, ",")
	for _, w := range want {
		for _, p := range parts {
			if strings.TrimSpace(p) == w {
				return true
			}
		}
	}
	return false
}

func setKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// refreshKinds looks up again, at most limit at a time, the cached matches saved before the kind of place was
// recorded (category NULL), so acceptable() can turn down a business or a road found for a place name. A query
// that no longer finds anything keeps its old match, marked with an empty kind so it isn't asked again.
func refreshKinds(ctx context.Context, env *Env, limit int) (int, error) {
	rs, err := env.Pool.Query(ctx, `SELECT query FROM geocache WHERE lat IS NOT NULL AND category IS NULL
		AND source = 'nominatim' ORDER BY query LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	var qs []string
	for rs.Next() {
		var q string
		if err := rs.Scan(&q); err != nil {
			rs.Close()
			return 0, err
		}
		qs = append(qs, q)
	}
	rs.Close()
	done := 0
	for i, q := range qs {
		if env.Stopped() {
			break
		}
		res, empty, err := nominatim(env, q)
		if err != nil {
			return done, err
		}
		if res == nil {
			continue // network or server trouble: next run
		}
		cat := ""
		if !empty {
			if res.Category != nil && *res.Category != "" {
				cat = *res.Category
			} else if res.Class != nil {
				cat = *res.Class
			}
		}
		if empty {
			_, err = env.Pool.Exec(ctx, "UPDATE geocache SET category='' WHERE query=$1", q)
		} else {
			// A different match than before: the old one is stale. Delete it; the sightings placed with it are
			// redone below (their label is no longer in the cache) and look the query up afresh.
			_, err = env.Pool.Exec(ctx, `WITH u AS (UPDATE geocache SET category=$2 WHERE query=$1 AND label=$3 RETURNING 1)
				DELETE FROM geocache WHERE query=$1 AND NOT EXISTS (SELECT 1 FROM u)`, q, cat, Trunc(strp(res.DisplayName), 300))
		}
		if err != nil {
			return done, err
		}
		done++
		if i%100 == 99 {
			env.Sayf("recheck: %d/%d older matches looked up again", i+1, len(qs))
		}
	}
	return done, nil
}

var reGeoNameWord = regexp.MustCompile(`\pL{3,}`)

// namedIn: the match's own name (its label's first part) is spelled out in the report's place text, word for
// word, and is more than one word: "Rendlesham Forest" or "Adler Planetarium" are the places meant, though
// OpenStreetMap files them as a park and an amenity; "Sixty Café" for "sixty-five miles from Rome" is not.
func namedIn(label, place string) bool {
	name, _, _ := strings.Cut(PyLower(label), ",")
	have := map[string]bool{}
	for _, w := range reGeoNameWord.FindAllString(PyLower(place), -1) {
		have[w] = true
	}
	n := 0
	for _, w := range reGeoNameWord.FindAllString(name, -1) {
		if w == "the" || w == "and" {
			continue
		}
		if !have[w] {
			return false
		}
		n++
	}
	return n >= 2
}
