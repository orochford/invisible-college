package sourcecheck

// The methods a check uses to find and to validate (dixie/sourcecheck/methods.py): finders locate a span of the
// body for a quote, validators decide datapoint by datapoint whether the body carries what the sentence asserts,
// enrichers say something about the source. Only deterministic methods enter a verdict.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Method describes one finder, validator or enricher.
type Method struct {
	Name, Version, Kind, Role, Description string
}

func (m Method) version() string { return m.Name + "/" + m.Version }

// Methods is the registry (FINDERS, VALIDATORS, ENRICHERS), in registration order.
var Methods = []Method{
	{"exact_passage", "1", "deterministic", "finder", "The quote's words in the body, character for character, case included. Forgiven and recorded: a line break for a space, markup around the same words, typographic quotes or dashes for straight ones."},
	{"figures", "1", "deterministic", "validator", "Every figure in the sentence must be in the body, after normalising separators, k / m / bn / trillion, lakh / crore, percents and ratios. Years and small counts are exempt. A figure only in the full page, outside the article body, is reported as such."},
	{"names", "1", "deterministic", "validator", "Every distinctive name in the sentence must be in the body, by word form (\"India\" for \"Indian\"). The cited outlet's own name is attribution, not a datapoint."},
	{"dates", "1", "deterministic", "validator", "Every date written out in the sentence must be in the body, by day when the sentence gives one. A day framed with a reporting or announcing verb (\"reported on 17 September\") may equal the article's own publication date within one day. A bare month matches nothing but the body."},
	{"regex_patterns", "1", "deterministic", "validator", "Named patterns that must appear in the body exactly as they appear in the sentence: CVE ids, software versions, currency amounts with their unit, ticker symbols, and any pattern a policy adds under ``patterns``. A pattern datapoint that is missing counts like a missing figure."},
	{"jev_paraphrase", "1", "model", "finder", "Jev reads the body's three most relevant chunks against the claim and says whether one of them states it, with probabilities. For sentences that paraphrase their source and cite no quote, this is the only method that can speak to the wording. It is a model: its reading is recorded with the chunk and the probabilities, shown beside the verdict, and never changes the verdict. Off unless a policy names it."},
	{"mbfc_reputation", "1", "deterministic", "enricher", "The outlet's Media Bias/Fact Check record, through the saas trust service (the Source station: factual reporting, bias, credibility; and the Owner station). A lookup, not a judgement. Neutral means the outlet is not rated, never that it is clean."},
	{"ai_tells", "1", "deterministic", "enricher", "A heuristic scan of the page body for the marks of AI-written prose (the house AI-tells rules: tells per thousand words, by type). Says whether the cited page itself reads as AI-written. Rules, not a model."},
}

// DefaultMethods run when a policy names none.
var DefaultMethods = []string{"exact_passage", "figures", "names", "dates", "regex_patterns", "mbfc_reputation", "ai_tells"}

func method(name string) (Method, bool) {
	for _, m := range Methods {
		if m.Name == name {
			return m, true
		}
	}
	return Method{}, false
}

// Enabled is methods.enabled: the names given (or the defaults) that are registered.
func Enabled(names []string) []string {
	if len(names) == 0 {
		names = DefaultMethods
	}
	var out []string
	for _, n := range names {
		if _, ok := method(n); ok {
			out = append(out, n)
		}
	}
	return out
}

func filterMethods(names []string, keep func(Method) bool) []string {
	var out []string
	for _, n := range names {
		if m, ok := method(n); ok && keep(m) {
			out = append(out, n)
		}
	}
	return out
}

func deterministicFinders(names []string) []string {
	return filterMethods(names, func(m Method) bool { return m.Kind == "deterministic" && m.Role == "finder" })
}

func deterministicValidators(names []string) []string {
	return filterMethods(names, func(m Method) bool { return m.Kind == "deterministic" && m.Role == "validator" })
}

func modelMethods(names []string) []string {
	return filterMethods(names, func(m Method) bool { return m.Kind == "model" })
}

func enrichers(names []string) []string {
	return filterMethods(names, func(m Method) bool { return m.Role == "enricher" })
}

// MethodVersions is methods.method_versions: name -> name/version, sorted by name.
func MethodVersions(names []string) *Obj {
	if len(names) == 0 {
		for _, m := range Methods {
			names = append(names, m.Name)
		}
	}
	s := append([]string{}, names...)
	sort.Strings(s)
	o := &Obj{}
	for _, n := range s {
		if m, ok := method(n); ok {
			o.Set(n, m.version())
		}
	}
	return o
}

// MethodsHash is methods.methods_hash.
func MethodsHash(names []string) string {
	mv := MethodVersions(names)
	var parts []string
	for i, k := range mv.Keys {
		parts = append(parts, k+"="+mv.Vals[i].(string))
	}
	h := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(h[:])
}

// Datapoint is one datapoint a validator decided.
type Datapoint struct {
	Kind, Text string
	Found      bool
	Via, Note  string
}

type validateCtx struct {
	PrintedTitle string
	Host         string
	Published    string
	Patterns     *Obj
}

func validate(name, sentence, body, full string, c validateCtx) []Datapoint {
	switch name {
	case "figures":
		return vFigures(sentence, body, full)
	case "names":
		return vNames(sentence, body, full, c)
	case "dates":
		return vDates(sentence, body, full, c)
	case "regex_patterns":
		return vPatterns(sentence, body, full, c)
	}
	return nil
}

func vFigures(sentence, body, full string) []Datapoint {
	pb, pf := ValuesIn(body), ValuesIn(full)
	var out []Datapoint
	for _, f := range FiguresIn(sentence) {
		switch {
		case ValueSupported(f, pb):
			out = append(out, Datapoint{"figure", f.Raw, true, "body", ""})
		case ValueSupported(f, pf):
			out = append(out, Datapoint{"figure", f.Raw, false, "full_text", "on the page but outside the article body"})
		default:
			out = append(out, Datapoint{"figure", f.Raw, false, "", ""})
		}
	}
	return out
}

var hostSplitRe = regexp.MustCompile(`[.\-]`)

func vNames(sentence, body, full string, c validateCtx) []Datapoint {
	fbody, ffull := Fold(body), Fold(full)
	outlet := map[string]bool{}
	for _, w := range strings.Fields(Fold(c.PrintedTitle)) {
		outlet[w] = true
	}
	for _, w := range hostSplitRe.Split(pyLower(c.Host), -1) {
		if runeLen(w) > 2 {
			outlet[w] = true
		}
	}
	var out []Datapoint
	for _, name := range NamesIn(sentence) {
		fn := Fold(name)
		squashed := strings.ReplaceAll(fn, " ", "")
		attribution := fn != "" && fn == Fold(c.PrintedTitle)
		if !attribution && len(squashed) >= 4 {
			for w := range outlet {
				if len(w) >= 4 && (strings.Contains(w, squashed) || strings.Contains(squashed, w)) {
					attribution = true
					break
				}
			}
		}
		switch {
		case NameSupported(name, fbody):
			out = append(out, Datapoint{"name", name, true, "body", ""})
		case attribution:
			out = append(out, Datapoint{"name", name, true, "attribution", ""})
		case NameSupported(name, ffull):
			out = append(out, Datapoint{"name", name, false, "full_text", "on the page but outside the article body"})
		default:
			out = append(out, Datapoint{"name", name, false, "", ""})
		}
	}
	return out
}

func vDates(sentence, body, full string, c validateCtx) []Datapoint {
	pub := PublishedDate(c.Published)
	var out []Datapoint
	for _, d := range DatesIn(sentence) {
		switch {
		case DateSupported(d.Date, d.HasDay, d.Raw, body):
			out = append(out, Datapoint{"date", d.Raw, true, "body", ""})
		case pub != nil && d.Date != nil && absInt(daysBetween(*d.Date, *pub)) <= 1 && IsReportingDate(sentence, d.Raw):
			out = append(out, Datapoint{"date", d.Raw, true, "publication_date", "the article's own date, " + pub.Format(time.DateOnly)})
		case DateSupported(d.Date, d.HasDay, d.Raw, full):
			out = append(out, Datapoint{"date", d.Raw, false, "full_text", "on the page but outside the article body"})
		default:
			out = append(out, Datapoint{"date", d.Raw, false, "", ""})
		}
	}
	return out
}

// DefaultPatterns are regex_patterns' named patterns, in order.
var DefaultPatterns = O(
	"cve", `\bCVE-\d{4}-\d{4,7}\b`,
	"version", `\bv?\d+\.\d+(?:\.\d+){1,2}\b`,
	"money", `(?<![\w.])(?:[$€£]\s?\d[\d,]*(?:\.\d+)?\s?(?:k|m|mn|bn|million|billion|trillion)?|\d[\d,]*(?:\.\d+)?\s?(?:USD|EUR|GBP|INR|JPY|CHF)\b)`,
	"ticker", `(?<![\w$])\$[A-Z]{2,5}\b`,
	"cvss", `\bCVSS\s*(?:v?\d(?:\.\d)?\s*)?(?:score\s*)?(?:of\s*)?\d{1,2}(?:\.\d)?\b`,
)

var leadingLookbehind = regexp.MustCompile(`^\(\?<!\[([^\]]*)\]\)`)

// compilePy compiles a pattern with re.I; a leading negative lookbehind of one character class becomes the
// predicate. Nil when RE2 cannot compile it (Python could; such a policy pattern is skipped here).
func compilePy(pat string) *pyRx {
	var lb func(rune) bool
	if m := leadingLookbehind.FindStringSubmatch(pat); m != nil {
		cls, err := regexp.Compile("^[" + pyPattern(m[1]) + "]$")
		if err != nil {
			return nil
		}
		lb = func(r rune) bool { return cls.MatchString(string(r)) }
		pat = pat[len(m[0]):]
	}
	re, err := regexp.Compile("(?i)" + pyPattern(pat))
	if err != nil {
		return nil
	}
	return &pyRx{re: re, proxy: strings.Contains(pat, `\b`), lb: lb}
}

var squashRe = rx(`[\s,]`)

func squash(s string) string { return squashRe.sub(pyLower(s), "") }

func vPatterns(sentence, body, full string, c validateCtx) []Datapoint {
	pats := &Obj{Keys: append([]string{}, DefaultPatterns.Keys...), Vals: append([]any{}, DefaultPatterns.Vals...)}
	if c.Patterns != nil {
		for i, k := range c.Patterns.Keys {
			pats.Set(k, pyStrOf(c.Patterns.Vals[i]))
		}
	}
	fb, ff := squash(body), squash(full)
	var out []Datapoint
	seen := map[string]bool{}
	for i, name := range pats.Keys {
		x := compilePy(pats.Vals[i].(string))
		if x == nil {
			continue
		}
		for _, loc := range x.all(sentence) {
			text := pyStrip(sentence[loc[0]:loc[1]])
			key := name + "\x00" + squash(text)
			if text == "" || seen[key] {
				continue
			}
			seen[key] = true
			sq := squash(text)
			switch {
			case strings.Contains(fb, sq):
				out = append(out, Datapoint{"pattern", text, true, "body", name})
			case strings.Contains(ff, sq):
				out = append(out, Datapoint{"pattern", text, false, "full_text", name + ": on the page but outside the article body"})
			default:
				out = append(out, Datapoint{"pattern", text, false, "", name})
			}
		}
	}
	return out
}

// pyStrOf is str(v) for the simple values a stored definition holds.
func pyStrOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case *string:
		if x != nil {
			return *x
		}
		return "None"
	case nil:
		return "None"
	}
	return PyJSON(v)
}

// ---------------------------------------------------------------- the model method (a side reading)

// JevParaphrase reads the body's most relevant chunks against the claim (methods.JevParaphrase.read).
const jevUseCase = "sourcecheck:paraphrase"

func jevQuestions(n int) *Obj {
	q := O("relation", O(
		"type", "choice",
		"instructions", "How do the `sources` relate to `claim`? Judge only what the sources state; a claim that adds a "+
			"date, figure, name or cause the sources do not contain is not supported. Read the polarity: a "+
			"claim that negates or reverses what a source says contradicts it even when every name and figure matches.",
		"criteria", O(
			"supports", "At least one source states the claim or directly implies it, including its specifics",
			"contradicts", "A source states the opposite, or gives a different date, figure, actor or outcome for the same thing",
			"says_nothing", "No source addresses what the claim asserts, or the claim adds a specific the sources do not contain",
		)))
	for i := 0; i < n; i++ {
		q.Set("src_"+itoa(i), O("type", "noul",
			"instructions", "Does `sources["+itoa(i)+"]` on its own state `claim`, including the claim's specifics?",
			"criteria", O("true", "This passage states or directly implies the claim",
				"false", "This passage does not address the claim, only part of it, or contradicts it")))
	}
	return q
}

// jevRead is JevParaphrase.read: {outcome, probabilities, chunk, chunk_text, chunk_p, latency_ms, response, model,
// response_hash} or {outcome: unchecked, error}.
func jevRead(ctx context.Context, host Host, claim, body string) *Obj {
	j, ok := host.(JevHost)
	if !ok {
		return O("outcome", "unchecked", "error", "no Jev on this host")
	}
	ranked := RankChunks(claim, ChunksOf(body, 2500), 3)
	if len(ranked) == 0 {
		return O("outcome", "unchecked", "error", "empty body")
	}
	var sources []any
	for _, r := range ranked {
		sources = append(sources, O("ref", "chunk "+itoa(r.I), "text", r.Text))
	}
	started := time.Now()
	out, err := j.Jev(ctx, O("claim", claim, "sources", sources), jevQuestions(len(sources)), jevUseCase)
	if err != nil {
		return O("outcome", "unchecked", "error", head(err.Error(), 200))
	}
	latency := int(time.Since(started).Milliseconds())
	if out == nil || !out.Has("answers") {
		var resp any
		if out != nil {
			resp = out
		}
		return O("outcome", "unchecked", "error", "no answer", "latency_ms", latency, "response", resp)
	}
	a, _ := out.Get("answers").(*Obj)
	rel, _ := a.Get("relation").(*Obj)
	probs := &Obj{}
	if p, ok := rel.Get("probabilities").(*Obj); ok {
		for i, k := range p.Keys {
			probs.Set(k, toFloat(p.Vals[i]))
		}
	}
	choice, _ := rel.Get("choice").(string)
	bestI, bestP := -1, -1.0
	for i := range sources {
		p := 0.0
		if s, ok := a.Get("src_" + itoa(i)).(*Obj); ok {
			p = toFloat(s.Get("noul"))
		}
		if p > bestP {
			bestI, bestP = i, p
		}
	}
	outcome := "unchecked"
	if choice == "supports" || choice == "contradicts" || choice == "says_nothing" {
		outcome = choice
	}
	var chunk, chunkText any
	if bestI >= 0 {
		s := sources[bestI].(*Obj)
		chunk, chunkText = s.Get("ref"), head(s.Get("text").(string), 600)
	}
	model := out.Get("model")
	if m, _ := model.(string); m == "" {
		model = "jev"
	}
	return O("outcome", outcome, "probabilities", probs, "chunk", chunk, "chunk_text", chunkText, "chunk_p", pyRound(bestP, 3),
		"latency_ms", latency, "response", out, "model", model, "response_hash", Sha256(PyJSONSorted(out)))
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

func itoa(i int) string { return strconv.Itoa(i) }
