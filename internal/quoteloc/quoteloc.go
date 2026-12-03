// Package quoteloc finds a quote that a model copied from a document in that document's stored page text. Models
// copy faithfully, but the stored text often is not what they saw: curly quotes and dashes, ligatures, words
// hyphenated across a line break, a passage that runs over a page break, a book whose text layer lost its word
// spaces ("consistingofdarkgray"), OCR that dropped or garbled a word, or a quote shortened with "…". Each of
// those used to send a correct sighting to the review queue as "quote not found".
//
// Locate tries, in order, and stops at the first that matches:
//
//	exact       the quote as written, on the hinted page first, then on any page
//	normalised  NFKC, quotes and dashes unified, hyphenated line breaks joined, case and punctuation ignored
//	tokens      at least 80% of the quote's words, in order, within a tight window (each "…" segment found
//	            separately, the segments close together and in order)
//	squashed    letters and digits only (no spaces or punctuation): exact, then at least 85% alike
//	fragments   a table row quoted as its cells joined by "…": every cell on one page, in order, close together
//	            (fragments.go)
//	words       every distinctive word of the quote on one page, in any order: a table or a page in columns that
//	            the text layer reads column by column while the model read across (words.go)
//
// The normalised, token and squashed stages search the whole document as one text, so a match that starts on one
// page and ends on the next is found too; it is reported with stage "pagebreak" (Via says which stage matched)
// and attributed to the page where it starts. The fuzzy stages (tokens, squashed fuzzy) need a quote of at least
// 20 characters and 4 words, so a short phrase that happens to recur does not count as found.
package quoteloc

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Page is one page of a document: its index and its text.
type Page struct {
	Idx  int
	Text string
}

// Match is where a quote was found. Start and End are code-point offsets into the text of page Page; a match
// running over a page break ends on EndPage (End is then an offset into that page's text).
type Match struct {
	Page, Start, End, EndPage int
	Stage                     string  // exact, normalised, tokens, squashed, fragments, words or pagebreak
	Via                       string  // for pagebreak: the stage that matched across the break
	Score                     float64 // 1 for exact and normalised matches, else the share of the quote matched
}

// Fuzzy reports whether the match is approximate: the page text then differs from the quote, and the quote as the
// model wrote it should be kept rather than replaced with the page's words.
func (m Match) Fuzzy() bool {
	s := m.Stage
	if s == "pagebreak" {
		s = m.Via
	}
	return s != "exact" && s != "normalised"
}

// Thresholds and limits of the fuzzy stages.
const (
	TokenMin     = 0.8  // share of a segment's words matched in order
	TokenCharMin = 0.7  // ...and of its letters (so that a match of the short words alone does not count)
	SquashedMin  = 0.85 // share of the letters and digits matched
	MinChars     = 20   // a fuzzy match needs a quote this long (letters and digits)...
	MinTokens    = 4    // ...and with this many words
	// MinLooseWords: a word-by-word match that leaves words out must still match this many words
	MinLooseWords = 6
	maxSquashed   = 600 // longer quotes are cut to this many letters for the fuzzy squashed comparison
)

// Locate finds quote in pages; hint is the page the quote is said to be on (nil: unknown). ok=false: not found.
func Locate(pages []Page, quote string, hint *int) (Match, bool) {
	return NewDoc(pages).Locate(quote, hint)
}

// Doc is a document prepared for repeated searches (the normalised text is built once).
type Doc struct {
	pages      []Page
	pageStart  []int  // offset of each page's first code point in the joined text
	nrm        []rune // normalised joined text: lower-case words separated by single spaces
	nrmPadded  string // " " + nrm + " ", for searching
	nsrc       []int32
	tokStart   []int // per token: offset in nrm
	tokEnd     []int
	toks       []string
	tokPos     map[string][]int // token -> its positions
	hyphEnd    []bool           // per token: the page breaks it at a line end with a hyphen ("ob-" + newline)
	sq         []rune           // letters and digits only
	sqsrc      []int32
	sqStr      string // sq as a string, for searching
	sqByteRune []int32
	tokPage    []int32 // per token: its page (position in pages), for the words stage
}

// NewDoc prepares pages for Locate. The pages are joined with a line break between them, so the normalised and
// fuzzy stages see a passage that runs over a page break as one.
func NewDoc(pages []Page) *Doc {
	d := &Doc{pages: pages, tokPos: map[string][]int{}}
	var joined []rune
	for i, p := range pages {
		if i > 0 {
			joined = append(joined, '\n')
		}
		d.pageStart = append(d.pageStart, len(joined))
		joined = append(joined, []rune(p.Text)...)
	}
	d.nrm, d.nsrc = normalise(joined)
	d.nrmPadded = " " + string(d.nrm) + " "
	// tokens
	start := -1
	for i := 0; i <= len(d.nrm); i++ {
		if i == len(d.nrm) || d.nrm[i] == ' ' {
			if start >= 0 {
				t := string(d.nrm[start:i])
				d.tokPos[t] = append(d.tokPos[t], len(d.toks))
				d.toks = append(d.toks, t)
				d.tokStart = append(d.tokStart, start)
				d.tokEnd = append(d.tokEnd, i)
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
		}
	}
	d.tokPage = make([]int32, len(d.toks))
	for i := range d.toks {
		p, _ := d.pageAt(int(d.nsrc[d.tokStart[i]]))
		d.tokPage[i] = int32(p)
	}
	d.hyphEnd = make([]bool, len(d.toks))
	for i := range d.toks {
		e := int(d.nsrc[d.tokEnd[i]-1]) + 1
		if e < len(joined) && isHyphen(joined[e]) {
			for j := e + 1; j < len(joined) && unicode.IsSpace(joined[j]); j++ {
				if joined[j] == '\n' {
					d.hyphEnd[i] = true
					break
				}
			}
		}
	}
	// squashed
	var b strings.Builder
	for i, r := range d.nrm {
		if r == ' ' {
			continue
		}
		d.sq = append(d.sq, r)
		d.sqsrc = append(d.sqsrc, d.nsrc[i])
		for range len(string(r)) {
			d.sqByteRune = append(d.sqByteRune, int32(len(d.sq)-1))
		}
		b.WriteRune(r)
	}
	d.sqStr = b.String()
	return d
}

// Locate is the package Locate on a prepared document.
func (d *Doc) Locate(quote string, hint *int) (Match, bool) {
	if strings.TrimSpace(quote) == "" || len(d.pages) == 0 {
		return Match{}, false
	}
	if m, ok := d.exact(quote, hint); ok {
		return m, true
	}
	nq, _ := normalise([]rune(quote))
	if len(nq) == 0 {
		return Match{}, false
	}
	if m, ok := d.normalised(string(nq), hint); ok {
		return m, true
	}
	sqq := squash(nq)
	if len([]rune(sqq)) < MinChars || len(strings.Fields(string(nq))) < MinTokens {
		// too little for the other loose stages; fragments and words have their own limits
		if m, ok := d.fragments(quote, hint); ok {
			return m, true
		}
		return d.Words(quote, hint)
	}
	if m, ok := d.tokens(quote, hint); ok {
		return m, true
	}
	if m, ok := d.squashedExact(sqq, hint, MinChars); ok {
		return m, true
	}
	if m, ok := d.squashedFuzzy(sqq, hint); ok {
		return m, true
	}
	if m, ok := d.fragments(quote, hint); ok {
		return m, true
	}
	return d.Words(quote, hint)
}

// ── stages ─────────────────────────────────────────────────────────────────────────────────────────────────

func (d *Doc) exact(quote string, hint *int) (Match, bool) {
	for _, i := range d.order(hint) {
		p := d.pages[i]
		if at := strings.Index(p.Text, quote); at >= 0 {
			s := len([]rune(p.Text[:at]))
			return Match{Page: p.Idx, Start: s, End: s + len([]rune(quote)), EndPage: p.Idx, Stage: "exact", Score: 1}, true
		}
	}
	return Match{}, false
}

// order is the positions of the pages to try: the hinted page first, then the others in order.
func (d *Doc) order(hint *int) []int {
	out := make([]int, 0, len(d.pages))
	if hint != nil {
		for i, p := range d.pages {
			if p.Idx == *hint {
				out = append(out, i)
			}
		}
	}
	for i, p := range d.pages {
		if hint == nil || p.Idx != *hint {
			out = append(out, i)
		}
	}
	return out
}

func (d *Doc) normalised(nq string, hint *int) (Match, bool) {
	text := d.nrmPadded
	needle := " " + nq + " "
	var best *Match
	from := 0
	for n := 0; n < 1000; n++ {
		at := strings.Index(text[from:], needle)
		if at < 0 {
			break
		}
		at += from
		s := utf8.RuneCountInString(text[:at]) // the leading space stands for the padding: s is the match's offset in nrm
		e := s + len([]rune(nq))
		m := d.match(s, e-1, "normalised", 1)
		if best == nil || hint != nil && m.Page == *hint && best.Page != *hint {
			best = &m
		}
		if hint == nil || m.Page == *hint {
			break
		}
		from = at + 1
	}
	if best == nil {
		return Match{}, false
	}
	return *best, true
}

// match builds a Match from normalised offsets [s, last] (inclusive), with "pagebreak" when it spans pages.
func (d *Doc) match(s, last int, stage string, score float64) Match {
	a, b := int(d.nsrc[s]), int(d.nsrc[last])+1
	return d.matchSrc(a, b, stage, score)
}

func (d *Doc) matchSrc(a, b int, stage string, score float64) Match {
	pa, oa := d.pageAt(a)
	pb, ob := d.pageAt(max(a, b-1))
	m := Match{Page: d.pages[pa].Idx, Start: oa, End: ob + 1, EndPage: d.pages[pb].Idx, Stage: stage, Score: score}
	if pa != pb {
		m.Stage, m.Via = "pagebreak", stage
	}
	return m
}

// pageAt is the page (position in d.pages) holding joined offset x, and x's offset in that page.
func (d *Doc) pageAt(x int) (int, int) {
	i := sort.Search(len(d.pageStart), func(i int) bool { return d.pageStart[i] > x }) - 1
	i = max(0, i)
	return i, x - d.pageStart[i]
}

// segments splits a quote at its ellipses ("...", "…", ". . ."), and with sentences also after each sentence
// (". ", "; ", "! ", "? "); segments of fewer than three words are dropped, unless that leaves none (then the
// whole quote, ellipses removed, is one segment).
func segments(quote string, sentences bool) [][]string {
	q := strings.ReplaceAll(quote, "…", "\x00")
	q = strings.ReplaceAll(q, ". . .", "\x00")
	q = strings.ReplaceAll(q, "...", "\x00")
	if sentences {
		q = sentenceEnd.ReplaceAllString(q, "$1\x00")
	}
	var out [][]string
	for _, part := range strings.Split(q, "\x00") {
		n, _ := normalise([]rune(part))
		if f := strings.Fields(string(n)); len(f) >= 3 {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		n, _ := normalise([]rune(strings.ReplaceAll(q, "\x00", " ")))
		if f := strings.Fields(string(n)); len(f) > 0 {
			out = append(out, f)
		}
	}
	return out
}

type tokHit struct {
	first, last int // token positions in the document
	matched     int
	score       float64
}

var sentenceEnd = regexp.MustCompile(`([.;!?:])\s+`)

// segGap is how far (in words) the next "…" segment may start after the previous one ends.
const segGap = 400

func (d *Doc) tokens(quote string, hint *int) (Match, bool) {
	segs := segments(quote, false)
	if m, ok := d.tokenChain(segs, segGap, hint); ok {
		return m, true
	}
	// models sometimes leave out a sentence or a clause without marking it: try the sentences as segments, which
	// must then follow each other closely
	if sents := segments(quote, true); len(sents) > len(segs) {
		return d.tokenChain(sents, sentGap, hint)
	}
	return Match{}, false
}

// sentGap is how far (in words) the next sentence may start after the previous one ends, when a quote is matched
// sentence by sentence.
const sentGap = 40

func (d *Doc) tokenChain(segs [][]string, gap int, hint *int) (Match, bool) {
	if len(segs) == 0 {
		return Match{}, false
	}
	// first segment: every good window, hinted page first; the rest must follow within gap words
	cands := d.segmentHits(segs[0], 0, len(d.toks))
	sort.SliceStable(cands, func(i, j int) bool {
		hi, hj := d.onHint(cands[i], hint), d.onHint(cands[j], hint)
		if hi != hj {
			return hi
		}
		return cands[i].score > cands[j].score
	})
	for ci, c := range cands {
		if ci >= 20 {
			break
		}
		first, last, matched, total := c.first, c.last, c.matched, len(segs[0])
		ok := true
		for _, seg := range segs[1:] {
			next := d.segmentHits(seg, last+1, min(len(d.toks), last+1+gap+len(seg)))
			if len(next) == 0 {
				ok = false
				break
			}
			sort.SliceStable(next, func(i, j int) bool {
				if next[i].score != next[j].score {
					return next[i].score > next[j].score
				}
				return next[i].first < next[j].first
			})
			last = next[0].last
			matched += next[0].matched
			total += len(seg)
		}
		// too little to go on: the segments that count are fewer than MinTokens words, or the match leaves words
		// out and has fewer than MinLooseWords (a short paraphrase of a common phrase)
		if !ok || total < MinTokens || matched < total && matched < MinLooseWords {
			continue
		}
		return d.match(d.tokStart[first], d.tokEnd[last]-1, "tokens", float64(matched)/float64(total)), true
	}
	return Match{}, false
}

func (d *Doc) onHint(h tokHit, hint *int) bool {
	if hint == nil {
		return false
	}
	p, _ := d.pageAt(int(d.nsrc[d.tokStart[h.first]]))
	return d.pages[p].Idx == *hint
}

// segmentHits is every window of the document's words [lo, hi) where at least TokenMin of the segment's words
// occur in order (also by length: the matched words must make up TokenMin of the segment's letters), packed
// tightly (the matched span at most a quarter longer than the segment, plus 4 words for a running head or a
// page number). One hit per place, the best.
func (d *Doc) segmentHits(seg []string, lo, hi int) []tokHit {
	if len(seg) == 0 || lo >= hi {
		return nil
	}
	segLen := 0
	for _, w := range seg {
		segLen += len([]rune(w))
	}
	// anchors: the segment's rarest words that the document has, up to 3
	type anc struct {
		k   int
		pos []int
	}
	var ancs []anc
	seen := map[string]bool{}
	for k, w := range seg {
		if seen[w] {
			continue
		}
		seen[w] = true
		if p := d.tokPos[w]; len(p) > 0 {
			ancs = append(ancs, anc{k, p})
		}
	}
	sort.SliceStable(ancs, func(i, j int) bool { return len(ancs[i].pos) < len(ancs[j].pos) })
	if len(ancs) > 3 {
		ancs = ancs[:3]
	}
	slack := max(4, len(seg)/4)
	best := map[int]tokHit{} // by window start bucket
	tried := map[int]bool{}
	for _, a := range ancs {
		// positions inside [lo, hi)
		i0 := sort.SearchInts(a.pos, lo)
		for n, i := 0, i0; i < len(a.pos) && a.pos[i] < hi && n < 400; i, n = i+1, n+1 {
			p := a.pos[i]
			ws := max(lo, p-a.k-slack)
			if tried[ws] {
				continue
			}
			tried[ws] = true
			we := min(hi, p-a.k+len(seg)+slack)
			if we <= ws {
				continue
			}
			matched, mlen, first, last := lcsTokens(seg, d.toks[ws:we])
			if matched == 0 {
				continue
			}
			sc := float64(matched) / float64(len(seg))
			if sc < TokenMin || float64(mlen)/float64(segLen) < TokenCharMin {
				continue
			}
			first, last = first+ws, last+ws
			if last-first+1 > len(seg)+slack {
				continue
			}
			h := tokHit{first, last, matched, sc}
			key := first / max(1, len(seg))
			if o, ok := best[key]; !ok || h.score > o.score {
				best[key] = h
			}
		}
	}
	out := make([]tokHit, 0, len(best))
	for _, h := range best {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].first < out[j].first })
	return out
}

// lcsTokens is the longest common subsequence of a and b: how many words, their total length, and the first and
// last positions in b that take part.
func lcsTokens(a, b []string) (int, int, int, int) {
	n, m := len(a), len(b)
	dp := make([]int32, (n+1)*(m+1))
	w := m + 1
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i*w+j] = dp[(i+1)*w+j+1] + 1
			} else {
				dp[i*w+j] = max(dp[(i+1)*w+j], dp[i*w+j+1])
			}
		}
	}
	count, mlen, first, last := 0, 0, -1, -1
	for i, j := 0, 0; i < n && j < m; {
		switch {
		case a[i] == b[j]:
			count++
			mlen += len([]rune(a[i]))
			if first < 0 {
				first = j
			}
			last = j
			i++
			j++
		case dp[(i+1)*w+j] >= dp[i*w+j+1]:
			i++
		default:
			j++
		}
	}
	return count, mlen, first, last
}

func (d *Doc) squashedExact(sqq string, hint *int, minLen int) (Match, bool) {
	if len([]rune(sqq)) < minLen || sqq == "" {
		return Match{}, false
	}
	var best *Match
	from := 0
	for n := 0; n < 1000; n++ {
		at := strings.Index(d.sqStr[from:], sqq)
		if at < 0 {
			break
		}
		at += from
		s := int(d.sqByteRune[at])
		e := int(d.sqByteRune[at+len(sqq)-1])
		m := d.matchSrc(int(d.sqsrc[s]), int(d.sqsrc[e])+1, "squashed", 1)
		if best == nil || hint != nil && m.Page == *hint && best.Page != *hint {
			best = &m
		}
		if hint == nil || m.Page == *hint {
			break
		}
		from = at + 1
	}
	if best == nil {
		return Match{}, false
	}
	return *best, true
}

const shingle = 8

func (d *Doc) squashedFuzzy(sqq string, hint *int) (Match, bool) {
	q := []rune(sqq)
	if len(q) > maxSquashed {
		q = q[:maxSquashed]
	}
	if len(q) < MinChars {
		return Match{}, false
	}
	type hit struct {
		s, e  int
		score float64
	}
	var hits []hit
	tried := map[int]bool{}
	step := max(1, (len(q)-shingle)/8)
	for k := 0; k+shingle <= len(q); k += step {
		sh := string(q[k : k+shingle])
		from := 0
		for n := 0; n < 30; n++ {
			at := strings.Index(d.sqStr[from:], sh)
			if at < 0 {
				break
			}
			at += from
			from = at + 1
			p := int(d.sqByteRune[at])
			ws := max(0, p-k-10)
			if tried[ws/4] {
				continue
			}
			tried[ws/4] = true
			we := min(len(d.sq), p-k+len(q)+10)
			matched, first, last := lcsRunes(q, d.sq[ws:we])
			if matched == 0 {
				continue
			}
			sc := float64(matched) / float64(len(q))
			if sc < SquashedMin || float64(last-first+1) > float64(len(q))*1.15+2 {
				continue
			}
			hits = append(hits, hit{first + ws, last + ws, sc})
		}
	}
	if len(hits) == 0 {
		return Match{}, false
	}
	bi := 0
	for i, h := range hits {
		b := hits[bi]
		hOn := hint != nil && d.pages[d.pageIdxOfSq(h.s)].Idx == *hint
		bOn := hint != nil && d.pages[d.pageIdxOfSq(b.s)].Idx == *hint
		if hOn && !bOn || hOn == bOn && h.score > b.score {
			bi = i
		}
	}
	h := hits[bi]
	return d.matchSrc(int(d.sqsrc[h.s]), int(d.sqsrc[h.e])+1, "squashed", h.score), true
}

func (d *Doc) pageIdxOfSq(s int) int {
	p, _ := d.pageAt(int(d.sqsrc[s]))
	return p
}

// lcsRunes is the longest common subsequence of a and b (characters): its length and the first and last
// positions in b that take part.
func lcsRunes(a, b []rune) (int, int, int) {
	n, m := len(a), len(b)
	w := m + 1
	dp := make([]int16, (n+1)*(m+1))
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i*w+j] = dp[(i+1)*w+j+1] + 1
			} else {
				dp[i*w+j] = max(dp[(i+1)*w+j], dp[i*w+j+1])
			}
		}
	}
	count, first, last := 0, -1, -1
	for i, j := 0, 0; i < n && j < m; {
		switch {
		case a[i] == b[j]:
			count++
			if first < 0 {
				first = j
			}
			last = j
			i++
			j++
		case dp[(i+1)*w+j] >= dp[i*w+j+1]:
			i++
		default:
			j++
		}
	}
	return count, first, last
}

// RankPages is the pages (their Idx) that match the quote best in part, best first, at most n of them: the pages
// holding its rarer words (each word weighs more the fewer pages have it) and runs of its letters (6-letter
// pieces of the quote with spaces and punctuation ignored, which survive OCR that splits or joins words). Only
// pages scoring at least a fifth of the quote's full weight count. It picks the pages worth reading again when the
// stored text is too poor for the quote to be found in it.
func (d *Doc) RankPages(quote string, n int) []int {
	nq, _ := normalise([]rune(quote))
	np := float64(len(d.pages))
	score := map[int]float64{}
	total := 0.0
	weigh := func(on map[int]bool) {
		w := math.Log(1 + np/float64(max(1, len(on))))
		total += w
		for p := range on {
			score[p] += w
		}
	}
	seen := map[string]bool{}
	for _, w := range strings.Fields(string(nq)) {
		if seen[w] || len([]rune(w)) < 3 {
			continue
		}
		seen[w] = true
		on := map[int]bool{}
		for i, t := range d.tokPos[w] {
			if i >= 2000 {
				break // a word on every page says nothing about where the quote is
			}
			p, _ := d.pageAt(int(d.nsrc[d.tokStart[t]]))
			on[p] = true
		}
		weigh(on)
	}
	sq := []rune(squash(nq))
	for k := 0; k+6 <= len(sq); k += 3 {
		sh := string(sq[k : k+6])
		if seen[sh] {
			continue
		}
		seen[sh] = true
		on := map[int]bool{}
		from := 0
		for c := 0; c < 2000; c++ {
			at := strings.Index(d.sqStr[from:], sh)
			if at < 0 {
				break
			}
			at += from
			from = at + 1
			p, _ := d.pageAt(int(d.sqsrc[d.sqByteRune[at]]))
			on[p] = true
		}
		weigh(on)
	}
	type ps struct {
		p int
		s float64
	}
	var all []ps
	for p, sc := range score {
		if sc >= total/5 {
			all = append(all, ps{p, sc})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].s != all[j].s {
			return all[i].s > all[j].s
		}
		return all[i].p < all[j].p
	})
	var out []int
	for _, x := range all[:min(n, len(all))] {
		out = append(out, d.pages[x.p].Idx)
	}
	return out
}

// ── normalising ────────────────────────────────────────────────────────────────────────────────────────────

var foldRunes = map[rune]rune{
	'‘': '\'', '’': '\'', '‚': '\'', '‛': '\'', '′': '\'', '`': '\'', '´': '\'',
	'“': '"', '”': '"', '„': '"', '‟': '"', '″': '"', '«': '"', '»': '"',
	'‐': '-', '‑': '-', '‒': '-', '–': '-', '—': '-', '―': '-', '−': '-', '﹣': '-', '－': '-',
}

func isHyphen(r rune) bool { return r == '-' || r == '‐' || r == '‑' || r == '­' }

// normalise is the text as the normalised stages compare it, with each output code point's source offset: NFKC
// (ligatures, full-width forms), quotes and dashes folded, soft hyphens dropped, a word hyphenated at a line
// break joined ("sight-\ning" -> "sighting"), lower case, and every run of anything but letters and digits
// turned into one space (no leading or trailing space).
func normalise(text []rune) ([]rune, []int32) {
	out := make([]rune, 0, len(text))
	src := make([]int32, 0, len(text))
	space := true // at the start: no leading space
	emit := func(r rune, at int) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			out = append(out, unicode.ToLower(r))
			src = append(src, int32(at))
			space = false
			return
		}
		if !space {
			out = append(out, ' ')
			src = append(src, int32(at))
			space = true
		}
	}
	for i := 0; i < len(text); i++ {
		r := text[i]
		if r == '­' {
			continue
		}
		if isHyphen(r) && i > 0 && (unicode.IsLetter(text[i-1])) {
			// a hyphen at the end of a line, the word going on on the next: join the halves
			j := i + 1
			for j < len(text) && (text[j] == ' ' || text[j] == '\t' || text[j] == '\r') {
				j++
			}
			if j < len(text) && text[j] == '\n' {
				j++
				for j < len(text) && unicode.IsSpace(text[j]) {
					j++
				}
				if j < len(text) && unicode.IsLower(text[j]) {
					i = j - 1
					continue
				}
			}
		}
		if f, ok := foldRunes[r]; ok {
			emit(f, i)
			continue
		}
		if r < 0x80 {
			emit(r, i)
			continue
		}
		for _, x := range norm.NFKC.String(string(r)) {
			emit(x, i)
		}
	}
	if len(out) > 0 && out[len(out)-1] == ' ' {
		out, src = out[:len(out)-1], src[:len(src)-1]
	}
	return out, src
}

// squash is a normalised text's letters and digits only.
func squash(n []rune) string {
	var b strings.Builder
	for _, r := range n {
		if r != ' ' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Normalise is the normalised form of a text (for display and tests).
func Normalise(s string) string {
	n, _ := normalise([]rune(s))
	return string(n)
}
