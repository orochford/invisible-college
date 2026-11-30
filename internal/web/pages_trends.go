package web

// /trends and /trends/data, ported from dixie/web_trends.py: patterns in the sightings table, counted
// server-side. The data endpoint loads every sighting (SQL), normalises its free-text fields (prepare), groups
// them into incidents, and aggregates one filtered view; everything is cached for 300 s and recounted in the
// background when stale (stale-while-refresh), as the Python module does. The same rows also serve the atlas's
// Trends filter (trMatching, used by pages_atlas.go).
//
// The Python regular expressions are Unicode-aware (\b, \s, \w); Go's are ASCII. trShadow maps a string to one
// byte per code point of the same class, so a Go regexp (or a hand-written scan) over it matches where Python's
// would. Known gap: non-ASCII decimal digits (which Python's \d matches) are treated as letters.

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"dixie/webassets"

	"golang.org/x/text/unicode/norm"
)

const (
	trCacheSeconds = 300
	trDecadesFrom  = 1940
	trSmallN       = 30
	trFadeN        = 20
	trNone         = math.MinInt32 // an int field that is None
)

// ---------------------------------------------------------------- normalising

type trWords struct {
	fam   string
	words []string
}

var trShapes = []trWords{
	{"triangle", []string{"triang", "delta", "boomerang", "chevron", "v-shape", "v shape", "wedge"}},
	{"cigar / cylinder", []string{"cigar", "cylind", "tube", "rocket", "torpedo", "pencil"}},
	{"disc", []string{"disc", "disk", "saucer", "plate", "dome", "hat", "round", "circular", "circle"}},
	{"sphere / orb", []string{"sphere", "spher", "orb", "ball", "globe"}},
	{"oval / egg", []string{"oval", "egg", "ellip"}},
	{"light", []string{"light", "fireball", "star", "flash", "glow", "point"}},
	{"rectangle / box", []string{"rectang", "square", "box", "cube", "block"}},
}
var trShapeOrder = append(trFams(trShapes), "other")

var trSensorFamilies = []trWords{
	{"radar", []string{"radar"}},
	{"video / infrared", []string{"video", "fmv", "flir", "infrared", "thermal", "night vision", "nods", "ir "}},
	{"photo", []string{"photo", "camera", "film"}},
	{"other instrument", []string{"electronic", "radio", "ground sensor", "satellite", "sonar", "seismic", "magnet",
		"spectro", "instrument", "geiger"}},
}
var trVisualAids = []string{"visual", "binocular", "telescope", "monocular", "theodolite", "eye"}
var trEvidenceOrder = []string{"visual only", "visual + 1 instrument type", "instrument only", "2+ instrument types"}
var trOutcomeOrder = []string{"unresolved", "insufficient data", "resolved", "hoax", "under analysis"}
var trWitnessOrder = []string{"one", "two or three", "four or more", "several (not counted)"}

var trNumWords = []struct {
	w string
	v int
}{{"one", 1}, {"two", 2}, {"three", 3}, {"four", 4}, {"five", 5}, {"six", 6}, {"seven", 7}, {"eight", 8}, {"nine", 9},
	{"ten", 10}, {"eleven", 11}, {"twelve", 12}, {"dozen", 12}, {"a couple", 2}, {"couple", 2}, {"both", 2}, {"pair", 2}}
var trMany = []string{"hundreds", "thousands", "dozens", "scores of", "crowd", "garrison", "many", "numerous", "entire",
	"whole town", "multitude", "townspeople", "population"}
var trPlural = []string{"witnesses", "people", "persons", "observers", "residents", "crews", "crew", "personnel", "pilots",
	"students", "fishermen", "children", "operators", "aircrews", "family", "men", "women", "officers",
	"soldiers", "troops", "sailors", "farmers", "workers", "employees", "passengers", "villagers",
	"police", "astronauts", "boys", "girls", "guards", "several", "various", "others", "multiple",
	"group", "members", "couple", "neighbors", "neighbours", "friends", "staff", "team", "scientists",
	"engineers", "gunners", "airmen", "marines", "citizens", "locals", "inhabitants", "spectators"}
var trUnknown = []string{"unspecified", "not specified", "unknown", "not named", "not stated", "unidentified observer",
	"unnamed", "none", "n/a"}
var trLightOrder = []string{"day", "civil twilight", "nautical twilight", "astronomical twilight", "night"}

func trFams(ws []trWords) []string {
	out := make([]string, 0, len(ws)+1)
	for _, w := range ws {
		out = append(out, w.fam)
	}
	return out
}

func trAnyIn(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

func trIn(s string, xs []string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func trIndex(xs []string, s string) int {
	for i, x := range xs {
		if x == s {
			return i
		}
	}
	return -1
}

// trShadow maps s to one byte per code point: ASCII stays (except \v and \x1c-\x1f, which Python's \s matches,
// → ' '), other whitespace → ' ', other letters and numbers (Python word characters) → '_', anything else →
// \x01. 'œ' → \x02 (a GEIPAN pattern names it).
func trShadow(s string) string {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r == '\v' || (r >= 0x1c && r <= 0x1f):
			b = append(b, ' ')
		case r < 0x80:
			b = append(b, byte(r))
		case r == 'œ':
			b = append(b, 2)
		case unicode.IsSpace(r):
			b = append(b, ' ')
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			b = append(b, '_')
		default:
			b = append(b, 1)
		}
	}
	return string(b)
}

func trIsWord(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func trIsSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

// trWordAt: does w occur in the shadow string sh with a word boundary on both sides (Python's \bw\b)?
func trWordAt(sh, w string) bool {
	for off := 0; ; {
		i := strings.Index(sh[off:], w)
		if i < 0 {
			return false
		}
		i += off
		j := i + len(w)
		okL := i == 0 || trIsWord(sh[i-1]) != trIsWord(w[0])
		okR := j == len(sh) || trIsWord(sh[j]) != trIsWord(w[len(w)-1])
		if okL && okR && trIsWord(w[0]) && trIsWord(w[len(w)-1]) {
			return true
		}
		off = i + 1
	}
}

func trShapeFamily(v string) string {
	s := strings.ToLower(grStrip(v))
	if s == "" || trIn(s, []string{"unknown", "unspecified", "none", "n/a", "not stated"}) {
		return ""
	}
	for _, f := range trShapes {
		if trAnyIn(s, f.words) {
			return f.fam
		}
	}
	return "other"
}

func trSensorFams(sensors []string) (bool, int, map[string]bool) {
	visual, fams := false, map[string]bool{}
	for _, raw := range sensors {
		s := strings.ToLower(raw) + " "
		hit := false
		for _, f := range trSensorFamilies {
			if trAnyIn(s, f.words) {
				fams[f.fam] = true
				hit = true
				break
			}
		}
		if !hit && trAnyIn(s, trVisualAids) {
			visual = true
		}
	}
	return visual, len(fams), fams
}

func trEvidenceBucket(sensors []string) (string, int) {
	visual, n, _ := trSensorFams(sensors)
	switch {
	case n == 0:
		if visual {
			return "visual only", 0
		}
		return "", 0
	case n >= 2:
		return "2+ instrument types", n
	case visual:
		return "visual + 1 instrument type", n
	}
	return "instrument only", n
}

func trOutcomeNorm(v string) string {
	s := strings.ReplaceAll(strings.ToLower(grStrip(v)), "_", " ")
	if s == "" {
		return ""
	}
	for _, o := range trOutcomeOrder {
		if strings.HasPrefix(s, o) {
			return o
		}
	}
	return s
}

// trWitnessBucket is witness_bucket: an estimate of how many people saw it, from the free-text witness field.
func trWitnessBucket(text string) string {
	t := strings.Join(pyFields(strings.ToLower(text)), " ")
	if t == "" {
		return ""
	}
	for _, u := range trUnknown {
		if strings.HasPrefix(t, u) {
			return ""
		}
	}
	sh := trShadow(t)
	n := -1
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	lower := func(c byte) bool { return c >= 'a' && c <= 'z' }
	// finditer over \b(\d{1,4})\s+(?!th\b|st\b|nd\b|rd\b)([a-z][a-z.\-]*)
	for pos := 0; pos < len(sh) && n < 0; {
		found := false
		for i := pos; i < len(sh); i++ {
			if !digit(sh[i]) || (i > 0 && trIsWord(sh[i-1])) {
				continue
			}
			j := i
			for j < len(sh) && digit(sh[j]) {
				j++
			}
			if j-i > 4 || j >= len(sh) || !trIsSpace(sh[j]) {
				continue
			}
			k := j
			for k < len(sh) && trIsSpace(sh[k]) {
				k++
			}
			if k+2 <= len(sh) && (k+2 == len(sh) || !trIsWord(sh[k+2])) {
				if p := sh[k : k+2]; p == "th" || p == "st" || p == "nd" || p == "rd" {
					continue
				}
			}
			if k >= len(sh) || !lower(sh[k]) {
				continue
			}
			e := k + 1
			for e < len(sh) && (lower(sh[e]) || sh[e] == '.' || sh[e] == '-') {
				e++
			}
			found, pos = true, e
			val, _ := strconv.Atoi(sh[i:j])
			before := sh[max(0, i-5):i]
			before = strings.TrimRight(before, " \t\n\r\f")
			id := strings.HasSuffix(before, "#")
			for _, w := range []string{"no.", "no"} {
				if strings.HasSuffix(before, w) {
					at := len(before) - len(w)
					if at == 0 || !trIsWord(before[at-1]) {
						id = true
					}
				}
			}
			if id {
				break
			}
			g2 := sh[k:e]
			bad := false
			for _, p := range []string{"no", "sq", "group", "squadron", "wing"} {
				bad = bad || strings.HasPrefix(g2, p)
			}
			if 1 <= val && val <= 5000 && !(1900 <= val && val <= 2100) && !bad {
				n = val
			}
			break
		}
		if !found {
			break
		}
	}
	if n < 0 {
		for _, w := range trNumWords {
			if trWordAt(sh, w.w) {
				n = max(n, w.v)
			}
		}
	}
	if n < 0 && trAnyIn(t, trMany) {
		n = 100
	}
	if n >= 0 {
		switch {
		case n == 1:
			return "one"
		case n <= 3:
			return "two or three"
		}
		return "four or more"
	}
	for _, p := range trPlural {
		if trWordAt(sh, p) {
			return "several (not counted)"
		}
	}
	if strings.Contains(t, " and ") || strings.Contains(t, "&") {
		return "several (not counted)"
	}
	return "one"
}

func trDecade(year int) string {
	if year == trNone {
		return ""
	}
	if year < trDecadesFrom {
		return "before " + strconv.Itoa(trDecadesFrom)
	}
	return strconv.Itoa(pyFloorDiv(year, 10)*10) + "s"
}

func pyFloorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// trDecadeOrder: "before …" first, then the rest sorted.
func trDecadeOrder(labels map[string]bool) []string {
	var pre, rest []string
	for x := range labels {
		if strings.HasPrefix(x, "before") {
			pre = append(pre, x)
		} else {
			rest = append(rest, x)
		}
	}
	sort.Strings(pre)
	sort.Strings(rest)
	return append(pre, rest...)
}

// trWilson is the 95% Wilson score interval for k successes in n.
func trWilson(k, n int) (float64, float64) {
	if n <= 0 {
		return 0, 0
	}
	z := 1.96
	fn := float64(n)
	p := float64(k) / fn
	den := 1 + z*z/fn
	mid := (p + z*z/(2*fn)) / den
	half := z * math.Sqrt(p*(1-p)/fn+z*z/float64(4*n*n)) / den
	return math.Max(0, mid-half), math.Min(1, mid+half)
}

var trMonths = []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
var trPartWords = []trWords{
	{"night", []string{"midnight", "late night", "night", "small hours", "pre-dawn", "predawn"}},
	{"evening", []string{"evening", "dusk", "sunset", "twilight", "nightfall"}},
	{"morning", []string{"morning", "dawn", "sunrise", "daybreak", "a.m.", "am "}},
	{"afternoon", []string{"afternoon", "noon", "midday", "p.m.", "pm "}},
	{"daytime (no hour)", []string{"daylight", "daytime", "day"}},
}
var trPartOrder = []string{"morning", "afternoon", "evening", "night", "daytime (no hour)"}

var trExplanations = []trWords{
	{"hoax", []string{"hoax", "fabricat", "con artist", "forgery", "fake", "prank", "nonauthentic"}},
	{"meteor / comet", []string{"meteor", "fireball", "bolide", "comet"}},
	{"balloon / lantern", []string{"balloon", "lantern"}},
	{"satellite / rocket / debris", []string{"satellite", "rocket", "missile", "launch", "re-entry", "reentry", "debris",
		"spacecraft", "starlink", "space station"}},
	{"star / planet / moon", []string{"star", "planet", "venus", "mars", "jupiter", "moon", "sirius", "astronomical"}},
	{"aircraft / drone", []string{"aircraft", "airplane", "plane", "jet", "helicopter", "drone", "b-29", "b-52", "blimp",
		"airship", "vapor trail", "contrail", "refuel"}},
	{"flares / searchlights", []string{"flare", "searchlight", "spotlight", "beacon"}},
	{"birds / animals", []string{"bird", "insect", "spider", "geese", "animal"}},
	{"reflection / optical / sensor", []string{"reflection", "mirage", "parhelia", "sun dog", "inversion", "optical",
		"artifact", "artefact", "lens", "glare", "sensor"}},
	{"atmospheric / natural light", []string{"lightning", "aurora", "marsh gas", "atmospheric", "cloud", "plasma",
		"zodiacal", "earthquake light", "st. elmo"}},
}
var trExplanationOrder = append(trFams(trExplanations), "other")

var trCountryAliases = map[string]string{"usa": "United States", "us": "United States", "u.s.": "United States",
	"u.s.a.": "United States", "united states of america": "United States", "america": "United States",
	"uk": "United Kingdom", "u.k.": "United Kingdom", "great britain": "United Kingdom", "england": "United Kingdom",
	"scotland": "United Kingdom", "wales": "United Kingdom", "ussr": "Russia", "soviet union": "Russia"}

var (
	trClock1 = regexp.MustCompile(`\b([01]?\d|2[0-3])[:.h]([0-5]\d)\b`)
	trClock2 = regexp.MustCompile(`\b([01]?\d|2[0-3])([0-5]\d)\s*(?:hrs|hours|h)\b`)
	trPM     = regexp.MustCompile(`p\.?m\b`)
	trAM     = regexp.MustCompile(`a\.?m\b`)
	trClock3 = regexp.MustCompile(`\b(1[0-2]|[1-9])\s*(a\.?m|p\.?m)\b`)
	trMonth  = regexp.MustCompile(`^\s*\d{3,4}-(\d{2})`)
	trFull   = regexp.MustCompile(`^\s*(\d{4})-(\d{2})-(\d{2})\s*$`)
	trLead   = regexp.MustCompile(`^(\d+)`)
	trHalfH  = regexp.MustCompile(`\bhalf an? hour\b`)
	trOneHH  = regexp.MustCompile(`\b(a|an|one) and a half hours?\b`)
	trNumF   = regexp.MustCompile(`^\d+(?:\.\d+)?$`)
	trDurRes []trDurUnit
)

type trDurUnit struct {
	re   *regexp.Regexp
	mult float64
}

func init() {
	num := `(\d+(?:\.\d+)?|a few|a couple of|couple of|few|several|forty-five|[a-z]+)`
	for _, u := range []struct {
		p string
		m float64
	}{{`sec(?:ond)?s?|s\b`, 1}, {`min(?:ute)?s?|mins?\b`, 60}, {`h(?:ou)?rs?|hours?|h\b`, 3600}, {`days?`, 86400}} {
		trDurRes = append(trDurRes, trDurUnit{regexp.MustCompile(num + `(?:\s*(?:-|to|or)\s*` + num + `)?\s*(?:` + u.p + `)`), u.m})
	}
	for i, f := range trGeipanFamilies {
		pats := make([]string, len(f.words))
		for j, p := range f.words {
			pats[j] = strings.ReplaceAll(p, "œ", "\x02")
		}
		trGeipanRes[i] = regexp.MustCompile(strings.Join(pats, "|"))
	}
}

// trPartOfDay is part_of_day: (part of day, hour or trNone) from the free-text time of day.
func trPartOfDay(v string) (string, int) {
	s := " " + strings.ToLower(grStrip(v)) + " "
	if grStrip(s) == "" || trAnyIn(s, []string{" unknown", " unspecified", " not stated", " n/a"}) {
		return "", trNone
	}
	sh := trShadow(s)
	hour := trNone
	m := trClock1.FindStringSubmatch(sh)
	if m == nil {
		m = trClock2.FindStringSubmatch(sh)
	}
	if m != nil {
		hour, _ = strconv.Atoi(m[1])
		if trPM.MatchString(sh) && hour < 12 {
			hour += 12
		} else if trAM.MatchString(sh) && hour == 12 {
			hour = 0
		}
	} else if m = trClock3.FindStringSubmatch(sh); m != nil {
		h, _ := strconv.Atoi(m[1])
		hour = h % 12
		if strings.HasPrefix(m[2], "p") {
			hour += 12
		}
	}
	if hour != trNone {
		switch {
		case hour >= 21 || hour < 5:
			return "night", hour
		case hour < 12:
			return "morning", hour
		case hour < 17:
			return "afternoon", hour
		}
		return "evening", hour
	}
	az := func(c byte) bool { return c >= 'a' && c <= 'z' }
	for _, p := range trPartWords {
		for _, w := range p.words {
			w = strings.TrimSpace(w)
			for off := 0; ; {
				i := strings.Index(s[off:], w)
				if i < 0 {
					break
				}
				i += off
				j := i + len(w)
				if (i == 0 || !az(s[i-1])) && (j == len(s) || !az(s[j])) {
					return p.fam, trNone
				}
				off = i + 1
			}
		}
	}
	return "", trNone
}

func trMonthOf(date string) int {
	m := trMonth.FindStringSubmatch(trShadow(date))
	if m == nil {
		return trNone
	}
	n, _ := strconv.Atoi(m[1])
	if n < 1 || n > 12 {
		return trNone
	}
	return n
}

func trExplanationFamily(v string) string {
	s := strings.ToLower(grStrip(v))
	if s == "" || trIn(s, []string{"none", "unknown", "n/a", "unexplained", "unidentified"}) {
		return ""
	}
	for _, f := range trExplanations {
		if trAnyIn(s, f.words) {
			return f.fam
		}
	}
	return "other"
}

func trCountryNorm(v string) string {
	s := grJoinWords(v)
	l := strings.ToLower(s)
	if s == "" || trIn(l, []string{"unknown", "unspecified", "n/a", "none"}) {
		return ""
	}
	if a, ok := trCountryAliases[l]; ok {
		return a
	}
	return s
}

var trDOW = []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}
var trMoon8 = []string{"new", "waxing crescent", "first quarter", "waxing gibbous", "full", "waning gibbous", "last quarter",
	"waning crescent"}

const (
	trSynodic    = 29.530588853
	trNewMoon200 = 2451550.1
)

var trObjectOrder = []string{"1", "2", "3", "4–9", "10 or more", "several (not counted)"}
var trDurationBins = []struct {
	top float64
	lab string
}{{10, "under 10 s"}, {60, "10–60 s"}, {300, "1–5 min"}, {900, "5–15 min"}, {3600, "15–60 min"},
	{3 * 3600, "1–3 h"}, {math.Inf(1), "over 3 h"}}
var trDurationOrder = func() []string {
	out := []string{}
	for _, b := range trDurationBins {
		out = append(out, b.lab)
	}
	return out
}()
var trWordNum = map[string]int{"a": 1, "an": 1, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6,
	"seven": 7, "eight": 8, "nine": 9, "ten": 10, "eleven": 11, "twelve": 12, "fifteen": 15, "twenty": 20, "thirty": 30,
	"forty": 40, "forty-five": 45, "fifty": 50, "sixty": 60, "ninety": 90, "a few": 3, "few": 3,
	"several": 4, "a couple of": 2, "couple of": 2}

// trFullDate: (proleptic Gregorian ordinal, weekday Mon=0) of a valid YYYY-MM-DD, ok=false otherwise.
func trFullDate(v string) (int64, int, bool) {
	m := trFull.FindStringSubmatch(trShadow(v))
	if m == nil {
		return 0, 0, false
	}
	y, _ := strconv.Atoi(m[1])
	mo, _ := strconv.Atoi(m[2])
	d, _ := strconv.Atoi(m[3])
	if y < 1 || mo < 1 || mo > 12 || d < 1 {
		return 0, 0, false
	}
	t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d || int(t.Month()) != mo {
		return 0, 0, false
	}
	ord := pyFloorDiv64(t.Unix(), 86400) + 719163
	return ord, (int(t.Weekday()) + 6) % 7, true
}

func pyFloorDiv64(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// pyMod is Python's float %.
func pyMod(x, y float64) float64 {
	m := math.Mod(x, y)
	if m != 0 && (y < 0) != (m < 0) {
		m += y
	}
	return m
}

func trMoonPhase8(ord int64) int {
	jd := float64(ord) + 1721424.5 + 0.5
	age := pyMod(jd-trNewMoon200, trSynodic) / trSynodic
	return int(pyMod(age*8+0.5, 8))
}

func trObjectsBucket(v string) string {
	s := strings.ToLower(grStrip(v))
	if s == "" || trIn(s, []string{"unknown", "unspecified", "n/a", "none"}) {
		return ""
	}
	m := trLead.FindStringSubmatch(s)
	vague := []string{"several", "multiple", "many", "numerous", "few", "group", "dozens", "hundreds", "formation", "couple"}
	if m == nil && trAnyIn(s, vague) {
		return "several (not counted)"
	}
	n := 0
	if m != nil {
		d := strings.TrimLeft(m[1], "0")
		if len(d) > 9 {
			n = 1 << 30
		} else {
			n, _ = strconv.Atoi("0" + d)
		}
	} else {
		k := grStrip(strings.SplitN(strings.SplitN(s, " or ", 2)[0], "-", 2)[0])
		var ok bool
		if n, ok = trWordNum[k]; !ok {
			return ""
		}
	}
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "1"
	case n == 2:
		return "2"
	case n == 3:
		return "3"
	case n < 10:
		return "4–9"
	}
	return "10 or more"
}

// trDurationSeconds is duration_seconds: seconds from free text, ok=false when there is no amount.
func trDurationSeconds(v string) (float64, bool) {
	s := strings.Join(pyFields(strings.ReplaceAll(strings.ToLower(v), "–", "-")), " ")
	if s == "" {
		return 0, false
	}
	sh := trShadow(s)
	if trHalfH.MatchString(sh) {
		return 1800, true
	}
	if trOneHH.MatchString(sh) {
		return 5400, true
	}
	for _, u := range trDurRes {
		m := u.re.FindStringSubmatchIndex(sh)
		if m == nil {
			continue
		}
		var vals []float64
		for _, g := range []int{1, 2} {
			if m[2*g] < 0 {
				continue
			}
			x := sh[m[2*g]:m[2*g+1]]
			if trNumF.MatchString(x) {
				f, _ := strconv.ParseFloat(x, 64)
				vals = append(vals, f)
			} else if n, ok := trWordNum[x]; ok {
				vals = append(vals, float64(n))
			}
		}
		if len(vals) > 0 {
			return pySum(vals) / float64(len(vals)) * u.mult, true
		}
	}
	return 0, false
}

func trDurationBin(sec float64) string {
	for _, b := range trDurationBins {
		if sec < b.top {
			return b.lab
		}
	}
	return ""
}

// ---------------------------------------------------------------- sky and context checks

var trSkyFlags = []string{"bright planet up", "Venus up", "Moon up, over half lit", "meteor shower peak (±1 day)",
	"rocket launch within 1,500 km, 3 h before"}
var trSkyTimed = map[string]bool{"bright planet up": true, "Venus up": true, "Moon up, over half lit": true,
	"rocket launch within 1,500 km, 3 h before": true}

type trSky struct {
	basis string
	flags [5]bool
}

// trNum is a JSON value as Python's `(x or default)` compares it.
func trNum(v any, def float64) float64 {
	switch x := v.(type) {
	case float64:
		if x == 0 {
			return def
		}
		return x
	case bool:
		if x {
			return 1
		}
		return def
	}
	return def
}

func trTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// The sky_checks JSON is decoded into just the fields the flags read (typed decoding is several times faster
// than generic maps over 110k rows). Python's truthiness of a whole value (`x or {}`) is judged from its text.
type trBody struct {
	Star, Alt, Mag, Name any
}
type trMoonJ struct{ Alt, Lit any }
type trShowerJ struct {
	Days any `json:"days_from_peak"`
	Zhr  any
}
type trLaunchJ struct {
	Km          any
	HoursBefore any `json:"hours_before"`
}
type trCheckJ struct {
	Status, Match, Cloudy, Precip any
	FogLikely                     any `json:"fog_likely"`
	Obscured                      any
	Stations                      []struct {
		PerDay any `json:"per_day"`
	}
}

// trJSONTruthy is Python's truthiness of json.loads(b) (None for SQL NULL).
func trJSONTruthy(b []byte) bool {
	t := strings.TrimSpace(string(b))
	switch t {
	case "", "null", "{}", "[]", "false", "0", `""`, "0.0":
		return false
	}
	return true
}

func trSkyFlagsOf(basisTxt *string, sunAlt *string, bodiesB, moonB, showersB, launchesB []byte) *trSky {
	if basisTxt == nil {
		return nil
	}
	bt := *basisTxt
	basis := "clock"
	if strings.Contains(bt, "date only") || strings.Contains(bt, "no sunrise or sunset") {
		basis = "date"
	} else if strings.HasPrefix(bt, "approximate") {
		basis = "approx"
	}
	dim := false
	if sunAlt != nil {
		if f, err := strconv.ParseFloat(grStrip(*sunAlt), 64); err == nil {
			dim = f < -3
		}
	}
	out := &trSky{basis: basis}
	var bodies []json.RawMessage
	if len(bodiesB) > 0 && json.Unmarshal(bodiesB, &bodies) == nil {
		for _, raw := range bodies {
			var b trBody
			if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &b) != nil {
				continue
			}
			if trTruthy(b.Star) || trNum(b.Alt, 0) < 3 {
				continue
			}
			mag := 9.0
			if b.Mag != nil {
				mag = trNum(b.Mag, 0)
			}
			if dim && mag <= -1.5 {
				out.flags[0] = true
			}
			if dim && b.Name == "Venus" {
				out.flags[1] = true
			}
		}
	}
	var moon trMoonJ
	if len(moonB) > 0 && moonB[0] == '{' {
		json.Unmarshal(moonB, &moon)
	}
	out.flags[2] = trNum(moon.Alt, -90) >= 3 && trNum(moon.Lit, 0) >= 50
	var showers []json.RawMessage
	if len(showersB) > 0 && json.Unmarshal(showersB, &showers) == nil {
		for _, raw := range showers {
			var sh trShowerJ
			if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &sh) != nil {
				continue
			}
			d := 99.0
			if sh.Days != nil {
				d = trNum(sh.Days, 0)
			}
			if math.Abs(d) <= 1 && trNum(sh.Zhr, 0) >= 20 {
				out.flags[3] = true
			}
		}
	}
	var launches []json.RawMessage
	if len(launchesB) > 0 && json.Unmarshal(launchesB, &launches) == nil {
		for _, raw := range launches {
			var l trLaunchJ
			if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &l) != nil || l.Km == nil {
				continue
			}
			hb := trNum(l.HoursBefore, -1)
			if trNum(l.Km, 0) <= 1500 && 0 <= hb && hb <= 3 {
				out.flags[4] = true
			}
		}
	}
	return out
}

var trCtxFlags = []string{"large fireball within 60 min (CNEOS)", "scheduled weather-balloon launch within 200 km",
	"mostly cloudy or overcast", "fog or mist likely, or sky obscured", "precipitation"}
var trCtxSources = []string{"fireballs", "radiosondes", "weather", "weather", "weather"}
var trCtxStatusSrc = []string{"fireballs", "radiosondes", "weather"}

type trCtx struct {
	flags     [5]int8 // -1 None, 0 falsy, 1 truthy
	status    [3]string
	chance    float64
	hasChance bool
}

func trTri(v any) int8 {
	if v == nil {
		return -1
	}
	if trTruthy(v) {
		return 1
	}
	return 0
}

func trCtxFlagsOf(fbB, rsB, wxB []byte) *trCtx {
	if !trJSONTruthy(fbB) && !trJSONTruthy(rsB) && !trJSONTruthy(wxB) {
		return nil
	}
	dec := func(b []byte) *trCheckJ {
		var d trCheckJ
		if len(b) == 0 || b[0] != '{' || json.Unmarshal(b, &d) != nil {
			return nil
		}
		return &d
	}
	fb, rs, wx := dec(fbB), dec(rsB), dec(wxB)
	ok := func(d *trCheckJ) bool { return d != nil && d.Status == "checked" }
	c := &trCtx{flags: [5]int8{-1, -1, -1, -1, -1}}
	if ok(wx) && (wx.FogLikely != nil || wx.Obscured != nil) {
		c.flags[3] = 0
		if trTruthy(wx.FogLikely) || trTruthy(wx.Obscured) {
			c.flags[3] = 1
		}
	}
	if ok(rs) {
		for _, s := range rs.Stations {
			if per := trNum(s.PerDay, 0); per >= 1.5 {
				k := 2.0
				if per >= 3 {
					k = 4
				}
				c.chance, c.hasChance = k*3/24, true
				break
			}
		}
	}
	if ok(fb) {
		c.flags[0] = trTri(fb.Match)
	}
	if ok(rs) {
		c.flags[1] = trTri(rs.Match)
	}
	if ok(wx) {
		c.flags[2] = trTri(wx.Cloudy)
		c.flags[4] = trTri(wx.Precip)
	}
	for i, d := range []*trCheckJ{fb, rs, wx} {
		if d != nil {
			st, _ := d.Status.(string)
			c.status[i] = strings.SplitN(st, ":", 2)[0]
		}
	}
	return c
}

// ---------------------------------------------------------------- rows

type trRow struct {
	id                                      int64
	year, collID                            int
	coll, decade, shape, evidence           string
	nInstr                                  int
	witnesses, kind, outcome, light, cls    string
	ndocs, month, hour, dow, moon8          int
	part, country, explanation, color, dura string
	objects                                 string
	durS                                    float64
	hasDur, placed, located                 bool
	event                                   int64 // -1 = none
	sky                                     *trSky
	ctx                                     *trCtx
	eventOutcome                            string
	eventYear                               int
	ids                                     []int64
	colls                                   []string // incidents: every collection of its reports
	nReports                                int      // incidents only
}

func (r *trRow) collsOf() []string {
	if r.colls != nil {
		return r.colls
	}
	return []string{r.coll}
}

func (r *trRow) inColl(c string) bool { return c == "" || trIn(c, r.collsOf()) }

const trSQL = `
SELECT s.id, s.year, s.date, coalesce(c.name, '(no collection)') AS coll, c.id AS coll_id, s.shape, s.color, s.sensors, s.witnesses,
       s.witness_kind, s.outcome, s.explanation, s.source_class, s.time_of_day, s.country, s.duration,
       s.lat IS NOT NULL AS placed, k.data->>'light' AS light, s.object_count, s.quote_located,
       k.data->>'basis' AS sky_basis, k.data->>'sun_alt' AS sun_alt, k.data->'bodies' AS sky_bodies,
       k.data->'moon' AS sky_moon, k.data->'showers' AS sky_showers, k.data->'launches' AS sky_launches,
       k.data->'fireballs' AS ctx_fb, k.data->'radiosondes' AS ctx_rs, k.data->'weather' AS ctx_wx,
       ev.id AS event_id, ev.n_documents AS ndocs, ev.outcome AS event_outcome, ev.year AS event_year
FROM sightings s JOIN documents d ON d.id = s.document_id
LEFT JOIN collections c ON c.id = d.collection_id
LEFT JOIN sky_checks k ON k.sighting_id = s.id
LEFT JOIN (SELECT DISTINCT ON (es.sighting_id) es.sighting_id, e.id, e.n_documents, e.outcome, e.year
           FROM event_sightings es JOIN events e ON e.id = es.event_id
           ORDER BY es.sighting_id, e.n_documents DESC, e.id) ev ON ev.sighting_id = s.id
WHERE s.review IS DISTINCT FROM 'dropped'
ORDER BY s.id
`

type trRaw struct {
	id                                                             int64
	year, collID, eventID, ndocs, eventYear                        *int64
	date, shape, color, witnesses, kind, outcome, expl, cls, tod   *string
	country, duration, light, objects, basis, sunAlt, eventOutcome *string
	coll                                                           string
	sensors                                                        []string
	placed                                                         bool
	located                                                        *bool
	bodies, moon, showers, launches, fb, rs, wx                    []byte
}

func sp(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func ip(p *int64) int {
	if p == nil {
		return trNone
	}
	return int(*p)
}

func trStripOrNone(p *string) string { return grStrip(sp(p)) }

func trPrepareOne(x *trRaw) trRow {
	part, hour := trPartOfDay(sp(x.tod))
	ev, nInstr := trEvidenceBucket(x.sensors)
	r := trRow{id: x.id, year: ip(x.year), coll: x.coll, collID: ip(x.collID), shape: trShapeFamily(sp(x.shape)),
		evidence: ev, nInstr: nInstr, witnesses: trWitnessBucket(sp(x.witnesses)),
		kind: strings.ToLower(grStrip(sp(x.kind))), outcome: trOutcomeNorm(sp(x.outcome)), light: sp(x.light),
		ndocs: ip(x.ndocs), cls: trStripOrNone(x.cls), month: trMonthOf(sp(x.date)), part: part, hour: hour,
		country: trCountryNorm(sp(x.country)), explanation: trExplanationFamily(sp(x.expl)),
		color: trStripOrNone(x.color), dura: trStripOrNone(x.duration), placed: x.placed, event: -1,
		dow: trNone, moon8: trNone, objects: trObjectsBucket(sp(x.objects)),
		sky:     trSkyFlagsOf(x.basis, x.sunAlt, x.bodies, x.moon, x.showers, x.launches),
		ctx:     trCtxFlagsOf(x.fb, x.rs, x.wx),
		located: x.located != nil && *x.located, eventOutcome: trOutcomeNorm(sp(x.eventOutcome)),
		eventYear: ip(x.eventYear), ids: []int64{x.id}}
	r.decade = trDecade(r.year)
	if x.eventID != nil {
		r.event = *x.eventID
	}
	if ord, wd, ok := trFullDate(sp(x.date)); ok {
		r.dow, r.moon8 = wd, trMoonPhase8(ord)
	}
	r.durS, r.hasDur = trDurationSeconds(sp(x.duration))
	return r
}

func (s *Server) trLoad(ctx context.Context) ([]trRow, error) {
	rows, err := s.Pool.Query(ctx, trSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var raw []trRaw
	for rows.Next() {
		var x trRaw
		if err := rows.Scan(&x.id, &x.year, &x.date, &x.coll, &x.collID, &x.shape, &x.color, &x.sensors, &x.witnesses,
			&x.kind, &x.outcome, &x.expl, &x.cls, &x.tod, &x.country, &x.duration, &x.placed, &x.light, &x.objects,
			&x.located, &x.basis, &x.sunAlt, &x.bodies, &x.moon, &x.showers, &x.launches, &x.fb, &x.rs, &x.wx,
			&x.eventID, &x.ndocs, &x.eventOutcome, &x.eventYear); err != nil {
			return nil, err
		}
		raw = append(raw, x)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]trRow, len(raw))
	var wg sync.WaitGroup
	const chunk = 4096
	for lo := 0; lo < len(raw); lo += chunk {
		hi := min(lo+chunk, len(raw))
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				out[i] = trPrepareOne(&raw[i])
			}
		}(lo, hi)
	}
	wg.Wait()
	return out, nil
}

type trGroupKey struct {
	loose bool
	id    int64
}

func trKeyOf(r *trRow) trGroupKey {
	if r.event >= 0 {
		return trGroupKey{false, r.event}
	}
	return trGroupKey{true, r.id}
}

// trIncidents is incidents(): one row per incident, each field from the first report that states it.
func trIncidents(prepared []trRow) []trRow {
	idx := map[trGroupKey]int{}
	var groups [][]*trRow
	for i := range prepared {
		k := trKeyOf(&prepared[i])
		g, ok := idx[k]
		if !ok {
			g = len(groups)
			idx[k] = g
			groups = append(groups, nil)
		}
		groups[g] = append(groups[g], &prepared[i])
	}
	out := make([]trRow, 0, len(groups))
	for _, reps := range groups {
		f := *reps[0]
		fillS := func(dst *string, get func(*trRow) string) {
			if *dst == "" {
				for _, x := range reps {
					if v := get(x); v != "" {
						*dst = v
						return
					}
				}
			}
		}
		fillI := func(dst *int, get func(*trRow) int) {
			if *dst == trNone {
				for _, x := range reps {
					if v := get(x); v != trNone {
						*dst = v
						return
					}
				}
			}
		}
		fillS(&f.shape, func(x *trRow) string { return x.shape })
		fillS(&f.evidence, func(x *trRow) string { return x.evidence })
		fillS(&f.witnesses, func(x *trRow) string { return x.witnesses })
		fillS(&f.kind, func(x *trRow) string { return x.kind })
		fillS(&f.outcome, func(x *trRow) string { return x.outcome })
		fillS(&f.light, func(x *trRow) string { return x.light })
		fillS(&f.cls, func(x *trRow) string { return x.cls })
		fillI(&f.month, func(x *trRow) int { return x.month })
		fillS(&f.part, func(x *trRow) string { return x.part })
		fillI(&f.hour, func(x *trRow) int { return x.hour })
		fillS(&f.country, func(x *trRow) string { return x.country })
		fillS(&f.explanation, func(x *trRow) string { return x.explanation })
		fillS(&f.color, func(x *trRow) string { return x.color })
		fillS(&f.dura, func(x *trRow) string { return x.dura })
		fillS(&f.objects, func(x *trRow) string { return x.objects })
		if !f.hasDur {
			for _, x := range reps {
				if x.hasDur {
					f.durS, f.hasDur = x.durS, true
					break
				}
			}
		}
		fillI(&f.dow, func(x *trRow) int { return x.dow })
		fillI(&f.moon8, func(x *trRow) int { return x.moon8 })
		if f.sky == nil {
			for _, x := range reps {
				if x.sky != nil {
					f.sky = x.sky
					break
				}
			}
		}
		if f.ctx == nil {
			for _, x := range reps {
				if x.ctx != nil {
					f.ctx = x.ctx
					break
				}
			}
		}
		if reps[0].eventYear != trNone {
			f.year = reps[0].eventYear
		} else {
			f.year = trNone
			for _, x := range reps {
				if x.year != trNone && (f.year == trNone || x.year < f.year) {
					f.year = x.year
				}
			}
		}
		f.decade = trDecade(f.year)
		if reps[0].eventOutcome != "" {
			f.outcome = reps[0].eventOutcome
		}
		f.placed, f.nInstr = false, 0
		cs := map[string]bool{}
		f.ids = make([]int64, 0, len(reps))
		for i, x := range reps {
			f.placed = f.placed || x.placed
			if i == 0 || x.nInstr > f.nInstr {
				f.nInstr = x.nInstr
			}
			cs[x.coll] = true
			f.ids = append(f.ids, x.id)
		}
		f.colls = make([]string, 0, len(cs))
		for c := range cs {
			f.colls = append(f.colls, c)
		}
		sort.Strings(f.colls)
		f.nReports = len(reps)
		out = append(out, f)
	}
	return out
}

// ---------------------------------------------------------------- ordered counting

// trCount is a Python dict of counts: keys in first-seen order.
type trCount struct {
	keys []string
	n    map[string]int
}

func newTrCount() *trCount { return &trCount{n: map[string]int{}} }

func (c *trCount) add(k string, d int) {
	if _, ok := c.n[k]; !ok {
		c.keys = append(c.keys, k)
	}
	c.n[k] += d
}

func (c *trCount) has(k string) bool { _, ok := c.n[k]; return ok }

func (c *trCount) sum() int {
	t := 0
	for _, k := range c.keys {
		t += c.n[k]
	}
	return t
}

func (c *trCount) obj() grObj {
	o := make(grObj, 0, len(c.keys))
	for _, k := range c.keys {
		o = append(o, grKV{k, c.n[k]})
	}
	return o
}

// byDesc: keys sorted by descending count, stable (Python's sorted(d, key=lambda x: -d[x])).
func (c *trCount) byDesc(keys []string) []string {
	out := append([]string(nil), keys...)
	sort.SliceStable(out, func(i, j int) bool { return c.n[out[i]] > c.n[out[j]] })
	return out
}

// byDescName: sorted by (-count, name).
func (c *trCount) byDescName() []string {
	out := append([]string(nil), c.keys...)
	sort.SliceStable(out, func(i, j int) bool {
		if c.n[out[i]] != c.n[out[j]] {
			return c.n[out[i]] > c.n[out[j]]
		}
		return out[i] < out[j]
	})
	return out
}

func trTop(c *trCount, k int) []any {
	out := []any{}
	for i, x := range c.byDescName() {
		if i >= k {
			break
		}
		out = append(out, grObj{{"label", x}, {"n", c.n[x]}})
	}
	return out
}

type trKeyFn func(*trRow) string

func trCorro(r *trRow) string {
	switch {
	case r.ndocs == trNone:
		return "not grouped into an incident"
	case r.ndocs <= 1:
		return "1 document"
	case r.ndocs == 2:
		return "2 documents"
	}
	return "3+ documents"
}

var trRateKeys = map[string]trKeyFn{
	"collection": func(r *trRow) string { return r.coll }, "witnesses": func(r *trRow) string { return r.witnesses },
	"kind": func(r *trRow) string { return r.kind }, "evidence": func(r *trRow) string { return r.evidence },
	"corroboration": trCorro, "light": func(r *trRow) string { return r.light },
	"class": func(r *trRow) string { return r.cls }, "objects": func(r *trRow) string { return r.objects }}
var trRateTitles = map[string]string{"collection": "Collection", "witnesses": "Witnesses", "kind": "Kind of witness",
	"evidence": "Sensors", "corroboration": "Documents reporting it", "light": "Sky",
	"class": "Grade", "objects": "Number of objects"}

func trRateRows(rows []*trRow, key trKeyFn, order []string, top int) []any {
	groups := newTrCount()
	unres := map[string]int{}
	for _, r := range rows {
		if r.outcome == "" {
			continue
		}
		g := key(r)
		if g == "" {
			continue
		}
		groups.add(g, 1)
		if r.outcome == "unresolved" {
			unres[g]++
		}
	}
	var labels []string
	if len(order) > 0 {
		for _, x := range order {
			if groups.has(x) {
				labels = append(labels, x)
			}
		}
		var rest []string
		for _, x := range groups.keys {
			if !trIn(x, order) {
				rest = append(rest, x)
			}
		}
		labels = append(labels, groups.byDesc(rest)...)
	} else {
		labels = groups.byDesc(groups.keys)
	}
	if top > 0 && len(labels) > top {
		labels = labels[:top]
	}
	out := []any{}
	for _, g := range labels {
		k, n := unres[g], groups.n[g]
		lo, hi := trWilson(k, n)
		out = append(out, grObj{{"label", g}, {"k", k}, {"n", n}, {"rate", float64(k) / float64(n)}, {"lo", lo},
			{"hi", hi}, {"small", n < trSmallN}})
	}
	return out
}

func trFieldOf(field string) trKeyFn {
	switch field {
	case "shape":
		return func(r *trRow) string { return r.shape }
	case "evidence":
		return func(r *trRow) string { return r.evidence }
	case "outcome":
		return func(r *trRow) string { return r.outcome }
	case "coll":
		return func(r *trRow) string { return r.coll }
	case "kind":
		return func(r *trRow) string { return r.kind }
	case "explanation":
		return func(r *trRow) string { return r.explanation }
	}
	panic("trends: no field " + field)
}

func trComposition(rows []*trRow, field string, order, decades []string, top int) grObj {
	fn := trFieldOf(field)
	totals := newTrCount()
	for _, r := range rows {
		if r.decade != "" && fn(r) != "" {
			totals.add(fn(r), 1)
		}
	}
	var cats []string
	for _, c := range order {
		if totals.has(c) && c != "other" {
			cats = append(cats, c)
		}
	}
	for _, c := range totals.byDesc(totals.keys) {
		if !trIn(c, cats) && c != "other" {
			cats = append(cats, c)
		}
	}
	keep := cats
	if len(keep) > top {
		keep = keep[:top]
	}
	fold := false
	for _, c := range totals.keys {
		if !trIn(c, keep) {
			fold = true
		}
	}
	per := map[string]*trCount{}
	for _, d := range decades {
		per[d] = newTrCount()
	}
	dated := 0
	for _, r := range rows {
		if r.decade != "" {
			dated++
		}
		v := fn(r)
		p, ok := per[r.decade]
		if v == "" || !ok {
			continue
		}
		if !trIn(v, keep) {
			v = "other"
		}
		p.add(v, 1)
	}
	outRows := []any{}
	for _, d := range decades {
		outRows = append(outRows, grObj{{"decade", d}, {"n", per[d].sum()}, {"by", per[d].obj()}})
	}
	stated := totals.sum()
	catsOut := append([]string{}, keep...)
	if fold {
		catsOut = append(catsOut, "other")
	}
	return grObj{{"cats", catsOut}, {"rows", outRows}, {"stated", stated},
		{"excluded", grObj{{"undated", len(rows) - dated}, {"not_stated", dated - stated}}}}
}

func trCounts(rows []*trRow, key trKeyFn, order []string, top int) grObj {
	c := newTrCount()
	for _, r := range rows {
		if v := key(r); v != "" {
			c.add(v, 1)
		}
	}
	var labels []string
	if order != nil {
		for _, x := range order {
			if c.has(x) {
				labels = append(labels, x)
			}
		}
		var rest []string
		for _, x := range c.keys {
			if !trIn(x, order) {
				rest = append(rest, x)
			}
		}
		labels = append(labels, c.byDesc(rest)...)
	} else {
		labels = c.byDescName()
	}
	shown := labels
	if top > 0 && len(shown) > top {
		shown = labels[:top]
	}
	rest := 0
	for _, x := range labels[len(shown):] {
		rest += c.n[x]
	}
	rs := []any{}
	for _, x := range shown {
		rs = append(rs, grObj{{"label", x}, {"n", c.n[x]}})
	}
	return grObj{{"rows", rs}, {"rest", rest}, {"rest_groups", len(labels) - len(shown)}, {"stated", c.sum()},
		{"total", len(rows)}}
}

func trEDA(rows []*trRow, unit string) grObj {
	hours := make([]int, 24)
	var noHour []*trRow
	for _, r := range rows {
		if r.hour != trNone {
			hours[r.hour]++
		} else {
			noHour = append(noHour, r)
		}
	}
	month := trCounts(rows, func(r *trRow) string {
		if r.month == trNone {
			return ""
		}
		return trMonths[r.month-1]
	}, trMonths, 0)
	m1947, jul := 0, 0
	for _, r := range rows {
		if r.month == 7 && r.year == 1947 {
			m1947++
		}
	}
	for _, x := range month.get("rows").([]any) {
		if o := x.(grObj); o.get("label") == "Jul" {
			jul = o.get("n").(int)
			break
		}
	}
	expl := trCounts(rows, func(r *trRow) string { return r.explanation }, trExplanationOrder, 0)
	resBy := map[string]int{}
	resolvedLike, resolvedWith := 0, 0
	for _, r := range rows {
		if r.outcome == "resolved" || r.outcome == "hoax" {
			resolvedLike++
			if r.explanation != "" {
				resolvedWith++
				resBy[r.explanation]++
			}
		}
	}
	for i, x := range expl.get("rows").([]any) {
		o := x.(grObj)
		expl.get("rows").([]any)[i] = append(o, grKV{"resolved", resBy[o.get("label").(string)]})
	}
	type field struct {
		label string
		fn    func(*trRow) bool
	}
	fields := []field{{"date (year)", func(r *trRow) bool { return r.year != trNone }},
		{"month", func(r *trRow) bool { return r.month != trNone }},
		{"time of day", func(r *trRow) bool { return r.part != "" }}, {"place on the map", func(r *trRow) bool { return r.placed }},
		{"country", func(r *trRow) bool { return r.country != "" }}, {"shape", func(r *trRow) bool { return r.shape != "" }},
		{"colour", func(r *trRow) bool { return r.color != "" }}, {"duration", func(r *trRow) bool { return r.dura != "" }},
		{"sensors", func(r *trRow) bool { return r.evidence != "" }},
		{"number of witnesses", func(r *trRow) bool { return r.witnesses != "" }},
		{"kind of witness", func(r *trRow) bool { return r.kind != "" }}, {"outcome", func(r *trRow) bool { return r.outcome != "" }},
		{"explanation", func(r *trRow) bool { return r.explanation != "" }}}
	comp := []any{}
	for _, f := range fields {
		n := 0
		for _, r := range rows {
			if f.fn(r) {
				n++
			}
		}
		comp = append(comp, grObj{{"label", f.label}, {"n", n}})
	}
	sumH := 0
	for _, h := range hours {
		sumH += h
	}
	months := append(append(grObj{}, month...), grKV{"jul_1947", m1947}, grKV{"jul", jul})
	expls := append(append(grObj{}, expl...), grKV{"resolved_total", resolvedLike}, grKV{"resolved_with", resolvedWith})
	return grObj{
		{"completeness", grObj{{"total", len(rows)}, {"rows", comp}}},
		{"hours", grObj{{"counts", hours}, {"stated", sumH},
			{"words", trCounts(noHour, func(r *trRow) string { return r.part }, trPartOrder, 0)}, {"total", len(rows)}}},
		{"months", months},
		{"countries", trCounts(rows, func(r *trRow) string { return r.country }, nil, 12)},
		{"explanations", expls},
		{"unit", unit},
	}
}

// trMedian: Python's _median; ints in, the middle value (or the mean of the two middle ones, a float).
func trMedian(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	n := len(s)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

func trWaves(rows []*trRow) grObj {
	by := map[int][]*trRow{}
	lo, hi := 0, 0
	for _, r := range rows {
		if r.year != trNone && r.year >= 1900 {
			if len(by) == 0 {
				lo, hi = r.year, r.year
			}
			lo, hi = min(lo, r.year), max(hi, r.year)
			by[r.year] = append(by[r.year], r)
		}
	}
	if len(by) == 0 {
		return grObj{{"series", []any{}}, {"waves", []any{}}, {"dated", 0}}
	}
	n := func(y int) int { return len(by[y]) }
	series, found := []any{}, []any{}
	dated := 0
	for y := lo; y <= hi; y++ {
		dated += n(y)
		var win []float64
		for x := y - 5; x <= y+5; x++ {
			if x != y {
				v := 0
				if x >= lo && x <= hi {
					v = n(x)
				}
				win = append(win, float64(v))
			}
		}
		med := trMedian(win)
		dev := make([]float64, len(win))
		for i, v := range win {
			dev[i] = math.Abs(v - med)
		}
		mad := trMedian(dev)
		spread := math.Max(math.Max(1.4826*mad, math.Sqrt(math.Max(med, 1.0))), 1.0)
		score := (float64(n(y)) - med) / spread
		wave := score >= 3.0 && n(y) >= 20 && float64(n(y)) >= 2*med
		series = append(series, grObj{{"year", y}, {"n", n(y)}, {"expected", med}, {"wave", wave}})
		if wave {
			rs := by[y]
			countries, colls := newTrCount(), newTrCount()
			reports := 0
			for _, r := range rs {
				if r.country != "" {
					countries.add(r.country, 1)
				}
				for _, c := range r.collsOf() {
					colls.add(c, 1)
				}
				reports += len(r.ids)
			}
			inc := len(rs)
			if rs[0].nReports == 0 {
				keys := map[trGroupKey]bool{}
				for _, r := range rs {
					keys[trKeyOf(r)] = true
				}
				inc = len(keys)
			}
			found = append(found, grObj{{"year", y}, {"n", n(y)}, {"expected", med}, {"score", pyRound(score, 1)},
				{"reports", reports}, {"incidents", inc}, {"countries", trTop(countries, 3)},
				{"collections", trTop(colls, 3)}, {"with_country", countries.sum()}})
		}
	}
	return grObj{{"series", series}, {"waves", found}, {"dated", dated}}
}

var trRepeatOrder = []string{"1 report", "2", "3", "4–5", "6–10", "11 or more"}
var trDocsOrder = []string{"1 document", "2", "3", "4 or more"}

type trEvent struct {
	date, place, country, summary *string
}

func ns(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func trRepeats(reports []*trRow, events map[int64]trEvent, top int) grObj {
	idx := map[int64]int{}
	var eids []int64
	var groups [][]*trRow
	loose := 0
	for _, r := range reports {
		if r.event < 0 {
			loose++
			continue
		}
		g, ok := idx[r.event]
		if !ok {
			g = len(groups)
			idx[r.event] = g
			groups = append(groups, nil)
			eids = append(eids, r.event)
		}
		groups[g] = append(groups[g], r)
	}
	rb := func(k int) string {
		switch {
		case k == 1:
			return "1 report"
		case k <= 3:
			return strconv.Itoa(k)
		case k <= 5:
			return "4–5"
		case k <= 10:
			return "6–10"
		}
		return "11 or more"
	}
	ndocsOr := func(r *trRow, d int) int {
		if r.ndocs == trNone || r.ndocs == 0 {
			return d
		}
		return r.ndocs
	}
	db := func(k int) string {
		switch {
		case k <= 1:
			return "1 document"
		case k <= 3:
			return strconv.Itoa(k)
		}
		return "4 or more"
	}
	repC, docC := map[string]int{}, map[string]int{}
	inInc, multi := 0, 0
	for _, rs := range groups {
		repC[rb(len(rs))]++
		docC[db(ndocsOr(rs[0], 1))]++
		inInc += len(rs)
		if ndocsOr(rs[0], 1) >= 2 {
			multi++
		}
	}
	order := make([]int, len(groups))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ga, gb := groups[order[a]], groups[order[b]]
		if len(ga) != len(gb) {
			return len(ga) > len(gb)
		}
		if da, dbb := ndocsOr(ga[0], 0), ndocsOr(gb[0], 0); da != dbb {
			return da > dbb
		}
		return eids[order[a]] < eids[order[b]]
	})
	tops := []any{}
	for i, g := range order {
		if i >= top {
			break
		}
		rs := groups[g]
		eid := eids[g]
		cs := map[string]bool{}
		for _, r := range rs {
			cs[r.coll] = true
		}
		colls := make([]string, 0, len(cs))
		for c := range cs {
			colls = append(colls, c)
		}
		sort.Strings(colls)
		meta, ok := events[eid]
		var date, place, country any
		summary := ""
		if ok {
			date, place, country = ns(meta.date), ns(meta.place), ns(meta.country)
			summary = pyCut(sp(meta.summary), 160)
		}
		tops = append(tops, grObj{{"event", eid}, {"reports", len(rs)}, {"documents", ndocsOr(rs[0], 1)},
			{"collections", colls}, {"date", date}, {"place", place}, {"country", country}, {"summary", summary}})
	}
	br, bd := []any{}, []any{}
	for _, k := range trRepeatOrder {
		br = append(br, grObj{{"label", k}, {"n", repC[k]}})
	}
	for _, k := range trDocsOrder {
		bd = append(bd, grObj{{"label", k}, {"n", docC[k]}})
	}
	return grObj{{"incidents", len(groups)}, {"in_incidents", inInc}, {"loose", loose}, {"by_reports", br},
		{"by_documents", bd}, {"multi_doc", multi}, {"top", tops}}
}

var trSkyOutcomes = []struct {
	label string
	keys  []string
}{{"unresolved", []string{"unresolved"}}, {"resolved or hoax", []string{"resolved", "hoax"}},
	{"insufficient data", []string{"insufficient data"}}}

func trRateObj(k, n int) (float64, float64, any) {
	lo, hi := trWilson(k, n)
	var rate any = 0
	if n > 0 {
		rate = float64(k) / float64(n)
	}
	return lo, hi, rate
}

// trFlagStats is the by_outcome / by_decade breakdown that sky() and context_checks() share.
func trFlagStats(pool []*trRow, on func(*trRow) bool) (int, []any, []any) {
	k := 0
	for _, r := range pool {
		if on(r) {
			k++
		}
	}
	byOut := []any{}
	for _, so := range trSkyOutcomes {
		kk, n := 0, 0
		for _, r := range pool {
			if trIn(r.outcome, so.keys) {
				n++
				if on(r) {
					kk++
				}
			}
		}
		l2, h2, rate := trRateObj(kk, n)
		byOut = append(byOut, grObj{{"label", so.label}, {"k", kk}, {"n", n}, {"rate", rate}, {"lo", l2}, {"hi", h2},
			{"small", n < trSmallN}})
	}
	decs := map[string]bool{}
	for _, r := range pool {
		if r.decade != "" {
			decs[r.decade] = true
		}
	}
	byDec := []any{}
	for _, d := range trDecadeOrder(decs) {
		kk, n := 0, 0
		for _, r := range pool {
			if r.decade == d {
				n++
				if on(r) {
					kk++
				}
			}
		}
		byDec = append(byDec, grObj{{"decade", d}, {"k", kk}, {"n", n}, {"small", n < trSmallN}})
	}
	return k, byOut, byDec
}

func trSkyAgg(rows []*trRow) grObj {
	var checked []*trRow
	basis := map[string]int{}
	for _, r := range rows {
		if r.sky != nil {
			checked = append(checked, r)
			basis[r.sky.basis]++
		}
	}
	out := []any{}
	for fi, f := range trSkyFlags {
		var pool []*trRow
		for _, r := range checked {
			if !trSkyTimed[f] || r.sky.basis == "clock" {
				pool = append(pool, r)
			}
		}
		k, byOut, byDec := trFlagStats(pool, func(r *trRow) bool { return r.sky.flags[fi] })
		lo, hi, rate := trRateObj(k, len(pool))
		out = append(out, grObj{{"flag", f}, {"timed", trSkyTimed[f]}, {"k", k}, {"n", len(pool)}, {"rate", rate},
			{"lo", lo}, {"hi", hi}, {"by_outcome", byOut}, {"by_decade", byDec}})
	}
	return grObj{{"total", len(rows)}, {"checked", len(checked)},
		{"basis", grObj{{"clock", basis["clock"]}, {"approx", basis["approx"]}, {"date", basis["date"]}}}, {"flags", out}}
}

func trContextChecks(rows []*trRow) grObj {
	var have []*trRow
	var srcs []string
	status := map[string]*trCount{}
	for _, r := range rows {
		if r.ctx == nil {
			continue
		}
		have = append(have, r)
		for i, st := range r.ctx.status {
			if st == "" {
				continue
			}
			src := trCtxStatusSrc[i]
			if status[src] == nil {
				status[src] = newTrCount()
				srcs = append(srcs, src)
			}
			status[src].add(st, 1)
		}
	}
	stObj := grObj{}
	for _, s := range srcs {
		stObj = append(stObj, grKV{s, status[s].obj()})
	}
	out := []any{}
	allDec := map[string]bool{}
	for fi, f := range trCtxFlags {
		var pool []*trRow
		for _, r := range have {
			if r.ctx.flags[fi] >= 0 {
				pool = append(pool, r)
			}
		}
		k, byOut, byDec := trFlagStats(pool, func(r *trRow) bool { return r.ctx.flags[fi] == 1 })
		lo, hi, rate := trRateObj(k, len(pool))
		item := grObj{{"flag", f}, {"source", trCtxSources[fi]}, {"k", k}, {"n", len(pool)}, {"rate", rate},
			{"lo", lo}, {"hi", hi}, {"small", len(pool) < trSmallN}, {"by_outcome", byOut}, {"by_decade", byDec}}
		if fi == 1 {
			var ch []float64
			for _, r := range pool {
				if r.ctx.hasChance {
					ch = append(ch, r.ctx.chance)
				}
			}
			var chance any
			if len(ch) > 0 {
				chance = pySum(ch) / float64(len(ch))
			}
			item = append(item, grKV{"chance", chance})
		}
		for _, x := range byDec {
			if o := x.(grObj); o.get("n").(int) > 0 {
				allDec[o.get("decade").(string)] = true
			}
		}
		out = append(out, item)
	}
	return grObj{{"total", len(rows)}, {"with", len(have)}, {"status", stObj}, {"flags", out},
		{"decades", trDecadeOrder(allDec)}}
}

func trNullCheck(counts []int) grObj {
	tot := 0
	for _, c := range counts {
		tot += c
	}
	exp := float64(tot) / float64(len(counts))
	chi2 := 0.0
	if exp != 0 {
		terms := make([]float64, len(counts))
		for i, c := range counts {
			d := float64(c) - exp
			terms[i] = d * d / exp
		}
		chi2 = pySum(terms)
	}
	var crit any
	switch len(counts) - 1 {
	case 6:
		crit = 12.59
	case 7:
		crit = 14.07
	}
	return grObj{{"counts", counts}, {"total", tot}, {"expected", exp}, {"chi2", pyRound(chi2, 1)},
		{"df", len(counts) - 1}, {"crit05", crit}}
}

func trDurations(rows []*trRow) grObj {
	stated, parsed := 0, 0
	c := map[string]int{}
	var secs []float64
	for _, r := range rows {
		if r.dura == "" {
			continue
		}
		stated++
		if r.hasDur {
			parsed++
			c[trDurationBin(r.durS)]++
			secs = append(secs, r.durS)
		}
	}
	rs := []any{}
	for _, k := range trDurationOrder {
		rs = append(rs, grObj{{"label", k}, {"n", c[k]}})
	}
	var med any
	if len(secs) > 0 {
		med = trMedian(secs)
	}
	return grObj{{"rows", rs}, {"stated", stated}, {"parsed", parsed}, {"total", len(rows)}, {"median_s", med}}
}

var trQualityFields = []struct {
	label string
	fn    func(*trRow) bool
}{{"year", func(r *trRow) bool { return r.year != trNone }}, {"full date", func(r *trRow) bool { return r.dow != trNone }},
	{"place on map", func(r *trRow) bool { return r.placed }}, {"country", func(r *trRow) bool { return r.country != "" }},
	{"time of day", func(r *trRow) bool { return r.part != "" }}, {"shape", func(r *trRow) bool { return r.shape != "" }},
	{"sensors", func(r *trRow) bool { return r.evidence != "" }}, {"duration", func(r *trRow) bool { return r.dura != "" }},
	{"outcome", func(r *trRow) bool { return r.outcome != "" }}}

type trReview struct {
	coll               string
	ok, fixed, dropped int64
}

func trQuality(prepared []trRow, review []trReview) grObj {
	rev := map[string]trReview{}
	for _, r := range review {
		rev[r.coll] = r
	}
	by := map[string][]*trRow{}
	var order []string
	for i := range prepared {
		r := &prepared[i]
		if _, ok := by[r.coll]; !ok {
			order = append(order, r.coll)
		}
		by[r.coll] = append(by[r.coll], r)
	}
	sort.SliceStable(order, func(i, j int) bool { return len(by[order[i]]) > len(by[order[j]]) })
	out := []any{}
	for _, c := range order {
		rs := by[c]
		located := 0
		fields := grObj{}
		counts := make([]int, len(trQualityFields))
		for _, r := range rs {
			if r.located {
				located++
			}
			for i, f := range trQualityFields {
				if f.fn(r) {
					counts[i]++
				}
			}
		}
		for i, f := range trQualityFields {
			fields = append(fields, grKV{f.label, counts[i]})
		}
		q := rev[c]
		out = append(out, grObj{{"coll", c}, {"reports", len(rs)}, {"located", located}, {"ok", q.ok}, {"fixed", q.fixed},
			{"dropped", q.dropped}, {"fields", fields}})
	}
	labels := []string{}
	for _, f := range trQualityFields {
		labels = append(labels, f.label)
	}
	return grObj{{"rows", out}, {"fields", labels}}
}

// ---------------------------------------------------------------- source coverage

var trCollNotes = []struct {
	pats []string
	note string
}{
	{[]string{"nuforc"}, "self-reported to NUFORC; not investigated or adjudicated"},
	{[]string{"blue book", "bluebook"}, "US Air Force case index; Project Blue Book closed in December 1969"},
	{[]string{"condon"}, "the Condon study (University of Colorado) ran 1966–68"},
	{[]string{"aaro"}, "AARO was set up in 2022"},
	{[]string{"geipan"}, "French CNES office; each case graded A–D"},
	{[]string{"pursue"}, "US government records released under PURSUE"},
}

func trCollNote(name string) string {
	n := strings.ToLower(name)
	for _, c := range trCollNotes {
		if trAnyIn(n, c.pats) {
			return c.note
		}
	}
	return ""
}

type trCov struct {
	coll              string
	n, undated, dated int
	years             map[int]int
	ys                []int // sorted
	note              string
}

func trCoverage(rows []*trRow, colls []string) grObj {
	by := map[string]*trCov{}
	for _, r := range rows {
		for _, c := range r.collsOf() {
			s := by[c]
			if s == nil {
				s = &trCov{coll: c, years: map[int]int{}}
				by[c] = s
			}
			s.n++
			if r.year == trNone {
				s.undated++
			} else {
				s.years[r.year]++
			}
		}
	}
	var order []string
	for _, c := range colls {
		if by[c] != nil {
			order = append(order, c)
		}
	}
	var rest []string
	for c := range by {
		if !trIn(c, colls) {
			rest = append(rest, c)
		}
	}
	sort.Strings(rest)
	order = append(order, rest...)
	out := []any{}
	var covs []*trCov
	lo, hi := trNone, trNone
	for _, c := range order {
		x := by[c]
		for y, v := range x.years {
			x.ys = append(x.ys, y)
			x.dated += v
		}
		sort.Ints(x.ys)
		x.note = trCollNote(c)
		var core, first, last, peak any
		if len(x.ys) > 0 {
			acc, loY, hiY := 0, trNone, trNone
			for _, y := range x.ys {
				acc += x.years[y]
				if loY == trNone && float64(acc) >= 0.05*float64(x.dated) {
					loY = y
				}
				if hiY == trNone && float64(acc) >= 0.95*float64(x.dated) {
					hiY = y
				}
			}
			core = []any{trOptInt(loY), trOptInt(hiY)}
			first, last = x.ys[0], x.ys[len(x.ys)-1]
			pk := x.ys[0]
			for _, y := range x.ys {
				if x.years[y] > x.years[pk] {
					pk = y
				}
			}
			peak = pk
			if lo == trNone || x.ys[0] < lo {
				lo = x.ys[0]
			}
			if hi == trNone || x.ys[len(x.ys)-1] > hi {
				hi = x.ys[len(x.ys)-1]
			}
		}
		years := grObj{}
		for _, y := range x.ys {
			years = append(years, grKV{strconv.Itoa(y), x.years[y]})
		}
		var note any
		if x.note != "" {
			note = x.note
		}
		out = append(out, grObj{{"coll", c}, {"n", x.n}, {"undated", x.undated}, {"dated", x.dated}, {"first", first},
			{"last", last}, {"core", core}, {"peak", peak}, {"years", years}, {"note", note}})
		covs = append(covs, x)
	}
	return grObj{{"rows", out}, {"from", trOptInt(lo)}, {"to", trOptInt(hi)}, {"caption", trCoverageCaption(covs, hi, 10)}}
}

func trOptInt(v int) any {
	if v == trNone {
		return nil
	}
	return v
}

func trCoverageCaption(rows []*trCov, latest, window int) string {
	total := 0
	perYear := map[int]int{}
	for _, x := range rows {
		total += x.dated
		for y, v := range x.years {
			perYear[y] += v
		}
	}
	if total == 0 || latest == trNone {
		return ""
	}
	sorted := append([]*trCov(nil), rows...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].dated > sorted[j].dated })
	var best *trCov
	var end int
	var before, after float64
	for _, x := range sorted {
		if len(x.ys) == 0 || float64(x.dated) < 0.15*float64(total) || x.ys[len(x.ys)-1] > latest-5 {
			continue
		}
		end = x.ys[len(x.ys)-1]
		b := 0
		for y := end - window + 1; y <= end; y++ {
			b += perYear[y]
		}
		before = float64(b) / float64(window)
		a := 0
		top := min(latest, end+window)
		for y := end + 1; y <= top; y++ {
			a += perYear[y]
		}
		after = float64(a) / float64(max(1, top-end))
		if before != 0 && after < 0.5*before {
			best = x
			break
		}
	}
	if best == nil {
		return ""
	}
	afterOf := func(x *trCov) int {
		t := 0
		for y, v := range x.years {
			if y > end {
				t += v
			}
		}
		return t
	}
	afterTotal := 0
	for _, x := range rows {
		afterTotal += afterOf(x)
	}
	if afterTotal == 0 {
		afterTotal = 1
	}
	var later []string
	for _, x := range rows {
		if x != best && float64(afterOf(x)) >= 0.1*float64(afterTotal) {
			later = append(later, x.coll)
		}
	}
	first := "The drop after " + strconv.Itoa(end) + " reflects the sources: " + best.coll + " ends in " + strconv.Itoa(end)
	if best.note != "" && strings.Contains(best.note, "closed") {
		parts := strings.Split(best.note, "; ")
		first += " (" + parts[len(parts)-1] + ")"
	}
	tail := "(about " + pyCommas0(after) + " a year in the next " + strconv.Itoa(window) + " years, against " +
		pyCommas0(before) + " before)"
	var rest string
	if len(later) > 0 && after >= 0.1*before {
		rest = ", and after it mainly " + strings.Join(later, ", ") + " contribute " + tail
	} else {
		rest = ", and no source in the library collects ordinary reports for most later years " + tail
	}
	return first + rest + ". Counts per year follow what was collected, not how much was seen."
}

// ---------------------------------------------------------------- flows (Sankey)

var trSankeyKeys = []string{"collection", "decade", "sensors", "kind", "shape", "outcome", "explanation"}
var trSankeyTitles = map[string]string{"collection": "Collection", "decade": "Decade", "sensors": "Sensors",
	"kind": "Kind of witness", "shape": "Shape", "outcome": "Outcome", "explanation": "Explanation given"}
var trSankeyFns = map[string]trKeyFn{"collection": func(r *trRow) string { return r.coll },
	"decade": func(r *trRow) string { return r.decade }, "sensors": func(r *trRow) string { return r.evidence },
	"kind": func(r *trRow) string { return r.kind }, "shape": func(r *trRow) string { return r.shape },
	"outcome": func(r *trRow) string { return r.outcome }, "explanation": func(r *trRow) string { return r.explanation }}
var trSankeyDefault = []string{"collection", "sensors", "outcome"}
var trSankeyOrder = map[string][]string{"sensors": trEvidenceOrder, "outcome": trOutcomeOrder, "shape": trShapeOrder,
	"explanation": trExplanationOrder}

const trSankeyTop = 8
const trNotStated = "not stated"

func trSankeyStages(v string) []string {
	var out []string
	for _, k := range strings.Split(v, ",") {
		k = grStrip(k)
		if _, ok := trSankeyFns[k]; ok && !trIn(k, out) {
			out = append(out, k)
		}
	}
	if len(out) >= 2 {
		if len(out) > 4 {
			out = out[:4]
		}
		return out
	}
	return append([]string(nil), trSankeyDefault...)
}

func trSankeyKeep(rows []*trRow, stages []string, top int) map[string]map[string]bool {
	keep := map[string]map[string]bool{}
	for _, st := range stages {
		fn := trSankeyFns[st]
		c := newTrCount()
		for _, r := range rows {
			if v := fn(r); v != "" {
				c.add(v, 1)
			}
		}
		ks := c.byDescName()
		if st != "decade" && len(ks) > top {
			ks = ks[:top]
		}
		m := map[string]bool{}
		for _, k := range ks {
			m[k] = true
		}
		keep[st] = m
	}
	return keep
}

// trSankeyKeepList is keep[st] as the ordered list Python holds.
func trSankeyKeepList(rows []*trRow, st string, top int) []string {
	fn := trSankeyFns[st]
	c := newTrCount()
	for _, r := range rows {
		if v := fn(r); v != "" {
			c.add(v, 1)
		}
	}
	ks := c.byDescName()
	if st != "decade" && len(ks) > top {
		ks = ks[:top]
	}
	return ks
}

func trSankeyValue(r *trRow, st string, keep map[string]map[string]bool, missing bool) (string, bool) {
	v := trSankeyFns[st](r)
	if v == "" {
		if missing {
			return trNotStated, true
		}
		return "", false
	}
	if keep[st][v] {
		return v, true
	}
	return "other", true
}

func trSankey(rows []*trRow, stages []string, missing bool, colls []string, top int) grObj {
	keepL := map[string][]string{}
	keep := map[string]map[string]bool{}
	for _, st := range stages {
		keepL[st] = trSankeyKeepList(rows, st, top)
		keep[st] = map[string]bool{}
		for _, v := range keepL[st] {
			keep[st][v] = true
		}
	}
	oi := trIndex(stages, "outcome")
	byOutcome := oi >= 0
	var paths [][]string
	excluded := 0
	for _, r := range rows {
		vals := make([]string, len(stages))
		ok := true
		for i, st := range stages {
			v, has := trSankeyValue(r, st, keep, missing)
			if !has {
				ok = false
				break
			}
			vals[i] = v
		}
		if !ok {
			excluded++
			continue
		}
		paths = append(paths, vals)
	}
	type nk struct {
		i int
		v string
	}
	index := map[nk]int{}
	nodes := []any{}
	missingShown := 0
	for i, st := range stages {
		counts := map[string]int{}
		for _, p := range paths {
			counts[p[i]]++
		}
		order := trSankeyOrder[st]
		if st == "collection" && len(colls) > 0 {
			order = colls
		}
		if st == "decade" {
			ds := map[string]bool{}
			for v := range counts {
				if v != "other" && v != trNotStated {
					ds[v] = true
				}
			}
			order = trDecadeOrder(ds)
		}
		var named []string
		for _, v := range keepL[st] {
			if _, ok := counts[v]; ok {
				named = append(named, v)
			}
		}
		if len(order) > 0 {
			var a, b []string
			for _, v := range order {
				if trIn(v, named) {
					a = append(a, v)
				}
			}
			for _, v := range named {
				if !trIn(v, order) {
					b = append(b, v)
				}
			}
			named = append(a, b...)
		}
		for _, v := range []string{"other", trNotStated} {
			if _, ok := counts[v]; ok {
				named = append(named, v)
			}
		}
		for _, v := range named {
			index[nk{i, v}] = len(nodes)
			kind := "value"
			if v == trNotStated {
				kind = "missing"
				missingShown++
			} else if v == "other" && !keep[st][v] {
				kind = "other"
			}
			nodes = append(nodes, grObj{{"stage", i}, {"label", v}, {"n", counts[v]}, {"kind", kind}})
		}
	}
	type lk struct {
		a, b int
		o    string
		hasO bool
	}
	links := map[lk]int{}
	for _, p := range paths {
		var o string
		if byOutcome {
			o = p[oi]
		}
		for i := 0; i+1 < len(stages); i++ {
			links[lk{index[nk{i, p[i]}], index[nk{i + 1, p[i+1]}], o, byOutcome}]++
		}
	}
	lks := make([]lk, 0, len(links))
	for k := range links {
		lks = append(lks, k)
	}
	strO := func(k lk) string {
		if !k.hasO {
			return "None"
		}
		return k.o
	}
	sort.Slice(lks, func(i, j int) bool {
		a, b := lks[i], lks[j]
		if a.a != b.a {
			return a.a < b.a
		}
		if a.b != b.b {
			return a.b < b.b
		}
		return strO(a) < strO(b)
	})
	linkOut := []any{}
	for _, k := range lks {
		var o any
		if k.hasO {
			o = k.o
		}
		linkOut = append(linkOut, grObj{{"source", k.a}, {"target", k.b}, {"outcome", o}, {"n", links[k]}})
	}
	folded := grObj{}
	for _, st := range stages {
		distinct := map[string]bool{}
		for _, r := range rows {
			if v := trSankeyFns[st](r); v != "" {
				distinct[v] = true
			}
		}
		folded = append(folded, grKV{st, max(0, len(distinct)-len(keepL[st]))})
	}
	stOut, opts := []any{}, []any{}
	for _, st := range stages {
		stOut = append(stOut, grObj{{"key", st}, {"title", trSankeyTitles[st]}})
	}
	for _, k := range trSankeyKeys {
		opts = append(opts, grObj{{"key", k}, {"title", trSankeyTitles[k]}})
	}
	return grObj{{"stages", stOut}, {"options", opts}, {"nodes", nodes}, {"links", linkOut}, {"total", len(paths)},
		{"in_view", len(rows)}, {"excluded", excluded}, {"missing", missing}, {"by_outcome", byOutcome}, {"top", top},
		{"folded", folded}, {"missing_shown", missingShown}}
}

// ---------------------------------------------------------------- how sources compare

var trSourceGroups = []string{"Project Blue Book", "GEIPAN", "Documents and books", "NUFORC (self-reported)"}
var trAdjudicating = trSourceGroups[:3]
var trVerdictOrder = []string{"explained", "insufficient data", "unexplained"}

const trNotStatedV = "not stated"

func trSourceGroup(coll string) string {
	n := strings.ToLower(coll)
	switch {
	case strings.Contains(n, "blue book") || strings.Contains(n, "bluebook"):
		return "Project Blue Book"
	case strings.Contains(n, "geipan"):
		return "GEIPAN"
	case strings.Contains(n, "nuforc"):
		return "NUFORC (self-reported)"
	}
	return "Documents and books"
}

func trVerdict(outcome string) string {
	switch outcome {
	case "resolved", "hoax":
		return "explained"
	case "insufficient data":
		return "insufficient data"
	case "unresolved":
		return "unexplained"
	}
	return trNotStatedV
}

// trFold is web_trends._fold: lower case, NFKD, combining marks dropped.
func trFold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(strings.ToLower(s)) {
		if norm.NFKD.PropertiesString(string(r)).CCC() == 0 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var trGeipanFamilies = []trWords{
	{"hoax", []string{`canular`, `mystification`, `supercherie`, `trucage`, `\bmontage`, `\bfarce`, `fabrication`}},
	{"meteor / comet", []string{`meteor`, `bolide`, `comete`, `etoile filante`, `boule de feu`}},
	{"flares / searchlights", []string{`fusee eclairante`, `projecteur`, `laser`, `sky ?tracer`, `feux? d.artifice`,
		`\bphare`, `animation lumineuse`, `festivit`, `spectacle`}},
	{"balloon / lantern", []string{`ballon`, `lanterne`}},
	{"satellite / rocket / debris", []string{`satellite`, `starlink`, `station spatiale`, `\biss\b`, `iridium`,
		`\bfusee`, `debris`, `lanceur`, `rentree`, `vehicule spatial`}},
	{"star / planet / moon", []string{`venus`, `jupiter`, `saturne`, `\bmars\b`, `planete`, `etoile`, `\blune\b`,
		`astronomique`, `sirius`, `\bastre`}},
	{"aircraft / drone", []string{`avion`, `helicoptere`, `aeronef`, `drone`, `dirigeable`, `planeur`, `\bulm\b`,
		`trafic aerien`, `trainee`, `paramoteur`, `parapente`, `patrouille de france`,
		`man(oe|œ)uvres? aerienne`, `aerien`}},
	{"birds / animals", []string{`oiseau`, `insecte`, `animal`}},
	{"reflection / optical / sensor", []string{`reflet`, `optique`, `poussiere`, `artefact`, `parasite`, `lentille`,
		`defaut`, `capteur`, `pixel`}},
	{"atmospheric / natural light", []string{`foudre`, `aurore`, `nuage`, `atmospherique`, `eclair\b`, `\bhalo`,
		`orage`}},
}
var trGeipanRes = make([]*regexp.Regexp, len(trGeipanFamilies))

func trGeipanFamily(text string) string {
	t := trFold(text)
	if t == "" {
		return ""
	}
	sh := trShadow(t)
	for i, rx := range trGeipanRes {
		if rx.MatchString(sh) {
			return trGeipanFamilies[i].fam
		}
	}
	return "other"
}

type trCmpRow struct {
	*trRow
	g, v, fam string
}

func trGroupShare(rows []*trCmpRow, key func(*trCmpRow) string, cats, groups []string) []any {
	out := []any{}
	for _, g := range groups {
		of := 0
		by := map[string]int{}
		n := 0
		for _, r := range rows {
			if r.g != g {
				continue
			}
			of++
			if v := key(r); v != "" {
				by[v]++
				n++
			}
		}
		bo := grObj{}
		for _, c := range cats {
			if by[c] > 0 {
				bo = append(bo, grKV{c, by[c]})
			}
		}
		out = append(out, grObj{{"group", g}, {"n", n}, {"of", of}, {"by", bo}, {"small", n < trSmallN}})
	}
	return out
}

func trCompare(prepared []trRow, rawExpl map[int64]string, events map[int64]trEvent) grObj {
	rows := make([]*trCmpRow, len(prepared))
	presentSet := map[string]bool{}
	for i := range prepared {
		r := &prepared[i]
		g, v := trSourceGroup(r.coll), trVerdict(r.outcome)
		fam := ""
		if v == "explained" {
			if g == "GEIPAN" {
				if t, ok := rawExpl[r.id]; ok {
					fam = trGeipanFamily(t)
				}
			} else {
				fam = r.explanation
			}
			if fam == "" {
				fam = "other"
			}
			if r.outcome == "hoax" {
				fam = "hoax"
			}
		}
		rows[i] = &trCmpRow{r, g, v, fam}
		presentSet[g] = true
	}
	var present, adj []string
	for _, g := range trSourceGroups {
		if presentSet[g] {
			present = append(present, g)
		}
	}
	for _, g := range trAdjudicating {
		if presentSet[g] {
			adj = append(adj, g)
		}
	}
	byG := map[string][]*trCmpRow{}
	for _, r := range rows {
		byG[r.g] = append(byG[r.g], r)
	}
	outcome := []any{}
	bbRead, bbTotal := 0, 0
	for _, g := range present {
		rr := byG[g]
		cnt := map[string]int{}
		for _, r := range rr {
			cnt[r.v]++
		}
		n := 0
		for _, c := range trVerdictOrder {
			n += cnt[c]
		}
		cis := grObj{}
		if n > 0 {
			for _, c := range trVerdictOrder {
				lo, hi := trWilson(cnt[c], n)
				cis = append(cis, grKV{c, []any{lo, hi}})
			}
		}
		by := grObj{}
		for _, c := range trVerdictOrder {
			by = append(by, grKV{c, cnt[c]})
		}
		outcome = append(outcome, grObj{{"group", g}, {"total", len(rr)}, {"n", n}, {"not_stated", cnt[trNotStatedV]},
			{"by", by}, {"ci", cis}, {"small", n < trSmallN}, {"adjudicating", trIn(g, trAdjudicating)}})
		if g == "Project Blue Book" {
			bbRead, bbTotal = n, len(rr)
		}
	}
	var explained []*trCmpRow
	for _, r := range rows {
		if r.v == "explained" && trIn(r.g, adj) {
			explained = append(explained, r)
		}
	}
	expl := trGroupShare(explained, func(r *trCmpRow) string { return r.fam }, trExplanationOrder, adj)
	decSet := map[string]bool{}
	for _, r := range rows {
		if r.decade != "" && r.v != trNotStatedV && trIn(r.g, adj) {
			decSet[r.decade] = true
		}
	}
	decs := trDecadeOrder(decSet)
	byDecade := []any{}
	hidden := 0
	for _, g := range adj {
		type kn struct{ k, n int }
		per := map[string]*kn{}
		for _, r := range byG[g] {
			if r.v == trNotStatedV || r.decade == "" {
				continue
			}
			x := per[r.decade]
			if x == nil {
				x = &kn{}
				per[r.decade] = x
			}
			x.n++
			if r.v == "unexplained" {
				x.k++
			}
		}
		pts := []any{}
		for _, d := range decs {
			x := per[d]
			if x == nil || x.n == 0 {
				continue
			}
			if x.n < trSmallN {
				hidden++
				continue
			}
			lo, hi := trWilson(x.k, x.n)
			pts = append(pts, grObj{{"decade", d}, {"k", x.k}, {"n", x.n}, {"rate", float64(x.k) / float64(x.n)},
				{"lo", lo}, {"hi", hi}})
		}
		byDecade = append(byDecade, grObj{{"group", g}, {"points", pts}})
	}
	// the same incident in two adjudicating sources
	type evG struct {
		groups []string
		vs     map[string][]string
	}
	evIdx := map[int64]*evG{}
	var evOrder []int64
	for _, r := range rows {
		if r.event >= 0 && trIn(r.g, adj) && r.v != trNotStatedV {
			e := evIdx[r.event]
			if e == nil {
				e = &evG{vs: map[string][]string{}}
				evIdx[r.event] = e
				evOrder = append(evOrder, r.event)
			}
			if _, ok := e.vs[r.g]; !ok {
				e.groups = append(e.groups, r.g)
			}
			e.vs[r.g] = append(e.vs[r.g], r.v)
		}
	}
	type pair struct {
		a, b     string
		n, agree int
	}
	pairIdx := map[[2]string]*pair{}
	var pairs []*pair
	disagree := []any{}
	shared := 0
	for _, eid := range evOrder {
		e := evIdx[eid]
		if len(e.vs) < 2 {
			continue
		}
		shared++
		top := map[string]string{}
		for g, vs := range e.vs {
			cnt := map[string]int{}
			for _, v := range vs {
				cnt[v]++
			}
			best := ""
			for v, c := range cnt {
				if best == "" || c > cnt[best] || (c == cnt[best] && trIndex(trVerdictOrder, v) < trIndex(trVerdictOrder, best)) {
					best = v
				}
			}
			top[g] = best
		}
		var gs []string
		for _, g := range adj {
			if _, ok := top[g]; ok {
				gs = append(gs, g)
			}
		}
		for i := 0; i < len(gs); i++ {
			for j := i + 1; j < len(gs); j++ {
				key := [2]string{gs[i], gs[j]}
				p := pairIdx[key]
				if p == nil {
					p = &pair{a: gs[i], b: gs[j]}
					pairIdx[key] = p
					pairs = append(pairs, p)
				}
				p.n++
				if top[gs[i]] == top[gs[j]] {
					p.agree++
				} else if len(disagree) < 40 {
					meta := events[eid]
					place := ns(meta.place)
					if meta.place == nil || *meta.place == "" {
						place = ns(meta.country)
					}
					disagree = append(disagree, grObj{{"event", eid}, {"date", ns(meta.date)}, {"place", place},
						{"a", gs[i]}, {"va", top[gs[i]]}, {"b", gs[j]}, {"vb", top[gs[j]]}})
				}
			}
		}
	}
	agreement := []any{}
	for _, p := range pairs {
		lo, hi := trWilson(p.agree, p.n)
		agreement = append(agreement, grObj{{"a", p.a}, {"b", p.b}, {"n", p.n}, {"agree", p.agree},
			{"rate", float64(p.agree) / float64(p.n)}, {"lo", lo}, {"hi", hi}, {"small", p.n < trSmallN}})
	}
	describe := grObj{
		{"shape", grObj{{"cats", trShapeOrder}, {"rows", trGroupShare(rows, func(r *trCmpRow) string { return r.shape }, trShapeOrder, present)}}},
		{"evidence", grObj{{"cats", trEvidenceOrder}, {"rows", trGroupShare(rows, func(r *trCmpRow) string { return r.evidence }, trEvidenceOrder, present)}}},
		{"part", grObj{{"cats", trPartOrder}, {"rows", trGroupShare(rows, func(r *trCmpRow) string { return r.part }, trPartOrder, present)}}},
	}
	return grObj{{"groups", orEmpty(present)}, {"adjudicating", orEmpty(adj)}, {"outcome", outcome}, {"explanations", expl},
		{"explanation_order", trExplanationOrder}, {"decades", decs}, {"by_decade", byDecade},
		{"hidden_decades", hidden}, {"agreement", agreement}, {"disagreements", disagree},
		{"incidents_shared", shared}, {"describe", describe},
		{"bluebook", grObj{{"read", bbRead}, {"total", bbTotal}}}, {"small_n", trSmallN}}
}

func orEmpty(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

// ---------------------------------------------------------------- aggregate

type trExtra struct {
	events    map[int64]trEvent
	review    []trReview
	reference []grObj // with "_year" for the filter
	refYears  []int
	geipan    map[int64]string
	incidents []trRow
	quality   grObj
	compare   grObj
}

func trYearIn(y, y0, y1 int) bool {
	return y != trNone && (y0 == trNone || y >= y0) && (y1 == trNone || y <= y1)
}

func trAggregate(prepared []trRow, coll string, y0, y1 int, allColls []string, mode string, extra *trExtra,
	stages []string, missing bool) grObj {
	base := prepared
	if mode == "incidents" {
		if extra != nil && extra.incidents != nil {
			base = extra.incidents
		} else {
			base = trIncidents(prepared)
		}
	}
	var rows []*trRow
	undatedTotal := 0
	for i := range base {
		r := &base[i]
		if r.inColl(coll) {
			rows = append(rows, r)
			if r.year == trNone {
				undatedTotal++
			}
		}
	}
	inColl := len(rows)
	yearFilter := y0 != trNone || y1 != trNone
	if yearFilter {
		var f []*trRow
		for _, r := range rows {
			if trYearIn(r.year, y0, y1) {
				f = append(f, r)
			}
		}
		rows = f
	}
	decSet := map[string]bool{}
	for _, r := range rows {
		if r.decade != "" {
			decSet[r.decade] = true
		}
	}
	decades := trDecadeOrder(decSet)
	colls := allColls
	if len(colls) == 0 {
		cs := map[string]bool{}
		for i := range prepared {
			cs[prepared[i].coll] = true
		}
		for c := range cs {
			colls = append(colls, c)
		}
		sort.Strings(colls)
	}
	vol := map[string]*trCount{}
	for _, d := range decades {
		vol[d] = newTrCount()
	}
	for _, r := range rows {
		if r.decade != "" {
			vol[r.decade].add(r.coll, 1)
		}
	}
	volume := []any{}
	dated := 0
	for _, d := range decades {
		n := vol[d].sum()
		dated += n
		volume = append(volume, grObj{{"decade", d}, {"n", n}, {"by", vol[d].obj()}})
	}
	var stated []*trRow
	unres := 0
	for _, r := range rows {
		if r.outcome != "" {
			stated = append(stated, r)
			if r.outcome == "unresolved" {
				unres++
			}
		}
	}
	lo, hi, rate := trRateObj(unres, len(stated))

	type panel struct {
		key, title, note string
		fn               trKeyFn
		order            []string
		top              int
	}
	panels := []panel{
		{"collection", "By collection",
			"Different populations: declassified records, books written about cases, and AARO's own imagery.",
			func(r *trRow) string { return r.coll }, colls, 0},
		{"witnesses", "Number of witnesses", "Estimated from the free-text witness field: named people, numbers " +
			"and plurals.", func(r *trRow) string { return r.witnesses }, trWitnessOrder, 0},
		{"kind", "Kind of witness", "The eight most common kinds.", func(r *trRow) string { return r.kind }, nil, 8},
		{"evidence", "Sensors", "Instrument types: radar, photo, video/infrared, other.",
			func(r *trRow) string { return r.evidence }, trEvidenceOrder, 0},
		{"corroboration", "Documents reporting the same incident", "From the events table. More documents is not " +
			"more independent witnesses: books often retell the same account.", trCorro,
			[]string{"1 document", "2 documents", "3+ documents", "not grouped into an incident"}, 0},
		{"light", "Sky at the time", "Only reports with a sky check (a full date and a place precise enough).",
			func(r *trRow) string { return r.light }, trLightOrder, 0},
		{"objects", "Number of objects", "As stated in the report; “several” and the like are not counted.",
			func(r *trRow) string { return r.objects }, trObjectOrder, 0},
	}
	var selfRep []string
	for _, c := range colls {
		if strings.Contains(trCollNote(c), "self-reported") {
			selfRep = append(selfRep, c)
		}
	}
	if len(selfRep) > 0 {
		panels[0].note += " " + strings.Join(selfRep, ", ") + ": self-reported and not " +
			"investigated, so its outcomes (if any) are not adjudications."
	}
	for _, r := range rows {
		if r.cls != "" {
			panels = append(panels, panel{"class", "Outside database's grade", "GEIPAN A–D where imported.",
				func(r *trRow) string { return r.cls }, nil, 0})
			break
		}
	}
	byColl := map[string][]*trRow{}
	for _, r := range rows {
		byColl[r.coll] = append(byColl[r.coll], r)
	}
	rates := []any{}
	for _, p := range panels {
		pooled := trRateRows(rows, p.fn, p.order, p.top)
		withField := 0
		for _, r := range stated {
			if p.fn(r) != "" {
				withField++
			}
		}
		within := []any{}
		if p.key != "collection" {
			for _, c := range colls {
				if rr := trRateRows(byColl[c], p.fn, p.order, p.top); len(rr) > 0 {
					within = append(within, grObj{{"coll", c}, {"rows", rr}})
				}
			}
		}
		rates = append(rates, grObj{{"key", p.key}, {"title", p.title}, {"note", p.note}, {"rows", pooled},
			{"within", within}, {"with_field", withField}, {"with_outcome", len(stated)}})
	}
	kinds := newTrCount()
	for i := range prepared {
		if k := prepared[i].kind; k != "" {
			kinds.add(k, 1)
		}
	}
	kindOrder := kinds.byDescName()
	if len(kindOrder) > 7 {
		kindOrder = kindOrder[:7]
	}
	comps := []any{}
	for _, c := range []struct {
		key, title, of string
		order          []string
		top            int
	}{{"shape", "Shape", "a stated shape", trShapeOrder, 7}, {"evidence", "Sensors", "a stated sensor", trEvidenceOrder, 7},
		{"outcome", "Outcome", "a stated outcome", trOutcomeOrder, 7}, {"coll", "Collection", "a collection", colls, 8},
		{"kind", "Kind of witness", "a stated kind of witness", kindOrder, 7},
		{"explanation", "Explanation given", "a stated explanation", trExplanationOrder, 7}} {
		comps = append(comps, append(grObj{{"key", c.key}, {"title", c.title}, {"of", c.of}},
			trComposition(rows, c.key, c.order, decades, c.top)...))
	}
	unit := "reports"
	if mode == "incidents" {
		unit = "incidents"
	}
	var reportsView []*trRow
	for i := range prepared {
		r := &prepared[i]
		if r.inColl(coll) && (!yearFilter || trYearIn(r.year, y0, y1)) {
			reportsView = append(reportsView, r)
		}
	}
	dow, moon := make([]int, 7), make([]int, 8)
	for _, r := range reportsView {
		if r.dow != trNone {
			dow[r.dow]++
		}
		if r.moon8 != trNone {
			moon[r.moon8]++
		}
	}
	var events map[int64]trEvent
	var quality, compare grObj
	var review []trReview
	var geipan map[int64]string
	if extra != nil {
		events, quality, compare, review, geipan = extra.events, extra.quality, extra.compare, extra.review, extra.geipan
	}
	if quality == nil {
		quality = trQuality(prepared, review)
	}
	if compare == nil {
		compare = trCompare(prepared, geipan, events)
	}
	more := grObj{{"waves", trWaves(rows)}, {"repeats", trRepeats(reportsView, events, 15)},
		{"sky", trSkyAgg(reportsView)}, {"context", trContextChecks(reportsView)}, {"durations", trDurations(rows)},
		{"objects", trCounts(rows, func(r *trRow) string { return r.objects }, trObjectOrder, 0)},
		{"dow", append(trNullCheck(dow), grKV{"labels", trDOW})},
		{"moon", append(trNullCheck(moon), grKV{"labels", trMoon8})},
		{"quality", quality}}
	corroborated, reportsTotal := 0, 0
	for _, r := range rows {
		if r.ndocs != trNone && r.ndocs >= 2 {
			corroborated++
		}
		reportsTotal += len(r.ids)
	}
	ref := []any{}
	if extra != nil {
		for i, r := range extra.reference {
			y := extra.refYears[i]
			if (y0 == trNone || y >= y0) && (y1 == trNone || y <= y1) {
				ref = append(ref, r)
			}
		}
	}
	notes := grObj{}
	for _, c := range colls {
		if n := trCollNote(c); n != "" {
			notes = append(notes, grKV{c, n})
		}
	}
	if stages == nil {
		stages = trSankeyDefault
	}
	colors := grObj{{"shape", trShapeOrder}, {"evidence", trEvidenceOrder}, {"outcome", trOutcomeOrder},
		{"part", trPartOrder}, {"explanation", trExplanationOrder}, {"kind", orEmpty(kindOrder)},
		{"objects", trObjectOrder}, {"duration", trDurationOrder}}
	return grObj{
		{"mode", mode}, {"unit", unit}, {"n", len(rows)}, {"in_collection", inColl}, {"undated", undatedTotal},
		{"dated", dated}, {"undated_in_view", len(rows) - dated}, {"year_filter", yearFilter},
		{"collections", orEmpty(colls)}, {"decades", decades}, {"volume", volume},
		{"unresolved", grObj{{"k", unres}, {"n", len(stated)}, {"rate", rate}, {"lo", lo}, {"hi", hi}}},
		{"corroborated", corroborated}, {"reports_total", reportsTotal},
		{"compositions", comps}, {"rates", rates}, {"small_n", trSmallN}, {"fade_n", trFadeN},
		{"colors", colors}, {"eda", trEDA(rows, unit)}, {"more", more},
		{"sankey", trSankey(rows, stages, missing, colls, trSankeyTop)},
		{"coverage", trCoverage(rows, colls)},
		{"reference", ref}, {"coll_notes", notes}, {"compare", compare},
	}
}

// ---------------------------------------------------------------- loading

func (s *Server) trLoadExtra(ctx context.Context) (*trExtra, error) {
	ex := &trExtra{events: map[int64]trEvent{}, geipan: map[int64]string{}}
	rows, err := s.Pool.Query(ctx, "SELECT id, date, place, country, summary FROM events")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var e trEvent
		if err := rows.Scan(&id, &e.date, &e.place, &e.country, &e.summary); err != nil {
			rows.Close()
			return nil, err
		}
		ex.events[id] = e
	}
	rows.Close()
	rows, err = s.Pool.Query(ctx,
		"SELECT coalesce(cl.name, '(no collection)') AS coll, count(*) FILTER (WHERE s.review='ok') AS ok, "+
			"count(*) FILTER (WHERE s.review='fixed') AS fixed, count(*) FILTER (WHERE s.review='dropped') AS dropped "+
			"FROM sightings s JOIN documents d ON d.id=s.document_id LEFT JOIN collections cl ON cl.id=d.collection_id "+
			"GROUP BY 1")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r trReview
		if err := rows.Scan(&r.coll, &r.ok, &r.fixed, &r.dropped); err != nil {
			rows.Close()
			return nil, err
		}
		ex.review = append(ex.review, r)
	}
	rows.Close()
	ex.reference, ex.refYears = s.trReferenceCounts(ctx)
	rows, err = s.Pool.Query(ctx,
		"SELECT s.id, s.explanation FROM sightings s JOIN documents d ON d.id=s.document_id "+
			"JOIN collections cl ON cl.id=d.collection_id WHERE cl.name ILIKE '%geipan%' AND s.explanation IS NOT NULL")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var t string
		if err := rows.Scan(&id, &t); err != nil {
			rows.Close()
			return nil, err
		}
		ex.geipan[id] = t
	}
	rows.Close()
	return ex, rows.Err()
}

// trReferenceCounts: cited yearly totals (table reference_counts) if it exists; nothing on any error.
func (s *Server) trReferenceCounts(ctx context.Context) ([]grObj, []int) {
	var ok bool
	if s.Pool.QueryRow(ctx, "SELECT to_regclass('reference_counts') IS NOT NULL").Scan(&ok); !ok {
		return nil, nil
	}
	rows, err := s.Pool.Query(ctx, "SELECT source, year, count, scope, kind, url, note FROM reference_counts "+
		"WHERE year IS NOT NULL AND count IS NOT NULL ORDER BY source, year")
	if err != nil {
		return nil, nil
	}
	defer rows.Close()
	var out []grObj
	var years []int
	for rows.Next() {
		var src, scope, kind, u, note *string
		var year, count int64
		if rows.Scan(&src, &year, &count, &scope, &kind, &u, &note) != nil {
			return nil, nil
		}
		out = append(out, grObj{{"source", ns(src)}, {"year", year}, {"count", count}, {"scope", ns(scope)},
			{"kind", ns(kind)}, {"url", ns(u)}, {"note", ns(note)}})
		years = append(years, int(year))
	}
	if rows.Err() != nil {
		return nil, nil
	}
	return out, years
}

// ---------------------------------------------------------------- cache (300 s, stale-while-refresh)

type trArgs struct {
	coll    string
	y0, y1  int
	mode    string
	stages  string
	missing bool
}

type trState struct {
	mu       sync.Mutex // guards the fields below
	at       time.Time
	rows     []trRow
	colls    []string
	extra    *trExtra
	results  map[trArgs][]byte
	running  bool
	done     chan struct{} // closed when the running rebuild ends
	lastErr  error
	rebuilds sync.Mutex // one rebuild at a time
}

var trStates sync.Map // *Server -> *trState

func (s *Server) tr() *trState {
	v, _ := trStates.LoadOrStore(s, &trState{})
	return v.(*trState)
}

// trRebuild counts everything into fresh objects, then swaps them in at once.
func (s *Server) trRebuild(ctx context.Context) error {
	t0 := time.Now()
	prepared, err := s.trLoad(ctx)
	if err != nil {
		return err
	}
	extra, err := s.trLoadExtra(ctx)
	if err != nil {
		return err
	}
	tLoad := time.Since(t0)
	firstID := map[string]int{}
	var names []string
	for i := range prepared {
		x := &prepared[i]
		cid := x.collID
		if cid == trNone {
			cid = 1_000_000_000
		}
		cur, ok := firstID[x.coll]
		if !ok {
			cur = 1_000_000_000
			names = append(names, x.coll)
		}
		firstID[x.coll] = min(cur, cid)
	}
	sort.Slice(names, func(i, j int) bool {
		if firstID[names[i]] != firstID[names[j]] {
			return firstID[names[i]] < firstID[names[j]]
		}
		return names[i] < names[j]
	})
	extra.incidents = trIncidents(prepared)
	extra.quality = trQuality(prepared, extra.review)
	extra.compare = trCompare(prepared, extra.geipan, extra.events)
	def := trArgs{"", trNone, trNone, "reports", strings.Join(trSankeyDefault, ","), true}
	res := pyDumpsC(trAggregate(prepared, "", trNone, trNone, names, "reports", extra, trSankeyDefault, true), false)
	log.Printf("trends: %d reports loaded and counted in %.1f s (load %.1f s)", len(prepared),
		time.Since(t0).Seconds(), tLoad.Seconds())
	st := s.tr()
	st.mu.Lock()
	st.at, st.rows, st.colls, st.extra = time.Now(), prepared, names, extra
	st.results = map[trArgs][]byte{def: []byte(res)}
	st.mu.Unlock()
	return nil
}

// trRefresh rebuilds if nothing is counted yet or the count is stale (one rebuild however many ask).
func (s *Server) trRefresh(ctx context.Context) error {
	st := s.tr()
	st.rebuilds.Lock()
	defer st.rebuilds.Unlock()
	st.mu.Lock()
	fresh := st.rows != nil && time.Since(st.at) <= trCacheSeconds*time.Second
	st.mu.Unlock()
	if fresh {
		return nil
	}
	return s.trRebuild(ctx)
}

// trRefreshLater recounts in the background; until it finishes, requests get the previous count.
func (s *Server) trRefreshLater() {
	st := s.tr()
	st.mu.Lock()
	if st.running {
		st.mu.Unlock()
		return
	}
	st.running = true
	st.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		err := s.trRefresh(ctx)
		if err != nil {
			log.Printf("trends: recount failed: %v", err)
		}
		st.mu.Lock()
		st.running, st.lastErr = false, err
		st.mu.Unlock()
	}()
}

// trRows answers from the cache: waits for the first count, recounts in the background when stale.
func (s *Server) trRows(ctx context.Context) ([]trRow, []string, *trExtra, error) {
	st := s.tr()
	st.mu.Lock()
	empty, stale := st.rows == nil, time.Since(st.at) > trCacheSeconds*time.Second
	st.mu.Unlock()
	if empty {
		if err := s.trRefresh(ctx); err != nil {
			return nil, nil, nil, err
		}
	} else if stale {
		s.trRefreshLater()
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.rows, st.colls, st.extra, nil
}

// ---------------------------------------------------------------- page and routes

func (s *Server) registerTrends() {
	s.Handle("/trends", http.HandlerFunc(s.trendsPage))
	s.Handle("/trends/data", http.HandlerFunc(s.trendsData))
}

// trYear is _year(): a 3- or 4-digit year, or trNone.
func trYear(v string) int {
	v = grStrip(v)
	if len(v) < 3 || len(v) > 4 {
		return trNone
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return trNone
		}
	}
	n, _ := strconv.Atoi(v)
	return n
}

func (s *Server) trPageHTML(colls []string, token, title string) string {
	var opts strings.Builder
	for _, c := range colls {
		opts.WriteString("<option>" + H(c) + "</option>")
	}
	p := webassets.Get("trends.html") // chained replaces in Python's order
	p = strings.ReplaceAll(p, "__STYLE__", webassets.Get("style.css"))
	p = strings.ReplaceAll(p, "__TITLE__", H(title))
	p = strings.ReplaceAll(p, "__T__", H(token))
	p = strings.ReplaceAll(p, "__TOPBAR__", webassets.Get("topbar.html")+s.Nav(token, "Trends", "trends", ""))
	p = strings.ReplaceAll(p, "__COLLS__", opts.String())
	p = strings.ReplaceAll(p, "__TOKEN__", grJS(token))
	p = strings.ReplaceAll(p, "__COLLSJSON__", grJS(colls))
	p = strings.ReplaceAll(p, "__SMALLN__", strconv.Itoa(trSmallN))
	p = strings.ReplaceAll(p, "__FADEN__", strconv.Itoa(trFadeN))
	return p
}

func (s *Server) trQuickColls(ctx context.Context) ([]string, error) {
	rows, err := s.Pool.Query(ctx,
		"SELECT coalesce(c.name, '(no collection)') AS coll, min(coalesce(c.id, 1000000000)) AS k "+
			"FROM documents d LEFT JOIN collections c ON c.id = d.collection_id "+
			"WHERE EXISTS (SELECT 1 FROM sightings s WHERE s.document_id = d.id) GROUP BY 1")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type ck struct {
		c string
		k int64
	}
	var got []ck
	for rows.Next() {
		var x ck
		if err := rows.Scan(&x.c, &x.k); err != nil {
			return nil, err
		}
		got = append(got, x)
	}
	sort.Slice(got, func(i, j int) bool {
		if got[i].k != got[j].k {
			return got[i].k < got[j].k
		}
		return got[i].c < got[j].c
	})
	out := []string{}
	for _, x := range got {
		out = append(out, x.c)
	}
	return out, rows.Err()
}

func (s *Server) trendsPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	st := s.tr()
	st.mu.Lock()
	empty := st.rows == nil
	st.mu.Unlock()
	var colls []string
	var err error
	if empty { // first visit since start: draw the page now, count meanwhile
		s.trRefreshLater()
		colls, err = s.trQuickColls(r.Context())
	} else {
		_, colls, _, err = s.trRows(r.Context())
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	page := s.anMarkers(r.Context(), homeLastParam(r, "t"), "/trends", s.trPageHTML(colls, homeLastParam(r, "t"), s.Title))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	pyWriteMaybeGzip(w, r, []byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)))
}

func (s *Server) trendsData(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	prepared, colls, extra, err := s.trRows(r.Context())
	if err != nil {
		anServerErr(w, err)
		return
	}
	mode := "reports"
	if homeLastParam(r, "m") == "incidents" {
		mode = "incidents"
	}
	_, hasSM := r.URL.Query()["sm"]
	stages := trSankeyStages(homeLastParam(r, "sk"))
	args := trArgs{homeLastParam(r, "c"), trYear(homeLastParam(r, "from")), trYear(homeLastParam(r, "to")), mode,
		strings.Join(stages, ","), !hasSM || homeLastParam(r, "sm") != "0"}
	st := s.tr()
	st.mu.Lock()
	res := st.results[args]
	st.mu.Unlock()
	if res == nil { // the same filters again before the next reload: no recount
		res = []byte(pyDumpsC(trAggregate(prepared, args.coll, args.y0, args.y1, colls, mode, extra, stages, args.missing), false))
		st.mu.Lock()
		if st.extra == extra { // not replaced by a rebuild meanwhile
			if len(st.results) >= 64 {
				st.results = map[trArgs][]byte{}
			}
			st.results[args] = res
		}
		st.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	pyWriteMaybeGzip(w, r, res)
}
