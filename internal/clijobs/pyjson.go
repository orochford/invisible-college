package clijobs

import (
	"bufio"
	"strconv"
	"unicode/utf16"
)

// pyJSON writes JSON byte for byte as Python's json.dump does by default: ", " and ": " separators,
// ensure_ascii (non-ASCII as \uXXXX), floats as repr. Values: nil, bool, int64, float64, string, []any, and
// ordered objects (pyObj).
type pyObj struct {
	Keys []string
	Vals []any
}

type pyRaw string // already-encoded JSON

func writePyJSON(w *bufio.Writer, v any) {
	switch x := v.(type) {
	case nil:
		w.WriteString("null")
	case bool:
		if x {
			w.WriteString("true")
		} else {
			w.WriteString("false")
		}
	case int64:
		w.WriteString(strconv.FormatInt(x, 10))
	case int:
		w.WriteString(strconv.Itoa(x))
	case float64:
		w.WriteString(pyJSONFloat(x))
	case string:
		writePyString(w, x)
	case pyRaw:
		w.WriteString(string(x))
	case []any:
		w.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				w.WriteString(", ")
			}
			writePyJSON(w, e)
		}
		w.WriteByte(']')
	case pyObj:
		w.WriteByte('{')
		for i, k := range x.Keys {
			if i > 0 {
				w.WriteString(", ")
			}
			writePyString(w, k)
			w.WriteString(": ")
			writePyJSON(w, x.Vals[i])
		}
		w.WriteByte('}')
	default:
		writePyString(w, "?")
	}
}

func pyJSONFloat(f float64) string {
	s := PyFloatRepr(f)
	switch s {
	case "nan":
		return "NaN"
	case "inf":
		return "Infinity"
	case "-inf":
		return "-Infinity"
	}
	return s
}

const hexDigits = "0123456789abcdef"

func writePyString(w *bufio.Writer, s string) {
	w.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			w.WriteString(`\"`)
		case '\\':
			w.WriteString(`\\`)
		case '\n':
			w.WriteString(`\n`)
		case '\r':
			w.WriteString(`\r`)
		case '\t':
			w.WriteString(`\t`)
		case '\b':
			w.WriteString(`\b`)
		case '\f':
			w.WriteString(`\f`)
		default:
			if r < 0x20 || r > 0x7e {
				if r > 0xffff {
					a, b := utf16.EncodeRune(r)
					writeU(w, a)
					writeU(w, b)
				} else {
					writeU(w, r)
				}
			} else {
				w.WriteRune(r)
			}
		}
	}
	w.WriteByte('"')
}

func writeU(w *bufio.Writer, r rune) {
	w.WriteString(`\u`)
	w.WriteByte(hexDigits[(r>>12)&0xf])
	w.WriteByte(hexDigits[(r>>8)&0xf])
	w.WriteByte(hexDigits[(r>>4)&0xf])
	w.WriteByte(hexDigits[r&0xf])
}
