package quoteloc

// The fragments stage: a row of a scanned table, form or index card that the model quoted as its cells joined by
// "…" ("Unk 2 ob- jects ... faded from ... silver ... view"), while the stored text has the cells on separate
// lines among OCR debris. The fragments must be found on one page, in order, within a bounded stretch of text
// (all of them, or all but one when there are four or more: OCR can garble a cell past recognition);
// short fragments match as whole words, longer ones may match loosely (OCR misreads), numbers exactly. Enough
// fragments, letters and exactly matched letters are required that a coincidence does not count.

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// Limits of the fragments stage.
const (
	FragMinCount     = 3    // fragments matched
	FragMinLetters   = 15   // letters and digits matched in all
	FragFuzzyLetters = 5    // a word needs this many letters to match loosely...
	FragFuzzyMin     = 0.75 // ...at this similarity (characters, as difflib's ratio)
	FragWindow       = 1500 // the fragments lie within this many characters of page text (or 2× the quote + 600)
)

var (
	fragSplit   = regexp.MustCompile(`\.\s?\.\s?\.|…|\|`)
	fragHyphen  = regexp.MustCompile(`(\pL)-\s+(\pL)`) // "ob- jects": a word broken at a line end, as copied
	maxAnchors  = 60
	maxFragPage = 40
)

type fragment struct {
	toks    []string
	sq      []rune // letters and digits
	digits  []string
	letters int
}

// fragmentsOf splits a quote into its fragments ("", too few: nil).
func fragmentsOf(quote string) []fragment {
	var out []fragment
	for _, part := range fragSplit.Split(fragHyphen.ReplaceAllString(quote, "$1$2"), -1) {
		n, _ := normalise([]rune(part))
		toks := strings.Fields(string(n))
		if len(toks) == 0 {
			continue
		}
		f := fragment{toks: toks, sq: []rune(squash(n))}
		f.letters = len(f.sq)
		for _, t := range toks {
			if strings.IndexFunc(t, unicode.IsDigit) >= 0 {
				f.digits = append(f.digits, t)
			}
		}
		out = append(out, f)
	}
	return out
}

type fragHit struct {
	end     int     // token after the match
	matched int     // letters of the fragment's words matched
	exact   int     // ...of them exactly
	sim     float64 // the matched letters times their similarity, summed
}

// fragGap is how many stray words (OCR debris between table lines) may sit between two words of one fragment.
const fragGap = 15

// FragWordsMin is the share of a fragment's letters its matched words must hold (OCR may lose a short word).
const FragWordsMin = 0.6

// matchAt matches fragment f starting at document token j (not beyond token lim): its words in order, each
// exactly, or loosely when it has FragFuzzyLetters letters or more (against one page word, two run together where
// OCR split it, or the halves of a word broken at a line end); up to fragGap stray words between them. The first
// word must match (firstExact: exactly); a later word may be missing, but never a number, and the matched words
// must hold FragWordsMin of the fragment's letters.
func (d *Doc) matchAt(f fragment, j, lim int, firstExact bool) (fragHit, bool) {
	var h fragHit
	k := j
	for i, w := range f.toks {
		found := false
		// an exact word within the gap first, then a loose one
		for pass := 0; pass < 2 && !found; pass++ {
			for g := 0; g <= fragGap && k+g < lim; g++ {
				if i == 0 && g > 0 {
					break // the fragment starts at j
				}
				if pass == 0 && !numberIn(w, d.toks[k+g]) && d.toks[k+g] != w || pass == 1 && i == 0 && firstExact {
					continue
				}
				n, ex, sim, ok := 1, true, 1.0, true
				if d.toks[k+g] != w && !numberIn(w, d.toks[k+g]) {
					n, ex, sim, ok = d.wordAt(w, k, k+g, lim)
				}
				if ok {
					l := len([]rune(w))
					h.matched += l
					if ex {
						h.exact += l
					}
					h.sim += sim * float64(l)
					k, found = k+g+n, true
					break
				}
			}
		}
		if !found && (i == 0 || strings.IndexFunc(w, unicode.IsDigit) >= 0) {
			return fragHit{}, false
		}
	}
	if float64(h.matched) < FragWordsMin*float64(f.letters) {
		return fragHit{}, false
	}
	h.end = k
	return h, true
}

// numberIn: w is a number found inside page word t with no digit either side ("1947" in "dato3ng1947", not "2"
// in "12").
func numberIn(w, t string) bool {
	if strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) >= 0 || w == "" {
		return false
	}
	for from := 0; ; {
		i := strings.Index(t[from:], w)
		if i < 0 {
			return false
		}
		i += from
		before, after := i == 0 || !unicode.IsDigit(rune(t[i-1])), i+len(w) == len(t) || !unicode.IsDigit(rune(t[i+len(w)]))
		if before && after {
			return true
		}
		from = i + 1
	}
}

// wordAt matches one word of a fragment at document token k (from: the first token after the previous word):
// how many page words it took, exactly or not, and its similarity.
func (d *Doc) wordAt(w string, from, k, lim int) (int, bool, float64, bool) {
	if d.toks[k] == w {
		return 1, true, 1, true
	}
	wr := []rune(w)
	if len(wr) < FragFuzzyLetters || strings.IndexFunc(w, unicode.IsDigit) >= 0 {
		return 0, false, 0, false
	}
	bestN, best := 0, 0.0
	cand := []rune(d.toks[k])
	for n := 1; n <= 2 && k+n <= lim; n++ {
		if n == 2 {
			cand = append(cand, []rune(d.toks[k+1])...)
		}
		if strings.IndexFunc(string(cand), unicode.IsDigit) >= 0 {
			break
		}
		if diff := len(cand) - len(wr); diff > max(2, len(wr)/3) || -diff > max(2, len(wr)/3) {
			continue // a word split by OCR is about as long as the word
		}
		m, _, _ := lcsRunes(wr, cand)
		if r := 2 * float64(m) / float64(len(wr)+len(cand)); r > best {
			bestN, best = n, r
		}
	}
	// a word broken at a line end ("ob-") whose rest OCR put further down, among debris ("jocts")
	if from < k && d.hyphEnd[from] {
		cand := append([]rune(d.toks[from]), []rune(d.toks[k])...)
		if diff := len(cand) - len(wr); diff <= max(2, len(wr)/3) && -diff <= max(2, len(wr)/3) {
			m, _, _ := lcsRunes(wr, cand)
			if r := 2 * float64(m) / float64(len(wr)+len(cand)); r > best {
				bestN, best = 1, r
			}
		}
	}
	if best >= FragFuzzyMin {
		return bestN, false, best, true
	}
	return 0, false, 0, false
}

func containsStr(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// pageTokens is the document token range [a, b) of page position p.
func (d *Doc) pageTokens(p int) (int, int) {
	start := d.pageStart[p]
	end := 1 << 62
	if p+1 < len(d.pageStart) {
		end = d.pageStart[p+1]
	}
	a := sort.Search(len(d.toks), func(i int) bool { return int(d.nsrc[d.tokStart[i]]) >= start })
	b := sort.Search(len(d.toks), func(i int) bool { return int(d.nsrc[d.tokStart[i]]) >= end })
	return a, b
}

func (d *Doc) fragments(quote string, hint *int) (Match, bool) {
	frs := fragmentsOf(quote)
	if len(frs) < FragMinCount {
		return Match{}, false
	}
	total := 0
	for _, f := range frs {
		total += f.letters
	}
	if total < FragMinLetters {
		return Match{}, false
	}
	window := max(FragWindow, 2*len([]rune(quote))+600)
	// pages worth trying: those where fragments occur exactly, most exact letters first (at least half of the
	// letters must match exactly, so a page without enough of them cannot pass)
	exactLetters := map[int]int{} // per page: letters of the fragments' words found there exactly (an upper bound)
	seen := map[string]bool{}
	for _, f := range frs {
		for _, w := range f.toks {
			if seen[w] {
				continue
			}
			seen[w] = true
			on := map[int]bool{}
			for i, j := range d.tokPos[w] {
				if i > 5000 {
					break
				}
				p, _ := d.pageAt(int(d.nsrc[d.tokStart[j]]))
				on[p] = true
			}
			for p := range on {
				exactLetters[p] += len([]rune(w))
			}
		}
	}
	var pages []int
	for p, n := range exactLetters {
		if 8*n >= 3*total { // half of three quarters
			pages = append(pages, p)
		}
	}
	sort.Slice(pages, func(i, j int) bool {
		hi := hint != nil && d.pages[pages[i]].Idx == *hint
		hj := hint != nil && d.pages[pages[j]].Idx == *hint
		if hi != hj {
			return hi
		}
		if exactLetters[pages[i]] != exactLetters[pages[j]] {
			return exactLetters[pages[i]] > exactLetters[pages[j]]
		}
		return pages[i] < pages[j]
	})
	if len(pages) > maxFragPage {
		pages = pages[:maxFragPage]
	}
	for _, p := range pages {
		a, b := d.pageTokens(p)
		anchors := 0
		for j := a; j < b && anchors < maxAnchors; j++ {
			h0, ok := d.matchAt(frs[0], j, b, false)
			if !ok {
				continue
			}
			anchors++
			startSrc := int(d.nsrc[d.tokStart[j]])
			pos, lastEnd := h0.end, h0.end
			exact, sims, matched, missed := h0.exact, h0.sim, h0.matched, 0
			for _, f := range frs[1:] {
				// the first place the fragment starts with an exact word, else the first loose one
				hit, got := fragHit{}, false
				for pass := 0; pass < 2 && !got; pass++ {
					for k := pos; k < b; k++ {
						if int(d.nsrc[d.tokStart[k]])-startSrc > window {
							break
						}
						if h, ok := d.matchAt(f, k, b, pass == 0); ok {
							hit, got = h, true
							break
						}
					}
				}
				if !got {
					missed++ // a cell OCR garbled past recognition: one may be missing, see below
					continue
				}
				pos, lastEnd = hit.end, hit.end
				sims += hit.sim
				exact += hit.exact
				matched += hit.matched
			}
			// every fragment, or all but one of four or more; enough letters, three quarters of the quote's, and
			// at least half of them exactly
			if missed > 1 || missed == 1 && len(frs) < 4 || len(frs)-missed < FragMinCount ||
				matched < FragMinLetters || 4*matched < 3*total || 2*exact < matched {
				continue
			}
			endSrc := int(d.nsrc[d.tokEnd[lastEnd-1]-1]) + 1
			if endSrc-startSrc > window {
				continue
			}
			return d.matchSrc(startSrc, endSrc, "fragments", sims/float64(total)), true
		}
	}
	return Match{}, false
}
