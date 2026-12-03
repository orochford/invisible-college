package quoteloc

// The words stage, tried last: every distinctive word of the quote on one page, in any order. A table, a form or
// a page in two columns is read by the model across a row ("Observer's Name D. A. Houser Occupation Railroad
// Employee"), while the text layer or OCR reads it column by column ("Observer's Name / D. A. Houser / F. Jo
// Smith / … / Occupation / Railroad Employee / …"), so the words are all there but not in the quote's order.
//
// To keep a coincidence from counting, the quote must have at least WordsMinTokens distinctive words (words of
// three letters or more that are not common words, and every number), every number and every capitalised word
// (a name or a place; not the first word of a sentence, nor a common capitalised word like "The" or "Mr") must
// be on the page, and of the other words none may be missing, or one when the quote has WordsSlipFrom or more
// distinctive words (an OCR slip). A quote with no name and no number needs WordsMinPlain distinctive words, all
// on the page. The words must be on one page, within WordsMaxSpan consecutive words of it, packed more tightly
// than the page's own words would be by chance (WordsChanceMax): a quote whose words are spread over two pages,
// or thinly over a long page, or are the commonest words of a catalogue page, does not match here.

import (
	"math"
	"strings"
	"unicode"
)

// Limits of the words stage.
const (
	WordsMinTokens = 5  // distinctive words a quote needs for the words stage
	WordsSlipFrom  = 10 // with this many distinctive words, one word that is not a name or a number may be missing
	WordsMinPlain  = 8  // a quote with no name and no number needs this many distinctive words, all on the page
	// WordsMaxSpan: the quote's words must lie within this many consecutive words of the page. A table row read
	// column by column or a newspaper column interleaved with its neighbours spreads them over a few hundred
	// words; on a long page (a catalogue of thousands of entries) common words and numbers are found by chance
	// thousands of words apart. Measured on the archive (1,000 located quotes against every other document's
	// stored text, 4.3 million pairs, leaving out documents that hold the quote itself): 381 pages matched with no
	// limit, 3 within 400 words, 2 with the chance test as well (both the same text in another document).
	WordsMaxSpan = 400
	// WordsChanceMax: the most windows of that length that would hold the quote's words by chance if the page's
	// words were shuffled (wordsChance). It turns away a dense catalogue page full of the quote's dates, states and
	// shapes ("2014-06-11 · 02:30 · Myrtle Beach, SC, United States · triangle", 0.013) while a real table row is
	// far below it (the Houser row: about 0.0003; most finds 1e-6 or less).
	WordsChanceMax = 0.005
)

// stopWords are common English words (three letters or more) that say nothing about where a quote is.
var stopWords = setOf(`
the and was were that with from this have had has they them their there what which when where into been also
very over some about would could should said for are not but his her its our you your one two three him she
who whom whose why how all any both each few more most other such only own same than too can will just don now
then once here these those being does did doing having out off again further under above below between through
during before after while because until against upon onto among within without along across behind beyond
toward towards per via yet nor may might must shall ought let get got gets getting make made makes come came
going went gone say says see saw seen look looked like well even still back much many any every another
mr mrs ms dr miss sir yes not no its it's itself himself herself themselves myself yourself ourselves`)

// commonCaps are words often capitalised that are not names: they count as distinctive words but need not be on
// the page (form labels, titles).
var commonCaps = setOf(`
observer observers observed witness witnesses name names date dates time place location address occupation
remarks page report reports subject case file note notes item items description details source reference
however therefore although also then there this that these those however further additional summary`)

func setOf(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// abbrevs end in a full stop without ending a sentence.
var abbrevs = setOf("mr mrs ms dr st jr sr no lt col gen capt sgt maj cpl pvt prof rev mt ft vs etc co inc")

type wordTok struct {
	t        string
	required bool // a number or a capitalised word: must be on the page
	label    bool // a form label ("Occupation", "Observed"): printed once per column, so it may be missing
}

// wordsOf is the quote's distinctive words, each once, with whether it must be on the page.
func wordsOf(quote string) []wordTok {
	var out []wordTok
	at := map[string]int{}
	add := func(t string, req bool) {
		if i, ok := at[t]; ok {
			out[i].required = out[i].required || req
			return
		}
		at[t] = len(out)
		out = append(out, wordTok{t: t, required: req, label: !req && commonCaps[t]})
	}
	raw := strings.Fields(quote)
	for i, w := range raw {
		sentenceStart := i == 0
		if i > 0 {
			prev := strings.TrimRight(raw[i-1], `"'”’)]»`)
			if strings.HasSuffix(prev, ".") || strings.HasSuffix(prev, "!") || strings.HasSuffix(prev, "?") {
				pn, _ := normalise([]rune(prev))
				pt := strings.Fields(string(pn))
				last := ""
				if len(pt) > 0 {
					last = pt[len(pt)-1]
				}
				// "D. A. Houser", "Mr. Smith": an initial or an abbreviation does not end a sentence
				sentenceStart = len([]rune(last)) > 1 && !abbrevs[last]
			}
		}
		rw := []rune(w)
		n, src := normalise(rw)
		start := 0
		for k := 0; k <= len(n); k++ {
			if k < len(n) && n[k] != ' ' {
				continue
			}
			if k > start {
				t := string(n[start:k])
				isNum := strings.IndexFunc(t, unicode.IsDigit) >= 0
				switch {
				case isNum:
					add(t, true)
				case len([]rune(t)) >= 3 && !stopWords[t]:
					capital := unicode.IsUpper(rw[src[start]])
					add(t, capital && !sentenceStart && !commonCaps[t])
				}
			}
			start = k + 1
		}
	}
	return out
}

// Words is the words stage alone (Locate tries it last): the page holding every distinctive word of the quote, in
// any order.
func (d *Doc) Words(quote string, hint *int) (Match, bool) {
	ws := wordsOf(quote)
	if len(ws) < WordsMinTokens || len(d.pages) == 0 {
		return Match{}, false
	}
	need := 0
	for _, w := range ws {
		if w.required {
			need++
		}
	}
	allowed := 0
	if len(ws) >= WordsSlipFrom {
		allowed = 1
	}
	if need == 0 {
		// no name or number to pin it down: common words in another order are too easily on a page by chance
		if len(ws) < WordsMinPlain {
			return Match{}, false
		}
		allowed = 0
	}
	tp := d.tokPage
	present := map[int32]int{}
	reqPresent := map[int32]int{}
	labelPresent := map[int32]int{}
	labels := 0
	for _, w := range ws {
		if w.label {
			labels++
		}
	}
	for _, w := range ws {
		last := int32(-1)
		for _, i := range d.tokPos[w.t] {
			p := tp[i]
			if p == last {
				continue
			}
			last = p
			present[p]++
			if w.required {
				reqPresent[p]++
			}
			if w.label {
				labelPresent[p]++
			}
		}
	}
	idx := map[string]int{}
	for i, w := range ws {
		idx[w.t] = i
	}
	best, bestN := -1, 0
	for p, n := range present {
		// missing form labels don't count: a table prints each label once, at the head of its column
		if reqPresent[p] < need || len(ws)-n-(labels-labelPresent[p]) > allowed {
			continue
		}
		pi := int(p)
		if span := d.wordsSpan(pi, idx, n); span > WordsMaxSpan || d.wordsChance(pi, idx, span) > WordsChanceMax {
			continue
		}
		switch {
		case best < 0 || n > bestN:
			best, bestN = pi, n
		case n == bestN:
			onP := hint != nil && d.pages[pi].Idx == *hint
			onB := hint != nil && d.pages[best].Idx == *hint
			if onP && !onB || onP == onB && pi < best {
				best = pi
			}
		}
	}
	if best < 0 {
		return Match{}, false
	}
	pg := d.pages[best]
	// the words are scattered over the page: the match is the whole page
	return Match{Page: pg.Idx, Start: 0, End: len([]rune(pg.Text)), EndPage: pg.Idx, Stage: "words",
		Score: float64(bestN) / float64(len(ws))}, true
}

// wordsSpan is the fewest consecutive words of page p (position) that hold all n of the quote's distinctive words
// present on it (idx: word -> its number).
func (d *Doc) wordsSpan(p int, idx map[string]int, n int) int {
	a, b := d.pageTokens(p)
	count := make([]int, len(idx))
	have, best, lo := 0, b-a+1, a
	for hi := a; hi < b; hi++ {
		k, ok := idx[d.toks[hi]]
		if !ok {
			continue
		}
		if count[k] == 0 {
			have++
		}
		count[k]++
		for have == n {
			if hi-lo+1 < best {
				best = hi - lo + 1
			}
			if k2, ok := idx[d.toks[lo]]; ok {
				count[k2]--
				if count[k2] == 0 {
					have--
				}
			}
			lo++
		}
	}
	return best
}

// wordsTypicalPage is the words of a typical page.
const wordsTypicalPage = 300

// wordsChance is how many windows of span words of page p would hold the quote's words present on it if the
// page's words were shuffled: the page's windows of that length times, for each word, the chance a window holds it.
func (d *Doc) wordsChance(p int, idx map[string]int, span int) float64 {
	a, b := d.pageTokens(p)
	n := float64(b - a)
	if n == 0 || span <= 0 {
		return 1
	}
	count := make([]int, len(idx))
	for i := a; i < b; i++ {
		if k, ok := idx[d.toks[i]]; ok {
			count[k]++
		}
	}
	e := math.Max(1, n/float64(span))
	m := math.Max(n, wordsTypicalPage) // a short page is not a sample of its words: weigh them as on a full page
	for _, c := range count {
		if c > 0 {
			e *= 1 - math.Pow(1-float64(c)/m, float64(span))
		}
	}
	return e
}
