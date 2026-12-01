package embedmap

// Names and descriptions of the map's regions, written by a language model from sample passages (the
// embed-map-describe command and the embed-map job, internal/clijobs). This file holds the parts that need no
// database or model: which passages a region shows the model, the prompt, reading the reply, and the grounding
// check that drops an answer naming people, places or numbers the samples do not show.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// Region kinds a description may give.
const (
	KindTopic       = "topic"
	KindOCRNoise    = "ocr_noise"
	KindBoilerplate = "boilerplate"
)

// RegionSamples picks each region's sample passages: near points nearest its centre (at most perDoc from one
// document, so one long document does not fill the list), then spread points at evenly spaced distances further
// out. Points belong to the region whose centre is nearest, as the page assigns them; ok(i) = false skips a point
// (its passage is gone). It returns point indices, per cluster of cl in that order.
func RegionSamples(pos []float32, docs []int32, cl []Cluster, near, spread, perDoc int, ok func(i int) bool) [][]int {
	cent := make([]float32, 0, len(cl)*3)
	for _, c := range cl {
		cent = append(cent, c.X, c.Y, c.Z)
	}
	type pd struct {
		i int
		d float32
	}
	members := make([][]pd, len(cl))
	n := min(len(pos)/3, len(docs))
	for i := 0; i < n; i++ {
		if ok != nil && !ok(i) {
			continue
		}
		g := Nearest(cent, pos[i*3], pos[i*3+1], pos[i*3+2])
		dx, dy, dz := pos[i*3]-cent[g*3], pos[i*3+1]-cent[g*3+1], pos[i*3+2]-cent[g*3+2]
		members[g] = append(members[g], pd{i, dx*dx + dy*dy + dz*dz})
	}
	out := make([][]int, len(cl))
	for g, m := range members {
		sort.Slice(m, func(a, b int) bool { return m[a].d < m[b].d || m[a].d == m[b].d && m[a].i < m[b].i })
		perD := map[int32]int{}
		taken := map[int]bool{}
		var pick []int
		take := func(k int) bool {
			p := m[k]
			if taken[k] || perD[docs[p.i]] >= perDoc {
				return false
			}
			taken[k] = true
			perD[docs[p.i]]++
			pick = append(pick, p.i)
			return true
		}
		for k := 0; k < len(m) && len(pick) < near; k++ {
			take(k)
		}
		for s := 0; s < spread && len(m) > 0; s++ {
			q := 0.3 + 0.6*float64(s)/float64(max(1, spread-1)) // 30% to 90% of the way out
			for k := int(q * float64(len(m)-1)); k < len(m); k++ {
				if take(k) {
					break
				}
			}
		}
		out[g] = pick
	}
	return out
}

// Sample is one passage shown to the model.
type Sample struct {
	Chunk int32
	Title string
	Year  int
	Text  string
}

var spaceRe = regexp.MustCompile(`\s+`)

// Garbled is a rough check that text is scanning debris: fewer than 55% of its tokens look like words.
func Garbled(text string) bool {
	f := strings.Fields(text)
	if len(f) < 8 {
		return false
	}
	good := 0
	for _, w := range f {
		w = strings.TrimFunc(w, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		if w == "" {
			continue
		}
		letters, ok := 0, true
		for _, r := range w {
			switch {
			case unicode.IsLetter(r):
				letters++
			case r == '\'' || r == '’' || r == '-' || unicode.IsDigit(r):
			default:
				ok = false
			}
		}
		lw := strings.ToLower(w)
		if ok && letters > 0 && (len([]rune(w)) >= 2 && strings.ContainsAny(lw, "aeiouyàáâäèéêëìíîïòóôöùúûü") || lw == "a" || lw == "i") ||
			ok && letters == 0 { // a number is fine
			good++
		}
	}
	return float64(good) < 0.55*float64(len(f))
}

// DescribePrompt is the request for one region: its distinctive words and its samples.
func DescribePrompt(terms []string, samples []Sample) string {
	var b strings.Builder
	b.WriteString(`The passages of a research library have been placed on a map by meaning and grouped into regions. ` +
		`Below are sample passages from one region: first the ones nearest its centre, then a few from further out. ` +
		`Each has its document's title and, when known, its year.`)
	if len(terms) > 0 {
		b.WriteString(" Words that are commoner in this region than elsewhere (counted, not chosen by a person): " +
			strings.Join(terms, ", ") + ".")
	}
	garbled := 0
	for _, s := range samples {
		if Garbled(s.Text) {
			garbled++
		}
	}
	if garbled*4 >= len(samples) && garbled > 0 {
		fmt.Fprintf(&b, " A rough check finds %d of the %d samples look garbled.", garbled, len(samples))
	}
	b.WriteString(`

Write:
- "name": a name for the region, 2 to 5 words, in plain English and sentence case (capitalise only the first word and proper names). Add a span of years only when the samples' years show one, as in "Navy pilot encounters, 2004–2021".
- "description": one or two sentences on what the passages have in common: their subject, the kind of text, or where they come from.
- "kind": "topic" when most samples are readable text about a subject; "ocr_noise" when most are garbled scanning output (broken words, stray characters); "boilerplate" when most are page furniture such as copyright pages, tables of contents, indexes, running headers or lists of references. For "ocr_noise" and "boilerplate" the name says so plainly, for example "Mostly scanning debris" or "Mostly copyright pages", and the description says what readable text there is.

Use only what the samples show. Do not add names of people, places, programmes or organisations, or numbers or dates, that do not appear in the samples. Do not count the passages, and do not begin with "This region". Reply with one JSON object and nothing else: {"name": "...", "description": "...", "kind": "topic"}

Samples:
`)
	for k, s := range samples {
		fmt.Fprintf(&b, "\n[%d] %q", k+1, s.Title)
		if s.Year > 0 {
			fmt.Fprintf(&b, " (%d)", s.Year)
		}
		b.WriteString("\n" + cutRunes(strings.TrimSpace(spaceRe.ReplaceAllString(s.Text, " ")), 600) + "\n")
	}
	return b.String()
}

// RetryPrompt asks again after an answer used words the samples do not show.
func RetryPrompt(prompt string, bad []string) string {
	return prompt + "\nYour previous answer used " + quoteList(bad) + ", which the samples do not show. " +
		"Answer again using only what the samples show.\n"
}

func quoteList(ws []string) string {
	q := make([]string, len(ws))
	for i, w := range ws {
		q[i] = "“" + w + "”"
	}
	return strings.Join(q, ", ")
}

func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// Description is a model's answer for one region, checked.
type Description struct {
	Name, Text, Kind string
}

var (
	thinkRe = regexp.MustCompile(`(?is)^\s*<think>.*?</think>`)
	objRe   = regexp.MustCompile(`(?s)\{.*\}`)
)

// ParseDescription reads the reply's JSON object: ok=false when there is none, or the name or description is
// empty, the name is longer than 7 words or 70 characters, or the description longer than 420 characters.
func ParseDescription(reply string) (Description, bool) {
	m := objRe.FindString(thinkRe.ReplaceAllString(reply, ""))
	var v struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Kind        string `json:"kind"`
	}
	if m == "" || json.Unmarshal([]byte(m), &v) != nil {
		return Description{}, false
	}
	d := Description{Name: strings.Trim(strings.TrimSpace(v.Name), `."“”`), Text: strings.TrimSpace(v.Description),
		Kind: strings.ToLower(strings.TrimSpace(v.Kind))}
	switch d.Kind {
	case KindOCRNoise, KindBoilerplate:
	default:
		d.Kind = KindTopic
	}
	if d.Name == "" || d.Text == "" || len(strings.Fields(d.Name)) > 7 || len([]rune(d.Name)) > 70 || len([]rune(d.Text)) > 420 {
		return d, false
	}
	return d, true
}

var (
	tokRe   = regexp.MustCompile(`[\p{L}\p{N}][\p{L}\p{N}'’]*`)
	digitRe = regexp.MustCompile(`\d+`)
)

// generic words a name or description may begin a sentence with though no sample uses them
var generic = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a an the this these those its their mostly mainly largely chiefly many most much
		several some various short long brief accounts account reports report passages passage pages page texts text
		excerpts excerpt fragments fragment notes letters letter lists list tables index indexes references citations
		footnotes bibliographic bibliography copyright publishing publication publications front matter boilerplate
		scanned scanning scans scan garbled ocr debris noise stray broken unreadable readable mixed miscellaneous
		discussion discussions descriptions description debates debate claims claim theories theory interviews
		interview articles article news press statements testimony testimonies eyewitness witness witnesses sighting
		sightings encounters encounter observations observation government official officials military investigations
		investigation records record documents document files correspondence memos memoranda early late recent modern
		historical old ancient folklore legends legend myths stories story anecdotes first-hand firsthand personal
		technical scientific religious spiritual occult esoteric mystical philosophical academic popular foreign
		non-english english french german spanish latin italian dutch portuguese russian chinese japanese text-heavy
		catalogue catalog catalogues entries entry summaries summary transcripts transcript poems poetry verse prayers
		rituals ritual instructions recipes speculation commentary analysis analyses reviews review hearings hearing
		radar sensor sensors video footage photographs photos photo images captions caption maps directories adverts advertisements ads credits
		acknowledgements dedications prefaces preface introductions introduction headings headers running
		passages' readers' authors' writers' authors author writers writer`) {
		generic[w] = true
	}
}

// words that may stand anywhere: languages and a few abbreviations
var anywhere = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`english french german spanish latin italian dutch portuguese russian chinese japanese
		greek hebrew arabic ocr pdf i`) {
		anywhere[w] = true
	}
}

// Ungrounded is the words of text the source does not support: numbers that do not appear in it (a decade such
// as "1950s" needs a year of that decade), and capitalised words (names) that do not appear in it, ignoring
// case and a plural or possessive ending. A word that begins a sentence is let through when it is a generic word
// (generic) or a stopword. source must be lower case.
func Ungrounded(text, source string) []string {
	var bad []string
	seen := map[string]bool{}
	add := func(w string) {
		if !seen[w] {
			seen[w] = true
			bad = append(bad, w)
		}
	}
	// numbers
	for _, loc := range digitRe.FindAllStringIndex(text, -1) {
		n := text[loc[0]:loc[1]]
		if loc[1] < len(text) && text[loc[1]] == 's' && len(n) == 4 && strings.HasSuffix(n, "0") {
			if !regexp.MustCompile(`\b` + n[:3] + `\d\b`).MatchString(source) {
				add(n + "s")
			}
			continue
		}
		if !regexp.MustCompile(`(^|[^\d])` + n + `([^\d]|$)`).MatchString(source) {
			add(n)
		}
	}
	// capitalised words
	locs := tokRe.FindAllStringIndex(text, -1)
	for k, loc := range locs {
		w := text[loc[0]:loc[1]]
		r := []rune(w)
		if !unicode.IsUpper(r[0]) || digitRe.MatchString(w) {
			continue
		}
		low := strings.ToLower(w)
		start := k == 0 || sentenceEnd(text[locs[k-1][1]:loc[0]])
		if anywhere[low] || start && (generic[low] || stop[low] || ordinaryWord(w)) {
			continue
		}
		if !inSource(low, source) {
			add(w)
		}
	}
	return bad
}

// ordinaryWord: a capitalised word that begins a sentence and reads as an ordinary English word rather than a
// name ("Declassified", "Heavily", "Exotic", "Internal"): not an acronym, and with a common adjective, adverb or
// participle ending. Names ("Roswell", "Patterson", "AARO") are still checked.
func ordinaryWord(w string) bool {
	r := []rune(w)
	if len(r) < 5 || strings.ToUpper(w) == w {
		return false
	}
	for _, c := range r[1:] {
		if unicode.IsUpper(c) {
			return false
		}
	}
	low := strings.ToLower(w)
	for _, suf := range []string{"ed", "ly", "al", "ing", "ic", "ical", "ive", "ous", "ary", "ent", "ant", "able", "ible", "ish", "less", "ful"} {
		if strings.HasSuffix(low, suf) {
			return true
		}
	}
	return false
}

// sentenceEnd: the text between two words ends a sentence or starts a new clause after a colon.
func sentenceEnd(between string) bool { return strings.ContainsAny(between, ".!?:;—–(\"“") }

func inSource(w, source string) bool {
	w = strings.TrimSuffix(strings.TrimSuffix(w, "'s"), "’s")
	if strings.Contains(source, w) {
		return true
	}
	if len(w) > 4 && strings.HasSuffix(w, "s") && strings.Contains(source, w[:len(w)-1]) {
		return true
	}
	if len(w) > 5 && strings.HasSuffix(w, "es") && strings.Contains(source, w[:len(w)-2]) {
		return true
	}
	return false
}

// Source is what an answer may draw on: the samples' titles, years and text, and the region's words, in lower
// case.
func Source(terms []string, samples []Sample) string {
	var b strings.Builder
	b.WriteString(strings.Join(terms, " "))
	for _, s := range samples {
		b.WriteString("\n" + s.Title)
		if s.Year > 0 {
			fmt.Fprintf(&b, " %d", s.Year)
		}
		b.WriteString("\n" + s.Text)
	}
	return strings.ToLower(b.String())
}
