package clijobs

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// The context checks of dixie/skycontext.py: fireballs (NASA/JPL CNEOS), weather balloons (NOAA IGRA v2 station
// list and the synoptic schedule), the weather (NOAA ISD-Lite), added to each sky check. Same sources, windows,
// statuses and cached files (~/.cache/dixie/sky) as Python.

var (
	contextUA     = map[string]string{"User-Agent": "dixie-research-tool/1.0 (UAP literature research; non-commercial)"}
	cneosURL      = "https://ssd-api.jpl.nasa.gov/fireball.api?req-loc=true&req-alt=true"
	igraListURL   = "https://www.ncei.noaa.gov/pub/data/igra/igra2-station-list.txt"
	isdHistoryURL = "https://www.ncei.noaa.gov/pub/data/noaa/isd-history.csv"
	isdLiteURL    = "https://noaa-isd-pds.s3.amazonaws.com/isd-lite/data/%d/%s-%s-%d.gz"
	isdPause      = 200 * time.Millisecond
)

var contextChecks = []string{"fireball", "balloon", "weather"}

func contextKnown(x string) bool {
	for _, c := range contextChecks {
		if c == x {
			return true
		}
	}
	return false
}

var (
	fireballStart = time.Date(1988, 4, 15, 0, 0, 0, 0, time.UTC)
	cloudyCodes   = map[int]bool{7: true, 8: true, 15: true, 16: true, 17: true, 18: true, 19: true}
	obscuredCodes = map[int]bool{9: true, 10: true}
	coverText     = map[int]string{0: "clear", 1: "1 okta", 2: "2 oktas", 3: "3 oktas", 4: "4 oktas", 5: "5 oktas",
		6: "6 oktas", 7: "7 oktas (broken)", 8: "overcast", 9: "sky obscured", 10: "partly obscured",
		11: "thin scattered", 12: "scattered", 13: "dark scattered", 14: "thin broken", 15: "broken",
		16: "dark broken", 17: "thin overcast", 18: "overcast", 19: "dark overcast"}
)

const (
	fireballMinutes                = 60
	fireballContextKM, fireballCtH = 1500, 24
	balloonKM                      = 200
	balloonBefore, balloonAfter    = 1.0, 2.0
	weatherKM, weatherMaxMin       = 100, 120
	fogSpreadC                     = 1.0
	contextVersion                 = 1
)

// cachedFile is skycontext._cached: the file, downloaded again when older than maxAge.
func cachedFile(name, url string, maxAge time.Duration) (string, error) {
	p := filepath.Join(skyDir(), name)
	st, err := os.Stat(p)
	if err != nil || time.Since(st.ModTime()) > maxAge {
		ok, err := fetchToFile(url, p, contextUA, 120*time.Second)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", &PyError{"FileNotFoundError", url}
		}
	}
	return p, nil
}

func clockTime(basis string) bool {
	return basis != "" && !strings.Contains(basis, "date only") && !strings.HasPrefix(basis, "approximate") &&
		!strings.Contains(basis, "no sunrise or sunset")
}

// ------------------------------------------------------------------ fireballs

type fireball struct {
	utc                 time.Time
	lat, lon            float64
	alt, energy, impact *float64
}

var (
	fbMu   sync.Mutex
	fbList []fireball
	fbOK   bool
)

func fireballs() ([]fireball, error) {
	fbMu.Lock()
	defer fbMu.Unlock()
	if fbOK {
		return fbList, nil
	}
	p, err := cachedFile("cneos-fireballs.json", cneosURL, 7*24*time.Hour)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Fields []string    `json:"fields"`
		Data   [][]*string `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, &PyError{"JSONDecodeError", err.Error()}
	}
	idx := map[string]int{}
	for i, f := range doc.Fields {
		idx[f] = i
	}
	out := []fireball{}
	for _, row := range doc.Data {
		g := func(k string) *string {
			if i, ok := idx[k]; ok && i < len(row) {
				return row[i]
			}
			return nil
		}
		opt := func(k string) (*float64, error) {
			v := g(k)
			if v == nil || *v == "" {
				return nil, nil
			}
			f, ok := pyFloat(*v)
			if !ok {
				return nil, &PyError{"ValueError", fmt.Sprintf("could not convert string to float: %s", PyRepr(*v))}
			}
			return &f, nil
		}
		if g("lat") == nil || g("lon") == nil {
			continue
		}
		lat, _ := pyFloat(*g("lat"))
		lon, _ := pyFloat(*g("lon"))
		if d := g("lat-dir"); d == nil || *d != "N" {
			lat = -lat
		}
		if d := g("lon-dir"); d == nil || *d != "E" {
			lon = -lon
		}
		ds := ""
		if d := g("date"); d != nil {
			ds = *d
		}
		when, err := time.Parse("2006-01-02 15:04:05", ds)
		if err != nil {
			return nil, &PyError{"ValueError", fmt.Sprintf("time data %s does not match format '%%Y-%%m-%%d %%H:%%M:%%S'", PyRepr(ds))}
		}
		f := fireball{utc: when, lat: lat, lon: lon}
		if f.alt, err = opt("alt"); err != nil {
			return nil, err
		}
		if f.energy, err = opt("energy"); err != nil {
			return nil, err
		}
		if f.impact, err = opt("impact-e"); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].utc.Before(out[j].utc) })
	fbList, fbOK = out, true
	return out, nil
}

func horizonKM(alt *float64) float64 {
	h := 30.0
	if alt != nil && *alt > 0 {
		h = *alt
	}
	return math.Sqrt(2 * 6371 * h)
}

func optFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return PyFloat(*p)
}

func fireballCheck(utc time.Time, lat, lon float64, clock bool) map[string]any {
	out := map[string]any{"source": "NASA/JPL CNEOS fireball database",
		"window":  fmt.Sprintf("±%d min, within the fireball's horizon distance", fireballMinutes),
		"covered": !utc.Before(fireballStart)}
	if utc.Before(fireballStart) {
		out["status"] = "not covered (database starts 1988-04-15)"
		return out
	}
	fb, err := fireballs()
	if err != nil {
		out["status"] = "not checked: " + errType(err)
		return out
	}
	lo := sort.Search(len(fb), func(i int) bool { return !fb[i].utc.Before(utc.Add(-fireballCtH * time.Hour)) })
	hi := sort.Search(len(fb), func(i int) bool { return fb[i].utc.After(utc.Add(fireballCtH * time.Hour)) })
	type nr struct {
		m       map[string]any
		minutes int
		km, hz  int
	}
	var near []nr
	for _, f := range fb[lo:max(lo, hi)] {
		km := haversineKM(lat, lon, f.lat, f.lon)
		if km <= fireballContextKM {
			mins := pyRoundInt(totalSeconds(utc.Sub(f.utc)) / 60)
			hz := pyRoundInt(horizonKM(f.alt))
			near = append(near, nr{map[string]any{"utc": f.utc.Format("2006-01-02T15:04-07:00"), "km": pyRoundInt(km),
				"minutes": mins, "alt_km": optFloat(f.alt), "horizon_km": hz, "energy_1e10J": optFloat(f.energy),
				"impact_kt": optFloat(f.impact)}, mins, pyRoundInt(km), hz})
		}
	}
	sort.SliceStable(near, func(i, j int) bool { return absInt(near[i].minutes) < absInt(near[j].minutes) })
	list := []any{}
	match := false
	for _, x := range near {
		list = append(list, x.m)
		if absInt(x.minutes) <= fireballMinutes && x.km <= x.hz {
			match = true
		}
	}
	out["near"] = list
	if !clock {
		out["status"] = "no clock time"
		out["match"] = nil
	} else {
		out["status"] = "checked"
		out["match"] = match
	}
	return out
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// errType is type(exc).__name__.
func errType(err error) string {
	if pe, ok := err.(*PyError); ok {
		return pe.Type
	}
	if os.IsNotExist(err) {
		return "FileNotFoundError"
	}
	return "Exception"
}

// ------------------------------------------------------------------ radiosondes

type igraStation struct {
	id, name    string
	lat, lon    float64
	first, last int
	perDay      float64
}

var (
	igraMu   sync.Mutex
	igraList []igraStation
	igraOK   bool
)

// pySlice is s[a:b] on a str (code points).
func strSlice(rs []rune, a, b int) string {
	if a > len(rs) {
		a = len(rs)
	}
	if b > len(rs) {
		b = len(rs)
	}
	return string(rs[a:b])
}

func igraStations() ([]igraStation, error) {
	igraMu.Lock()
	defer igraMu.Unlock()
	if igraOK {
		return igraList, nil
	}
	p, err := cachedFile("igra2-station-list.txt", igraListURL, 30*24*time.Hour)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var out []igraStation
	for _, line := range pySplitLines(strings.ToValidUTF8(string(raw), "�")) {
		rs := []rune(line)
		if len(rs) < 88 {
			continue
		}
		first, ok1 := pyInt(strSlice(rs, 72, 76))
		last, ok2 := pyInt(strSlice(rs, 77, 81))
		nobs, ok3 := pyInt(strSlice(rs, 82, 88))
		lat, ok4 := pyFloat(strSlice(rs, 12, 20))
		lon, ok5 := pyFloat(strSlice(rs, 21, 30))
		if !(ok1 && ok2 && ok3 && ok4 && ok5) {
			continue
		}
		out = append(out, igraStation{id: strSlice(rs, 0, 11), lat: lat, lon: lon, name: PyStrip(strSlice(rs, 41, 71)),
			first: first, last: last, perDay: float64(nobs) / (float64(max(1, last-first+1)) * 365.25)})
	}
	var keep []igraStation
	for _, s := range out {
		if math.Abs(s.lat) <= 90 && math.Abs(s.lon) <= 180 && !(s.lat == 0 && s.lon == 0) {
			keep = append(keep, s)
		}
	}
	igraList, igraOK = keep, true
	return keep, nil
}

// pySplitLines is str.splitlines() for the line breaks these files use.
func pySplitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func nominalHours(perDay float64) []int {
	if perDay >= 3.0 {
		return []int{0, 6, 12, 18}
	}
	if perDay >= 1.5 {
		return []int{0, 12}
	}
	return nil
}

func balloonCheck(utc time.Time, lat, lon float64, clock bool) map[string]any {
	out := map[string]any{"source": "NOAA IGRA v2 station list; WMO synoptic schedule (scheduled, not confirmed launches)",
		"window": fmt.Sprintf("within %d km, %s h before to %s h after a nominal 00/12 UTC sounding", balloonKM,
			pyG(balloonBefore), pyG(balloonAfter))}
	st, err := igraStations()
	if err != nil {
		out["status"] = "not checked: " + errType(err)
		return out
	}
	type nst struct {
		id, name string
		km       int
		perDay   float64
	}
	var near []nst
	for _, s := range st {
		if !(s.first <= utc.Year() && utc.Year() <= s.last) || math.Abs(s.lat-lat) > 2.5 {
			continue
		}
		km := haversineKM(lat, lon, s.lat, s.lon)
		if km <= balloonKM {
			near = append(near, nst{s.id, s.name, pyRoundInt(km), pyRound(s.perDay, 1)})
		}
	}
	sort.SliceStable(near, func(i, j int) bool { return near[i].km < near[j].km })
	stations := []any{}
	for i, s := range near {
		if i == 5 {
			break
		}
		stations = append(stations, map[string]any{"id": s.id, "name": s.name, "km": s.km, "per_day": PyFloat(s.perDay)})
	}
	out["stations"] = stations
	if !clock {
		out["status"], out["match"] = "no clock time", nil
		return out
	}
	if utc.Year() < 1957 {
		out["status"], out["match"] = "launch hours unknown before 1957", nil
		return out
	}
	var best map[string]any
	bestKM := 0
	ud := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
	timed := false
	for _, s := range near {
		hours := nominalHours(s.perDay)
		if hours == nil {
			continue
		}
		timed = true
		for _, day := range []time.Time{ud.AddDate(0, 0, -1), ud, ud.AddDate(0, 0, 1)} {
			for _, h := range hours {
				nom := day.Add(time.Duration(h) * time.Hour)
				d := totalSeconds(utc.Sub(nom)) / 3600
				if -balloonBefore <= d && d <= balloonAfter && (best == nil || s.km < bestKM) {
					best = map[string]any{"id": s.id, "name": s.name, "km": s.km, "per_day": PyFloat(s.perDay),
						"nominal_utc": nom.Format("2006-01-02T15:04-07:00"), "hours_after": PyFloat(pyRound(d, 1))}
					bestKM = s.km
				}
			}
		}
	}
	switch {
	case timed:
		out["status"] = "checked"
	case len(near) == 0:
		out["status"] = "no station within range"
	default:
		out["status"] = "launch hours unknown"
	}
	if timed {
		out["match"] = best != nil
	} else {
		out["match"] = nil
	}
	if best != nil {
		out["launch"] = best
	}
	return out
}

// pyG is format(x, "g") for the window text.
func pyG(x float64) string { return fmt.Sprintf("%g", x) }

// ------------------------------------------------------------------ weather

type isdStation struct {
	usaf, wban, name string
	lat, lon         float64
	begin, end       string
}

var (
	isdMu   sync.Mutex
	isdList []isdStation
	isdOK   bool
)

func isdStations() ([]isdStation, error) {
	isdMu.Lock()
	defer isdMu.Unlock()
	if isdOK {
		return isdList, nil
	}
	p, err := cachedFile("isd-history.csv", isdHistoryURL, 30*24*time.Hour)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	r := csv.NewReader(strings.NewReader(strings.ToValidUTF8(string(raw), "�")))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	recs, err := r.ReadAll()
	if err != nil {
		return nil, &PyError{"Error", err.Error()}
	}
	if len(recs) == 0 {
		isdOK = true
		return nil, nil
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[h] = i
	}
	get := func(rec []string, k string) (string, bool) {
		i, ok := col[k]
		if !ok || i >= len(rec) {
			return "", false
		}
		return rec[i], true
	}
	var out []isdStation
	for _, rec := range recs[1:] {
		if len(rec) == 0 || (len(rec) == 1 && rec[0] == "") {
			continue
		}
		las, ok1 := get(rec, "LAT")
		los, ok2 := get(rec, "LON")
		lat, ok3 := pyFloat(las)
		lon, ok4 := pyFloat(los)
		if !(ok1 && ok2 && ok3 && ok4) || (lat == 0 && lon == 0) {
			continue
		}
		u, _ := get(rec, "USAF")
		w, _ := get(rec, "WBAN")
		n, _ := get(rec, "STATION NAME")
		b, _ := get(rec, "BEGIN")
		e, _ := get(rec, "END")
		out = append(out, isdStation{usaf: u, wban: w, name: PyStrip(n), lat: lat, lon: lon, begin: b, end: e})
	}
	isdList, isdOK = out, true
	return out, nil
}

type isdObs struct {
	when                    time.Time
	temp, dew, p1, p6, wind *float64
	cover                   *int
}

// isdYear is skycontext.isd_year: the station-year's observations (nil when NOAA has no file).
func isdYear(usaf, wban string, year int) ([]isdObs, error) {
	d := filepath.Join(skyDir(), "isd-lite")
	os.MkdirAll(d, 0o755)
	f := filepath.Join(d, fmt.Sprintf("%s-%s-%d.gz", usaf, wban, year))
	miss := strings.TrimSuffix(f, ".gz") + ".missing"
	if _, err := os.Stat(miss); err == nil {
		return nil, nil
	}
	if _, err := os.Stat(f); err != nil {
		ok, err := fetchToFile(fmt.Sprintf(isdLiteURL, year, usaf, wban, year), f, contextUA, 60*time.Second)
		time.Sleep(isdPause)
		if err != nil {
			return nil, err
		}
		if !ok {
			os.WriteFile(miss, nil, 0o644)
			return nil, nil
		}
	}
	raw, err := os.ReadFile(f)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, &PyError{"BadGzipFile", err.Error()}
	}
	body, err := io.ReadAll(zr)
	if err != nil {
		return nil, &PyError{"EOFError", err.Error()}
	}
	var rows []isdObs
	sc := bufio.NewScanner(bytes.NewReader([]byte(strings.ToValidUTF8(string(body), "�"))))
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		p := PyFields(sc.Text())
		if len(p) < 12 {
			continue
		}
		var v [12]int
		ok := true
		for i := 0; i < 12; i++ {
			n, good := pyInt(p[i])
			if !good {
				ok = false
				break
			}
			v[i] = n
		}
		if !ok {
			continue
		}
		if v[1] < 1 || v[1] > 12 || v[2] < 1 || v[2] > daysIn(v[0], v[1]) || v[3] < 0 || v[3] > 23 || v[0] < 1 {
			return nil, &PyError{"ValueError", "observation date out of range"}
		}
		m := func(x int) *float64 {
			if x == -9999 {
				return nil
			}
			f := float64(x) / 10
			return &f
		}
		o := isdObs{when: time.Date(v[0], time.Month(v[1]), v[2], v[3], 0, 0, 0, time.UTC), temp: m(v[4]),
			dew: m(v[5]), p1: m(v[10]), p6: m(v[11]), wind: m(v[8])}
		if v[9] != -9999 {
			c := v[9]
			o.cover = &c
		}
		rows = append(rows, o)
	}
	return rows, nil
}

func weatherCheck(utc time.Time, lat, lon float64, clock bool) map[string]any {
	out := map[string]any{"source": "NOAA ISD-Lite hourly surface observations",
		"window": fmt.Sprintf("nearest station within %d km, observation within %d min", weatherKM, weatherMaxMin)}
	if !clock {
		out["status"] = "no clock time"
		return out
	}
	st, err := isdStations()
	if err != nil {
		out["status"] = "not checked: " + errType(err)
		return out
	}
	ymd := utc.Format("20060102")
	type cand struct {
		km float64
		s  isdStation
	}
	var cands []cand
	for _, s := range st {
		if math.Abs(s.lat-lat) > 1.0 || !(s.begin <= ymd && ymd <= s.end) {
			continue
		}
		if km := haversineKM(lat, lon, s.lat, s.lon); km <= weatherKM {
			cands = append(cands, cand{km, s})
		}
	}
	if len(cands) == 0 {
		out["status"] = "no station within range"
		return out
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].km < cands[j].km })
	top := cands[:min(3, len(cands))]
	errors := 0
	for _, c := range top {
		rows, err := isdYear(c.s.usaf, c.s.wban, utc.Year())
		if err != nil {
			errors++
			continue
		}
		if len(rows) == 0 {
			continue
		}
		i := sort.Search(len(rows), func(k int) bool { return !rows[k].when.Before(utc) })
		var best *isdObs
		for _, j := range []int{i - 1, i} {
			if j >= 0 && j < len(rows) {
				if best == nil || math.Abs(totalSeconds(rows[j].when.Sub(utc))) < math.Abs(totalSeconds(best.when.Sub(utc))) {
					best = &rows[j]
				}
			}
		}
		if best == nil || math.Abs(totalSeconds(best.when.Sub(utc))) > weatherMaxMin*60 {
			continue
		}
		out["status"] = "checked"
		out["station"] = fmt.Sprintf("%s (%s-%s)", c.s.name, c.s.usaf, c.s.wban)
		out["km"] = pyRoundInt(c.km)
		out["obs_utc"] = best.when.Format("2006-01-02T15:04-07:00")
		out["minutes"] = pyRoundInt(totalSeconds(utc.Sub(best.when)) / 60)
		out["temp_c"], out["dewpoint_c"] = optFloat(best.temp), optFloat(best.dew)
		if best.cover != nil {
			out["cover_code"] = *best.cover
			if t, ok := coverText[*best.cover]; ok {
				out["cover"] = t
			} else {
				out["cover"] = nil
			}
			out["cloudy"] = cloudyCodes[*best.cover]
			out["obscured"] = obscuredCodes[*best.cover]
		} else {
			out["cover_code"], out["cover"], out["cloudy"], out["obscured"] = nil, nil, nil, nil
		}
		out["precip_1h_mm"], out["precip_6h_mm"], out["wind_ms"] = optFloat(best.p1), optFloat(best.p6), optFloat(best.wind)
		if best.temp == nil || best.dew == nil {
			out["fog_likely"] = nil
		} else {
			out["fog_likely"] = (*best.temp - *best.dew) <= fogSpreadC
		}
		if best.p1 == nil && best.p6 == nil {
			out["precip"] = nil
		} else {
			v := func(p *float64) float64 {
				if p == nil {
					return 0
				}
				return *p
			}
			out["precip"] = v(best.p1) != 0 || v(best.p6) != 0
		}
		return out
	}
	if errors > 0 && errors == len(top) {
		out["status"] = "not checked: download failed"
		return out
	}
	out["status"] = "no observation near that time"
	return out
}

// ------------------------------------------------------------------ run

func skyContext(utc time.Time, lat, lon float64, basis string, only []string) map[string]any {
	clock := clockTime(basis)
	out := map[string]any{}
	has := func(k string) bool {
		for _, o := range only {
			if o == k {
				return true
			}
		}
		return false
	}
	if has("fireball") {
		out["fireballs"] = fireballCheck(utc, lat, lon, clock)
	}
	if has("balloon") {
		out["radiosondes"] = balloonCheck(utc, lat, lon, clock)
	}
	if has("weather") {
		out["weather"] = weatherCheck(utc, lat, lon, clock)
	}
	out["context_version"] = contextVersion
	return out
}

// pyTitle is str.title(): a cased letter is upper (title) case after an uncased character, lower case after a
// cased one.
func pyTitle(s string) string {
	var b strings.Builder
	prevCased := false
	for _, r := range s {
		if prevCased {
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(unicode.ToTitle(r))
		}
		prevCased = unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r)
	}
	return b.String()
}

// summarizeContext is skycontext.summarize: extra sentences for the summary.
func summarizeContext(d map[string]any) (string, error) {
	var parts []string
	f := dictOf(d["fireballs"])
	if pyTruthy(f["match"]) {
		var x map[string]any
		for _, n := range listOf(f["near"]) {
			if m := dictOf(n); math.Abs(num(m["minutes"])) <= fireballMinutes {
				x = m
				break
			}
		}
		if x == nil {
			return "", &PyError{"StopIteration", ""}
		}
		dir := "after"
		if num(x["minutes"]) >= 0 {
			dir = "before"
		}
		parts = append(parts, fmt.Sprintf("fireball (CNEOS) %s km away, %s min %s", pyStrVal(x["km"]),
			pyStrVal(absAny(x["minutes"])), dir))
	}
	b := dictOf(d["radiosondes"])
	if pyTruthy(b["match"]) {
		L := dictOf(b["launch"])
		nom := []rune(pyStrVal(L["nominal_utc"]))
		parts = append(parts, fmt.Sprintf("scheduled weather-balloon launch at %s (%s km), %s UTC",
			pyTitle(pyStrVal(L["name"])), pyStrVal(L["km"]), strSlice(nom, 11, 16)))
	}
	w := dictOf(d["weather"])
	if w["status"] == "checked" {
		var bits []string
		if pyTruthy(w["cover"]) {
			bits = append(bits, pyStrVal(w["cover"]))
		}
		if pyTruthy(w["fog_likely"]) {
			bits = append(bits, "fog or mist likely")
		}
		if pyTruthy(w["precip"]) {
			bits = append(bits, "precipitation")
		}
		if len(bits) > 0 {
			name, _, _ := strings.Cut(pyStrVal(w["station"]), " (")
			parts = append(parts, fmt.Sprintf("weather at %s (%s km): %s", pyTitle(name), pyStrVal(w["km"]),
				strings.Join(bits, ", ")))
		}
	}
	return strings.Join(parts, ". "), nil
}

func absAny(v any) any {
	switch x := v.(type) {
	case int:
		return absInt(x)
	case int64:
		if x < 0 {
			return -x
		}
		return x
	case PyFloat:
		return PyFloat(math.Abs(float64(x)))
	}
	return v
}

// ordered tallies, printed in the order first seen (Python dicts)
type tally struct {
	keys []string
	vals map[string]int
}

func (t *tally) add(k string, n int) {
	if t.vals == nil {
		t.vals = map[string]int{}
	}
	if _, ok := t.vals[k]; !ok {
		t.keys = append(t.keys, k)
	}
	t.vals[k] += n
}

type tallies struct {
	keys []string
	vals map[string]*tally
}

func (t *tallies) get(k string) *tally {
	if t.vals == nil {
		t.vals = map[string]*tally{}
	}
	if _, ok := t.vals[k]; !ok {
		t.keys = append(t.keys, k)
		t.vals[k] = &tally{}
	}
	return t.vals[k]
}

func (t *tallies) asMap() map[string]any {
	out := map[string]any{}
	for _, k := range t.keys {
		m := map[string]any{}
		for _, s := range t.vals[k].keys {
			m[s] = t.vals[k].vals[s]
		}
		out[k] = m
	}
	return out
}

var contextKeys = map[string]string{"fireball": "fireballs", "balloon": "radiosondes", "weather": "weather"}

// runContext is skycontext.run_context.
func runContext(ctx context.Context, env *Env, only []string, redo bool, collection *string) (map[string]any, *tallies, error) {
	where := []string{"k.utc IS NOT NULL", "s.lat IS NOT NULL"}
	if !redo {
		var missing []string
		for _, o := range only {
			missing = append(missing, fmt.Sprintf("NOT (k.data ? '%s')", contextKeys[o]))
		}
		where = append(where, "NOT (k.data ? 'context_version') OR "+strings.Join(missing, " OR "))
	}
	var args []any
	if collection != nil {
		args = append(args, *collection)
		where = append(where, fmt.Sprintf("c.name ILIKE $%d", len(args)))
	}
	for i, w := range where {
		where[i] = "(" + w + ")"
	}
	rs, err := env.Pool.Query(ctx, "SELECT k.sighting_id, k.utc, k.time_basis, k.data::text, s.lat, s.lon FROM sky_checks k "+
		"JOIN sightings s ON s.id=k.sighting_id JOIN documents d ON d.id=s.document_id "+
		"LEFT JOIN collections c ON c.id=d.collection_id "+
		"WHERE "+strings.Join(where, " AND ")+" ORDER BY k.sighting_id", args...)
	if err != nil {
		return nil, nil, err
	}
	type crow struct {
		id       int64
		utc      time.Time
		basis    string
		data     string
		lat, lon float32
	}
	var rows []crow
	for rs.Next() {
		var r crow
		if err := rs.Scan(&r.id, &r.utc, &r.basis, &r.data, &r.lat, &r.lon); err != nil {
			rs.Close()
			return nil, nil, err
		}
		rows = append(rows, r)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, nil, err
	}
	done := 0
	counts := &tallies{}
	for i, r := range rows {
		if env.Stopped() {
			break
		}
		data, err := decodePyJSON([]byte(r.data))
		if err != nil {
			return nil, nil, err
		}
		c := skyContext(r.utc.UTC(), float64(r.lat), float64(r.lon), r.basis, only)
		for k, v := range c {
			data[k] = v
		}
		extra, err := summarizeContext(data)
		if err != nil {
			return nil, nil, err
		}
		base := ""
		if _, ok := data["light"]; ok {
			if base, err = summarizeSky(data); err != nil {
				return nil, nil, err
			}
		}
		summary := base
		if extra != "" {
			summary += " " + extra + "."
		}
		js, err := json.Marshal(data)
		if err != nil {
			return nil, nil, err
		}
		if _, err := env.Pool.Exec(ctx, "UPDATE sky_checks SET data=$2::jsonb, summary=$3 WHERE sighting_id=$1",
			r.id, string(js), summary); err != nil {
			return nil, nil, err
		}
		for _, key := range []string{"fireballs", "radiosondes", "weather"} {
			v, ok := c[key]
			if !ok {
				continue
			}
			m := dictOf(v)
			t := counts.get(key)
			st := "?"
			if s, ok := m["status"].(string); ok {
				st = s
			}
			st, _, _ = strings.Cut(st, ":")
			t.add(st, 1)
			if pyTruthy(m["match"]) {
				t.add("match", 1)
			}
			for _, flag := range []string{"cloudy", "obscured", "fog_likely", "precip"} {
				if pyTruthy(m[flag]) {
					t.add(flag, 1)
				}
			}
		}
		done++
		if i%100 == 0 || i == len(rows)-1 {
			env.Sayf("[%d/%d] context checks done", i+1, len(rows))
		}
	}
	return map[string]any{"rows": len(rows), "done": done, "counts": counts.asMap()}, counts, nil
}
