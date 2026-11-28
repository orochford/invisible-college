package clijobs

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Helpers that reproduce Python's string behaviour where the commands' output or stored values depend on it:
// padding and slicing count code points, str.lower/strip/split use Python's whitespace and case rules, regex
// classes \s \d \w are Unicode, numbers print as Python prints them.

// pyIsSpace is str.isspace() for one character (what \s, strip() and split() use in Python).
func pyIsSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x1f, 0x85, 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

// digitValue is the value of a Unicode decimal digit (what Python's \d and int() accept).
func digitValue(r rune) (int, bool) {
	if r >= '0' && r <= '9' {
		return int(r - '0'), true
	}
	if !unicode.Is(unicode.Nd, r) {
		return 0, false
	}
	// decimal digits come in contiguous runs of ten starting at a code point whose value is 0
	z := r
	for i := 0; i < 10 && unicode.Is(unicode.Nd, z-1); i++ {
		z--
	}
	return int(r-z) % 10, true
}

func atoiPy(s string) int { n, _ := pyInt(s); return n }

func PyStrip(s string) string        { return strings.TrimFunc(s, pyIsSpace) }
func PyStripChars(s, cs string) string { return strings.Trim(s, cs) }
func PyFields(s string) []string     { return strings.FieldsFunc(s, pyIsSpace) }

// PyLower is str.lower(): like strings.ToLower except 'İ' becomes "i̇" as in Python.
func PyLower(s string) string {
	if strings.ContainsRune(s, 'İ') {
		s = strings.ReplaceAll(s, "İ", "i̇")
	}
	return strings.ToLower(s)
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// Trunc is s[:n] on code points.
func Trunc(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// Ljust/Rjust are f"{s:<n}" / f"{s:>n}".
func Ljust(s string, n int) string {
	if k := runeLen(s); k < n {
		return s + strings.Repeat(" ", n-k)
	}
	return s
}
func Rjust(s string, n int) string {
	if k := runeLen(s); k < n {
		return strings.Repeat(" ", n-k) + s
	}
	return s
}

// Commas is f"{n:,}".
func Commas(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// PyRepr is repr(str).
func PyRepr(s string) string {
	q := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(q):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x` + strconv.FormatInt(int64(r)+0x100, 16)[1:])
		case r >= 0x80 && !unicode.IsPrint(r) && r != ' ':
			if r <= 0xff {
				b.WriteString(`\x` + strconv.FormatInt(int64(r)+0x100, 16)[1:])
			} else if r <= 0xffff {
				b.WriteString(`\u` + strconv.FormatInt(int64(r)+0x10000, 16)[1:])
			} else {
				b.WriteString(`\U` + strconv.FormatInt(int64(r)+0x100000000, 16)[1:])
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// PyFloatRepr is repr(float): shortest round-trip digits, exponent below 1e-4 and from 1e16, ".0" on integers.
func PyFloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde±XX
	mant, expS, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expS)
	if exp < -4 || exp >= 16 {
		if !strings.Contains(mant, ".") {
			// Python: 1e+16
		}
		sign := "+"
		if exp < 0 {
			sign, exp = "-", -exp
		}
		es := strconv.Itoa(exp)
		if len(es) < 2 {
			es = "0" + es
		}
		return mant + "e" + sign + es
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".") {
		s += ".0"
	}
	return s
}

// PyFloat marshals to JSON as Python's json.dumps writes a float (1.0, not 1).
type PyFloat float64

func (f PyFloat) MarshalJSON() ([]byte, error) {
	if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
		return []byte("null"), nil
	}
	return []byte(PyFloatRepr(float64(f))), nil
}

// PyFloatPtr is an optional float (None when nil).
func PyFloatPtr(p *float64) any {
	if p == nil {
		return nil
	}
	return PyFloat(*p)
}

// PyDatetime is str(datetime) for an aware timestamp as asyncpg returns it (UTC): "2026-11-28 10:00:00.123456+00:00".
func PyDatetime(t time.Time) string {
	t = t.UTC()
	s := t.Format("2006-01-02 15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += "." + strconv.Itoa(us+1000000)[1:]
	}
	return s + "+00:00"
}

// PyDate is str(date).
func PyDate(t time.Time) string { return t.Format("2006-01-02") }

// pyre compiles a Python regex for Go: \s \d \w (and \S \D \W) get Python's Unicode meaning. Python's \b stays
// RE2's ASCII \b (a difference only next to non-ASCII letters or digits).
func pyre(p string) *regexp.Regexp {
	return regexp.MustCompile(pyPattern(p))
}

const (
	pySpaceCls = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`
	pyDigitCls = `\p{Nd}`
	pyWordCls  = `\p{L}\p{N}_`
)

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
			case inClass && neg: // e.g. [\W_]: RE2 accepts \PN etc., keep it simple via Go's ASCII class
				b.WriteString(`\` + string(n))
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

// jsonRound is json.loads(json.dumps(v)): what a value looks like once stored as a job result.
func jsonRound(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	json.Unmarshal(b, &out)
	return out
}
