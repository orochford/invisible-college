package clijobs

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The headless commands' arguments, parsed the way dixie/cli.py's argparse parser parses them (long options with
// a value as "--x v" or "--x=v", unique prefixes of long options, "-cVALUE", the last of a repeated option wins,
// "append" options collect), so a job's argv means the same thing in Go and in Python, and bad arguments fail
// with argparse's own messages ("dixie events: argument --show: invalid int value: 'x'").

type kind int

const (
	kBool kind = iota
	kStr
	kInt
	kFloat
	kAppendInt
	kAppendStr
)

// Opt is one option of a command (as cli.py's p.add_argument).
type Opt struct {
	Long    string // "--show"
	Short   string // "-c" or ""
	Dest    string // default: Long without dashes, '-' -> '_'
	Kind    kind
	Default any
	Choices []string
}

// Pos is a positional argument (one value, or optional with Optional; Rest: nargs="*", every positional left,
// as a []string).
type Pos struct {
	Dest     string
	Optional bool
	Choices  []string
	Rest     bool
}

func Bool(long string) Opt                { return Opt{Long: long, Kind: kBool} }
func Str(long string, def any) Opt        { return Opt{Long: long, Kind: kStr, Default: def} }
func Int(long string, def any) Opt        { return Opt{Long: long, Kind: kInt, Default: def} }
func Float(long string, def float64) Opt  { return Opt{Long: long, Kind: kFloat, Default: def} }
func AppendInt(long string) Opt           { return Opt{Long: long, Kind: kAppendInt} }
func (o Opt) S(short string) Opt          { o.Short = short; return o }
func (o Opt) To(dest string) Opt          { o.Dest = dest; return o }
func (o Opt) OneOf(choices ...string) Opt { o.Choices = choices; return o }

func (o Opt) dest() string {
	if o.Dest != "" {
		return o.Dest
	}
	return strings.ReplaceAll(strings.TrimLeft(o.Long, "-"), "-", "_")
}

func (o Opt) name() string {
	if o.Short != "" {
		return o.Long + "/" + o.Short
	}
	return o.Long
}

// Args are the parsed values by dest: bool, *string (nil = None), *int, float64, []int, []string.
type Args map[string]any

func (a Args) Bool(k string) bool { b, _ := a[k].(bool); return b }
func (a Args) Str(k string) string {
	if p, ok := a[k].(*string); ok && p != nil {
		return *p
	}
	return ""
}
func (a Args) Has(k string) bool { // set and not None
	switch v := a[k].(type) {
	case *string:
		return v != nil
	case *int:
		return v != nil
	case nil:
		return false
	}
	return true
}
func (a Args) Int(k string) int {
	if p, ok := a[k].(*int); ok && p != nil {
		return *p
	}
	return 0
}
func (a Args) IntPtr(k string) *int { p, _ := a[k].(*int); return p }
func (a Args) Float(k string) float64 { f, _ := a[k].(float64); return f }
func (a Args) Ints(k string) []int   { v, _ := a[k].([]int); return v }
func (a Args) Strs(k string) []string { v, _ := a[k].([]string); return v }

// ArgError is a bad command line, reported like argparse: "<prog>: <message>".
type ArgError struct{ Prog, Msg string }

func (e *ArgError) Error() string { return e.Prog + ": " + e.Msg }

func pyQuote(s string) string { return PyRepr(s) }

// isNegNumber is argparse's _negative_number_matcher: '-3', '-.5'.
func isNegNumber(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}
	_, err := strconv.ParseFloat(s[1:], 64)
	return err == nil && (s[1] >= '0' && s[1] <= '9' || s[1] == '.')
}

// pyInt is Python's int(str): surrounding whitespace, a sign, '_' between digits.
func pyInt(s string) (int, bool) {
	t := strings.TrimFunc(s, pyIsSpace)
	if strings.Contains(t, "__") || strings.HasPrefix(strings.TrimLeft(t, "+-"), "_") || strings.HasSuffix(t, "_") {
		return 0, false
	}
	t = strings.ReplaceAll(t, "_", "")
	var b strings.Builder
	for i, r := range t {
		if (r == '+' || r == '-') && i == 0 {
			b.WriteRune(r)
			continue
		}
		d, ok := digitValue(r)
		if !ok {
			return 0, false
		}
		b.WriteByte(byte('0' + d))
	}
	n, err := strconv.Atoi(b.String())
	return n, err == nil
}

func pyFloat(s string) (float64, bool) {
	t := strings.TrimFunc(s, pyIsSpace)
	f, err := strconv.ParseFloat(strings.ReplaceAll(t, "_", ""), 64)
	if err != nil {
		switch strings.ToLower(t) {
		case "inf", "+inf", "infinity":
			return f, false
		}
	}
	return f, err == nil
}

// parse reads argv (without the command name) for command `cmd`.
func parse(cmd string, opts []Opt, pos []Pos, argv []string) (Args, error) {
	prog := "dixie " + cmd
	opts = append(append([]Opt{}, opts...), Str("--profile", nil).S("-p"))
	a := Args{}
	for _, o := range opts {
		switch o.Kind {
		case kBool:
			a[o.dest()] = false
		case kStr:
			if s, ok := o.Default.(string); ok {
				a[o.dest()] = &s
			} else {
				a[o.dest()] = (*string)(nil)
			}
		case kInt:
			if n, ok := o.Default.(int); ok {
				a[o.dest()] = &n
			} else {
				a[o.dest()] = (*int)(nil)
			}
		case kFloat:
			a[o.dest()] = o.Default.(float64)
		case kAppendInt:
			a[o.dest()] = []int(nil)
		case kAppendStr:
			a[o.dest()] = []string(nil)
		}
	}
	for _, p := range pos {
		if p.Rest {
			a[p.Dest] = []string{}
		} else {
			a[p.Dest] = (*string)(nil)
		}
	}
	find := func(tok string) (*Opt, string, bool, error) { // option, attached value, has value
		if strings.HasPrefix(tok, "--") {
			name, val, has := strings.Cut(tok, "=")
			for i := range opts {
				if opts[i].Long == name {
					return &opts[i], val, has, nil
				}
			}
			var hits []int
			for i := range opts {
				if strings.HasPrefix(opts[i].Long, name) {
					hits = append(hits, i)
				}
			}
			if len(hits) == 1 {
				return &opts[hits[0]], val, has, nil
			}
			if len(hits) > 1 {
				var names []string
				for _, i := range hits {
					names = append(names, opts[i].Long)
				}
				return nil, "", false, &ArgError{prog, fmt.Sprintf("ambiguous option: %s could match %s", name, strings.Join(names, ", "))}
			}
			return nil, "", false, nil
		}
		for i := range opts {
			if opts[i].Short != "" && strings.HasPrefix(tok, opts[i].Short) {
				if tok == opts[i].Short {
					return &opts[i], "", false, nil
				}
				if opts[i].Kind != kBool {
					return &opts[i], strings.TrimPrefix(strings.TrimPrefix(tok, opts[i].Short), "="), true, nil
				}
			}
		}
		return nil, "", false, nil
	}
	var positional, extras []string
	onlyPos := false
	for i := 0; i < len(argv); i++ {
		tok := argv[i]
		if onlyPos || tok == "-" || !strings.HasPrefix(tok, "-") || isNegNumber(tok) {
			positional = append(positional, tok)
			continue
		}
		if tok == "--" {
			onlyPos = true
			continue
		}
		o, val, has, err := find(tok)
		if err != nil {
			return nil, err
		}
		if o == nil {
			extras = append(extras, tok)
			continue
		}
		if o.Kind == kBool {
			if has {
				return nil, &ArgError{prog, fmt.Sprintf("argument %s: ignored explicit argument %s", o.name(), pyQuote(val))}
			}
			a[o.dest()] = true
			continue
		}
		if !has {
			if i+1 >= len(argv) || (strings.HasPrefix(argv[i+1], "-") && argv[i+1] != "-" && !isNegNumber(argv[i+1])) {
				return nil, &ArgError{prog, fmt.Sprintf("argument %s: expected one argument", o.name())}
			}
			i++
			val = argv[i]
		}
		if err := set(a, o, val, prog); err != nil {
			return nil, err
		}
	}
	for _, p := range pos {
		if p.Rest {
			a[p.Dest] = append([]string{}, positional...)
			positional = nil
			continue
		}
		if len(positional) == 0 {
			if !p.Optional {
				var missing []string
				for _, q := range pos {
					if v, ok := a[q.Dest].(*string); ok && !q.Optional && v == nil {
						missing = append(missing, q.Dest)
					}
				}
				return nil, &ArgError{prog, "the following arguments are required: " + strings.Join(missing, ", ")}
			}
			continue
		}
		v := positional[0]
		positional = positional[1:]
		if len(p.Choices) > 0 && !contains(p.Choices, v) {
			return nil, &ArgError{prog, fmt.Sprintf("argument %s: invalid choice: %s (choose from %s)", p.Dest, pyQuote(v), choiceList(p.Choices))}
		}
		a[p.Dest] = &v
	}
	extras = append(extras, positional...)
	if len(extras) > 0 {
		return nil, &ArgError{"dixie", "unrecognized arguments: " + strings.Join(extras, " ")}
	}
	return a, nil
}

func set(a Args, o *Opt, val, prog string) error {
	bad := func(t string) error {
		return &ArgError{prog, fmt.Sprintf("argument %s: invalid %s value: %s", o.name(), t, pyQuote(val))}
	}
	switch o.Kind {
	case kStr:
		if len(o.Choices) > 0 && !contains(o.Choices, val) {
			return &ArgError{prog, fmt.Sprintf("argument %s: invalid choice: %s (choose from %s)", o.name(), pyQuote(val), choiceList(o.Choices))}
		}
		v := val
		a[o.dest()] = &v
	case kInt:
		n, ok := pyInt(val)
		if !ok {
			return bad("int")
		}
		a[o.dest()] = &n
	case kFloat:
		f, ok := pyFloat(val)
		if !ok {
			return bad("float")
		}
		a[o.dest()] = f
	case kAppendInt:
		n, ok := pyInt(val)
		if !ok {
			return bad("int")
		}
		a[o.dest()] = append(a.Ints(o.dest()), n)
	case kAppendStr:
		v, _ := a[o.dest()].([]string)
		a[o.dest()] = append(v, val)
	}
	return nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func choiceList(cs []string) string {
	q := make([]string, len(cs))
	for i, c := range cs {
		q[i] = pyQuote(c)
	}
	return strings.Join(q, ", ")
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
