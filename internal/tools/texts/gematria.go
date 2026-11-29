// Package texts is the "texts" feature module's tools: gematria and isopsephy (Scriptorium's plugin,
// profiles/esoteric/plugins/gematria.py, as a built-in).
package texts

import (
	"context"
	_ "embed"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"dixie/internal/agent"
)

//go:embed specs.json
var specsJSON []byte

var hebrew = map[rune]int{'א': 1, 'ב': 2, 'ג': 3, 'ד': 4, 'ה': 5, 'ו': 6, 'ז': 7, 'ח': 8, 'ט': 9, 'י': 10, 'כ': 20, 'ך': 20,
	'ל': 30, 'מ': 40, 'ם': 40, 'נ': 50, 'ן': 50, 'ס': 60, 'ע': 70, 'פ': 80, 'ף': 80, 'צ': 90, 'ץ': 90,
	'ק': 100, 'ר': 200, 'ש': 300, 'ת': 400}
var hebrewFinalsGadol = map[rune]int{'ך': 500, 'ם': 600, 'ן': 700, 'ף': 800, 'ץ': 900}
var greek = map[rune]int{'α': 1, 'β': 2, 'γ': 3, 'δ': 4, 'ε': 5, 'ϛ': 6, 'ϝ': 6, 'ζ': 7, 'η': 8, 'θ': 9, 'ι': 10, 'κ': 20,
	'λ': 30, 'μ': 40, 'ν': 50, 'ξ': 60, 'ο': 70, 'π': 80, 'ϙ': 90, 'ϟ': 90, 'ρ': 100, 'σ': 200, 'ς': 200,
	'τ': 300, 'υ': 400, 'φ': 500, 'χ': 600, 'ψ': 700, 'ω': 800, 'ϡ': 900}

// Systems are the numbering systems, in the order the tool lists them.
var Systems = []string{"hebrew_standard", "hebrew_gadol", "hebrew_katan", "greek_isopsephy", "english_ordinal",
	"english_reduction"}

func init() {
	specs := agent.SpecsFromJSON(specsJSON)
	spec := specs["gematria"]
	spec.Source = "built-in" // was the esoteric profile's plugin; now the texts module's (profile.Tools)
	agent.AddNative(agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
		return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
			a, err := agent.PyArgs(spec, call)
			if err != nil {
				return "", err
			}
			return Gematria(a.Str("text", ""), a.StrList("systems"))
		})
	}})
}

// stripMarks is _strip_marks: NFD, without combining marks (niqqud, cantillation, Greek accents).
func stripMarks(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if norm.NFD.PropertiesString(string(r)).CCC() != 0 {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func reduce(n int) int {
	for n > 9 {
		s := 0
		for _, d := range strconv.Itoa(n) {
			s += int(d - '0')
		}
		n = s
	}
	return n
}

type letter struct {
	ch rune
	v  int
}

// Compute is compute(): the total and the letters counted, for one system.
func Compute(text, system string) (int, []letter) {
	var letters []letter
	for _, ch := range pyLower(stripMarks(text)) {
		switch {
		case system == "hebrew_standard" && hebrew[ch] > 0:
			letters = append(letters, letter{ch, hebrew[ch]})
		case system == "hebrew_gadol" && hebrew[ch] > 0:
			v := hebrew[ch]
			if g, ok := hebrewFinalsGadol[ch]; ok {
				v = g
			}
			letters = append(letters, letter{ch, v})
		case system == "hebrew_katan" && hebrew[ch] > 0:
			letters = append(letters, letter{ch, int(strconv.Itoa(hebrew[ch])[0] - '0')})
		case system == "greek_isopsephy" && greek[ch] > 0:
			letters = append(letters, letter{ch, greek[ch]})
		case system == "english_ordinal" && ch >= 'a' && ch <= 'z':
			letters = append(letters, letter{ch, int(ch) - 96})
		case system == "english_reduction" && ch >= 'a' && ch <= 'z':
			letters = append(letters, letter{ch, reduce(int(ch) - 96)})
		}
	}
	total := 0
	for _, l := range letters {
		total += l.v
	}
	return total, letters
}

// Gematria is the tool: each ';'-separated phrase with a line per system.
func Gematria(text string, systems []string) (string, error) {
	var phrases []string
	for _, p := range strings.Split(text, ";") {
		if p = pyStrip(p); p != "" {
			phrases = append(phrases, p)
		}
	}
	if len(phrases) == 0 {
		return "", agent.Errorf("no text given")
	}
	var out []string
	for _, phrase := range phrases {
		base := pyLower(stripMarks(phrase))
		var auto []string
		if strings.IndexFunc(base, func(r rune) bool { return hebrew[r] > 0 }) >= 0 {
			auto = append(auto, "hebrew_standard", "hebrew_gadol", "hebrew_katan")
		}
		if strings.IndexFunc(base, func(r rune) bool { return greek[r] > 0 }) >= 0 {
			auto = append(auto, "greek_isopsephy")
		}
		if strings.IndexFunc(base, func(r rune) bool { return r >= 'a' && r <= 'z' }) >= 0 {
			auto = append(auto, "english_ordinal", "english_reduction")
		}
		use := systems
		if len(use) == 0 {
			use = auto
		}
		var rows []string
		for _, system := range use {
			total, letters := Compute(phrase, system)
			if len(letters) > 0 {
				parts := make([]string, len(letters))
				for i, l := range letters {
					parts[i] = fmt.Sprintf("%c=%d", l.ch, l.v)
				}
				rows = append(rows, fmt.Sprintf("  %s: %d  (reduced %d)  [%s]", system, total, reduce(total), strings.Join(parts, " + ")))
			}
		}
		body := "  no letters in the chosen systems"
		if len(rows) > 0 {
			body = strings.Join(rows, "\n")
		}
		out = append(out, phrase+"\n"+body)
	}
	return strings.Join(out, "\n\n"), nil
}

// pyStrip is str.strip(): Python's whitespace (unicode.IsSpace plus the separators \x1c-\x1f).
func pyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) })
}

// pyLower is str.lower(), with its final-sigma rule (Σ at the end of a word becomes ς).
func pyLower(s string) string {
	rs := []rune(s)
	var b strings.Builder
	for i, r := range rs {
		if r == 'Σ' {
			if finalSigma(rs, i) {
				b.WriteRune('ς')
			} else {
				b.WriteRune('σ')
			}
			continue
		}
		if r == 'İ' {
			b.WriteString("i̇")
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// finalSigma is Unicode's Final_Sigma condition: a cased letter before (skipping case-ignorables) and none after.
func finalSigma(rs []rune, i int) bool {
	before := false
	for j := i - 1; j >= 0; j-- {
		if caseIgnorable(rs[j]) {
			continue
		}
		before = cased(rs[j])
		break
	}
	if !before {
		return false
	}
	for j := i + 1; j < len(rs); j++ {
		if caseIgnorable(rs[j]) {
			continue
		}
		return !cased(rs[j])
	}
	return true
}

func cased(r rune) bool {
	return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) || unicode.In(r, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

func caseIgnorable(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) ||
		strings.ContainsRune("'.:^`­·‘’․‧", r)
}
