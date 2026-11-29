package clijobs

// The report features resemblance.py builds on: families.text_tokens / feature_tokens / describable and the
// facets.py normalisers (shape, part of day, duration, objects, sensors, sky and context flags, country, source
// group, verdict, explanation families). Used by the Go resemblance comparison (stats_resemblance.go).

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// ftRow is one sightings row as resemblance.SQL reads it.
type ftRow struct {
	ID                                                               int64
	Summary, Shape, Color, TimeOfDay, Duration, ObjectCount          *string
	Sensors                                                          []string
	Outcome, Explanation, Country                                    *string
	Year                                                             *int64
	Date, Location                                                   *string
	DocumentID                                                       int64
	PageIdx                                                          *int64
	Coll                                                             string
	SkyBasis, SunAlt                                                 *string
	SkyBodies, SkyMoon, SkyShowers, SkyLaunches, CtxFB, CtxRS, CtxWX []byte
	EventID                                                          *int64
}

func sv(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// famFold is families._fold / facets._fold: lower case, NFKD, combining marks dropped.
func famFold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(PyLower(s)) {
		if norm.NFKD.PropertiesString(string(r)).CCC() != 0 {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ------------------------------------------------------------------ families.py
var famFR = map[string]string{
	"lumiere": "light", "lumieres": "lights", "lumineux": "luminous", "lumineuse": "luminous", "lumineuses": "luminous",
	"boule": "ball", "boules": "balls", "sphere": "sphere", "spherique": "spherical", "rond": "round", "ronde": "round",
	"disque": "disc", "soucoupe": "saucer", "cigare": "cigar", "ovale": "oval", "triangle": "triangle",
	"triangulaire": "triangular", "losange": "diamond", "cylindre": "cylinder", "rectangle": "rectangle",
	"orange": "orange", "orangee": "orange", "orangees": "orange", "rouge": "red", "rouges": "red",
	"blanc": "white", "blanche": "white", "blanches": "white", "vert": "green", "verte": "green", "bleu": "blue",
	"bleue": "blue", "jaune": "yellow", "dore": "golden", "doree": "golden", "brillant": "bright",
	"brillante": "bright", "intense": "intense", "point": "point", "points": "points", "etoile": "star",
	"etoiles": "stars", "ciel": "sky", "nuit": "night", "soir": "evening", "matin": "morning", "jour": "day",
	"avion": "aircraft", "avions": "aircraft", "helicoptere": "helicopter", "ballon": "balloon", "lanterne": "lantern",
	"lanternes": "lanterns", "satellite": "satellite", "satellites": "satellites", "fusee": "rocket",
	"meteore": "meteor", "bolide": "fireball", "silencieux": "silent", "silencieuse": "silent", "bruit": "noise",
	"sifflement": "whistling", "immobile": "stationary", "stationnaire": "stationary", "vitesse": "speed",
	"rapide": "fast", "rapidement": "fast", "lent": "slow", "lente": "slow", "lentement": "slowly",
	"clignotant": "blinking", "clignotante": "blinking", "clignotantes": "blinking", "scintillant": "twinkling",
	"nuage": "cloud", "nuages": "clouds", "horizon": "horizon", "lune": "moon", "venus": "venus", "trainee": "trail",
	"formation": "formation", "alignees": "aligned", "alignes": "aligned", "ligne": "line", "plusieurs": "several",
	"groupe": "group", "disparu": "disappeared", "disparait": "disappeared", "disparition": "disappeared",
	"voiture": "car", "route": "road", "atterrissage": "landing", "trace": "trace", "traces": "traces", "sol": "ground",
	"etre": "being", "etres": "beings", "humanoide": "humanoid", "humanoides": "humanoids", "pilote": "pilot",
	"radar": "radar", "photo": "photo", "photos": "photos", "photographie": "photo", "video": "video",
	"drone": "drone", "drones": "drones", "zigzag": "zigzag", "montee": "climb", "descente": "descent",
	"altitude": "altitude", "hauteur": "height", "objet": "object", "objets": "objects", "forme": "shape",
	"feu": "fire", "flamme": "flame", "halo": "halo", "faisceau": "beam", "rayon": "beam", "projecteur": "searchlight",
	"chaleur": "heat", "panne": "failure", "moteur": "engine", "phares": "headlights", "chien": "dog",
	"animaux": "animals", "enfants": "children", "temoin": "witness", "temoins": "witnesses", "famille": "family",
	"gendarmes": "police", "gendarmerie": "police", "militaire": "military", "base": "base",
}

var (
	famJudgement = set_("explained", "unexplained", "identified", "unidentified", "identification", "explanation", "hoax",
		"resolved", "unresolved", "verdict", "evaluation", "conclusion", "conclusions", "classified",
		"classification", "class", "insufficient", "data", "probable", "probably", "possible", "possibly",
		"blue", "book", "geipan", "nuforc", "case", "file", "report", "reported", "reports", "witness",
		"witnesses", "observed", "observation", "saw", "seen", "described", "describes", "said", "says")
	famStop = set_(strings.Fields(`a an the and or but if of to in on at by for with from into onto over under above below about
after before during between through as is was were be been being are am it its this that these those there here
he she they them his her their we our you your i me my one two three four five six seven eight nine ten
not no yes very more most some any all each other such than then so just also only same while when where which who
whom whose what why how up down out off again further once can could would should will may might must do does
did done has have had having near nearby around approximately about like time times local area
ufo ufos uap uaps sighting sightings sighted spotted noticed looked look looking went back first see saw seeing
appeared seemed got get going came come also still went`)...)
	famDirections = set_(strings.Fields(`north south east west northeast northwest southeast southwest northern southern eastern western
northward southward eastward westward northwards southwards eastwards westwards northerly southerly easterly westerly
nne nnw ene ese sse ssw wnw wsw left right leftward rightward`)...)
	famInstitutions = []string{"air force base", "air national guard", "air force", "air base", "naval air station", "marine corps",
		"coast guard", "afb", "usaf", "raf", "navy", "naval", "army", "nasa", "cia", "fbi", "nicap", "apro",
		"mufon", "pentagon", "aaro", "norad", "faa", "sheriff", "police department", "project blue book",
		"blue book", "condon"}
	famUSStates = []string{"alabama", "alaska", "arizona", "arkansas", "california", "colorado", "connecticut", "delaware",
		"florida", "georgia", "hawaii", "idaho", "illinois", "indiana", "iowa", "kansas", "kentucky", "louisiana",
		"maine", "maryland", "massachusetts", "michigan", "minnesota", "mississippi", "missouri", "montana",
		"nebraska", "nevada", "new hampshire", "new jersey", "new mexico", "new york", "north carolina",
		"north dakota", "ohio", "oklahoma", "oregon", "pennsylvania", "rhode island", "south carolina",
		"south dakota", "tennessee", "texas", "utah", "vermont", "virginia", "washington", "west virginia",
		"wisconsin", "wyoming", "puerto rico"}
	famCountries = []string{"united states", "usa", "america", "american", "canada", "canadian", "united kingdom", "england",
		"britain", "british", "scotland", "wales", "ireland", "france", "french", "germany", "german", "spain",
		"italy", "australia", "australian", "mexico", "mexican", "brazil", "brazilian", "argentina", "chile",
		"russia", "russian", "soviet", "ussr", "china", "chinese", "japan", "japanese", "iran", "iraq", "syria",
		"india", "belgium", "norway", "sweden", "denmark", "netherlands", "portugal", "new zealand", "africa"}
	famPlaces = func() []string { // sorted(..., key=len, reverse=True): stable
		all := append(append(append([]string(nil), famInstitutions...), famUSStates...), famCountries...)
		sort.SliceStable(all, func(i, j int) bool { return len(all[i]) > len(all[j]) })
		return all
	}()
	famWordRe        = regexp.MustCompile(`[a-z][a-z'-]{1,}`)
	famGeipanVerdict = regexp.MustCompile(pyPattern(`(?i)[^.]*\b(geipan|classe|classement|classification|identifi\w*|cas (a|b|c|d)\b)[^.]*\.?`))
	famSilent        = regexp.MustCompile(`\b(sans|aucun|pas de) (bruit|son)\b`)
)

// pyBoundary reports a Python (Unicode) word boundary between position i-1 and i of s.
func pyBoundary(s string, i int) bool {
	before, after := false, false
	if i > 0 {
		r := lastRune(s[:i])
		before = pyWordRune(r)
	}
	if i < len(s) {
		r := []rune(s[i:min(len(s), i+4)])
		after = len(r) > 0 && pyWordRune(r[0])
	}
	return before != after
}

func lastRune(s string) rune {
	r := []rune(s[max(0, len(s)-4):])
	if len(r) == 0 {
		return 0
	}
	return r[len(r)-1]
}

// famPlaceSub is _PLACE_RX.sub(" ", text): \b(alternatives, longest first)\b with Python's Unicode \b.
func famPlaceSub(text string) string {
	var b strings.Builder
	i := 0
	for i < len(text) {
		matched := ""
		if pyBoundary(text, i) {
			for _, p := range famPlaces {
				if strings.HasPrefix(text[i:], p) && pyBoundary(text, i+len(p)) {
					matched = p
					break
				}
			}
		}
		if matched != "" {
			b.WriteByte(' ')
			i += len(matched)
			continue
		}
		_, n := firstRune(text[i:])
		b.WriteString(text[i : i+n])
		i += n
	}
	return b.String()
}

func firstRune(s string) (rune, int) { return utf8.DecodeRuneInString(s) }

func famStripPlaces(text string, r *ftRow) string {
	text = famPlaceSub(text)
	own := map[string]bool{}
	for _, w := range famWordRe.FindAllString(famFold(sv(r.Location)+" "+sv(r.Country)), -1) {
		if len(w) > 3 {
			own[w] = true
		}
	}
	if len(own) > 0 {
		var keep []string
		for _, w := range PyFields(text) {
			if !own[strings.Trim(w, ".,;:!?()\"'")] {
				keep = append(keep, w)
			}
		}
		text = strings.Join(keep, " ")
	}
	return text
}

func famIsFrench(r *ftRow) bool { return strings.Contains(PyLower(r.Coll), "geipan") }

func famDescribable(r *ftRow) bool {
	return !strings.HasPrefix(sv(r.Summary), "Project Blue Book case file")
}

// famTextTokens is families.text_tokens.
func famTextTokens(r *ftRow) []string {
	text := sv(r.Summary)
	if famIsFrench(r) {
		text = famGeipanVerdict.ReplaceAllString(famFold(text), " ")
		text = famSilent.ReplaceAllString(text, " silencieux ")
		var out []string
		for _, w := range famWordRe.FindAllString(text, -1) {
			if en, ok := famFR[w]; ok && !famJudgement[en] {
				out = append(out, en)
			}
		}
		return out
	}
	var out []string
	for _, w := range famWordRe.FindAllString(famStripPlaces(famFold(text), r), -1) {
		s := strings.Trim(w, "'-")
		if !famStop[w] && !famJudgement[w] && !famDirections[w] && len(s) > 2 {
			out = append(out, s)
		}
	}
	return out
}

var pyNonWord = pyre(`\W+`)

func famTok(prefix, v string) string {
	return prefix + strings.Trim(pyNonWord.ReplaceAllString(v, "_"), "_")
}

// famFeatureTokens is families.feature_tokens.
func famFeatureTokens(r *ftRow) []string {
	var out []string
	if sh := fcShapeFamily(sv(r.Shape)); sh != "" {
		out = append(out, famTok("shape_", sh))
	}
	if part, _ := fcPartOfDay(sv(r.TimeOfDay)); part != "" {
		out = append(out, "part_"+strings.SplitN(part, " ", 2)[0])
	}
	if db := fcDurationBin(fcDurationSeconds(sv(r.Duration))); db != "" {
		out = append(out, "dur_"+pyNonWord.ReplaceAllString(db, ""))
	}
	if ob := fcObjectsBucket(r.ObjectCount); ob != "" {
		out = append(out, "obj_"+pyNonWord.ReplaceAllString(ob, ""))
	}
	_, fams := fcSensorFamilies(r.Sensors)
	for _, f := range fams {
		out = append(out, famTok("sensor_", f))
	}
	return out
}

// ------------------------------------------------------------------ facets.py
var fcShapes = []struct {
	fam   string
	words []string
}{
	{"triangle", []string{"triang", "delta", "boomerang", "chevron", "v-shape", "v shape", "wedge"}},
	{"cigar / cylinder", []string{"cigar", "cylind", "tube", "rocket", "torpedo", "pencil"}},
	{"disc", []string{"disc", "disk", "saucer", "plate", "dome", "hat", "round", "circular", "circle"}},
	{"sphere / orb", []string{"sphere", "spher", "orb", "ball", "globe"}},
	{"oval / egg", []string{"oval", "egg", "ellip"}},
	{"light", []string{"light", "fireball", "star", "flash", "glow", "point"}},
	{"rectangle / box", []string{"rectang", "square", "box", "cube", "block"}},
}

func anyIn(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

func fcShapeFamily(v string) string {
	s := PyLower(PyStrip(v))
	switch s {
	case "", "unknown", "unspecified", "none", "n/a", "not stated":
		return ""
	}
	for _, f := range fcShapes {
		if anyIn(s, f.words) {
			return f.fam
		}
	}
	return "other"
}

var fcSensorFams = []struct {
	fam   string
	words []string
}{
	{"radar", []string{"radar"}},
	{"video / infrared", []string{"video", "fmv", "flir", "infrared", "thermal", "night vision", "nods", "ir "}},
	{"photo", []string{"photo", "camera", "film"}},
	{"other instrument", []string{"electronic", "radio", "ground sensor", "satellite", "sonar", "seismic", "magnet",
		"spectro", "instrument", "geiger"}},
}
var fcVisualAids = []string{"visual", "binocular", "telescope", "monocular", "theodolite", "eye"}

// fcSensorFamilies returns (visual?, the instrument families, sorted).
func fcSensorFamilies(sensors []string) (bool, []string) {
	visual := false
	fams := map[string]bool{}
	for _, raw := range sensors {
		s := PyLower(raw) + " "
		hit := false
		for _, f := range fcSensorFams {
			if anyIn(s, f.words) {
				fams[f.fam] = true
				hit = true
				break
			}
		}
		if !hit && anyIn(s, fcVisualAids) {
			visual = true
		}
	}
	return visual, sortedKeys(fams)
}

var (
	fcClock1 = pyre(`\b([01]?\d|2[0-3])[:.h]([0-5]\d)\b`)
	fcClock2 = pyre(`\b([01]?\d|2[0-3])([0-5]\d)\s*(?:hrs|hours|h)\b`)
	fcPM     = regexp.MustCompile(`p\.?m\b`)
	fcAM     = regexp.MustCompile(`a\.?m\b`)
	fcClock3 = pyre(`\b(1[0-2]|[1-9])\s*(a\.?m|p\.?m)\b`)
	fcParts  = []struct {
		part  string
		words []string
	}{
		{"night", []string{"midnight", "late night", "night", "small hours", "pre-dawn", "predawn"}},
		{"evening", []string{"evening", "dusk", "sunset", "twilight", "nightfall"}},
		{"morning", []string{"morning", "dawn", "sunrise", "daybreak", "a.m.", "am "}},
		{"afternoon", []string{"afternoon", "noon", "midday", "p.m.", "pm "}},
		{"daytime (no hour)", []string{"daylight", "daytime", "day"}},
	}
)

func isAZ(b byte) bool { return b >= 'a' && b <= 'z' }

// containsWord is re.search(r"(?<![a-z])w(?![a-z])", s).
func containsWord(s, w string) bool {
	for i := 0; i+len(w) <= len(s); {
		j := strings.Index(s[i:], w)
		if j < 0 {
			return false
		}
		j += i
		if (j == 0 || !isAZ(s[j-1])) && (j+len(w) == len(s) || !isAZ(s[j+len(w)])) {
			return true
		}
		i = j + 1
	}
	return false
}

func pyIntDigits(s string) int {
	n := 0
	for _, r := range s {
		d, _ := digitValue(r)
		n = n*10 + d
	}
	return n
}

// fcPartOfDay is facets.part_of_day: (part, hour or -1).
func fcPartOfDay(v string) (string, int) {
	s := " " + PyLower(PyStrip(v)) + " "
	if PyStrip(s) == "" {
		return "", -1
	}
	for _, u := range []string{" unknown", " unspecified", " not stated", " n/a"} {
		if strings.Contains(s, u) {
			return "", -1
		}
	}
	hour := -1
	m := fcClock1.FindStringSubmatch(s)
	if m == nil {
		m = fcClock2.FindStringSubmatch(s)
	}
	if m != nil {
		hour = pyIntDigits(m[1])
		if fcPM.MatchString(s) && hour < 12 {
			hour += 12
		} else if fcAM.MatchString(s) && hour == 12 {
			hour = 0
		}
	} else if m := fcClock3.FindStringSubmatch(s); m != nil {
		hour = pyIntDigits(m[1]) % 12
		if strings.HasPrefix(m[2], "p") {
			hour += 12
		}
	}
	if hour >= 0 {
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
	for _, p := range fcParts {
		for _, w := range p.words {
			if containsWord(s, strings.TrimSpace(w)) {
				return p.part, -1
			}
		}
	}
	return "", -1
}

var fcWordNum = map[string]float64{"a": 1, "an": 1, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6,
	"seven": 7, "eight": 8, "nine": 9, "ten": 10, "eleven": 11, "twelve": 12, "fifteen": 15, "twenty": 20, "thirty": 30,
	"forty": 40, "forty-five": 45, "fifty": 50, "sixty": 60, "ninety": 90, "a few": 3, "few": 3,
	"several": 4, "a couple of": 2, "couple of": 2}

var (
	fcHalfHour    = regexp.MustCompile(`\bhalf an? hour\b`)
	fcHourAndHalf = regexp.MustCompile(`\b(a|an|one) and a half hours?\b`)
	fcNum         = `(\d+(?:\.\d+)?|a few|a couple of|couple of|few|several|forty-five|[a-z]+)`
	fcUnits       = []struct {
		re   *regexp.Regexp
		mult float64
	}{
		{pyre(fcNum + `(?:\s*(?:-|to|or)\s*` + fcNum + `)?\s*(?:` + `sec(?:ond)?s?|s\b` + `)`), 1},
		{pyre(fcNum + `(?:\s*(?:-|to|or)\s*` + fcNum + `)?\s*(?:` + `min(?:ute)?s?|mins?\b` + `)`), 60},
		{pyre(fcNum + `(?:\s*(?:-|to|or)\s*` + fcNum + `)?\s*(?:` + `h(?:ou)?rs?|hours?|h\b` + `)`), 3600},
		{pyre(fcNum + `(?:\s*(?:-|to|or)\s*` + fcNum + `)?\s*(?:` + `days?` + `)`), 86400},
	}
	fcNumeric = pyre(`^\d+(?:\.\d+)?$`)
)

// fcDurationSeconds is facets.duration_seconds (NaN for None).
func fcDurationSeconds(v string) float64 {
	s := strings.Join(PyFields(strings.ReplaceAll(PyLower(v), "–", "-")), " ")
	if s == "" {
		return math.NaN()
	}
	if fcHalfHour.MatchString(s) {
		return 1800
	}
	if fcHourAndHalf.MatchString(s) {
		return 5400
	}
	for _, u := range fcUnits {
		m := u.re.FindStringSubmatchIndex(s)
		if m == nil {
			continue
		}
		var vals []float64
		for _, g := range []int{1, 2} {
			if m[2*g] < 0 {
				continue
			}
			t := s[m[2*g]:m[2*g+1]]
			if fcNumeric.MatchString(t) {
				f, ok := pyFloat(t)
				if !ok {
					f, _ = strconv.ParseFloat(t, 64)
				}
				vals = append(vals, f)
			} else if n, ok := fcWordNum[t]; ok {
				vals = append(vals, n)
			}
		}
		if len(vals) > 0 {
			sum := 0.0
			for _, x := range vals {
				sum += x
			}
			return sum / float64(len(vals)) * u.mult
		}
	}
	return math.NaN()
}

func fcDurationBin(sec float64) string {
	if math.IsNaN(sec) {
		return ""
	}
	for _, b := range []struct {
		top float64
		lab string
	}{{10, "under 10 s"}, {60, "10–60 s"}, {300, "1–5 min"}, {900, "5–15 min"}, {3600, "15–60 min"},
		{3 * 3600, "1–3 h"}} {
		if sec < b.top {
			return b.lab
		}
	}
	return "over 3 h"
}

var fcLeadingDigits = pyre(`^(\d+)`)

func fcObjectsBucket(v *string) string {
	s := PyLower(PyStrip(sv(v)))
	switch s {
	case "", "unknown", "unspecified", "n/a", "none":
		return ""
	}
	m := fcLeadingDigits.FindStringSubmatch(s)
	if m == nil && anyIn(s, []string{"several", "multiple", "many", "numerous", "few", "group", "dozens", "hundreds",
		"formation", "couple"}) {
		return "several (not counted)"
	}
	var n float64
	if m != nil {
		n = 0
		for _, r := range m[1] {
			d, _ := digitValue(r)
			n = n*10 + float64(d)
		}
	} else {
		k := PyStrip(strings.SplitN(strings.SplitN(s, " or ", 2)[0], "-", 2)[0])
		x, ok := fcWordNum[k]
		if !ok {
			return ""
		}
		n = x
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

var fcOutcomes = []string{"unresolved", "insufficient data", "resolved", "hoax", "under analysis"}

func fcOutcomeNorm(v *string) string {
	s := strings.ReplaceAll(PyLower(PyStrip(sv(v))), "_", " ")
	if s == "" {
		return ""
	}
	for _, o := range fcOutcomes {
		if strings.HasPrefix(s, o) {
			return o
		}
	}
	return s
}

func fcVerdict(outcome string) string {
	switch outcome {
	case "resolved", "hoax":
		return "explained"
	case "insufficient data":
		return "insufficient data"
	case "unresolved":
		return "unexplained"
	}
	return "not stated"
}

var fcExplanations = []struct {
	fam   string
	words []string
}{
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

func fcExplanationFamily(v *string) string {
	s := PyLower(PyStrip(sv(v)))
	switch s {
	case "", "none", "unknown", "n/a", "unexplained", "unidentified":
		return ""
	}
	for _, e := range fcExplanations {
		if anyIn(s, e.words) {
			return e.fam
		}
	}
	return "other"
}

var fcGeipanFamilies = func() []struct {
	fam string
	re  *regexp.Regexp
} {
	raw := []struct {
		fam  string
		pats []string
	}{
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
	out := make([]struct {
		fam string
		re  *regexp.Regexp
	}, len(raw))
	for i, r := range raw {
		out[i].fam, out[i].re = r.fam, pyre(strings.Join(r.pats, "|"))
	}
	return out
}()

func fcGeipanFamily(v *string) string {
	t := famFold(sv(v))
	if t == "" {
		return ""
	}
	for _, g := range fcGeipanFamilies {
		if g.re.MatchString(t) {
			return g.fam
		}
	}
	return "other"
}

var fcBlueBook = regexp.MustCompile(`blue ?book`)

func fcSourceGroup(coll string) string {
	n := PyLower(coll)
	switch {
	case fcBlueBook.MatchString(n):
		return "Project Blue Book"
	case strings.Contains(n, "geipan"):
		return "GEIPAN"
	case strings.Contains(n, "nuforc"):
		return "NUFORC (self-reported)"
	}
	return "Documents and books"
}

var fcCountryAliases = map[string]string{"usa": "United States", "us": "United States", "u.s.": "United States",
	"u.s.a.": "United States", "united states of america": "United States", "america": "United States",
	"uk": "United Kingdom", "u.k.": "United Kingdom", "great britain": "United Kingdom", "england": "United Kingdom",
	"scotland": "United Kingdom", "wales": "United Kingdom", "ussr": "Russia", "soviet union": "Russia"}

func fcCountryNorm(v *string) string {
	s := strings.Join(PyFields(sv(v)), " ")
	switch PyLower(s) {
	case "", "unknown", "unspecified", "n/a", "none":
		return ""
	}
	if a, ok := fcCountryAliases[PyLower(s)]; ok {
		return a
	}
	return s
}

// pyJS is facets._js on a jsonb column: the decoded value, or nil.
func pyJS(b []byte) any {
	if b == nil {
		return nil
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	return v
}

func jsDict(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func jsList(v any) []any {
	l, _ := v.([]any)
	return l
}

// pyTruth is Python truthiness of a decoded JSON value.
func pyTruth(v any) bool {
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

func jsNum(v any, def float64) float64 { // (v or def) for a number
	if f, ok := v.(float64); ok && f != 0 {
		return f
	}
	if b, ok := v.(bool); ok && b {
		return 1
	}
	return def
}

var fcSkyFlagNames = []string{"bright planet up", "Venus up", "Moon up, over half lit", "meteor shower peak (±1 day)",
	"rocket launch within 1,500 km, 3 h before"}

// fcSkyFlags is facets.sky_flags: nil, or the flags (in SKY_FLAGS order) that hold.
func fcSkyFlags(r *ftRow) ([]bool, bool) {
	if r.SkyBasis == nil {
		return nil, false
	}
	var sun *float64
	if r.SunAlt != nil {
		if f, ok := pyFloat(PyStrip(*r.SunAlt)); ok {
			sun = &f
		}
	}
	dim := sun != nil && *sun < -3
	var planets []map[string]any
	for _, b := range jsList(pyJS(r.SkyBodies)) {
		if d := jsDict(b); d != nil && !pyTruth(d["star"]) && jsNum(d["alt"], 0) >= 3 {
			planets = append(planets, d)
		}
	}
	moon := jsDict(pyJS(r.SkyMoon))
	bright, venus := false, false
	for _, b := range planets {
		mag := 9.0
		if f, ok := b["mag"].(float64); ok {
			mag = f
		}
		if mag <= -1.5 {
			bright = true
		}
		if b["name"] == "Venus" {
			venus = true
		}
	}
	moonUp := jsNum(moon["alt"], -90) >= 3 && jsNum(moon["lit"], 0) >= 50
	shower := false
	for _, s := range jsList(pyJS(r.SkyShowers)) {
		if d := jsDict(s); d != nil {
			dfp := 99.0
			if f, ok := d["days_from_peak"].(float64); ok {
				dfp = f
			}
			if math.Abs(dfp) <= 1 && jsNum(d["zhr"], 0) >= 20 {
				shower = true
			}
		}
	}
	launch := false
	for _, l := range jsList(pyJS(r.SkyLaunches)) {
		if d := jsDict(l); d != nil {
			km, ok := d["km"].(float64)
			if ok && km <= 1500 {
				hb := jsNum(d["hours_before"], -1)
				if 0 <= hb && hb <= 3 {
					launch = true
				}
			}
		}
	}
	return []bool{dim && bright, dim && venus, moonUp, shower, launch}, true
}

var fcCtxFlagNames = []string{"large fireball within 60 min (CNEOS)", "scheduled weather-balloon launch within 200 km",
	"mostly cloudy or overcast", "fog or mist likely, or sky obscured", "precipitation"}

// fcCtxFlags is facets.ctx_flags's flags (truthy or not), or false when there is no context check at all.
func fcCtxFlags(r *ftRow) ([]bool, bool) {
	fbv, rsv, wxv := pyJS(r.CtxFB), pyJS(r.CtxRS), pyJS(r.CtxWX)
	if !pyTruth(fbv) && !pyTruth(rsv) && !pyTruth(wxv) {
		return nil, false
	}
	fb, rs, wx := jsDict(fbv), jsDict(rsv), jsDict(wxv)
	ok := func(d map[string]any) bool { return d != nil && d["status"] == "checked" }
	fog := false
	if ok(wx) && (wx["fog_likely"] != nil || wx["obscured"] != nil) {
		fog = pyTruth(wx["fog_likely"]) || pyTruth(wx["obscured"])
	}
	return []bool{ok(fb) && pyTruth(fb["match"]), ok(rs) && pyTruth(rs["match"]), ok(wx) && pyTruth(wx["cloudy"]),
		fog, ok(wx) && pyTruth(wx["precip"])}, true
}

var fcSlugRe = regexp.MustCompile(`[^a-z0-9]+`)

func fcSlug(s string) string { return strings.Trim(fcSlugRe.ReplaceAllString(PyLower(s), "_"), "_") }

// ------------------------------------------------------------------ resemblance.py
// rsLabel is resemblance.label: "unexplained", an explanation family, or "" (None).
func rsLabel(r *ftRow) string {
	v := fcVerdict(fcOutcomeNorm(r.Outcome))
	if v == "unexplained" {
		return "unexplained"
	}
	if v != "explained" {
		return ""
	}
	if PyLower(PyStrip(sv(r.Outcome))) == "hoax" {
		return "hoax"
	}
	if fcSourceGroup(r.Coll) == "GEIPAN" {
		return fcGeipanFamily(r.Explanation)
	}
	return fcExplanationFamily(r.Explanation)
}

// rsFieldTokens is resemblance.field_tokens.
func rsFieldTokens(r *ftRow) []string {
	out := famFeatureTokens(r)
	if sky, ok := fcSkyFlags(r); ok {
		out = append(out, "sky_checked")
		for i, on := range sky {
			if on {
				out = append(out, "sky_"+fcSlug(fcSkyFlagNames[i]))
			}
		}
	}
	if ctx, ok := fcCtxFlags(r); ok {
		for i, on := range ctx {
			if on {
				out = append(out, "ctx_"+fcSlug(fcCtxFlagNames[i]))
			}
		}
	}
	if c := fcCountryNorm(r.Country); c != "" {
		out = append(out, "country_"+fcSlug(c))
	}
	if r.Year != nil && *r.Year != 0 {
		out = append(out, "dec_"+strconv.FormatInt(pyFloorDiv(*r.Year, 10)*10, 10)+"s")
	}
	return append(out, "src_"+fcSlug(fcSourceGroup(r.Coll)))
}

func pyFloorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

var rsCauseWords = regexp.MustCompile(`^(balloon|balloons|lantern|lanterns|venus|jupiter|saturn|mars|sirius|planet|planets|star|stars|moon|meteor|` +
	`meteors|meteorite|fireball|fireballs|bolide|comet|satellite|satellites|starlink|iss|rocket|rockets|booster|` +
	`debris|reentry|re-entry|spacecraft|aircraft|airplane|airplanes|plane|planes|jet|jets|helicopter|helicopters|` +
	`drone|drones|blimp|airship|flare|flares|searchlight|searchlights|spotlight|laser|lasers|bird|birds|insect|` +
	`insects|kite|kites|mirage|reflection|reflections|optical|hoax|hoaxes|prank|fabricated|fake|forgery|exposed|` +
	`astronomical|explanation|explained|identified|attributed|misidentified|misidentification|mistaken|` +
	`conventional|mundane|probably|probable|possibly|likely)$`)

const rsMinTokens = 3

// rsDocument is resemblance.document: (words, fields) or ok=false.
func rsDocument(r *ftRow) (string, string, bool) {
	if !famDescribable(r) {
		return "", "", false
	}
	var words []string
	for _, w := range famTextTokens(r) {
		if !rsCauseWords.MatchString(w) {
			words = append(words, w)
		}
	}
	fields := rsFieldTokens(r)
	if len(words) < rsMinTokens {
		n := 0
		for _, f := range fields {
			if !strings.HasPrefix(f, "src_") && !strings.HasPrefix(f, "dec_") && !strings.HasPrefix(f, "country_") {
				n++
			}
		}
		if n < 2 {
			return "", "", false
		}
	}
	return strings.Join(words, " "), strings.Join(fields, " "), true
}
