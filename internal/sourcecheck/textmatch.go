package sourcecheck

// Matching text against a page, all of it deterministic (dixie/sourcecheck/textmatch.py): passages, datapoints
// (figures, names, dates), titles and regions. Offsets are code point offsets, as Python's are: they are stored
// (captures' regions, findings' start and end) and read back by both implementations.

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const MinQuoteChars = 20

// ---------------------------------------------------------------- folding

// Fold is textmatch.fold: lower-case ASCII word tokens, accents stripped, punctuation gone.
func Fold(s string) string {
	d := norm.NFKD.String(s)
	var b strings.Builder
	for i := 0; i < len(d); i++ {
		if d[i] < utf8.RuneSelf {
			c := d[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			b.WriteByte(c)
		}
	}
	plain := b.String()
	var out []string
	start := -1
	for i := 0; i <= len(plain); i++ {
		w := i < len(plain) && (plain[i] == '_' || plain[i] >= 'a' && plain[i] <= 'z' || plain[i] >= '0' && plain[i] <= '9' ||
			plain[i] >= 'A' && plain[i] <= 'Z')
		if w && start < 0 {
			start = i
		} else if !w && start >= 0 {
			out = append(out, plain[start:i])
			start = -1
		}
	}
	return strings.Join(out, " ")
}

var quoteRepl = strings.NewReplacer("’", "'", "‘", "'", "“", `"`, "”", `"`, "—", "-", "–", "-", " ", " ")

// NormQuotes is textmatch.norm_quotes.
func NormQuotes(s string) string { return quoteRepl.Replace(s) }

func termIn(term, folded string) bool {
	t := Fold(term)
	return t != "" && strings.Contains(" "+folded+" ", " "+t+" ")
}

// TermInOrStem is textmatch.term_in_or_stem.
func TermInOrStem(word, folded string) bool {
	w := Fold(word)
	if w == "" {
		return false
	}
	if termIn(w, folded) {
		return true
	}
	if strings.Contains(w, " ") {
		for _, part := range strings.Fields(w) {
			if !TermInOrStem(part, folded) {
				return false
			}
		}
		return true
	}
	if len(w) < 5 {
		return false
	}
	for _, x := range strings.Fields(folded) {
		if len(x) >= 5 && (strings.HasPrefix(x, w) || strings.HasPrefix(w, x)) && absInt(len(x)-len(w)) <= 2 {
			return true
		}
	}
	return false
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// ---------------------------------------------------------------- passages

// wsMap is _ws_map: whitespace runs collapsed to one space, with each output character's code point offset.
func wsMap(text []rune) ([]rune, []int) {
	out := make([]rune, 0, len(text))
	idx := make([]int, 0, len(text))
	prev := false
	for i, ch := range text {
		if isPySpace(ch) {
			if prev {
				continue
			}
			out = append(out, ' ')
			prev = true
		} else {
			out = append(out, ch)
			prev = false
		}
		idx = append(idx, i)
	}
	return out, idx
}

var (
	mdLinkRe     = regexp.MustCompile(`^` + pyPattern(`!?\[([^\]\n]*)\]\((?:[^()\s]|\([^()\s]*\))*(?:\s+"[^"\n]*")?\)`))
	mdLinkTailRe = regexp.MustCompile(`^` + pyPattern(`\]\((?:[^()\s]|\([^()\s]*\))*(?:\s+"[^"\n]*")?\)`))
)

const mdEscapable = "\\`*_{}[]()#+-.!>~|"

func isASCIIAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// emphasisEnd is _MD_EMPHASIS.match(text, i): the end of the match, or -1.
func emphasisEnd(t []rune, i int) int {
	n := len(t)
	if t[i] == '*' {
		k := i
		for k < n && k-i < 3 && t[k] == '*' {
			k++
		}
		return k
	}
	if t[i] != '_' {
		return -1
	}
	run := 0
	for i+run < n && run < 3 && t[i+run] == '_' {
		run++
	}
	if i == 0 || !isASCIIAlnum(t[i-1]) {
		return i + run
	}
	for k := run; k >= 1; k-- {
		if i+k >= n || !isASCIIAlnum(t[i+k]) {
			return i + k
		}
	}
	return -1
}

// rtext is a string with its code point to byte offset table.
type rtext struct {
	s  string
	r  []rune
	bo []int // bo[i] is the byte offset of rune i; bo[len(r)] = len(s)
}

func newRtext(s string) *rtext {
	t := &rtext{s: s, r: make([]rune, 0, len(s)), bo: make([]int, 0, len(s)+1)}
	for b, r := range s {
		t.r = append(t.r, r)
		t.bo = append(t.bo, b)
	}
	t.bo = append(t.bo, len(s))
	return t
}

// runeAt is the code point offset of a byte offset.
func (t *rtext) runeAt(b int) int { return sort.SearchInts(t.bo, b) }

// matchAt runs an anchored regexp at code point i; the end in code points, the submatch spans in code points.
func (t *rtext) matchAt(re *regexp.Regexp, i int) []int {
	loc := re.FindStringSubmatchIndex(t.s[t.bo[i]:])
	if loc == nil {
		return nil
	}
	out := make([]int, len(loc))
	for k, v := range loc {
		if v < 0 {
			out[k] = -1
		} else {
			out[k] = t.runeAt(t.bo[i] + v)
		}
	}
	return out
}

// MarkdownView is textmatch.markdown_view: links reduced to their text, escapes and emphasis marks dropped, with
// each output character's code point offset in text.
func MarkdownView(text string, keepEscapedMarks bool) (string, []int) {
	t := newRtext(text)
	r := t.r
	out := make([]rune, 0, len(r))
	idx := make([]int, 0, len(r))
	n := len(r)
	for i := 0; i < n; {
		ch := r[i]
		if ch == '[' || ch == '!' {
			if m := t.matchAt(mdLinkRe, i); m != nil {
				s, e := m[2], m[3]
				out = append(out, r[s:e]...)
				for k := s; k < e; k++ {
					idx = append(idx, k)
				}
				i = m[1]
				continue
			}
		}
		if ch == '\\' && i+1 < n && strings.ContainsRune(mdEscapable, r[i+1]) {
			if keepEscapedMarks || (r[i+1] != '*' && r[i+1] != '_') {
				out = append(out, r[i+1])
				idx = append(idx, i+1)
			}
			i += 2
			continue
		}
		if ch == '*' || ch == '_' {
			if e := emphasisEnd(r, i); e > i {
				i = e
				continue
			}
		}
		out = append(out, ch)
		idx = append(idx, i)
		i++
	}
	return string(out), idx
}

func coverMarkup(t *rtext, start, end int) (int, int) {
	r := t.r
	for start > 0 && (r[start-1] == '[' || r[start-1] == '*' || r[start-1] == '_') {
		start--
	}
	if start > 0 && r[start-1] == '!' && start < len(r) && r[start] == '[' {
		start--
	}
	for {
		if end <= len(r) {
			if m := t.matchAt(mdLinkTailRe, end); m != nil {
				end = m[1]
				continue
			}
		}
		if end < len(r) && (r[end] == '*' || r[end] == '_') && (end+1 >= len(r) || !pyIsAlnum(r[end+1])) {
			end++
			continue
		}
		return start, end
	}
}

// findAllRunes are the code point offsets of every (overlapping) occurrence of sub in s, as repeated
// s.find(sub, pos + 1) gives them.
func findAllRunes(s, sub string) []int {
	var out []int
	if sub == "" {
		return out
	}
	b, rn := 0, 0
	for {
		j := strings.Index(s[b:], sub)
		if j < 0 {
			return out
		}
		rn += utf8.RuneCountInString(s[b : b+j])
		out = append(out, rn)
		_, w := utf8.DecodeRuneInString(s[b+j:])
		b += j + w
		rn++
	}
}

// Passage is one occurrence of a quote: its text as the page has it, code point offsets, and the tier.
type Passage struct {
	Quote      string
	Start, End int
	Match      string // exact | whitespace | markdown | typographic
}

var wsRunRe = rx(`\s+`)

func occurrences(text, q string, yield func(start, end int, how string) bool) {
	found := false
	for _, pos := range findAllRunes(text, q) {
		found = true
		if !yield(pos, pos+runeLen(q), "exact") {
			return
		}
	}
	if found {
		return
	}
	tr := []rune(text)
	flatR, idx := wsMap(tr)
	flat := string(flatR)
	fq := wsRunRe.sub(q, " ")
	fqn := runeLen(fq)
	for _, pos := range findAllRunes(flat, fq) {
		found = true
		if !yield(idx[pos], idx[pos+fqn-1]+1, "whitespace") {
			return
		}
	}
	if found {
		return
	}
	mv, _ := MarkdownView(q, false)
	for _, c := range []struct {
		keep bool
		cand string
	}{{true, pyStrip(fq)}, {false, pyStrip(wsRunRe.sub(mv, " "))}} {
		if runeLen(c.cand) < MinQuoteChars {
			continue
		}
		view, vidx := MarkdownView(text, c.keep)
		vflatR, widx := wsMap([]rune(view))
		vflat := string(vflatR)
		hits := findAllRunes(vflat, c.cand)
		if len(hits) == 0 {
			continue
		}
		t := newRtext(text)
		cn := runeLen(c.cand)
		for _, pos := range hits {
			s, e := coverMarkup(t, vidx[widx[pos]], vidx[widx[pos+cn-1]]+1)
			if !yield(s, e, "markdown") {
				return
			}
		}
		return
	}
	nflat, nq := NormQuotes(flat), pyStrip(NormQuotes(fq))
	nqn := runeLen(nq)
	if nqn >= MinQuoteChars && runeLen(nflat) == len(flatR) {
		for _, pos := range findAllRunes(nflat, nq) {
			if !yield(idx[pos], idx[pos+nqn-1]+1, "typographic") {
				return
			}
		}
	}
}

// FindPassage is textmatch.find_passage: the quote in text, or nil. skip rejects an occurrence (a title line, a
// link list); the first occurrence it does not reject wins, else the first found.
func FindPassage(text, quote string, skip func(Passage) bool) *Passage {
	q := pyStrip(quote)
	if runeLen(q) < MinQuoteChars || text == "" {
		return nil
	}
	var first, got *Passage
	occurrences(text, q, func(start, end int, how string) bool {
		p := &Passage{Quote: rslice(text, start, end), Start: start, End: end, Match: how}
		if skip == nil {
			got = p
			return false
		}
		if first == nil {
			first = p
		}
		if !skip(*p) {
			got = p
			return false
		}
		return true
	})
	if got != nil {
		return got
	}
	return first
}

// ---------------------------------------------------------------- regions

var normLineRe = rx(`[#*_` + "`" + `>\[\]()"'“”‘’:;,.!?\-–—|]`)

// NormLine is textmatch.norm_line.
func NormLine(s string) string {
	return pyJoinFields(normLineRe.sub(pyLower(s), " "))
}

// lineBounds is textmatch.line_bounds on code points.
func lineBounds(r []rune, pos int) (int, int) {
	ls := 0
	for k := min(pos, len(r)) - 1; k >= 0; k-- {
		if r[k] == '\n' {
			ls = k + 1
			break
		}
	}
	le := len(r)
	for k := max(pos, 0); k < len(r); k++ {
		if r[k] == '\n' {
			le = k
			break
		}
	}
	return ls, le
}

// IsTitleLine is textmatch.is_title_line.
func IsTitleLine(text []rune, start, end int, title, quote string) bool {
	nt := NormLine(title)
	if nt == "" {
		return false
	}
	if quote != "" {
		if nq := NormLine(quote); nq != "" && strings.Contains(nt, nq) {
			return true
		}
	}
	ls, le := lineBounds(text, start)
	return end <= le && NormLine(string(text[ls:le])) == nt
}

const linkText = `(?:\\.|!\[[^\]\n]*\]\([^()\s]*\)|[^\]\n\\])*`
const anyLink = `!?\[` + linkText + `\]\((?:[^()\s]|\([^()\s]*\))*(?:\s+"(?:\\.|[^"\n\\])*")?\)`

var (
	listMarkRe   = rx(`^\s*(?:(?:[-*+•>]|\d{1,3}[.)])\s+)*`)
	linkOnlyRe   = rx(`^(?:[*_]*` + anyLink + `[*_]*[\s,;|/·•\-]*)+$`)
	headingRe    = rx(`^#{1,6}\s+`)
	trailBreakRe = rx(`[\s\\]+$`)
)

func subOnce(x *pyRx, s string) string {
	loc := x.search(s)
	if loc == nil {
		return s
	}
	return s[:loc[0]] + s[loc[1]:]
}

// IsLinkOnlyLine is textmatch.is_link_only_line.
func IsLinkOnlyLine(line string) bool {
	rest := pyStrip(subOnce(listMarkRe, line))
	rest = subOnce(headingRe, rest)
	rest = subOnce(listMarkRe, rest)
	rest = pyStrip(trailBreakRe.sub(rest, ""))
	return rest != "" && linkOnlyRe.has(rest)
}

// Span is a [start, end) range of code points.
type Span [2]int

// LinkOnlyRanges is textmatch.link_only_ranges.
func LinkOnlyRanges(text string) []Span {
	var out []Span
	pos := 0
	for _, line := range strings.Split(text, "\n") {
		n := runeLen(line)
		if strings.Contains(line, "](") && IsLinkOnlyLine(line) {
			out = append(out, Span{pos, pos + n})
		}
		pos += n + 1
	}
	return out
}

// Overlaps is textmatch.overlaps.
func Overlaps(start, end int, ranges []Span) bool {
	for _, r := range ranges {
		if start < r[1] && end > r[0] {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- dates (regexes)

var relativeRe = rx(`(?i)\b(?:earlier today|today|yesterday|tomorrow|this (?:week|month|year|morning|afternoon|evening)|` +
	`last (?:week|month|year|night)|next (?:week|month|year)|recently|hours? ago|days? ago|weeks? ago)\b`)

const monthAlt = `(?:January|February|March|April|May|June|July|August|September|October|November|December|` +
	`Jan|Feb|Mar|Apr|Jun|Jul|Aug|Sep|Sept|Oct|Nov|Dec)`

// _DATE_RE; its (?!\d) after "September 17[, 2026]" is implied by the closing \b and left out.
var dateRe = rx(`\b(?:` +
	`\d{1,2}(?:st|nd|rd|th)?\s+` + monthAlt + `\.?(?:,?\s+\d{4})?` +
	`|` + monthAlt + `\.?\s+\d{1,2}(?:st|nd|rd|th)?(?:,?\s+\d{4})?` +
	`|` + monthAlt + `\.?\s+\d{4}` +
	`|\d{4}-\d{2}-\d{2}` +
	`|\d{1,2}/\d{1,2}/\d{2,4}` +
	`)\b`)

// ---------------------------------------------------------------- figures

const yearMin, yearMax = 1900, 2100

func notWordOrDot(prev rune) bool { return isPyWord(prev) || prev == '.' }

var (
	numberRe = rxLB(`(?i)(?:[$€£]\s?)?(\d{1,3}(?:,\d{3})+|\d+(?:\.\d+)?)\s*`+
		`(%|percent|per cent|k\b|thousand|lakhs?|crores?|m\b|mn\b|million|bn\b|billion|tn\b|trillion|x\b)?`, notWordOrDot)
	rangeRe = rxLB(`(?i)(\d+(?:\.\d+)?)\s*(?:-|–|—|to)\s*(\d+(?:\.\d+)?)\s*(%|percent|per cent)?`, notWordOrDot)
	units   = map[string]float64{"k": 1e3, "thousand": 1e3, "lakh": 1e5, "lakhs": 1e5, "m": 1e6, "mn": 1e6, "million": 1e6,
		"crore": 1e7, "crores": 1e7, "bn": 1e9, "billion": 1e9, "tn": 1e12, "trillion": 1e12}
	wordNumOrder = []string{"one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten", "eleven", "twelve",
		"fifteen", "twenty", "thirty", "forty", "fifty", "hundred"}
	wordNum = map[string]int{"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9,
		"ten": 10, "eleven": 11, "twelve": 12, "fifteen": 15, "twenty": 20, "thirty": 30, "forty": 40, "fifty": 50, "hundred": 100}
	ratioRe = rx(`(?i)\b(one|two|three|four|five|six|seven|eight|nine|ten|\d{1,3})\s+(?:in|out of)\s+` +
		`(two|three|four|five|six|seven|eight|nine|ten|\d{1,4})\b`)
	wordNumRe   = rx(`(?i)\b(` + strings.Join(wordNumOrder, "|") + `)(\s+and\s+a\s+half)?\b`)
	halfRe      = rx(`(?i)\b(?:half|a half)\b`)
	sinceYearRe = rx(`(?i)\bsince (?:the )?((?:19|20)\d)(\d)(s)?\b`)
	horizonRe   = rx(`(?i)\b(?:within|in|over|for|by)\s+(?:the\s+)?(?:next\s+|coming\s+)?\d{1,3}(?:\s*[-–]\s*\d{1,3})?\s+` +
		`(?:months?|years?|weeks?|quarters?)\b`)
	citationMarkRe = rx(`\[(?:[A-Z]{1,2}\d{1,4}(?:\s*,\s*[A-Z]{1,2}\d{1,4})*|\d{1,3}|E\d+)\]`)
)

// pyFloat is float() of a run of digits (Unicode decimal digits as Python reads them).
func pyFloat(s string) (float64, bool) {
	var b strings.Builder
	for _, r := range s {
		if r == '.' {
			b.WriteByte('.')
			continue
		}
		d := unicode.ToLower(r)
		if d >= '0' && d <= '9' {
			b.WriteRune(d)
			continue
		}
		if v, ok := digitValue(r); ok {
			b.WriteByte(byte('0' + v))
			continue
		}
		return 0, false
	}
	f, err := strconv.ParseFloat(b.String(), 64)
	return f, err == nil
}

// digitValue is the value of a Unicode decimal digit (\p{Nd} runs of ten).
func digitValue(r rune) (int, bool) {
	if r >= '0' && r <= '9' {
		return int(r - '0'), true
	}
	if !unicode.Is(unicode.Nd, r) {
		return 0, false
	}
	z := r
	for z > 0 && unicode.Is(unicode.Nd, z-1) && r-z < 9 {
		z--
	}
	return int(r - z), true
}

func pyIntDigits(s string) (int, bool) {
	n := 0
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		d, ok := digitValue(r)
		if !ok {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

// Number is one figure canonical_numbers reads: (raw, value, kind).
type Number struct {
	Raw   string
	Value float64
	Kind  string // pct | x | n
}

// CanonicalNumbers is textmatch.canonical_numbers.
func CanonicalNumbers(text string) []Number {
	var out []Number
	for _, loc := range numberRe.all(text) {
		raw, unit := grp(text, loc, 1), pyLower(grp(text, loc, 2))
		core := strings.ReplaceAll(raw, ",", "")
		value, ok := pyFloat(core)
		if !ok {
			continue
		}
		var kind string
		switch unit {
		case "%", "percent", "per cent":
			kind = "pct"
		case "x":
			kind = "x"
		default:
			kind = "n"
			if u, ok := units[unit]; ok {
				value *= u
			}
		}
		if kind == "n" && unit == "" && value >= yearMin && value <= yearMax && !strings.Contains(core, ".") && !strings.Contains(raw, ",") {
			continue
		}
		if kind == "n" && unit == "" && value < 10 && !strings.Contains(core, ".") {
			continue
		}
		out = append(out, Number{pyStrip(text[loc[0]:loc[1]]), value, kind})
	}
	return out
}

// Value is one supportable value: (round(v, 6), kind).
type Value struct {
	V    float64
	Kind string
}

func round6(v float64) float64 { return pyRound(v, 6) }

// pyRound is round(x, n) for a float: the nearest decimal with n places, from the exact binary value.
func pyRound(x float64, n int) float64 {
	if math.IsInf(x, 0) || math.IsNaN(x) {
		return x
	}
	f, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', n, 64), 64)
	return f
}

// Today is the current date (date.today()); tests replace it.
var Today = func() time.Time { return time.Now() }

func wordOrInt(s string) (int, bool) {
	ls := pyLower(s)
	if isDigits(ls) {
		return pyIntDigits(ls)
	}
	v, ok := wordNum[ls]
	return v, ok
}

// isDigits is str.isdigit() (close enough: decimal digits).
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// ValuesIn is textmatch.values_in: every value a source text can support.
func ValuesIn(text string) map[Value]bool {
	vals := map[Value]bool{}
	for _, n := range CanonicalNumbers(text) {
		vals[Value{round6(n.Value), n.Kind}] = true
	}
	for _, loc := range ratioRe.all(text) {
		num, ok1 := wordOrInt(grp(text, loc, 1))
		den, ok2 := wordOrInt(grp(text, loc, 2))
		if ok1 && ok2 && num != 0 && den != 0 && num <= den {
			vals[Value{round6(100.0 * float64(num) / float64(den)), "pct"}] = true
		}
	}
	if halfRe.has(text) {
		vals[Value{50.0, "pct"}] = true
	}
	for _, loc := range wordNumRe.all(text) {
		v := float64(wordNum[pyLower(grp(text, loc, 1))])
		if hasGrp(loc, 2) {
			v += 0.5
		}
		vals[Value{v, "n"}] = true
	}
	now := Today().Year()
	for _, loc := range sinceYearRe.all(text) {
		y, _ := pyIntDigits(grp(text, loc, 1) + grp(text, loc, 2))
		span := now - y
		if span > 0 {
			vals[Value{float64(span), "n"}] = true
			if hasGrp(loc, 3) {
				vals[Value{float64(span / 10 * 10), "n"}] = true
			}
		}
	}
	for _, loc := range rangeRe.all(text) {
		kind := "n"
		if hasGrp(loc, 3) {
			kind = "pct"
		}
		a, _ := pyFloat(grp(text, loc, 1))
		b, _ := pyFloat(grp(text, loc, 2))
		vals[Value{a, kind}] = true
		vals[Value{b, kind}] = true
	}
	return vals
}

// Figure is one figure a sentence asserts: a value, or a range (Lo, Hi) when Kind starts with "range_".
type Figure struct {
	Raw    string
	Value  float64
	Lo, Hi float64
	Kind   string
}

// FiguresIn is textmatch.figures_in.
func FiguresIn(sentence string) []Figure {
	body := citationMarkRe.sub(sentence, " ")
	body = horizonRe.sub(body, " ")
	body = dateRe.sub(body, " ")
	var out []Figure
	for _, loc := range rangeRe.all(body) {
		a, _ := pyFloat(grp(body, loc, 1))
		b, _ := pyFloat(grp(body, loc, 2))
		if b <= a || (a >= yearMin && a <= yearMax && b >= yearMin && b <= yearMax) {
			continue
		}
		kind := "range_n"
		if hasGrp(loc, 3) {
			kind = "range_pct"
		}
		out = append(out, Figure{Raw: pyStrip(body[loc[0]:loc[1]]), Lo: a, Hi: b, Kind: kind})
	}
	body = rangeRe.subFunc(body, func(s string, loc []int) string {
		a, _ := pyFloat(grp(s, loc, 1))
		b, _ := pyFloat(grp(s, loc, 2))
		if b > a {
			return " "
		}
		return s[loc[0]:loc[1]]
	})
	for _, n := range CanonicalNumbers(body) {
		out = append(out, Figure{Raw: n.Raw, Value: n.Value, Kind: n.Kind})
	}
	return out
}

func valueSupported1(value float64, kind string, pool map[Value]bool) bool {
	for v := range pool {
		if v.Kind != kind {
			continue
		}
		if v.V == value {
			return true
		}
		if value != 0 && math.Abs(v.V-value)/math.Max(math.Abs(value), 1e-9) <= 0.02 {
			return true
		}
		if kind == "pct" && math.Abs(v.V-value) <= 1.0 {
			return true
		}
	}
	return false
}

// ValueSupported is textmatch.value_supported.
func ValueSupported(f Figure, pool map[Value]bool) bool {
	if base, ok := strings.CutPrefix(f.Kind, "range_"); ok {
		a, b := f.Lo, f.Hi
		if base == "n" && a < 10 && b < 10 && a == math.Trunc(a) && b == math.Trunc(b) {
			return true
		}
		return valueSupported1(a, base, pool) || valueSupported1(b, base, pool)
	}
	return valueSupported1(f.Value, f.Kind, pool)
}

// ---------------------------------------------------------------- names

var (
	acronymRe      = rx(`\b[A-Z][A-Za-z]*[A-Z]\d*[A-Za-z]*\b`)
	properRe       = rx(`\b[A-Z][a-z]{2,}(?:\s+(?:of\s+|the\s+|&\s+)?[A-Z][a-z]{2,})*\b`)
	commonAcronyms = setOf("SaaS", "PaaS", "IaaS", "API", "APIs", "CVE", "CVEs", "CEO", "CEOs", "CTO", "CFO", "CISO", "CISOs", "IoT", "LLM",
		"LLMs", "SME", "SMEs", "MFA", "SOC", "GPU", "GPUs", "CPU", "VPN", "VPNs", "DDoS", "NGO", "NGOs", "GDP", "ESG",
		"B2B", "OEM", "KPI", "ROI", "SDK", "URL", "OT", "ICS", "EDR", "XDR", "AI", "US", "UK", "EU", "UN", "IT", "PR",
		"HR", "RSS", "PDF", "USD", "EUR", "GBP", "Q1", "Q2", "Q3", "Q4", "H1", "H2", "FY", "YoY", "QoQ", "GLP")
	calendarWords = setOf("January", "February", "March", "April", "May", "June", "July", "August", "September",
		"October", "November", "December", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday")
	commonCaps = setOf("The", "This", "These", "Those", "That", "With", "While", "When", "After", "Before", "Current", "Future",
		"Transition", "Horizon", "Security", "Data", "Cloud", "Enterprise", "Government", "Global", "National",
		"Federal", "State", "Industry", "Market", "Digital", "Public", "Private", "New", "North", "South", "East",
		"West", "American", "European", "Asian", "Chinese", "Indian", "Russian", "British", "However", "Meanwhile",
		"According", "Although", "Despite", "Since", "Because", "There", "Here", "They", "Their", "What", "Which",
		"Who", "Where", "Why", "How", "Its", "His", "Her", "Our", "Your", "Both", "Many", "Most", "Some", "Several",
		"Other", "Another", "Such", "Each", "Every", "First", "Second", "Third", "Last", "Next", "Also", "Yet", "But",
		"And", "For", "Not", "One", "Two", "Three", "Four", "Five", "Ten", "Company", "Report", "Study", "Research",
		"Analysis", "Group", "Team", "Agency", "Department", "Ministry", "University", "Institute", "Centre", "Center",
		"Earlier", "Later", "Today", "Yesterday", "Tomorrow", "Week", "Month", "Year",
		"Chief", "Executive", "President", "Minister", "Director", "Officer", "Spokesperson", "Spokesman", "Spokeswoman",
		"Professor", "Doctor", "Senator", "Governor", "Prime", "General", "Secretary", "Chairman", "Chairwoman", "Chair",
		"Founder", "Analyst", "Analysts", "Officials", "Sources", "Researchers", "Police", "Court", "Judge")
)

func setOf(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// NamesIn is textmatch.names_in.
func NamesIn(sentence string) []string {
	body := citationMarkRe.sub(sentence, " ")
	body = NormQuotes(body)
	var terms []string
	for _, t := range acronymRe.findAll(body) {
		if runeLen(t) >= 3 && !commonAcronyms[t] && !contains(terms, t) {
			terms = append(terms, t)
		}
	}
	for _, loc := range properRe.all(body) {
		t := body[loc[0]:loc[1]]
		var words []string
		for _, w := range pyFields(t) {
			if r, _ := utf8.DecodeRuneInString(w); unicode.IsUpper(r) {
				words = append(words, w)
			}
		}
		if loc[0] == 0 && len(words) == 1 && !pyIsUpper(words[0]) {
			if !contains(acronymRe.findAll(words[0]), words[0]) {
				continue
			}
		}
		var kept []string
		for _, w := range words {
			if !commonCaps[w] && !calendarWords[w] {
				kept = append(kept, w)
			}
		}
		if len(kept) == 0 {
			continue
		}
		t2 := strings.Join(kept, " ")
		if t2 != "" && !contains(terms, t2) && !commonAcronyms[t2] {
			terms = append(terms, t2)
		}
	}
	return terms
}

// NameSupported is textmatch.name_supported.
func NameSupported(name, foldedBody string) bool {
	if TermInOrStem(name, foldedBody) {
		return true
	}
	var words []string
	for _, w := range strings.Fields(Fold(name)) {
		if len(w) >= 4 {
			words = append(words, w)
		}
	}
	if len(words) <= 1 {
		return false
	}
	for _, w := range words {
		if !TermInOrStem(w, foldedBody) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------- lower-case specifics

var termStop = setOf(strings.Fields(`about above across after against although always among another anyone anything around because
become before behind being below between beyond cannot certain company companies could despite during either enough
every everything following further having however including instead itself little longer making mostly nothing other
others people perhaps rather really recent recently report reported reports saying several should something sometimes
still system systems their there these things those though through toward towards under unless until various whether
which while within without working would years according announced analysis article organisation organization
business businesses customer customers service services security attack attacks data information government officials
statement spokesperson company`)...)

var lowerTermRe = rx(`\b[a-z][a-z\-]{5,}\b`)

// ContentTermsMissing is textmatch.content_terms_missing.
func ContentTermsMissing(sentence, foldedBody string) []string {
	bodyWords := map[string]bool{}
	for _, w := range strings.Fields(foldedBody) {
		bodyWords[w] = true
	}
	out := []string{}
	for _, w := range lowerTermRe.findAll(sentence) {
		fw := Fold(w)
		if fw == "" || termStop[fw] || contains(out, fw) {
			continue
		}
		if bodyWords[fw] || TermInOrStem(fw, foldedBody) {
			continue
		}
		out = append(out, fw)
	}
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

// ---------------------------------------------------------------- dates

// RelativeTimes is textmatch.relative_times.
func RelativeTimes(sentence string) []string {
	out := []string{}
	for _, loc := range relativeRe.all(sentence) {
		out = append(out, sentence[loc[0]:loc[1]])
	}
	return out
}

// DateIn is one date written out in a sentence.
type DateIn struct {
	Raw    string
	Date   *time.Time // nil: dateparser did not read it
	HasDay bool
}

var (
	dateLetterRe = regexp.MustCompile(`[A-Za-z]|-|/`)
	hasDayRe     = rx(`\b\d{1,2}(?:st|nd|rd|th)?\b`)
	fourDigitsRe = rx(`\d{4}`)
)

// DatesIn is textmatch.dates_in.
func DatesIn(sentence string) []DateIn {
	var out []DateIn
	for _, loc := range dateRe.all(sentence) {
		raw := strings.TrimRight(pyStrip(sentence[loc[0]:loc[1]]), ",")
		if runeLen(raw) < 5 || !dateLetterRe.MatchString(raw) {
			continue
		}
		hasDay := hasDayRe.has(fourDigitsRe.sub(raw, ""))
		out = append(out, DateIn{Raw: raw, Date: ParseDate(raw), HasDay: hasDay})
	}
	return out
}

var isoDatePrefix = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})`)

// PublishedDate is textmatch.published_date: the stored publication date, whatever shape the column holds.
func PublishedDate(value string) *time.Time {
	if value == "" {
		return nil
	}
	v := pyStrip(value)
	if m := isoDatePrefix.FindStringSubmatch(v); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
		if t.Year() != y || int(t.Month()) != mo || t.Day() != d || y < 1 {
			return nil
		}
		return &t
	}
	return ParseDate(head(v, 40))
}

var reportingRe = rx(`(?i)\b(?:reported|published|disclosed|announced|said|stated|wrote|posted|released|introduced|launched|shipped|` +
	`unveiled|described|noted|noting|claimed|cited|revealed|confirmed|shared|highlighted|warned|told|issued)\b` +
	`[^;]{0,110}?\b(?:on|dated)\b\s*$`)

// IsReportingDate is textmatch.is_reporting_date.
func IsReportingDate(sentence, raw string) bool {
	i := pyFind(sentence, raw, 0)
	if i < 0 {
		return false
	}
	before := rslice(sentence, max(0, i-140), i)
	return reportingRe.has(before)
}

// DateSupported is textmatch.date_supported.
func DateSupported(parsed *time.Time, hasDay bool, raw, body string) bool {
	if strings.Contains(pyLower(body), pyLower(raw)) {
		return true
	}
	if parsed == nil {
		return false
	}
	for _, d := range DatesIn(body) {
		if d.Date == nil {
			continue
		}
		if hasDay && d.HasDay {
			if sameDay(*d.Date, *parsed) {
				return true
			}
		} else if d.Date.Year() == parsed.Year() && d.Date.Month() == parsed.Month() {
			return true
		}
	}
	return false
}

func sameDay(a, b time.Time) bool {
	return a.Year() == b.Year() && a.Month() == b.Month() && a.Day() == b.Day()
}

// daysBetween is (a - b).days for two dates.
func daysBetween(a, b time.Time) int {
	da := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	db := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	return int(da.Sub(db).Hours() / 24)
}

// ---------------------------------------------------------------- titles

var suffixSplitRe = rx(`\s+[|–—-]\s+|\s+·\s+|\s+::\s+`)

// StripSiteSuffix is textmatch.strip_site_suffix.
func StripSiteSuffix(title string) string {
	t := pyStrip(NormQuotes(title))
	if t == "" {
		return ""
	}
	var parts []string
	last := 0
	for _, loc := range suffixSplitRe.all(t) {
		if p := pyStrip(t[last:loc[0]]); p != "" {
			parts = append(parts, p)
		}
		last = loc[1]
	}
	if p := pyStrip(t[last:]); p != "" {
		parts = append(parts, p)
	}
	if len(parts) <= 1 {
		return t
	}
	best := parts[0]
	for _, p := range parts[1:] {
		if runeLen(p) > runeLen(best) {
			best = p
		}
	}
	return best
}

// TitleSim is title_similarity's answer.
type TitleSim struct {
	Ratio, Jaccard float64
	Contained      *bool // nil when either title is empty (Python leaves the key out)
}

// TitleSimilarity is textmatch.title_similarity.
func TitleSimilarity(printed, page string) TitleSim {
	a, b := Fold(StripSiteSuffix(printed)), Fold(StripSiteSuffix(page))
	if a == "" || b == "" {
		return TitleSim{}
	}
	ratio := newSeqMatcher([]rune(a), []rune(b), true).ratio()
	ta, tb := map[string]bool{}, map[string]bool{}
	for _, w := range strings.Fields(a) {
		ta[w] = true
	}
	for _, w := range strings.Fields(b) {
		tb[w] = true
	}
	inter, union := 0, len(tb)
	for w := range ta {
		if tb[w] {
			inter++
		} else {
			union++
		}
	}
	jacc := float64(inter) / float64(max(1, union))
	c := strings.Contains(b, a) || strings.Contains(a, b)
	return TitleSim{Ratio: pyRound(ratio, 3), Jaccard: pyRound(jacc, 3), Contained: &c}
}

// TitleOutcome is textmatch.title_outcome.
func TitleOutcome(sim TitleSim) string {
	if (sim.Contained != nil && *sim.Contained) || sim.Ratio >= 0.80 || sim.Jaccard >= 0.70 {
		return "match"
	}
	if sim.Ratio >= 0.50 || sim.Jaccard >= 0.40 {
		return "partial"
	}
	return "mismatch"
}

// ---------------------------------------------------------------- chunks for the model

var paraSplitRe = rx(`\n\s*\n`)

func splitRx(x *pyRx, s string) []string {
	var out []string
	last := 0
	for _, loc := range x.all(s) {
		out = append(out, s[last:loc[0]])
		last = loc[1]
	}
	return append(out, s[last:])
}

// ChunksOf is textmatch.chunks_of.
func ChunksOf(text string, size int) []string {
	if runeLen(text) <= size {
		if pyStrip(text) != "" {
			return []string{text}
		}
		return nil
	}
	var out []string
	cur := ""
	for _, p := range splitRx(paraSplitRe, text) {
		if runeLen(cur)+runeLen(p)+2 > size && cur != "" {
			out = append(out, cur)
			cur = ""
		}
		for runeLen(p) > size {
			out = append(out, head(p, size))
			p = rslice(p, size, -1)
		}
		if cur != "" {
			cur = cur + "\n\n" + p
		} else {
			cur = p
		}
	}
	if pyStrip(cur) != "" {
		out = append(out, cur)
	}
	return out
}

var chunkTokRe = rx(`[a-z][a-z\-]{3,}|\d[\d.,]*`)

// RankChunks is textmatch.rank_chunks: (index, chunk) by shared tokens with the claim, stable.
func RankChunks(claim string, chunks []string, top int) []RankedChunk {
	toks := map[string]bool{}
	for _, t := range chunkTokRe.findAll(pyLower(claim)) {
		toks[t] = true
	}
	scored := make([]RankedChunk, len(chunks))
	score := make([]int, len(chunks))
	for i, c := range chunks {
		scored[i] = RankedChunk{i, c}
		seen := map[string]bool{}
		for _, t := range chunkTokRe.findAll(pyLower(c)) {
			if toks[t] && !seen[t] {
				seen[t] = true
				score[i]++
			}
		}
	}
	sort.SliceStable(scored, func(a, b int) bool { return score[scored[a].I] > score[scored[b].I] })
	if len(scored) > top {
		scored = scored[:top]
	}
	return scored
}

// RankedChunk is one (index, chunk) pair.
type RankedChunk struct {
	I    int
	Text string
}
