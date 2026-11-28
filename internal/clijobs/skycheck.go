package clijobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // zone rules on systems without a tz database (Windows); /usr/share/zoneinfo wins where present

	"dixie/internal/sky"
)

// dixie skycheck (dixie/skycheck.py, dixie/skycontext.py): what was in the sky at each dated, geocoded sighting
// (Sun, Moon, bright planets and stars, meteor showers, rocket launches; internal/sky computes the positions as
// skyfield does), then the context checks (fireballs, weather balloons, weather), with the same rows in
// sky_checks, the same printed lines and the same result. The data files are the ones Python uses, in
// ~/.cache/dixie/sky; a missing one is downloaded from the same source.

func init() {
	register(&Command{
		Name: "skycheck",
		Opts: []Opt{Str("--collection", nil).S("-c"), Bool("--redo"), Str("--only", nil)},
		Run:  runSkycheck,
	})
}

var (
	gcatURL      = "https://planet4589.org/space/gcat/tsv/derived/launchlog.tsv"
	gcatSitesURL = "https://planet4589.org/space/gcat/tsv/tables/sites.tsv"
	// skyDataDir is skycheck.data_dir(): shared by every profile
	skyDataDir = func() string {
		h, _ := os.UserHomeDir()
		return filepath.Join(h, ".cache", "dixie", "sky")
	}
)

func skyDir() string {
	d := skyDataDir()
	os.MkdirAll(d, 0o755)
	return d
}

// the sky data, loaded once per process like skycheck._sky() (lru_cache: a failure is retried next time)
var (
	skyMu  sync.Mutex
	skyEph *sky.Sky
	skyTZ  *sky.TZFinder
)

func skyData() (*sky.Sky, error) {
	skyMu.Lock()
	defer skyMu.Unlock()
	if skyEph == nil {
		s, err := sky.Load(context.Background(), skyDir())
		if err != nil {
			return nil, err
		}
		skyEph = s
	}
	return skyEph, nil
}

func tzFinder() (*sky.TZFinder, error) {
	skyMu.Lock()
	defer skyMu.Unlock()
	if skyTZ == nil {
		f, err := sky.LoadTZ(context.Background(), skyDir())
		if err != nil {
			return nil, err
		}
		skyTZ = f
	}
	return skyTZ, nil
}

var skyPlanets = [][2]string{{"Venus", "venus"}, {"Jupiter", "jupiter barycenter"}, {"Mars", "mars"},
	{"Saturn", "saturn barycenter"}, {"Mercury", "mercury"}}

var skyStars = []struct {
	name         string
	ra, dec, mag float64
}{{"Sirius", 6.7525, -16.7161, -1.46}, {"Canopus", 6.3992, -52.6957, -0.74}, {"Arcturus", 14.2610, 19.1824, -0.05},
	{"Alpha Centauri", 14.6600, -60.8340, -0.27}, {"Vega", 18.6156, 38.7837, 0.03}, {"Capella", 5.2782, 45.9980, 0.08}}

type shower struct {
	name             string
	start, peak, end string
	zhr              int
}

var showers = []shower{{"Quadrantids", "12-28", "01-03", "01-12", 110}, {"Lyrids", "04-14", "04-22", "04-30", 18},
	{"Eta Aquariids", "04-19", "05-06", "05-28", 50}, {"Southern Delta Aquariids", "07-12", "07-30", "08-23", 25},
	{"Alpha Capricornids (bright fireballs)", "07-03", "07-30", "08-15", 5},
	{"Perseids", "07-17", "08-12", "08-24", 100}, {"Draconids", "10-06", "10-08", "10-10", 10},
	{"Southern Taurids (fireballs)", "09-10", "10-10", "11-20", 5}, {"Orionids", "10-02", "10-21", "11-07", 20},
	{"Northern Taurids (fireballs)", "10-20", "11-12", "12-10", 5}, {"Leonids", "11-06", "11-17", "11-30", 15},
	{"Geminids", "12-04", "12-14", "12-20", 150}, {"Ursids", "12-17", "12-22", "12-26", 10}}

var skyZones = []struct {
	name string
	off  int
}{{"Z", 0}, {"ZULU", 0}, {"UTC", 0}, {"GMT", 0}, {"UT", 0}, {"EST", -5}, {"EDT", -4}, {"CST", -6}, {"CDT", -5},
	{"MST", -7}, {"MDT", -6}, {"PST", -8}, {"PDT", -7}, {"AKST", -9}, {"HST", -10}, {"BST", 1}, {"CET", 1},
	{"CEST", 2}}

var skyZoneRes = func() []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(skyZones))
	for i, z := range skyZones {
		out[i] = pyre(`\b` + z.name + `\b`)
	}
	return out
}()

type approx struct {
	re    *regexp.Regexp
	hours float64
	label string // "dawn"/"dusk" for the sun events
}

var skyApprox = []approx{{pyre(`\bdawn|daybreak|sunrise|first light\b`), 0, "dawn"},
	{pyre(`\bdusk|sunset|twilight\b`), 0, "dusk"}, {pyre(`\bmidnight\b`), 0.0, ""},
	{pyre(`\bnoon|midday|lunch`), 12.5, ""}, {pyre(`\bearly morning\b`), 6.0, ""},
	{pyre(`\blate afternoon\b`), 17.0, ""}, {pyre(`\bafternoon\b`), 15.0, ""}, {pyre(`\bmorning\b`), 9.0, ""},
	{pyre(`\bevening\b`), 20.5, ""}, {pyre(`\blate night|small hours\b`), 2.0, ""},
	{pyre(`\bnight|nighttime|after dark\b`), 22.0, ""}, {pyre(`\bdaytime|daylight|day\b`), 13.0, ""}}

var compassPoints = []string{"N", "NNE", "NE", "ENE", "E", "ESE", "SE", "SSE", "S", "SSW", "SW", "WSW", "W", "WNW",
	"NW", "NNW"}

func compass(az float64) string {
	return compassPoints[int(pyFmod(az, 360)/22.5+0.5)%16]
}

func pyFmod(a, b float64) float64 {
	m := math.Mod(a, b)
	if m != 0 && (b < 0) != (m < 0) {
		m += b
	}
	return m
}

var (
	reTimeZulu   = pyre(`\b(\d{1,2})(\d{2})\s*Z\b`)
	reTimeUTC    = pyre(`(?i)\b(\d{1,2}):?(\d{2})\s*(?:Z|ZULU|UTC|GMT)\b`)
	reTimeAMPM   = pyre(`\b(\d{1,2})(?::(\d{2}))?\s*([ap])\.?\s*m\b`)
	reTime24     = pyre(`\b([01]?\d|2[0-3])[:.h]([0-5]\d)\b`)
	reTime24b    = pyre(`\b([01]\d|2[0-3])([0-5]\d)\b`)
	reOClock     = pyre(`\b(\d{1,2})\s*o'?clock\b`)
	reEveningish = pyre(`evening|night|p\.?m`)
	reSkyDate    = pyre(`^(\d{4})-(\d{2})-(\d{2})$`)
)

// timeRead is skycheck.parse_time's answer: hours (nil: no usable time), the UTC offset (nil: local time),
// and how the text was read.
type timeRead struct {
	hours  *float64
	offset *int
	basis  string
}

func fp(x float64) *float64 { return &x }
func ip(x int) *int         { return &x }

func fmtH(h float64) string {
	return fmt.Sprintf("%02d:%02d", int(h), int(math.RoundToEven(pyFmod(h, 1)*60)))
}

func parseTime(text *string) timeRead {
	t := PyStrip(strp(text))
	if t == "" {
		return timeRead{basis: "time not stated"}
	}
	low := PyLower(t)
	m := reTimeZulu.FindStringSubmatch(t)
	if m == nil {
		m = reTimeUTC.FindStringSubmatch(t)
	}
	if m != nil {
		return timeRead{fp(float64(atoiPy(m[1])) + float64(atoiPy(m[2]))/60), ip(0), t + " (UTC)"}
	}
	var zone *int
	for i, z := range skyZones {
		if skyZoneRes[i].MatchString(t) {
			zone = ip(z.off)
			break
		}
	}
	switch {
	case strings.Contains(low, "eastern daylight"):
		zone = ip(-4)
	case strings.Contains(low, "eastern standard"):
		zone = ip(-5)
	case strings.Contains(low, "central standard"):
		zone = ip(-6)
	case strings.Contains(low, "mountain standard"):
		zone = ip(-7)
	case strings.Contains(low, "pacific standard"):
		zone = ip(-8)
	}
	if m := reTimeAMPM.FindStringSubmatch(low); m != nil {
		h := atoiPy(m[1]) % 12
		if m[3] == "p" {
			h += 12
		}
		mins := 0
		if m[2] != "" {
			mins = atoiPy(m[2])
		}
		return timeRead{fp(float64(h) + float64(mins)/60), zone, t}
	}
	m = reTime24.FindStringSubmatch(t)
	if m == nil {
		m = reTime24b.FindStringSubmatch(t)
	}
	if m != nil {
		return timeRead{fp(float64(atoiPy(m[1])) + float64(atoiPy(m[2]))/60), zone, t}
	}
	if m := reOClock.FindStringSubmatch(low); m != nil {
		h := atoiPy(m[1]) % 12
		if reEveningish.MatchString(low) || (1 <= h && h <= 6 && !strings.Contains(low, "morning")) {
			h += 12
		}
		return timeRead{fp(float64(h)), zone, t}
	}
	for _, a := range skyApprox {
		if a.re.MatchString(low) {
			if a.label != "" {
				return timeRead{nil, zone, "approximate: '" + t + "' (" + a.label + ")"}
			}
			return timeRead{fp(a.hours), zone, "approximate: '" + t + "' (taken as " + fmtH(a.hours) + " local)"}
		}
	}
	return timeRead{basis: "time not read: '" + t + "'"}
}

// tzName is skycheck._tz_name: the IANA zone at the place ("" where there is none).
func tzName(lat, lon float64) (string, error) {
	f, err := tzFinder()
	if err != nil {
		return "", err
	}
	name, err := f.ZoneAt(lat, lon)
	if err != nil {
		return "", &PyError{"ValueError", err.Error()}
	}
	return name, nil
}

// hoursDuration is timedelta(hours=h) as CPython builds it (whole hours exact, the rest rounded half-even to the
// microsecond).
func hoursDuration(h float64) time.Duration {
	whole, frac := math.Modf(h)
	us := int64(whole)*3600000000 + int64(math.RoundToEven(frac*3.6e9))
	return time.Duration(us) * time.Microsecond
}

func localWall(day time.Time, h float64) time.Time { return day.Add(hoursDuration(h)) }

// zoneUTC is datetime(...).replace(tzinfo=ZoneInfo(name)).astimezone(timezone.utc) for a wall time.
func zoneUTC(name string, wall time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.Time{}, &PyError{"ZoneInfoNotFoundError", fmt.Sprintf("'No time zone found with key %s'", name)}
	}
	return sky.LocalToUTC(loc, wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(),
		wall.Nanosecond()), nil
}

// toUTC is skycheck.to_utc: the UTC time and the zone used.
func toUTC(day time.Time, hours float64, offset *int, lat, lon float64) (time.Time, string, error) {
	local := localWall(day, hours)
	if offset != nil {
		return local.Add(-time.Duration(*offset) * time.Hour), fmt.Sprintf("UTC%+d", *offset), nil
	}
	name, err := tzName(lat, lon)
	if err != nil {
		return time.Time{}, "", err
	}
	if name != "" {
		u, err := zoneUTC(name, local)
		return u, name, err
	}
	off := int(math.RoundToEven(lon / 15))
	return local.Add(-time.Duration(off) * time.Hour), fmt.Sprintf("nautical UTC%+d", off), nil
}

// sunEvent is skycheck._sun_event: the UTC time of local sunrise ("dawn") or sunset ("dusk") on that date.
func sunEvent(day time.Time, lat, lon float64, kind string) (*time.Time, error) {
	s, err := skyData()
	if err != nil {
		return nil, err
	}
	name, err := tzName(lat, lon)
	if err != nil {
		return nil, err
	}
	start, end := day, day.AddDate(0, 0, 1)
	if name != "" {
		if start, err = zoneUTC(name, day); err != nil {
			return nil, err
		}
		if end, err = zoneUTC(name, day.AddDate(0, 0, 1)); err != nil {
			return nil, err
		}
	}
	times, ups, err := s.SunriseSunset(s.TS.FromTime(start), s.TS.FromTime(end), sky.NewTopos(lat, lon))
	if err != nil {
		return nil, skyErr(err)
	}
	for i, t := range times {
		if ups[i] == (kind == "dawn") {
			u := t.UTCTime()
			return &u, nil
		}
	}
	return nil, nil
}

func skyErr(err error) error {
	if _, ok := err.(*sky.RangeError); ok {
		return &PyError{"EphemerisRangeError", err.Error()}
	}
	return err
}

func pyRoundInt(x float64) int { return int(math.RoundToEven(x)) }

// skyAt is skycheck.sky_at.
func skyAt(utc time.Time, lat, lon float64) (map[string]any, error) {
	s, err := skyData()
	if err != nil {
		return nil, err
	}
	t := s.TS.FromTime(utc)
	tp := sky.NewTopos(lat, lon)
	here, err := s.Here(t, tp)
	if err != nil {
		return nil, skyErr(err)
	}
	out := map[string]any{"utc": utc.UTC().Format("2006-01-02T15:04-07:00")}
	sunAlt, err := s.SunAlt(here)
	if err != nil {
		return nil, skyErr(err)
	}
	out["sun_alt"] = PyFloat(pyRound(sunAlt, 1))
	light := "night"
	switch {
	case sunAlt > 0:
		light = "day"
	case sunAlt > -6:
		light = "civil twilight"
	case sunAlt > -12:
		light = "nautical twilight"
	case sunAlt > -18:
		light = "astronomical twilight"
	}
	out["light"] = light
	alt, az, err := s.MoonAltAz(here)
	if err != nil {
		return nil, skyErr(err)
	}
	moon, _ := s.Body("moon")
	lit, err := s.FractionIlluminated(moon, t)
	if err != nil {
		return nil, skyErr(err)
	}
	out["moon"] = map[string]any{"alt": PyFloat(pyRound(alt, 1)), "az": pyRoundInt(az), "dir": compass(az),
		"lit": pyRoundInt(100 * lit)}
	type body struct {
		m   map[string]any
		key float64
	}
	var bodies []body
	for _, p := range skyPlanets {
		b, err := s.Body(p[1])
		if err != nil {
			return nil, err
		}
		alt, az, err := s.AltAz(here, b)
		if err != nil {
			return nil, skyErr(err)
		}
		if alt > 0 {
			var mag any
			key := 9.0
			if m, err := s.Magnitude(b, t); err == nil && !math.IsNaN(m) {
				r := pyRound(m, 1)
				mag, key = PyFloat(r), r
			}
			bodies = append(bodies, body{map[string]any{"name": p[0], "alt": PyFloat(pyRound(alt, 1)),
				"az": pyRoundInt(az), "dir": compass(az), "mag": mag}, key})
		}
	}
	for _, st := range skyStars {
		alt, az, err := s.StarAltAz(here, sky.NewStar(st.ra, st.dec))
		if err != nil {
			return nil, skyErr(err)
		}
		if alt > 0 {
			bodies = append(bodies, body{map[string]any{"name": st.name, "alt": PyFloat(pyRound(alt, 1)),
				"az": pyRoundInt(az), "dir": compass(az), "mag": PyFloat(st.mag), "star": true}, st.mag})
		}
	}
	sort.SliceStable(bodies, func(i, j int) bool { return bodies[i].key < bodies[j].key })
	list := []any{}
	for _, b := range bodies {
		list = append(list, b.m)
	}
	out["bodies"] = list
	return out, nil
}

// showersOn is skycheck.showers_on.
func showersOn(day time.Time) []any {
	out := []any{}
	d := func(mmdd string, year int) time.Time {
		return time.Date(year, time.Month(atoiPy(mmdd[:2])), atoiPy(mmdd[3:]), 0, 0, 0, 0, time.UTC)
	}
	for _, sh := range showers {
		for _, y := range []int{day.Year() - 1, day.Year()} {
			s := d(sh.start, y)
			ey := y
			if sh.end < sh.start {
				ey = y + 1
			}
			e := d(sh.end, ey)
			if !day.Before(s) && !day.After(e) {
				py := y
				if sh.peak < sh.start {
					py = y + 1
				}
				p := d(sh.peak, py)
				out = append(out, map[string]any{"name": sh.name, "peak": p.Format("2006-01-02"),
					"days_from_peak": int(day.Sub(p).Hours() / 24), "zhr": sh.zhr})
				break
			}
		}
	}
	return out
}

// ------------------------------------------------------------------ launches

type launch struct {
	when                   time.Time
	vehicle, payload, site string
}

var (
	launchMu    sync.Mutex
	launchList  []launch
	launchSites map[string][2]float64
)

// fetchToFile downloads url into path when the file is missing.
func fetchToFile(url, path string, headers map[string]string, timeout time.Duration) (bool, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return false, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return false, &PyError{"ConnectError", err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return false, nil
	}
	if resp.StatusCode >= 400 {
		return false, &PyError{"HTTPStatusError", fmt.Sprintf("Client error '%s' for url '%s'", resp.Status, url)}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, &PyError{"ReadError", err.Error()}
	}
	tmp := path + ".part"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, path)
}

// readTSV reads a tab-separated file as Python's csv.reader(delimiter="\t") does (quoted fields, doubled quotes),
// decoding UTF-8 with errors="replace".
func readTSV(path string) ([][]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := strings.ToValidUTF8(string(raw), "�")
	var rows [][]string
	var row []string
	var field strings.Builder
	inQuote, quotedField, atStart := false, false, true
	endField := func() {
		row = append(row, field.String())
		field.Reset()
		quotedField, atStart = false, true
	}
	endRow := func() {
		if len(row) > 0 || !atStart || field.Len() > 0 {
			endField()
		}
		rows = append(rows, row)
		row = nil
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case inQuote:
			if c == '"' {
				if i+1 < len(text) && text[i+1] == '"' {
					field.WriteByte('"')
					i++
				} else {
					inQuote = false
				}
			} else {
				field.WriteByte(c)
			}
		case c == '"' && atStart && !quotedField:
			inQuote, quotedField, atStart = true, true, false
		case c == '\t':
			endField()
		case c == '\n' || c == '\r':
			if c == '\r' && i+1 < len(text) && text[i+1] == '\n' {
				i++
			}
			if len(row) == 0 && atStart && field.Len() == 0 {
				rows = append(rows, nil) // an empty line: csv.reader yields []
			} else {
				endRow()
			}
		default:
			field.WriteByte(c)
			atStart = false
		}
	}
	if len(row) > 0 || field.Len() > 0 {
		endRow()
	}
	return rows, nil
}

var (
	reLaunchDate = pyre(`^(\d{4})\s+(\w{3})\s+(\d{1,2})(?:\s+(\d{2})(\d{2}))?`)
	monthNumbers = map[string]int{"Jan": 1, "Feb": 2, "Mar": 3, "Apr": 4, "May": 5, "Jun": 6, "Jul": 7, "Aug": 8,
		"Sep": 9, "Oct": 10, "Nov": 11, "Dec": 12}
)

// launches is skycheck._launches: GCAT's launch log (one row per launch) and launch sites.
func launches() ([]launch, map[string][2]float64, error) {
	launchMu.Lock()
	defer launchMu.Unlock()
	if launchList != nil {
		return launchList, launchSites, nil
	}
	d := skyDir()
	for _, f := range [][2]string{{gcatURL, "launchlog.tsv"}, {gcatSitesURL, "sites.tsv"}} {
		p := filepath.Join(d, f[1])
		if _, err := os.Stat(p); err != nil {
			ok, err := fetchToFile(f[0], p, nil, 60*time.Second)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				return nil, nil, &PyError{"HTTPStatusError", "Client error '404 Not Found' for url '" + f[0] + "'"}
			}
		}
	}
	srows, err := readTSV(filepath.Join(d, "sites.tsv"))
	if err != nil {
		return nil, nil, err
	}
	sites := map[string][2]float64{}
	for _, row := range srows {
		if len(row) == 0 || strings.HasPrefix(row[0], "#") || len(row) < 12 {
			continue
		}
		lat, ok1 := pyFloat(row[11])
		lon, ok2 := pyFloat(row[10])
		if ok1 && ok2 {
			sites[PyStrip(row[0])] = [2]float64{lat, lon}
		}
	}
	lrows, err := readTSV(filepath.Join(d, "launchlog.tsv"))
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	var out []launch
	for _, row := range lrows {
		if len(row) == 0 || strings.HasPrefix(row[0], "#") || len(row) < 13 {
			continue
		}
		tag := PyStrip(row[0])
		if seen[tag] {
			continue
		}
		m := reLaunchDate.FindStringSubmatch(PyStrip(row[1]))
		if m == nil {
			continue
		}
		mon, ok := monthNumbers[m[2]]
		if !ok {
			continue
		}
		seen[tag] = true
		hour, minute := 12, 0
		if m[4] != "" {
			hour, minute = atoiPy(m[4]), atoiPy(m[5])
		}
		y, dd := atoiPy(m[1]), atoiPy(m[3])
		if hour > 23 || minute > 59 || dd < 1 || dd > daysIn(y, mon) {
			return nil, nil, &PyError{"ValueError", "launch date out of range: " + PyStrip(row[1])}
		}
		payload := PyStrip(row[4])
		if payload == "" {
			payload = PyStrip(row[5])
		}
		out = append(out, launch{time.Date(y, time.Month(mon), dd, hour, minute, 0, 0, time.UTC), PyStrip(row[9]),
			payload, PyStrip(row[12])})
	}
	sort.SliceStable(out, func(i, j int) bool { return launchLess(out[i], out[j]) })
	launchList, launchSites = out, sites
	return out, sites, nil
}

func daysIn(y, m int) int { return time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day() }

func launchLess(a, b launch) bool {
	if !a.when.Equal(b.when) {
		return a.when.Before(b.when)
	}
	if a.vehicle != b.vehicle {
		return a.vehicle < b.vehicle
	}
	if a.payload != b.payload {
		return a.payload < b.payload
	}
	return a.site < b.site
}

// haversineKM is skycheck._km.
func haversineKM(lat1, lon1, lat2, lon2 float64) float64 {
	rad := math.Pi / 180.0
	p1, p2 := lat1*rad, lat2*rad
	dp, dl := p2-p1, (lon2-lon1)*rad
	a := math.Pow(math.Sin(dp/2), 2) + math.Cos(p1)*math.Cos(p2)*math.Pow(math.Sin(dl/2), 2)
	return 6371 * 2 * math.Asin(math.Sqrt(a))
}

// totalSeconds is timedelta.total_seconds().
func totalSeconds(d time.Duration) float64 { return float64(d.Microseconds()) / 1e6 }

// launchesNear is skycheck.launches_near.
func launchesNear(utc time.Time, lat, lon float64) ([]any, error) {
	ls, sites, err := launches()
	if err != nil {
		return nil, err
	}
	t0, t1 := utc.Add(-24*time.Hour), utc.Add(2*time.Hour)
	lo := sort.Search(len(ls), func(i int) bool { return !ls[i].when.Before(t0) })
	// bisect_right(launches, (t1, "~")): launches at t1 count only with a vehicle sorting before "~"
	hi := sort.Search(len(ls), func(i int) bool {
		return ls[i].when.After(t1) || (ls[i].when.Equal(t1) && ls[i].vehicle >= "~")
	})
	type near struct {
		m   map[string]any
		key float64
	}
	var out []near
	for _, l := range ls[lo:max(lo, hi)] {
		pos, ok := sites[l.site]
		var km any
		key := 1e9
		if ok {
			k := pyRoundInt(haversineKM(lat, lon, pos[0], pos[1]))
			km, key = k, float64(k)
		}
		out = append(out, near{map[string]any{"utc": l.when.Format("2006-01-02T15:04-07:00"), "vehicle": l.vehicle,
			"payload": l.payload, "site": l.site, "hours_before": PyFloat(pyRound(totalSeconds(utc.Sub(l.when))/3600, 1)),
			"km": km}, key})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].key < out[j].key })
	list := []any{}
	for _, n := range out {
		list = append(list, n.m)
	}
	return list, nil
}

// ------------------------------------------------------------------ one sighting

type skyRow struct {
	id                       int64
	date, timeOfDay, geoPrec *string
	lat, lon                 *float32
}

type skyResult struct {
	utc     time.Time
	basis   string
	summary string
	data    map[string]any
}

// pyDate is datetime.date(y, m, d) with its errors.
func pyDate(y, m, d int) (time.Time, error) {
	if y < 1 || y > 9999 {
		return time.Time{}, &PyError{"ValueError", fmt.Sprintf("year %d is out of range", y)}
	}
	if m < 1 || m > 12 {
		return time.Time{}, &PyError{"ValueError", "month must be in 1..12"}
	}
	if d < 1 || d > daysIn(y, m) {
		return time.Time{}, &PyError{"ValueError", "day is out of range for month"}
	}
	return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC), nil
}

// skyCheck is skycheck.check: nil when the row has no full date or coordinates.
func skyCheck(r skyRow) (*skyResult, error) {
	m := reSkyDate.FindStringSubmatch(PyStrip(strp(r.date)))
	if m == nil || r.lat == nil || r.lon == nil {
		return nil, nil
	}
	day, err := pyDate(atoiPy(m[1]), atoiPy(m[2]), atoiPy(m[3]))
	if err != nil {
		return nil, err
	}
	if day.Year() < 1900 || day.Year() > 2052 {
		return nil, nil
	}
	lat, lon := float64(*r.lat), float64(*r.lon)
	tr := parseTime(r.timeOfDay)
	basis := tr.basis
	var utc *time.Time
	hours := tr.hours
	if hours == nil && (strings.Contains(basis, "(dawn)") || strings.Contains(basis, "(dusk)")) {
		dawn := strings.Contains(basis, "(dawn)")
		kind := "dusk"
		if dawn {
			kind = "dawn"
		}
		ev, err := sunEvent(day, lat, lon, kind)
		if err != nil {
			return nil, err
		}
		if ev != nil {
			var u time.Time
			if dawn {
				u = ev.Add(-20 * time.Minute)
				basis += ": 20 min before sunrise"
			} else {
				u = ev.Add(30 * time.Minute)
				basis += ": 30 min after sunset"
			}
			utc = &u
		} else {
			hours, basis = fp(22.0), basis+": no sunrise or sunset that day; 22:00 local"
		}
	}
	if utc == nil && hours == nil {
		hours = fp(22.0)
		if basis != "time not stated" {
			basis += "; "
		} else {
			basis = ""
		}
		basis += "date only: checked at 22:00 local"
	}
	if utc == nil {
		u, zone, err := toUTC(day, *hours, tr.offset, lat, lon)
		if err != nil {
			return nil, err
		}
		utc = &u
		basis += " [" + zone + "]"
	}
	data, err := skyAt(*utc, lat, lon)
	if err != nil {
		return nil, err
	}
	data["showers"] = showersOn(day)
	if ls, err := launchesNear(*utc, lat, lon); err != nil {
		name := "Exception"
		if pe, ok := err.(*PyError); ok {
			name = pe.Type
		}
		data["launches_error"] = name
		data["launches"] = []any{}
	} else {
		data["launches"] = ls
	}
	data["basis"] = basis
	if r.geoPrec != nil {
		data["precision"] = *r.geoPrec
	} else {
		data["precision"] = nil
	}
	sum, err := summarizeSky(data)
	if err != nil {
		return nil, err
	}
	return &skyResult{utc: *utc, basis: basis, summary: sum, data: data}, nil
}

// ------------------------------------------------------------------ values as Python sees them

// num is a JSON number as a float (ints and floats alike).
func num(v any) float64 {
	switch x := v.(type) {
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case float64:
		return x
	case PyFloat:
		return float64(x)
	}
	return math.NaN()
}

// pyStrVal is str(v) / f"{v}".
func pyStrVal(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case int:
		return fmt.Sprint(x)
	case int64:
		return fmt.Sprint(x)
	case float64:
		return PyFloatRepr(x)
	case PyFloat:
		return PyFloatRepr(float64(x))
	}
	return fmt.Sprint(v)
}

// keyErr is a Python KeyError for a missing key.
func keyErr(k string) error { return &PyError{"KeyError", "'" + k + "'"} }

func getKey(m map[string]any, k string) (any, error) {
	v, ok := m[k]
	if !ok {
		return nil, keyErr(k)
	}
	return v, nil
}

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

func dictOf(v any) map[string]any {
	d, _ := v.(map[string]any)
	return d
}

// decodePyJSON is json.loads: numbers with a fraction or exponent are floats, the rest ints.
func decodePyJSON(b []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	m, ok := pyNumbers(v).(map[string]any)
	if !ok {
		return nil, fmt.Errorf("sky_checks.data is not an object")
	}
	return m, nil
}

func pyCapitalize(s string) string {
	if s == "" {
		return s
	}
	rs := []rune(PyLower(s))
	return strings.ToUpper(string(rs[0])) + string(rs[1:])
}

// summarizeSky is skycheck.summarize.
func summarizeSky(d map[string]any) (string, error) {
	lightV, err := getKey(d, "light")
	if err != nil {
		return "", err
	}
	sunAlt, err := getKey(d, "sun_alt")
	if err != nil {
		return "", err
	}
	light := pyStrVal(lightV)
	parts := []string{fmt.Sprintf("%s (Sun %+.0f°)", pyCapitalize(light), num(sunAlt))}
	bodiesV, err := getKey(d, "bodies")
	if err != nil {
		return "", err
	}
	var shown []map[string]any
	for _, bv := range listOf(bodiesV) {
		b := dictOf(bv)
		if b["mag"] != nil && num(b["mag"]) <= 1.0 && num(b["alt"]) > 2 {
			shown = append(shown, b)
		}
	}
	venus := false
	for _, b := range shown {
		if b["name"] == "Venus" && num(b["mag"]) <= -4 {
			venus = true
		}
	}
	if light != "day" || venus {
		if len(shown) > 0 {
			var bs []string
			for i, b := range shown {
				if i == 5 {
					break
				}
				bs = append(bs, fmt.Sprintf("%s %.0f° %s (mag %+.1f)", pyStrVal(b["name"]), num(b["alt"]),
					pyStrVal(b["dir"]), num(b["mag"])))
			}
			parts = append(parts, strings.Join(bs, "; "))
		} else {
			parts = append(parts, "no bright planet or star above 2°")
		}
	}
	moV, err := getKey(d, "moon")
	if err != nil {
		return "", err
	}
	mo := dictOf(moV)
	moon := "Moon " + pyStrVal(mo["lit"]) + "% lit, "
	if num(mo["alt"]) > 0 {
		moon += fmt.Sprintf("%.0f° %s", num(mo["alt"]), pyStrVal(mo["dir"]))
	} else {
		moon += "below the horizon"
	}
	parts = append(parts, moon)
	shV, err := getKey(d, "showers")
	if err != nil {
		return "", err
	}
	var near []string
	for _, sv := range listOf(shV) {
		sh := dictOf(sv)
		n := int(num(sh["days_from_peak"]))
		if n > 7 || n < -7 {
			continue
		}
		when := "peak night"
		if n != 0 {
			when = fmt.Sprintf("%+d d from peak", n)
		}
		near = append(near, pyStrVal(sh["name"])+" ("+when+")")
	}
	if len(near) > 0 {
		parts = append(parts, "meteor showers: "+strings.Join(near, ", "))
	}
	lsV, err := getKey(d, "launches")
	if err != nil {
		return "", err
	}
	ls := listOf(lsV)
	var close []string
	for _, xv := range ls {
		x := dictOf(xv)
		if x["km"] != nil && num(x["km"]) <= 1500 {
			if len(close) == 3 {
				break
			}
			hb := num(x["hours_before"])
			dir := "after"
			if hb >= 0 {
				dir = "before"
			}
			close = append(close, fmt.Sprintf("%s from %s %s km away, %.1f h %s", pyStrVal(x["vehicle"]),
				pyStrVal(x["site"]), pyStrVal(x["km"]), math.Abs(hb), dir))
		}
	}
	if len(close) > 0 {
		parts = append(parts, "launches: "+strings.Join(close, "; "))
	} else if len(ls) > 0 {
		parts = append(parts, fmt.Sprintf("%d launch(es) worldwide within a day, none within 1,500 km", len(ls)))
	}
	if p, ok := d["precision"].(string); ok && (p == "region" || p == "country") {
		parts = append(parts, "place known only to the "+p)
	}
	return strings.Join(parts, ". ") + ".", nil
}

// ------------------------------------------------------------------ the command

func runSkycheck(ctx context.Context, env *Env, a Args) (any, error) {
	var only []string
	for _, x := range strings.Split(a.Str("only"), ",") {
		if x = PyStrip(x); x != "" {
			only = append(only, x)
		}
	}
	var bad []string
	for _, x := range only {
		if !contextKnown(x) {
			bad = append(bad, x)
		}
	}
	if len(bad) > 0 {
		env.Sayf("unknown check(s): %s; choose from %s", strings.Join(bad, ", "), strings.Join(contextChecks, ", "))
		return nil, nil
	}
	var coll *string
	if a.Has("collection") {
		c := a.Str("collection")
		coll = &c
	}
	res := map[string]any{}
	if len(only) == 0 {
		r, err := runSkyChecks(ctx, env, coll, a.Bool("redo"))
		if err != nil {
			return nil, err
		}
		res = r
		env.Sayf("sky checks: %d done, %d skipped of %d dated, geocoded sighting(s)", r["done"], r["skipped"], r["rows"])
	}
	checks := only
	redo := a.Bool("redo")
	if len(only) == 0 {
		checks, redo = contextChecks, false
	}
	cres, counts, err := runContext(ctx, env, checks, redo, coll)
	if err != nil {
		return nil, err
	}
	var tallies []string
	for _, k := range counts.keys {
		t := counts.vals[k]
		var items []string
		for _, s := range t.keys {
			items = append(items, fmt.Sprintf("%s %d", s, t.vals[s]))
		}
		tallies = append(tallies, k+": "+strings.Join(items, ", "))
	}
	env.Sayf("context checks (fireballs, weather balloons, weather): %d report(s); %s", cres["done"],
		strings.Join(tallies, "; "))
	res["context"] = cres
	return res, nil
}

// runSkyChecks is skycheck.run_sky_checks.
func runSkyChecks(ctx context.Context, env *Env, collection *string, redo bool) (map[string]any, error) {
	where := []string{"s.lat IS NOT NULL", `s.date ~ '^\d{4}-\d{2}-\d{2}$'`}
	if !redo {
		where = append(where, "NOT EXISTS (SELECT 1 FROM sky_checks k WHERE k.sighting_id = s.id)")
	}
	var args []any
	if collection != nil {
		args = append(args, *collection)
		where = append(where, fmt.Sprintf("c.name ILIKE $%d", len(args)))
	}
	rs, err := env.Pool.Query(ctx, "SELECT s.id, s.date, s.time_of_day, s.lat, s.lon, s.geo_precision FROM sightings s "+
		"JOIN documents d ON d.id=s.document_id LEFT JOIN collections c ON c.id=d.collection_id "+
		"WHERE "+strings.Join(where, " AND ")+" ORDER BY s.id", args...)
	if err != nil {
		return nil, err
	}
	var rows []skyRow
	for rs.Next() {
		var r skyRow
		if err := rs.Scan(&r.id, &r.date, &r.timeOfDay, &r.lat, &r.lon, &r.geoPrec); err != nil {
			rs.Close()
			return nil, err
		}
		rows = append(rows, r)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	done, skipped := 0, 0
	for i, r := range rows {
		if env.Stopped() {
			break
		}
		res, err := skyCheck(r)
		if err != nil {
			res = nil
			env.Sayf("sighting %d: %s", r.id, pyErrText(err))
		}
		if res == nil {
			skipped++
			continue
		}
		js, err := json.Marshal(res.data)
		if err != nil {
			return nil, err
		}
		if _, err := env.Pool.Exec(ctx, "INSERT INTO sky_checks(sighting_id,utc,time_basis,summary,data) "+
			"VALUES($1,$2,$3,$4,$5) ON CONFLICT(sighting_id) DO UPDATE SET at=now(), utc=EXCLUDED.utc, "+
			"time_basis=EXCLUDED.time_basis, summary=EXCLUDED.summary, data=EXCLUDED.data",
			r.id, res.utc, res.basis, res.summary, string(js)); err != nil {
			return nil, err
		}
		done++
		if i%100 == 0 || i == len(rows)-1 {
			env.Sayf("[%d/%d] sky checks: %d done, %d skipped", i+1, len(rows), done, skipped)
		}
	}
	return map[string]any{"rows": len(rows), "done": done, "skipped": skipped}, nil
}

// pyErrText is f"{type(exc).__name__}: {exc}".
func pyErrText(err error) string {
	if pe, ok := err.(*PyError); ok {
		return pe.Type + ": " + pe.Msg
	}
	return "Exception: " + err.Error()
}
