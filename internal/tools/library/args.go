package library

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"dixie/internal/agent"
)

// sig is a Python tool handler's signature after ctx: its parameters in order, which are required, and whether
// it takes **kw (any other keyword is accepted).
type sig struct {
	fn     string // the handler's name, for TypeError texts (the tool's name unless it differs)
	params []string
	req    map[string]bool
	varKW  bool
}

// params builds a signature: names ending in "!" are required ("query!", "top_k").
func params(fn string, names ...string) sig {
	s := sig{fn: fn, req: map[string]bool{}}
	for _, n := range names {
		if n == "**" {
			s.varKW = true
			continue
		}
		if strings.HasSuffix(n, "!") {
			n = strings.TrimSuffix(n, "!")
			s.req[n] = true
		}
		s.params = append(s.params, n)
	}
	return s
}

// Args are a call's keyword arguments, as Python's handler(**args) receives them.
type Args struct {
	tool string
	keys []string // in the order the model wrote them
	vals map[string]json.RawMessage
}

// bind is handler(ctx, **args): Python's TypeError for an unexpected or missing argument, worded as
// tools.execute reports it ("bad arguments for NAME: NAME() got an unexpected keyword argument 'x'").
func bind(call agent.Call, s sig) (*Args, error) {
	a := &Args{tool: call.Name, vals: map[string]json.RawMessage{}}
	raw := bytes.TrimSpace(call.Args)
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if t, err := dec.Token(); err != nil || t != json.Delim('{') {
			return nil, agent.Errorf("bad arguments for %s: arguments must be a JSON object", call.Name)
		}
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return nil, agent.Errorf("bad arguments for %s: %s", call.Name, err)
			}
			k, _ := t.(string)
			var v json.RawMessage
			if err := dec.Decode(&v); err != nil {
				return nil, agent.Errorf("bad arguments for %s: %s", call.Name, err)
			}
			if _, seen := a.vals[k]; !seen {
				a.keys = append(a.keys, k)
			}
			a.vals[k] = v
		}
	}
	fn := s.fn
	if fn == "" {
		fn = call.Name
	}
	if !s.varKW {
		known := map[string]bool{}
		for _, p := range s.params {
			known[p] = true
		}
		for _, k := range a.keys {
			if !known[k] {
				return nil, agent.Errorf("bad arguments for %s: %s() got an unexpected keyword argument '%s'", call.Name, fn, k)
			}
		}
	}
	var missing []string
	for _, p := range s.params {
		if _, ok := a.vals[p]; s.req[p] && !ok {
			missing = append(missing, "'"+p+"'")
		}
	}
	if len(missing) > 0 {
		var list string
		switch len(missing) {
		case 1:
			list = missing[0]
		case 2:
			list = missing[0] + " and " + missing[1]
		default:
			list = strings.Join(missing[:len(missing)-1], ", ") + ", and " + missing[len(missing)-1]
		}
		word := "argument"
		if len(missing) > 1 {
			word = "arguments"
		}
		return nil, agent.Errorf("bad arguments for %s: %s() missing %d required positional %s: %s", call.Name, fn,
			len(missing), word, list)
	}
	return a, nil
}

// given reports whether the argument was passed and is not null (None).
func (a *Args) given(k string) bool {
	v, ok := a.vals[k]
	return ok && string(v) != "null"
}

func (a *Args) bad(k, want string) error {
	return agent.Errorf("bad arguments for %s: %s must be %s", a.tool, k, want)
}

// Str is a string argument; def when absent or null. A number or boolean is taken as its JSON text.
func (a *Args) Str(k, def string) (string, error) {
	if !a.given(k) {
		return def, nil
	}
	var s string
	if err := json.Unmarshal(a.vals[k], &s); err != nil {
		return "", a.bad(k, "a string")
	}
	return s, nil
}

// StrP is an optional string argument (nil = None).
func (a *Args) StrP(k string) (*string, error) {
	if !a.given(k) {
		return nil, nil
	}
	s, err := a.Str(k, "")
	return &s, err
}

// Int is an integer argument; def when absent or null. An integral float (5.0) counts.
func (a *Args) Int(k string, def int64) (int64, error) {
	if !a.given(k) {
		return def, nil
	}
	return a.intOf(k, a.vals[k])
}

func (a *Args) intOf(k string, raw json.RawMessage) (int64, error) {
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, a.bad(k, "an integer")
	}
	if i, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
		return i, nil
	}
	f, err := strconv.ParseFloat(n.String(), 64)
	if err != nil || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
		return 0, a.bad(k, "an integer")
	}
	return int64(f), nil
}

// IntP is an optional integer argument (nil = None).
func (a *Args) IntP(k string) (*int64, error) {
	if !a.given(k) {
		return nil, nil
	}
	n, err := a.Int(k, 0)
	return &n, err
}

// Float is a number argument (nil = None).
func (a *Args) FloatP(k string) (*float64, error) {
	if !a.given(k) {
		return nil, nil
	}
	var f float64
	if err := json.Unmarshal(a.vals[k], &f); err != nil {
		return nil, a.bad(k, "a number")
	}
	return &f, nil
}

// Bool is a flag with Python's truthiness (a string "false" is true, as `if flag:` reads it).
func (a *Args) Bool(k string, def bool) bool {
	if !a.given(k) {
		return def
	}
	return truthy(a.vals[k])
}

func truthy(raw json.RawMessage) bool {
	s := string(bytes.TrimSpace(raw))
	switch s {
	case "false", "null", `""`, "0", "[]", "{}":
		return false
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f != 0
	}
	if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{") {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			switch x := v.(type) {
			case []any:
				return len(x) > 0
			case map[string]any:
				return len(x) > 0
			}
		}
	}
	return true
}

// Strs is a list of strings (nil = None or absent). Items are str(x) as Python would see them in a join.
func (a *Args) Strs(k string) ([]string, error) {
	if !a.given(k) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(a.vals[k], &items); err != nil {
		return nil, a.bad(k, "a list of strings")
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		var s string
		if err := json.Unmarshal(it, &s); err != nil {
			s = strings.TrimSpace(string(it))
		}
		out = append(out, s)
	}
	return out, nil
}

// Ints is a list of integers (nil = None or absent).
func (a *Args) Ints(k string) ([]int64, error) {
	if !a.given(k) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(a.vals[k], &items); err != nil {
		return nil, a.bad(k, "a list of integers")
	}
	out := make([]int64, 0, len(items))
	for _, it := range items {
		n, err := a.intOf(k, it)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// pyList is Python's str() of a list of strings: ['a', 'b'].
func pyList(xs []string) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = pyRepr(x)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// pyRepr is repr(str).
func pyRepr(s string) string {
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	var b strings.Builder
	b.WriteString(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case string(r) == q:
			b.WriteString(`\` + q)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(fmt.Sprintf(`\x%02x`, r))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(q)
	return b.String()
}
