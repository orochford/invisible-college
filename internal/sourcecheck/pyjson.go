package sourcecheck

// Python's json, as the package's rows need it. The json columns (sa.JSON on Postgres json, which keeps the text)
// hold json.dumps(...) output: ", " and ": " separators, non-ASCII as \uXXXX, floats as repr, dict keys in
// insertion order. Obj is an insertion-ordered dict; DecodeOrdered reads JSON back into Obj, []any, float64 or
// int64 the way json.loads does, so a reused finding is written again byte for byte.

import (
	"bytes"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Obj is an insertion-ordered dict.
type Obj struct {
	Keys []string
	Vals []any
}

// O builds an Obj from alternating keys and values.
func O(kv ...any) *Obj {
	o := &Obj{}
	for i := 0; i+1 < len(kv); i += 2 {
		o.Set(kv[i].(string), kv[i+1])
	}
	return o
}

// Set adds or replaces a key (a replaced key keeps its place, as in a dict).
func (o *Obj) Set(k string, v any) *Obj {
	for i, x := range o.Keys {
		if x == k {
			o.Vals[i] = v
			return o
		}
	}
	o.Keys = append(o.Keys, k)
	o.Vals = append(o.Vals, v)
	return o
}

// Get is d.get(k).
func (o *Obj) Get(k string) any {
	if o == nil {
		return nil
	}
	for i, x := range o.Keys {
		if x == k {
			return o.Vals[i]
		}
	}
	return nil
}

// Has is k in d.
func (o *Obj) Has(k string) bool {
	if o == nil {
		return false
	}
	for _, x := range o.Keys {
		if x == k {
			return true
		}
	}
	return false
}

// Del removes a key.
func (o *Obj) Del(k string) {
	for i, x := range o.Keys {
		if x == k {
			o.Keys = append(o.Keys[:i], o.Keys[i+1:]...)
			o.Vals = append(o.Vals[:i], o.Vals[i+1:]...)
			return
		}
	}
}

// Len is len(d).
func (o *Obj) Len() int {
	if o == nil {
		return 0
	}
	return len(o.Keys)
}

// MarshalJSON writes the dict in order (Go's encoding, for jsonb and results).
func (o *Obj) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.Keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		vb, err := json.Marshal(toJSONValue(o.Vals[i]))
		if err != nil {
			return nil, err
		}
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// pyer is a value with a Python (dict) form.
type pyer interface{ Py() any }

func toJSONValue(v any) any {
	switch x := v.(type) {
	case pyer:
		return toJSONValue(x.Py())
	case float64:
		return pyFloatJSON(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = toJSONValue(e)
		}
		return out
	}
	return v
}

// pyFloatJSON marshals a float as Python writes it (1.0, not 1).
type pyFloatJSON float64

func (f pyFloatJSON) MarshalJSON() ([]byte, error) {
	if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
		return []byte("null"), nil
	}
	return []byte(pyFloatRepr(float64(f))), nil
}

// PyJSON is json.dumps(v) with Python's defaults.
func PyJSON(v any) string {
	var b strings.Builder
	writePy(&b, v, true)
	return b.String()
}

// PyJSONUnicode is json.dumps(v, ensure_ascii=False).
func PyJSONUnicode(v any) string {
	var b strings.Builder
	writePy(&b, v, false)
	return b.String()
}

func writePy(w *strings.Builder, v any, ascii bool) {
	switch x := v.(type) {
	case nil:
		w.WriteString("null")
	case bool:
		if x {
			w.WriteString("true")
		} else {
			w.WriteString("false")
		}
	case int:
		w.WriteString(strconv.Itoa(x))
	case int64:
		w.WriteString(strconv.FormatInt(x, 10))
	case float64:
		w.WriteString(pyJSONFloat(x))
	case string:
		writePyString(w, x, ascii)
	case *string:
		if x == nil {
			w.WriteString("null")
		} else {
			writePyString(w, *x, ascii)
		}
	case *int64:
		if x == nil {
			w.WriteString("null")
		} else {
			w.WriteString(strconv.FormatInt(*x, 10))
		}
	case *int:
		if x == nil {
			w.WriteString("null")
		} else {
			w.WriteString(strconv.Itoa(*x))
		}
	case []any:
		w.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				w.WriteString(", ")
			}
			writePy(w, e, ascii)
		}
		w.WriteByte(']')
	case []string:
		w.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				w.WriteString(", ")
			}
			writePyString(w, e, ascii)
		}
		w.WriteByte(']')
	case *Obj:
		if x == nil {
			w.WriteString("null")
			return
		}
		w.WriteByte('{')
		for i, k := range x.Keys {
			if i > 0 {
				w.WriteString(", ")
			}
			writePyString(w, k, ascii)
			w.WriteString(": ")
			writePy(w, x.Vals[i], ascii)
		}
		w.WriteByte('}')
	case pyer:
		writePy(w, x.Py(), ascii)
	case json.RawMessage:
		w.Write(x)
	default:
		b, _ := json.Marshal(x)
		w.Write(b)
	}
}

func pyJSONFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return pyFloatRepr(f)
}

// pyFloatRepr is repr(float).
func pyFloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	mant, expS, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expS)
	if exp < -4 || exp >= 16 {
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
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

const hexDigits = "0123456789abcdef"

func writePyString(w *strings.Builder, s string, ascii bool) {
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
			if r < 0x20 || (ascii && r > 0x7e) {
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

func writeU(w *strings.Builder, r rune) {
	w.WriteString(`\u`)
	w.WriteByte(hexDigits[(r>>12)&0xf])
	w.WriteByte(hexDigits[(r>>8)&0xf])
	w.WriteByte(hexDigits[(r>>4)&0xf])
	w.WriteByte(hexDigits[r&0xf])
}

// DecodeOrdered is json.loads: objects as *Obj (key order kept), integers as int64, other numbers as float64.
func DecodeOrdered(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return decodeValue(dec)
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := &Obj{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				o.Set(kt.(string), v)
			}
			_, err := dec.Token()
			return o, err
		case '[':
			out := []any{}
			for dec.More() {
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			_, err := dec.Token()
			return out, err
		}
	case json.Number:
		s := string(t)
		if !strings.ContainsAny(s, ".eE") {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n, nil
			}
		}
		f, _ := strconv.ParseFloat(s, 64)
		return f, nil
	}
	return tok, nil
}

// PyJSONSorted is json.dumps(v, sort_keys=True).
func PyJSONSorted(v any) string { return PyJSON(sortKeys(v)) }

func sortKeys(v any) any {
	switch x := v.(type) {
	case pyer:
		return sortKeys(x.Py())
	case *Obj:
		if x == nil {
			return nil
		}
		idx := make([]int, len(x.Keys))
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(a, b int) bool { return x.Keys[idx[a]] < x.Keys[idx[b]] })
		o := &Obj{}
		for _, i := range idx {
			o.Keys = append(o.Keys, x.Keys[i])
			o.Vals = append(o.Vals, sortKeys(x.Vals[i]))
		}
		return o
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = sortKeys(e)
		}
		return out
	}
	return v
}
