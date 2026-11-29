package extract

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Book hints from the text (dixie/books.py): ISBNs and the copyright year in the front and back matter.

var (
	isbnRE      = pyRe(`ISBN(?:-1[03])?:?\s*((?:97[89][-\s]?)?(?:\d[-\s]?){9}[\dXx])\b|\b(97[89][-\s]?(?:\d[-\s]?){9}\d)\b`)
	copyrightRE = regexp.MustCompile(`(?i)(?:copyright|©|\(c\))` + pyWS + `*(?:©` + pyWS + `*)?(?:by` + pyWS +
		`+)?[^\n\p{Nd}]{0,40}?(1[5-9]\p{Nd}\p{Nd}|20\p{Nd}\p{Nd})`)
	nonISBNRE = regexp.MustCompile(`[^0-9Xx]`)
)

// isbnValid is books.isbn_valid: the normalised ISBN-13 or ISBN-10 if its checksum holds, else "".
func isbnValid(raw string) string {
	s := strings.ToUpper(nonISBNRE.ReplaceAllString(raw, ""))
	if len(s) == 13 && allDigits(s) {
		total := 0
		for i := 0; i < 12; i++ {
			w := 1
			if i%2 == 1 {
				w = 3
			}
			total += int(s[i]-'0') * w
		}
		if (10-total%10)%10 == int(s[12]-'0') {
			return s
		}
		return ""
	}
	if len(s) == 10 && allDigits(s[:9]) {
		total := 0
		for i := 0; i < 9; i++ {
			total += (10 - i) * int(s[i]-'0')
		}
		switch {
		case s[9] == 'X':
			total += 10
		case s[9] >= '0' && s[9] <= '9':
			total += int(s[9] - '0')
		default:
			total += -999
		}
		if total%11 == 0 {
			return s
		}
	}
	return ""
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func findISBNs(text string) []string {
	var out []string
	for _, m := range isbnRE.FindAllStringSubmatch(text, -1) {
		raw := m[1]
		if raw == "" {
			raw = m[2]
		}
		if v := isbnValid(raw); v != "" && !contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func copyrightYear(text string) string {
	best := -1
	for _, m := range copyrightRE.FindAllStringSubmatch(text, -1) {
		if y := pyInt(m[1]); best < 0 || y < best {
			best = y
		}
	}
	if best < 0 {
		return ""
	}
	return strconv.Itoa(best)
}

// hintsFromPages is books.hints_from_pages: ISBN and copyright year from a book's first ten and last three pages.
func hintsFromPages(pages []string) map[string]any {
	front := strings.Join(pages[:min(10, len(pages))], "\n")
	back := ""
	if len(pages) > 10 {
		back = strings.Join(pages[len(pages)-3:], "\n")
	}
	out := map[string]any{}
	if isbns := findISBNs(front + "\n" + back); len(isbns) > 0 {
		out["isbn"] = isbns[0]
		if len(isbns) > 1 {
			out["other_isbns"] = isbns[1:min(5, len(isbns))]
		}
	}
	if y := copyrightYear(front); y != "" {
		out["copyright_year"] = y
	}
	return out
}

func countDigits(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

// HintsFromPages is books.hints_from_pages for callers outside the package (the PDF reader of the import):
// {"isbn", "other_isbns", "copyright_year"} as found, empty when nothing is.
func HintsFromPages(pages []string) map[string]any { return hintsFromPages(pages) }
