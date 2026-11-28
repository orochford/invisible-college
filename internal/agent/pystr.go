package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// OrderedArgs are a tool call's arguments with their keys in the order the model wrote them, as a Python dict
// keeps them (labels list arguments in that order).
type OrderedArgs []kv

type kv struct {
	Key string
	Val any // string, json.Number, bool, nil, []any, OrderedArgs
}

func (a OrderedArgs) Keys() []string {
	out := make([]string, len(a))
	for i, p := range a {
		out[i] = p.Key
	}
	return out
}

// Get returns the last value for k (a repeated JSON key keeps the last, as json.loads does).
func (a OrderedArgs) Get(k string) (any, bool) {
	for i := len(a) - 1; i >= 0; i-- {
		if a[i].Key == k {
			return a[i].Val, true
		}
	}
	return nil, false
}

// PreviewArgs is the loop's reading of raw tool arguments for the ToolCall event: the object, {} for empty
// arguments, or {"raw": raw} when they are not a JSON object.
func PreviewArgs(raw string) (OrderedArgs, map[string]any) {
	if strings.TrimSpace(raw) == "" {
		return OrderedArgs{}, map[string]any{}
	}
	v, err := decodeOrdered([]byte(raw))
	o, isObj := v.(OrderedArgs)
	var m map[string]any
	if err != nil || !isObj || json.Unmarshal([]byte(raw), &m) != nil {
		return OrderedArgs{{"raw", raw}}, map[string]any{"raw": raw}
	}
	// Dedupe repeated keys, keeping the first position and last value.
	seen := map[string]bool{}
	var out OrderedArgs
	for _, p := range o {
		if !seen[p.Key] {
			seen[p.Key] = true
			v, _ := o.Get(p.Key)
			out = append(out, kv{p.Key, v})
		}
	}
	return out, m
}

func decodeOrdered(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err == nil {
		return nil, fmt.Errorf("trailing data")
	}
	return v, nil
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
			o := OrderedArgs{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, _ := kt.(string)
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				o = append(o, kv{k, v})
			}
			_, err := dec.Token()
			return o, err
		case '[':
			a := []any{}
			for dec.More() {
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err := dec.Token()
			return a, err
		}
		return nil, fmt.Errorf("unexpected %v", t)
	default:
		return t, nil
	}
}

// PyStr is Python's str() of a decoded JSON value (string, json.Number, bool, nil, []any, OrderedArgs).
func PyStr(v any) string { return pyStr(v) }

// pyStr is Python's str() of a decoded JSON value.
func pyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return pyRepr(v)
}

func pyRepr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case string:
		return pyQuote(t)
	case json.Number:
		s := t.String()
		if !strings.ContainsAny(s, ".eE") {
			return s
		}
		f, err := t.Float64()
		if err != nil {
			return s
		}
		return pyFloat(f)
	case float64:
		return pyFloat(t)
	case []any:
		parts := make([]string, len(t))
		for i, x := range t {
			parts[i] = pyRepr(x)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case OrderedArgs:
		parts := make([]string, 0, len(t))
		seen := map[string]bool{}
		for _, p := range t {
			if seen[p.Key] {
				continue
			}
			seen[p.Key] = true
			x, _ := t.Get(p.Key)
			parts = append(parts, pyQuote(p.Key)+": "+pyRepr(x))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case map[string]any:
		b, _ := json.Marshal(t)
		return string(b)
	}
	return fmt.Sprint(v)
}

// pyFloat is repr(float): shortest round-trip digits, exponent form below 1e-4 and from 1e16.
func pyFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde±XX
	mant, expS, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expS)
	if exp < -4 || exp >= 16 {
		sign := "+"
		if exp < 0 {
			sign, exp = "-", -exp
		}
		return fmt.Sprintf("%se%s%02d", mant, sign, exp)
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// pyQuote is repr(str): single quotes unless the text has a single quote and no double quote.
func pyQuote(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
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
			fmt.Fprintf(&b, `\x%02x`, r)
		case !unicode.IsPrint(r) && r > 0x7f && r <= 0xff:
			fmt.Fprintf(&b, `\x%02x`, r)
		case !unicode.IsPrint(r) && r > 0xff && r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		case !unicode.IsPrint(r) && r > 0xffff:
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}
