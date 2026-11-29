package sourcecheck

// Python's re on str patterns, as far as the source checker's patterns need it. RE2 has the same leftmost-first
// preference as Python's backtracking engine for patterns without backreferences or lookaround; what differs is
// handled here:
//
//   - \s \d \w (and \S \D \W outside classes) get their Unicode meaning (pyPattern);
//   - \b is ASCII in RE2. A pattern marked "proxy" runs over a copy of the text in which every non-ASCII word
//     character is '_' (an ASCII word character no pattern here names), so \b sees the boundaries Python sees.
//     The copy has one rune per rune, so counted repeats ({0,110}) count the same; offsets are mapped back;
//   - a lookbehind at the start of a match ((?<![\w.])) is a predicate on the rune before the match;
//   - a lookahead is rewritten by hand where it occurs (none is left in a compiled pattern).
//
// Offsets returned are byte offsets into the original string.

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	pySpaceCls = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`
	pyDigitCls = `\p{Nd}`
	pyWordCls  = `\p{L}\p{N}_`
)

// pyPattern rewrites \s \d \w for RE2.
func pyPattern(p string) string {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '\\' && i+1 < len(p) {
			n := p[i+1]
			i++
			var cls string
			neg := false
			switch n {
			case 's':
				cls = pySpaceCls
			case 'S':
				cls, neg = pySpaceCls, true
			case 'd':
				cls = pyDigitCls
			case 'D':
				cls, neg = pyDigitCls, true
			case 'w':
				cls = pyWordCls
			case 'W':
				cls, neg = pyWordCls, true
			default:
				b.WriteByte('\\')
				b.WriteByte(n)
				continue
			}
			switch {
			case inClass && !neg:
				b.WriteString(cls)
			case inClass:
				b.WriteString(`\` + string(n)) // not used by the patterns here
			case neg:
				b.WriteString("[^" + cls + "]")
			default:
				b.WriteString("[" + cls + "]")
			}
			continue
		}
		if c == '[' && !inClass {
			inClass = true
			b.WriteByte(c)
			if i+1 < len(p) && p[i+1] == '^' {
				b.WriteByte('^')
				i++
			}
			if i+1 < len(p) && p[i+1] == ']' {
				b.WriteString(`\]`)
				i++
			}
			continue
		}
		if c == ']' && inClass {
			inClass = false
		}
		b.WriteByte(c)
	}
	return b.String()
}

// isPyWord is a character Python's \w matches.
func isPyWord(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

// isPySpace is str.isspace() for one character (and what \s matches).
func isPySpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x1c, 0x1d, 0x1e, 0x1f, 0x85, 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

// pyRx is one compiled Python pattern.
type pyRx struct {
	re    *regexp.Regexp
	proxy bool
	// lb, when set, is a negative lookbehind at the match start: a match may not start right after a rune for
	// which lb returns true.
	lb func(prev rune) bool
}

// rx compiles a Python pattern (flags as an RE2 prefix like "(?i)"). Patterns with \b are run on the word proxy.
func rx(pattern string) *pyRx {
	return &pyRx{re: regexp.MustCompile(pyPattern(pattern)), proxy: strings.Contains(pattern, `\b`)}
}

// rxLB is rx with a negative lookbehind predicate at the match start.
func rxLB(pattern string, lb func(prev rune) bool) *pyRx {
	x := rx(pattern)
	x.lb = lb
	return x
}

// wordProxy is s with each non-ASCII word character replaced by '_', and the map from proxy byte offsets to s's.
func wordProxy(s string) (string, []int) {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return s, nil
	}
	var b strings.Builder
	off := make([]int, 0, len(s)+1)
	for i, r := range s {
		if r >= utf8.RuneSelf && isPyWord(r) {
			b.WriteByte('_')
			off = append(off, i)
			continue
		}
		_, n := utf8.DecodeRuneInString(s[i:])
		b.WriteString(s[i : i+n])
		for k := 0; k < n; k++ {
			off = append(off, i+k)
		}
	}
	off = append(off, len(s))
	return b.String(), off
}

func mapLoc(loc []int, off []int) []int {
	if off == nil {
		return loc
	}
	out := make([]int, len(loc))
	for i, v := range loc {
		if v < 0 {
			out[i] = v
		} else {
			out[i] = off[v]
		}
	}
	return out
}

// all is finditer: every non-overlapping match, as submatch index pairs into s.
func (x *pyRx) all(s string) [][]int {
	t, off := s, []int(nil)
	if x.proxy {
		t, off = wordProxy(s)
	}
	if x.lb == nil {
		locs := x.re.FindAllStringSubmatchIndex(t, -1)
		if off != nil {
			for i := range locs {
				locs[i] = mapLoc(locs[i], off)
			}
		}
		return locs
	}
	var out [][]int
	pos := 0
	for pos <= len(t) {
		loc := x.re.FindStringSubmatchIndex(t[pos:])
		if loc == nil {
			break
		}
		for i := range loc {
			if loc[i] >= 0 {
				loc[i] += pos
			}
		}
		start := loc[0]
		orig := start
		if off != nil {
			orig = off[start]
		}
		if orig > 0 {
			prev, _ := utf8.DecodeLastRuneInString(s[:orig])
			if x.lb(prev) {
				_, n := utf8.DecodeRuneInString(t[start:])
				if n == 0 {
					n = 1
				}
				pos = start + n
				continue
			}
		}
		out = append(out, mapLoc(loc, off))
		if loc[1] > start {
			pos = loc[1]
		} else {
			_, n := utf8.DecodeRuneInString(t[loc[1]:])
			if n == 0 {
				n = 1
			}
			pos = loc[1] + n
		}
	}
	return out
}

// search is re.search: the first match, or nil.
func (x *pyRx) search(s string) []int {
	if x.lb == nil {
		t, off := s, []int(nil)
		if x.proxy {
			t, off = wordProxy(s)
		}
		loc := x.re.FindStringSubmatchIndex(t)
		if loc == nil {
			return nil
		}
		return mapLoc(loc, off)
	}
	a := x.all(s)
	if len(a) == 0 {
		return nil
	}
	return a[0]
}

func (x *pyRx) has(s string) bool { return x.search(s) != nil }

// findAll is re.findall for a pattern without groups (or group 1 when there is one).
func (x *pyRx) findAll(s string) []string {
	var out []string
	for _, loc := range x.all(s) {
		g := 0
		if len(loc) > 2 {
			g = 1
		}
		if loc[2*g] < 0 {
			out = append(out, "")
			continue
		}
		out = append(out, s[loc[2*g]:loc[2*g+1]])
	}
	return out
}

// sub is re.sub with a function of the match (group spans into s).
func (x *pyRx) subFunc(s string, fn func(s string, loc []int) string) string {
	locs := x.all(s)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		b.WriteString(s[last:loc[0]])
		b.WriteString(fn(s, loc))
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

// sub is re.sub with a literal replacement.
func (x *pyRx) sub(s, repl string) string {
	return x.subFunc(s, func(string, []int) string { return repl })
}

func grp(s string, loc []int, g int) string {
	if 2*g+1 >= len(loc) || loc[2*g] < 0 {
		return ""
	}
	return s[loc[2*g]:loc[2*g+1]]
}

func hasGrp(loc []int, g int) bool { return 2*g+1 < len(loc) && loc[2*g] >= 0 }

// ---------------------------------------------------------------- Python str helpers

func pyStrip(s string) string { return strings.TrimFunc(s, isPySpace) }

func pyFields(s string) []string { return strings.FieldsFunc(s, isPySpace) }

func pyJoinFields(s string) string { return strings.Join(pyFields(s), " ") }

// runeLen is len(s) in Python.
func runeLen(s string) int { return utf8.RuneCountInString(s) }

// rslice is s[i:j] on code points (j < 0: to the end), clamped as Python clamps.
func rslice(s string, i, j int) string {
	n := runeLen(s)
	if j < 0 || j > n {
		j = n
	}
	if i < 0 {
		i = 0
	}
	if i >= j {
		return ""
	}
	if i == 0 && j == n {
		return s
	}
	bi, bj := -1, len(s)
	k := 0
	for b := range s {
		if k == i {
			bi = b
		}
		if k == j {
			bj = b
			break
		}
		k++
	}
	if bi < 0 {
		return ""
	}
	return s[bi:bj]
}

// head is s[:n] on code points.
func head(s string, n int) string { return rslice(s, 0, n) }

// runeIndex is the code point offset of byte offset b in s.
func runeIndex(s string, b int) int { return utf8.RuneCountInString(s[:b]) }

// byteIndex is the byte offset of code point offset i in s (len(s) at or past the end).
func byteIndex(s string, i int) int {
	k := 0
	for b := range s {
		if k == i {
			return b
		}
		k++
	}
	return len(s)
}

// pyFind is str.find(sub, start) on code points.
func pyFind(s, sub string, start int) int {
	b := byteIndex(s, start)
	if b > len(s) {
		return -1
	}
	j := strings.Index(s[b:], sub)
	if j < 0 {
		return -1
	}
	return start + runeIndex(s[b:], j)
}

// pyLower is str.lower().
func pyLower(s string) string { return strings.ToLower(s) }

// pyIsUpper is str.isupper(): at least one cased character and no lower-case one.
func pyIsUpper(s string) bool {
	cased := false
	for _, r := range s {
		if unicode.IsLower(r) || unicode.IsTitle(r) {
			return false
		}
		if unicode.IsUpper(r) {
			cased = true
		}
	}
	return cased
}

// pyIsAlnum is str.isalnum() for one character.
func pyIsAlnum(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
