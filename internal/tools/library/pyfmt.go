package library

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// pyIsDigit is str.isdigit().
func pyIsDigit(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) && !isOtherDigit(r) {
			return false
		}
	}
	return true
}

// isOtherDigit: the superscript and circled digits str.isdigit() also accepts (Numeric_Type=Digit).
func isOtherDigit(r rune) bool {
	return r == 0xb2 || r == 0xb3 || r == 0xb9 || (r >= 0x2070 && r <= 0x2079) || (r >= 0x2080 && r <= 0x2089) ||
		(r >= 0x2460 && r <= 0x2468) || (r >= 0x2474 && r <= 0x247c) || (r >= 0x2488 && r <= 0x2490) ||
		r == 0x24ea || (r >= 0x24f5 && r <= 0x24fd) || r == 0x24ff || (r >= 0x2776 && r <= 0x277e) ||
		(r >= 0x2780 && r <= 0x2788) || (r >= 0x278a && r <= 0x2792)
}

// pageWhere is "p. 12" for a digit label, else the label.
func pageWhere(label string) string {
	if pyIsDigit(label) {
		return "p. " + label
	}
	return label
}

// cut is s[:n] in code points.
func cut(s string, n int) string {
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

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// pySlice is the [lo, hi) bounds of seq[lo:hi] for a sequence of length n (Python's negative and clamped indexes).
func pySlice(n, lo, hi int) (int, int) {
	norm := func(i int) int {
		if i < 0 {
			i += n
			if i < 0 {
				i = 0
			}
		}
		if i > n {
			i = n
		}
		return i
	}
	lo, hi = norm(lo), norm(hi)
	if hi < lo {
		hi = lo
	}
	return lo, hi
}

// isWordRune is a Unicode \w character (re's default for str patterns).
func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.IsNumber(r)
}

// pyYear is models.Document.year: the first \b(1[5-9]\d\d|20\d\d)\b in s (ASCII digits; Unicode boundaries).
func pyYear(s string) string {
	rs := []rune(s)
	for i := 0; i+4 <= len(rs); i++ {
		if i > 0 && isWordRune(rs[i-1]) {
			continue
		}
		if i+4 < len(rs) && isWordRune(rs[i+4]) {
			continue
		}
		ok := true
		for _, r := range rs[i : i+4] {
			if r < '0' || r > '9' {
				ok = false
			}
		}
		if !ok {
			continue
		}
		y := string(rs[i : i+4])
		if (y[0] == '1' && y[1] >= '5') || (y[0] == '2' && y[1] == '0') {
			return y
		}
	}
	return ""
}

// pySplitlines is str.splitlines().
func pySplitlines(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(rs[start:i]))
			start = i + 1
		case '\r':
			out = append(out, string(rs[start:i]))
			if i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

// decodeReplace is bytes.decode("utf-8", errors="replace").
func decodeReplace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size <= 1 {
			sb.WriteRune(utf8.RuneError)
			b = b[1:]
			continue
		}
		sb.WriteRune(r)
		b = b[size:]
	}
	return sb.String()
}

// pyFloatRepr is repr(float).
func pyFloatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	if f == math.Trunc(f) && math.Abs(f) < 1e16 {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if strings.Contains(s, "e") {
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		exp = strings.TrimLeft(exp[1:], "0")
		if len(exp) < 2 {
			exp = strings.Repeat("0", 2-len(exp)) + exp
		}
		return mant + "e" + string(sign) + exp
	}
	return s
}

// pyStrJSON is str() of a JSON value as Python sees it after json.loads (True, None, {'a': 1}, ...).
func pyStrJSON(v any) string { return pyValue(v, false) }

func pyValue(v any, nested bool) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case string:
		if nested {
			return pyRepr(x)
		}
		return x
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return strconv.FormatInt(i, 10)
		}
		f, _ := x.Float64()
		return pyFloatRepr(f)
	case float64:
		return pyFloatRepr(x)
	case []any:
		parts := make([]string, len(x))
		for i, it := range x {
			parts[i] = pyValue(it, true)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case orderedObj:
		parts := make([]string, len(x))
		for i, kv := range x {
			parts[i] = pyRepr(kv.k) + ": " + pyValue(kv.v, true)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = pyRepr(k) + ": " + pyValue(x[k], true)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return ""
}

type kv struct {
	k string
	v any
}

// orderedObj is a JSON object with its keys in document order (json.loads keeps it).
type orderedObj []kv

// decodeOrdered is json.loads with object key order kept and numbers as json.Number.
func decodeOrdered(raw []byte) (any, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	return decodeValue(dec)
}

func decodeValue(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch d := t.(type) {
	case json.Delim:
		switch d {
		case '{':
			var obj orderedObj
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				k := kt.(string)
				replaced := false
				for i := range obj {
					if obj[i].k == k {
						obj[i].v, replaced = v, true
					}
				}
				if !replaced {
					obj = append(obj, kv{k, v})
				}
			}
			_, err := dec.Token()
			return obj, err
		case '[':
			arr := []any{}
			for dec.More() {
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			_, err := dec.Token()
			return arr, err
		}
	}
	return t, nil
}

func (o orderedObj) get(k string) (any, bool) {
	for _, x := range o {
		if x.k == k {
			return x.v, true
		}
	}
	return nil, false
}

// joinOr is sep.join(xs) or empty; ", ".join(xs) or "-".
func joinOr(xs []string, sep, empty string) string {
	if j := strings.Join(xs, sep); j != "" {
		return j
	}
	return empty
}
