package web

// The graph explorer, ported from dixie/web_graph.py (the split POSTs are in pages_graph_split.go):
//
//	/graph?q=&type=&view=outliers      search by name or alias; with no query, the most connected per type, or outliers
//	/graph/entity/<id>                 one entity: names, warnings, relations by type, evidence, neighbourhood, news
//	/graph/entity/<id>/rel.json        more of one relation group (?rel=&dir=out|in&offset=)
//	/graph/entity/<id>/evidence.json   more evidence quotes (?offset=, or ?relation=<id>)
//	/graph/communities                 the latest community analysis
//
// The outlier lists are computed in the background and kept for ten minutes, as in Python. The outliers page
// says when they were computed (local time, HH:MM), so it differs from Python's when the two computed them in
// different minutes. Helpers prefixed gr* (Python-style JSON, difflib's ratio, the graph audit's name checks)
// live here too; pages_timelines.go uses some of them.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"dixie/webassets"
)

const (
	grGroupRows       = 12
	grEvidenceRows    = 25
	grNeighbours      = 40
	grRecentDays      = 14
	grOutlierTTL      = 600 * time.Second
	grOutlierRows     = 10
	grOutlierTypeRows = 25
	grAuditCandidates = 1200
)

func (s *Server) registerGraph() {
	s.Handle("/graph", http.HandlerFunc(s.graphIndex))
	s.Handle("/graph/communities", http.HandlerFunc(s.graphCommunities))
	s.Handle("/graph/entity/", http.HandlerFunc(s.graphEntityRoutes))
	s.registerGraphExplore()
	s.registerEmbedMap()
	s.registerTimelines()
}

// ── Python-compatible text and JSON helpers ─────────────────────────────────────────────────────────

// grKV/grObj: a JSON object with its keys in order, so dumps match Python's dict order (and jsonb's).
type grKV struct {
	K string
	V any
}
type grObj []grKV

func (o grObj) get(k string) any {
	for _, kv := range o {
		if kv.K == k {
			return kv.V
		}
	}
	return nil
}

// grDecode parses JSON keeping object key order; numbers stay json.Number. Bad JSON gives nil.
func grDecode(b []byte) any {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	v, err := grTok(dec)
	if err != nil {
		return nil
	}
	return v
}

func grTok(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, ok := t.(json.Delim)
	if !ok {
		return t, nil
	}
	switch d {
	case '{':
		o := grObj{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			v, err := grTok(dec)
			if err != nil {
				return nil, err
			}
			k, _ := kt.(string)
			replaced := false
			for i := range o { // Python keeps the last value of a repeated key, at the first key's place
				if o[i].K == k {
					o[i].V, replaced = v, true
				}
			}
			if !replaced {
				o = append(o, grKV{k, v})
			}
		}
		_, err := dec.Token()
		return o, err
	case '[':
		out := []any{}
		for dec.More() {
			v, err := grTok(dec)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		_, err := dec.Token()
		return out, err
	}
	return nil, fmt.Errorf("unexpected %v", d)
}

// grFloat is Python's repr(float).
func grFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	i := strings.IndexByte(e, 'e')
	exp, _ := strconv.Atoi(e[i+1:])
	if exp >= -4 && exp < 16 {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	return e
}

func grNumStr(n json.Number) string {
	s := string(n)
	if strings.ContainsAny(s, ".eE") {
		f, _ := n.Float64()
		return grFloat(f)
	}
	return s
}

func grQuote(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// grDumps is json.dumps(v, ensure_ascii=False) with Python's default separators.
func grDumps(v any) string {
	var b strings.Builder
	grDump(&b, v)
	return b.String()
}

func grDump(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case int:
		b.WriteString(strconv.Itoa(x))
	case int32:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		b.WriteString(grFloat(x))
	case json.Number:
		b.WriteString(grNumStr(x))
	case string:
		grQuote(b, x)
	case *string:
		if x == nil {
			b.WriteString("null")
		} else {
			grQuote(b, *x)
		}
	case *int64:
		if x == nil {
			b.WriteString("null")
		} else {
			b.WriteString(strconv.FormatInt(*x, 10))
		}
	case *int:
		if x == nil {
			b.WriteString("null")
		} else {
			b.WriteString(strconv.Itoa(*x))
		}
	case []string:
		b.WriteByte('[')
		for i, s := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			grQuote(b, s)
		}
		b.WriteByte(']')
	case []int:
		b.WriteByte('[')
		for i, n := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Itoa(n))
		}
		b.WriteByte(']')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			grDump(b, e)
		}
		b.WriteByte(']')
	case []grObj:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			grDump(b, e)
		}
		b.WriteByte(']')
	case grObj:
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			grQuote(b, kv.K)
			b.WriteString(": ")
			grDump(b, kv.V)
		}
		b.WriteByte('}')
	default:
		j, _ := json.Marshal(x)
		b.Write(j)
	}
}

// grJS is the pages' js(): JSON safe inside a <script>.
func grJS(v any) string { return strings.ReplaceAll(grDumps(v), "</", `<\/`) }

// grStr is Python's str() of a decoded JSON value (as an f-string shows it).
func grStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return grNumStr(x)
	case string:
		return x
	}
	return grDumps(v)
}

func grInt(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return int64(f)
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

func grFloatOf(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	case int64:
		return float64(x)
	}
	return 0
}

// grTruthy is Python's bool() of a decoded JSON value.
func grTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case grObj:
		return len(x) > 0
	}
	return true
}

func grList(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

func grObjOf(v any) grObj {
	if o, ok := v.(grObj); ok {
		return o
	}
	return nil
}

func grStrOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// grCut is s[:n] in Python (code points).
func grCut(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for p := range s {
		if i == n {
			return s[:p]
		}
		i++
	}
	return s
}

func grLen(s string) int { return utf8.RuneCountInString(s) }

func grIsSpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// grStrip is Python's str.strip().
func grStrip(s string) string { return strings.TrimFunc(s, grIsSpace) }

// grJoinWords is " ".join(s.split()).
func grJoinWords(s string) string { return strings.Join(pyFields(s), " ") }

func grUpperFirst(w string) bool {
	r, _ := utf8.DecodeRuneInString(w)
	return r != utf8.RuneError && unicode.IsUpper(r)
}

func grLowerFirst(w string) bool {
	r, _ := utf8.DecodeRuneInString(w)
	return r != utf8.RuneError && unicode.IsLower(r)
}

func grIsDigits(s string) bool { // str.isdigit()
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// grEnc is urllib.parse.urlencode of pairs (nothing skipped).
func grEnc(kv ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(kv[i]) + "=" + url.QueryEscape(kv[i+1]))
	}
	return b.String()
}

// grAtoi is the routes' _int(v, default): int(v) or the default.
func grAtoi(v string, def int) int {
	n, err := strconv.Atoi(strings.ReplaceAll(grStrip(v), "_", ""))
	if err != nil {
		return def
	}
	return n
}

func grPlural(n int64, word string) string {
	if n == 1 {
		return N(n) + " " + word
	}
	return N(n) + " " + word + "s"
}

func grSet(ws ...string) map[string]bool {
	m := map[string]bool{}
	for _, w := range ws {
		m[w] = true
	}
	return m
}

// grIsWord is a character of Python's \w (str.isalnum() or "_").
func grIsWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// grYears finds 4-digit years like Python's re.findall(r"\b(...)\b", s) with Unicode word boundaries; ok says
// whether four ASCII digits form a year of the pattern.
func grYears(s string, ok func(string) bool) []int {
	var out []int
	rs := []rune(s)
	for i := 0; i+4 <= len(rs); i++ {
		if i > 0 && grIsWord(rs[i-1]) {
			continue
		}
		if i+4 < len(rs) && grIsWord(rs[i+4]) {
			continue
		}
		d := true
		for _, r := range rs[i : i+4] {
			if r < '0' || r > '9' {
				d = false
				break
			}
		}
		if d && ok(string(rs[i:i+4])) {
			n, _ := strconv.Atoi(string(rs[i : i+4]))
			out = append(out, n)
			i += 3
		}
	}
	return out
}

// ── difflib.SequenceMatcher(None, a, b).ratio() ─────────────────────────────────────────────────────

func grRatio(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la+lb == 0 {
		return 1.0
	}
	b2j := map[rune][]int{}
	for j, r := range rb {
		b2j[r] = append(b2j[r], j)
	}
	if lb >= 200 { // autojunk: popular elements don't seed matches
		ntest := lb/100 + 1
		for r, idx := range b2j {
			if len(idx) > ntest {
				delete(b2j, r)
			}
		}
	}
	longest := func(alo, ahi, blo, bhi int) (int, int, int) {
		bi, bj, bs := alo, blo, 0
		j2len := map[int]int{}
		for i := alo; i < ahi; i++ {
			nj := map[int]int{}
			for _, j := range b2j[ra[i]] {
				if j < blo {
					continue
				}
				if j >= bhi {
					break
				}
				k := j2len[j-1] + 1
				nj[j] = k
				if k > bs {
					bi, bj, bs = i-k+1, j-k+1, k
				}
			}
			j2len = nj
		}
		for bi > alo && bj > blo && ra[bi-1] == rb[bj-1] {
			bi, bj, bs = bi-1, bj-1, bs+1
		}
		for bi+bs < ahi && bj+bs < bhi && ra[bi+bs] == rb[bj+bs] {
			bs++
		}
		return bi, bj, bs
	}
	m := 0
	var rec func(alo, ahi, blo, bhi int)
	rec = func(alo, ahi, blo, bhi int) {
		i, j, k := longest(alo, ahi, blo, bhi)
		if k == 0 {
			return
		}
		m += k
		if alo < i && blo < j {
			rec(alo, i, blo, j)
		}
		if i+k < ahi && j+k < bhi {
			rec(i+k, ahi, j+k, bhi)
		}
	}
	rec(0, la, 0, lb)
	return 2.0 * float64(m) / float64(la+lb)
}

// ── the graph audit's name checks (dixie/graph_audit.py check_entity) ───────────────────────────────

var grTitlesX = grSet("a", "adm", "admiral", "agent", "an", "brother", "capt", "captain", "cdr", "chief", "col", "colonel", "commander", "congressman", "congresswoman", "corporal", "dame", "deputy", "doctor", "dr", "dt", "father", "gen", "general", "lieutenant", "lt", "maj", "major", "mother", "mr", "mrs", "ms", "officer", "private", "prof", "professor", "rev", "sen", "senator", "sergeant", "sgt", "sheriff", "sir", "sister", "the")
var grRoleWords = grSet("agency", "air", "and", "anonymous", "army", "author", "base", "bureau", "command", "committee", "corps", "crew", "department", "force", "group", "institute", "investigator", "navy", "observer", "observers", "of", "office", "officer", "pilot", "pilots", "police", "project", "society", "squadron", "staff", "station", "subject", "team", "the", "unit", "university", "unnamed", "witness", "witnesses")
var grGenericWords = grSet("a", "an", "anonymous", "author", "committee", "group", "individual", "interviewee", "narrator", "object", "observer", "person", "pilot", "program", "programme", "project", "redacted", "source", "subject", "that", "the", "this", "unidentified", "unknown", "unnamed", "witness", "witnesses")
var grPronouns = grSet("he", "her", "hers", "him", "his", "i", "it", "me", "my", "she", "them", "they", "us", "we", "you")
var grKeyGeneric = grSet("a", "an", "anomalous", "anonymous", "author", "case", "committee", "craft", "encounter", "event", "events", "flying", "group", "incident", "individual", "interviewee", "light", "lights", "narrator", "object", "objects", "observer", "person", "phenomena", "phenomenon", "photo", "pilot", "program", "programme", "project", "redacted", "report", "resolution", "sighting", "sightings", "source", "subject", "that", "the", "this", "unidentified", "unknown", "unnamed", "video", "witness", "witnesses")

var (
	grWordRe    = regexp.MustCompile(`[A-Za-zÀ-ÿ'-]+`)
	grKeyWordRe = regexp.MustCompile(`[A-Za-zÀ-ÿ0-9'-]+`)
	grParenRe   = regexp.MustCompile(`\(.*?\)`)
	grAcroRe    = regexp.MustCompile(`^[A-Z][A-Z0-9.&-]{1,7}$`)
	grAcroKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9-]{2,}$`)
)

func grFold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(s) {
		if norm.NFKD.PropertiesString(string(r)).CCC() == 0 {
			b.WriteRune(r)
		}
	}
	return strings.ToLower(b.String())
}

func grSameSurname(a, b string) bool {
	a, b = grFold(a), grFold(b)
	return a == b || (min(grLen(a), grLen(b)) >= 4 && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a))) ||
		grRatio(a, b) >= 0.75
}

// grPersonName is person_name: (first, surname) of a personal name; ok=false for a description.
func grPersonName(text string) (string, string, bool) {
	t := grStrip(text)
	for _, w := range grWordRe.FindAllString(t, -1) {
		if grRoleWords[strings.ToLower(w)] {
			return "", "", false
		}
	}
	if strings.Contains(t, ",") {
		last, first, _ := strings.Cut(t, ",")
		lw := grWordRe.FindAllString(last, -1)
		var fw []string
		for _, w := range grWordRe.FindAllString(first, -1) {
			if !grTitlesX[strings.ToLower(w)] {
				fw = append(fw, w)
			}
		}
		if len(lw) == 1 && grUpperFirst(lw[0]) && len(fw) > 0 && grUpperFirst(fw[0]) {
			return strings.ToLower(fw[0]), strings.ToLower(lw[0]), true
		}
		return "", "", false
	}
	raw := grWordRe.FindAllString(t, -1)
	if len(raw) == 0 || len(raw) > 4 {
		return "", "", false
	}
	for _, w := range raw {
		if !(grUpperFirst(w) || grTitlesX[strings.ToLower(w)] || grLen(w) == 1) {
			return "", "", false
		}
	}
	var words []string
	for _, w := range raw {
		if !grTitlesX[strings.ToLower(w)] {
			words = append(words, strings.ToLower(w))
		}
	}
	if len(words) == 0 || grLen(words[len(words)-1]) < 2 {
		return "", "", false
	}
	first := ""
	if len(words) > 1 {
		first = words[0]
	}
	return first, words[len(words)-1], true
}

func grIsDescription(alias string) bool {
	a := grStrip(alias)
	if grPronouns[strings.ToLower(a)] {
		return true
	}
	words := grWordRe.FindAllString(a, -1)
	if len(words) < 2 {
		return false
	}
	for _, w := range words {
		if grUpperFirst(w) {
			return false
		}
	}
	return true
}

func grProper(alias string) bool {
	n := 0
	for _, w := range grWordRe.FindAllString(alias, -1) {
		l := strings.ToLower(w)
		if grUpperFirst(w) && l != "the" && l != "a" && l != "an" {
			n++
		}
	}
	return n >= 2
}

func grKeys(name string) []string {
	set := map[string]bool{}
	for _, w := range grKeyWordRe.FindAllString(name, -1) {
		if grAcroKeyRe.MatchString(w) || (grLen(w) >= 5 && !grKeyGeneric[strings.ToLower(w)]) {
			set[strings.ToLower(w)] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type grProblem struct{ Kind, Detail string }

func grJoin3(groups [][]string, limit int) string {
	var parts []string
	for i, g := range groups {
		if limit > 0 && i >= limit {
			break
		}
		if len(g) > 3 {
			g = g[:3]
		}
		parts = append(parts, strings.Join(g, ", "))
	}
	return strings.Join(parts, " | ")
}

// grCheckEntity is check_entity: the problems with one entity's names. A panic counts as no problems, as the
// Python callers catch exceptions.
func grCheckEntity(name, typ string, aliases []string) (out []grProblem) {
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	names := append([]string{name}, aliases...)
	if typ == "person" {
		type pn struct{ first, sur string }
		parsed := map[string]pn{}
		var order []string
		for _, n := range names {
			if f, s, ok := grPersonName(n); ok && f != "" {
				if _, seen := parsed[n]; !seen {
					order = append(order, n)
				}
				parsed[n] = pn{f, s}
			}
		}
		var surKeys []string
		surnames := map[string][]string{}
		for _, n := range order {
			sur := parsed[n].sur
			key := sur
			for _, k := range surKeys {
				if grSameSurname(k, sur) {
					key = k
					break
				}
			}
			if _, ok := surnames[key]; !ok {
				surKeys = append(surKeys, key)
			}
			surnames[key] = append(surnames[key], n)
		}
		if len(surKeys) >= 2 {
			var groups [][]string
			for _, k := range surKeys {
				groups = append(groups, surnames[k])
			}
			sort.SliceStable(groups, func(i, j int) bool { return len(groups[i]) > len(groups[j]) })
			out = append(out, grProblem{"different surnames", grJoin3(groups, 5)})
		}
		given := func(n string) map[string]bool {
			sur := parsed[n].sur
			g := map[string]bool{}
			for _, w := range grWordRe.FindAllString(n, -1) {
				if grTitlesX[strings.ToLower(w)] {
					continue
				}
				f := grFold(w)
				if !grSameSurname(f, sur) {
					g[f] = true
					r, _ := utf8.DecodeRuneInString(f)
					if f == "" {
						panic("empty word")
					}
					g[string(r)] = true
				}
			}
			return g
		}
		meets := func(a, b map[string]bool) bool {
			for k := range a {
				if b[k] {
					return true
				}
			}
			return false
		}
		for _, sur := range surKeys {
			var groups [][]string
			for _, n := range surnames[sur] {
				g := given(n)
				home := -1
				for gi, grp := range groups {
					for _, m := range grp {
						if meets(given(m), g) {
							home = gi
							break
						}
					}
					if home >= 0 {
						break
					}
				}
				if home >= 0 {
					groups[home] = append(groups[home], n)
				} else {
					groups = append(groups, []string{n})
				}
			}
			if len(groups) >= 2 {
				sort.SliceStable(groups, func(i, j int) bool { return len(groups[i]) > len(groups[j]) })
				out = append(out, grProblem{"different first names (" + sur + ")", grJoin3(groups, 0)})
			}
		}
		var desc []string
		for _, n := range names[1:] {
			if grIsDescription(n) {
				desc = append(desc, n)
			}
		}
		if len(desc) > 0 && (len(parsed) > 0 || !grIsDescription(name)) {
			d := desc
			if len(d) > 8 {
				d = d[:8]
			}
			detail := strings.Join(d, ", ")
			if len(desc) > 8 {
				detail += fmt.Sprintf(" (+%d)", len(desc)-8)
			}
			out = append(out, grProblem{"descriptions as aliases", detail})
		}
	}
	words := grWordRe.FindAllString(grParenRe.ReplaceAllString(name, ""), -1)
	generic := len(words) > 0
	for _, w := range words {
		if !(grGenericWords[strings.ToLower(w)] || grLowerFirst(w)) {
			generic = false
		}
	}
	var distinct []string
	for _, n := range names[1:] {
		if !grProper(n) {
			continue
		}
		fn, all := grFold(n), true
		for _, d := range distinct {
			if grRatio(fn, grFold(d)) >= 0.6 {
				all = false
				break
			}
		}
		if all {
			distinct = append(distinct, n)
		}
	}
	many := len(names) >= 40 && len(distinct) >= 10 && (typ == "person" || typ == "event" || typ == "artifact" || typ == "document")
	if typ != "person" && typ != "claim" && typ != "concept" && typ != "date" && !grAcroRe.MatchString(grStrip(name)) {
		if keys := grKeys(name); len(keys) > 0 {
			var stray []string
			for _, n := range names[1:] {
				ln, hit := strings.ToLower(n), false
				for _, k := range keys {
					if strings.Contains(ln, k) {
						hit = true
						break
					}
				}
				if !hit && !grAcroRe.MatchString(grStrip(n)) {
					stray = append(stray, n)
				}
			}
			if len(stray) >= 8 {
				k3 := keys
				if len(k3) > 3 {
					k3 = k3[:3]
				}
				detail := fmt.Sprintf("%d of %d aliases don't mention %s: ", len(stray), len(names)-1, strings.Join(k3, ", ")) +
					strings.Join(stray[:6], ", ")
				if len(stray) > 6 {
					detail += " …"
				}
				out = append(out, grProblem{"unrelated aliases", detail})
			}
		}
	}
	if (generic && len(distinct) >= 2) || many {
		why := fmt.Sprintf("%d aliases spanning", len(names)-1)
		if generic {
			why = "generic name holding"
		}
		d6 := distinct
		if len(d6) > 6 {
			d6 = d6[:6]
		}
		detail := fmt.Sprintf("%s %d different names: ", why, len(distinct)) + strings.Join(d6, ", ")
		if len(distinct) > 6 {
			detail += " …"
		}
		out = append(out, grProblem{"catch-all", detail})
	}
	return out
}

// ── caches ──────────────────────────────────────────────────────────────────────────────────────────

type grTypeN struct {
	Type string
	N    int64
}

type grTop struct {
	ID              int64
	Name, Type      string
	Aliases, Degree int64
}

type grState struct {
	mu       sync.Mutex
	types    []grTypeN
	typesAt  time.Time
	top      map[string][]grTop
	topAt    map[string]time.Time
	out      *grOutliers
	outAt    time.Time
	running  chan struct{}
	timeline map[int64]grTimelineHit
	sug      []grSug
	sugAt    time.Time
}

var grStates sync.Map // *Server -> *grState

func (s *Server) gr() *grState {
	v, _ := grStates.LoadOrStore(s, &grState{top: map[string][]grTop{}, topAt: map[string]time.Time{},
		timeline: map[int64]grTimelineHit{}})
	return v.(*grState)
}

func (s *Server) grTypes(ctx context.Context) ([]grTypeN, error) {
	st := s.gr()
	st.mu.Lock()
	if st.types != nil && time.Since(st.typesAt) < 300*time.Second {
		t := st.types
		st.mu.Unlock()
		return t, nil
	}
	st.mu.Unlock()
	rows, err := s.Pool.Query(ctx, "SELECT type, count(*) n FROM entities GROUP BY 1 ORDER BY 2 DESC")
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grTypeN, error) {
		var t grTypeN
		return t, r.Scan(&t.Type, &t.N)
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []grTypeN{}
	}
	st.mu.Lock()
	st.types, st.typesAt = out, time.Now()
	st.mu.Unlock()
	return out, nil
}

func (s *Server) grTopPerType(ctx context.Context, per int, typ string) ([]grTop, error) {
	st := s.gr()
	key := fmt.Sprintf("%d:%s", per, typ)
	st.mu.Lock()
	if t, ok := st.top[key]; ok && time.Since(st.topAt[key]) < 300*time.Second {
		st.mu.Unlock()
		return t, nil
	}
	st.mu.Unlock()
	var t any
	if typ != "" {
		t = typ
	}
	rows, err := s.Pool.Query(ctx, `WITH d AS (SELECT id, count(*) n FROM (SELECT src_id id FROM relations UNION ALL
		SELECT dst_id FROM relations) x GROUP BY id),
		r AS (SELECT e.id, e.name, e.type, coalesce(array_length(e.aliases, 1), 0) aliases, d.n degree,
		row_number() OVER (PARTITION BY e.type ORDER BY d.n DESC, e.name) k
		FROM entities e JOIN d ON d.id=e.id WHERE ($2::text IS NULL OR e.type=$2))
		SELECT id, name, type, aliases, degree FROM r WHERE k <= $1 ORDER BY type, degree DESC`, per, t)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grTop, error) {
		var x grTop
		return x, r.Scan(&x.ID, &x.Name, &x.Type, &x.Aliases, &x.Degree)
	})
	if err != nil {
		return nil, err
	}
	st.mu.Lock()
	st.top[key], st.topAt[key] = out, time.Now()
	st.mu.Unlock()
	return out, nil
}

// ── outliers ────────────────────────────────────────────────────────────────────────────────────────

type grMeasure struct {
	Key, Title, What, Hue string
	Skip                  map[string]bool
}

var grMeasures = []grMeasure{
	{"wide", "Widely cited, thinly linked", "Named in many documents but linked to few other entities. The documents mention it more often than the graph shows.", "--hue-2", grSet("date")},
	{"single", "Single source", "Quoted many times, but always in the same document. No other document supports it yet.", "--hue-1", grSet("date", "document")},
	{"rising", "Rising", fmt.Sprintf("Most of its quotes were added in the last %d days. New documents mention it.", grRecentDays), "--hue-3", grSet()},
	{"time", "Odd time spread for its type", "Its dated links cover many more decades than is usual for its type. For example, a person active over a century is probably two people merged into one entity.", "--hue-4", grSet("document")},
	{"bridge", "Between communities", "Its ties spread evenly over several communities, more than its number of links suggests. It can link groups that have no other contact.", "--hue-2", grSet()},
	{"loose", "Loose ends", "Quoted often or described at length, but linked to one other entity at most. It can be a lead that nobody followed.", "--hue-1", grSet("date")},
	{"merge", "Possible bad merges", "The graph audit found names on this entity that can belong to different people or things. The entity page shows the warning and lets you split the entity.", "--bad", grSet()},
}

const grOutlierSQL = `
WITH ed AS (
  SELECT x.eid, v.document_id doc, count(*) n,
         count(*) FILTER (WHERE v.created_at > now() - make_interval(days => $1)) nr
  FROM evidence v LEFT JOIN relations r ON r.id = v.relation_id
  CROSS JOIN LATERAL unnest(CASE WHEN v.entity_id IS NOT NULL THEN ARRAY[v.entity_id]
    WHEN r.src_id = r.dst_id THEN ARRAY[r.src_id] ELSE ARRAY[r.src_id, r.dst_id] END) x(eid)
  GROUP BY 1, 2),
ev AS (
  SELECT eid, sum(n)::int nev, count(doc)::int ndocs, count(DISTINCT d.collection_id)::int ncoll,
         sum(nr)::int nrecent, (array_agg(doc ORDER BY n DESC, doc))[1] top_doc
  FROM ed LEFT JOIN documents d ON d.id = ed.doc GROUP BY eid),
dg AS (
  SELECT id, count(*)::int degree FROM (SELECT src_id id FROM relations UNION ALL
    SELECT dst_id FROM relations WHERE dst_id <> src_id) x GROUP BY id),
yr AS (
  SELECT x.eid, min(d.y)::int y0, max(d.y)::int y1, count(DISTINCT d.y)::int ny, count(DISTINCT d.y / 10)::int nd
  FROM relations r CROSS JOIN LATERAL (VALUES (r.src_id), (r.dst_id)) x(eid)
  CROSS JOIN LATERAL (SELECT substring(f FROM '^[12][0-9]{3}')::int y FROM unnest(ARRAY[r.date_from, r.date_to]) f) d
  WHERE d.y BETWEEN 1800 AND 2035 GROUP BY 1)
SELECT e.id, e.type, length(e.description) dlen, cardinality(e.aliases) naliases,
  e.created_at > now() - make_interval(days => $1) AS new,
  coalesce(dg.degree, 0) degree, coalesce(ev.nev, 0) nev, coalesce(ev.ndocs, 0) ndocs, coalesce(ev.ncoll, 0) ncoll,
  coalesce(ev.nrecent, 0) nrecent, ev.top_doc, yr.y0, yr.y1, coalesce(yr.ny, 0) ny, coalesce(yr.nd, 0) nd
FROM entities e LEFT JOIN dg ON dg.id = e.id LEFT JOIN ev ON ev.eid = e.id LEFT JOIN yr ON yr.eid = e.id
`

type grStat struct {
	ID                                         int64
	Type                                       string
	Dlen, Naliases                             int64
	New                                        bool
	Degree, Nev, Ndocs, Ncoll, Nrecent, Ny, Nd int64
	TopDoc, Y0, Y1                             *int64
}

type grItem struct {
	ID         int64
	Type       string
	N          int64
	Unit, Why  string
	Doc        int64
	Desc, Warn bool
}

type grOutList struct {
	All    []grItem
	ByType map[string][]grItem
	Total  int
}

type grEnt struct {
	ID                      int64
	Name, Type, Description string
}

type grOutliers struct {
	Lists  map[string]grOutList
	Ents   map[int64]grEnt
	Titles map[int64]string
	At     time.Time
}

type grMerge struct {
	ID    int64
	Score int64
	Why   string
}

type grBridge struct {
	ID            int64
	Participation float64
}

func grRankOutliers(stats []grStat, merges []grMerge, bridges []grBridge) map[string][]grItem {
	by := map[int64]*grStat{}
	for i := range stats {
		by[stats[i].ID] = &stats[i]
	}
	out := map[string][]grItem{}
	filter := func(f func(s *grStat) bool) []*grStat {
		var xs []*grStat
		for i := range stats {
			if f(&stats[i]) {
				xs = append(xs, &stats[i])
			}
		}
		return xs
	}
	item := func(s *grStat, n int64, unit, why string) grItem {
		return grItem{ID: s.ID, Type: s.Type, N: n, Unit: unit, Why: why}
	}
	wide := filter(func(s *grStat) bool { return s.Ndocs >= 4 && s.Ndocs > 2*s.Degree })
	wkey := func(s *grStat) float64 { return -float64(s.Ndocs*max(1, s.Ncoll)) / float64(s.Degree+1) }
	sort.SliceStable(wide, func(i, j int) bool {
		a, b := wide[i], wide[j]
		if ka, kb := wkey(a), wkey(b); ka != kb {
			return ka < kb
		}
		if a.Ndocs != b.Ndocs {
			return a.Ndocs > b.Ndocs
		}
		return a.ID < b.ID
	})
	for _, s := range wide {
		out["wide"] = append(out["wide"], item(s, s.Ndocs, "documents", grPlural(s.Ncoll, "collection")+" · only "+grPlural(s.Degree, "link")))
	}
	single := filter(func(s *grStat) bool { return s.Ndocs == 1 && s.Nev >= 8 })
	sort.SliceStable(single, func(i, j int) bool {
		if single[i].Nev != single[j].Nev {
			return single[i].Nev > single[j].Nev
		}
		return single[i].ID < single[j].ID
	})
	for _, s := range single {
		x := item(s, s.Nev, "quotes", "all in one document")
		if s.TopDoc != nil {
			x.Doc = *s.TopDoc
		}
		out["single"] = append(out["single"], x)
	}
	rising := filter(func(s *grStat) bool { return s.Nrecent >= 3 && float64(s.Nrecent) >= 0.6*float64(s.Nev) })
	sort.SliceStable(rising, func(i, j int) bool {
		if rising[i].Nrecent != rising[j].Nrecent {
			return rising[i].Nrecent > rising[j].Nrecent
		}
		return rising[i].ID < rising[j].ID
	})
	for _, s := range rising {
		why := "all of its quotes"
		if s.Nrecent < s.Nev {
			why = "of " + N(s.Nev) + " in all"
		}
		if s.New {
			why += " · new entity"
		}
		out["rising"] = append(out["rising"], item(s, s.Nrecent, "new quotes", why))
	}
	// decades with dated links, as a z-score within the type
	type acc struct{ n, s1, s2 int64 }
	spread := map[string]*acc{}
	for _, s := range stats {
		if s.Ny != 0 {
			a := spread[s.Type]
			if a == nil {
				a = &acc{}
				spread[s.Type] = a
			}
			a.n, a.s1, a.s2 = a.n+1, a.s1+s.Nd, a.s2+s.Nd*s.Nd
		}
	}
	type mstd struct{ mean, std float64 }
	normT := map[string]mstd{}
	for t, a := range spread {
		if a.n >= 5 {
			mean := float64(a.s1) / float64(a.n)
			std := math.Sqrt(float64(a.n*a.s2-a.s1*a.s1)) / float64(a.n)
			if std == 0 {
				std = 1.0
			}
			normT[t] = mstd{mean, std}
		}
	}
	type tz struct {
		s *grStat
		z float64
	}
	var timed []tz
	for i := range stats {
		s := &stats[i]
		nm, ok := normT[s.Type]
		if s.Ny >= 3 && s.Nd >= 3 && ok {
			if z := (float64(s.Nd) - nm.mean) / nm.std; z >= 2 {
				timed = append(timed, tz{s, z})
			}
		}
	}
	sort.SliceStable(timed, func(i, j int) bool {
		if timed[i].z != timed[j].z {
			return timed[i].z > timed[j].z
		}
		return timed[i].s.ID < timed[j].s.ID
	})
	for _, t := range timed {
		y0, y1 := "None", "None"
		if t.s.Y0 != nil {
			y0 = strconv.FormatInt(*t.s.Y0, 10)
		}
		if t.s.Y1 != nil {
			y1 = strconv.FormatInt(*t.s.Y1, 10)
		}
		out["time"] = append(out["time"], item(t.s, t.s.Nd, "decades",
			fmt.Sprintf("%s–%s; a typical %s spans %.1f decades", y0, y1, t.s.Type, normT[t.s.Type].mean)))
	}
	loose := filter(func(s *grStat) bool { return s.Degree <= 1 && (s.Nev >= 3 || s.Dlen >= 80) })
	sort.SliceStable(loose, func(i, j int) bool {
		a, b := loose[i], loose[j]
		if a.Nev != b.Nev {
			return a.Nev > b.Nev
		}
		if a.Dlen != b.Dlen {
			return a.Dlen > b.Dlen
		}
		return a.ID < b.ID
	})
	for _, s := range loose {
		why := grPlural(s.Degree, "link")
		if s.Dlen >= 80 {
			why += " · described"
		}
		x := item(s, s.Nev, "quotes", why)
		x.Desc = true
		out["loose"] = append(out["loose"], x)
	}
	var brs []grBridge
	for _, b := range bridges {
		if by[b.ID] != nil {
			brs = append(brs, b)
		}
	}
	bkey := func(b grBridge) float64 { return -b.Participation / math.Log10(float64(by[b.ID].Degree)+10) }
	sort.SliceStable(brs, func(i, j int) bool {
		if ki, kj := bkey(brs[i]), bkey(brs[j]); ki != kj {
			return ki < kj
		}
		return brs[i].ID < brs[j].ID
	})
	for _, b := range brs {
		s := by[b.ID]
		out["bridge"] = append(out["bridge"], item(s, s.Degree, "links", fmt.Sprintf("participation %.2f", b.Participation)))
	}
	for _, m := range merges {
		if s := by[m.ID]; s != nil {
			x := item(s, s.Degree, "links", m.Why)
			x.Warn = true
			out["merge"] = append(out["merge"], x)
		}
	}
	return out
}

func grCutOutliers(ranked map[string][]grItem) map[string]grOutList {
	res := map[string]grOutList{}
	for _, m := range grMeasures {
		xs, ok := ranked[m.Key]
		if !ok {
			res[m.Key] = grOutList{ByType: map[string][]grItem{}}
			continue
		}
		c := grOutList{ByType: map[string][]grItem{}, Total: len(xs)}
		for _, x := range xs {
			if len(c.ByType[x.Type]) < grOutlierTypeRows {
				c.ByType[x.Type] = append(c.ByType[x.Type], x)
			}
			if !m.Skip[x.Type] && len(c.All) < grOutlierRows {
				c.All = append(c.All, x)
			}
		}
		res[m.Key] = c
	}
	return res
}

func (s *Server) grMergeCandidates(ctx context.Context, stats []grStat) ([]grMerge, error) {
	type dg struct{ id, deg int64 }
	var cands []dg
	deg := map[int64]int64{}
	for _, st := range stats {
		if st.Naliases >= 2 {
			if _, ok := deg[st.ID]; !ok {
				cands = append(cands, dg{st.ID, st.Degree})
			}
			deg[st.ID] = st.Degree
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].deg > cands[j].deg })
	if len(cands) > grAuditCandidates {
		cands = cands[:grAuditCandidates]
	}
	ids := make([]int64, len(cands))
	for i, c := range cands {
		ids[i] = c.id
	}
	rows, err := s.Pool.Query(ctx, "SELECT id, name, type, aliases FROM entities WHERE id = ANY($1::int[])", ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	weight := map[string]int64{"different surnames": 3, "catch-all": 3, "unrelated aliases": 3, "descriptions as aliases": 1}
	var found []grMerge
	for rows.Next() {
		var id int64
		var name, typ string
		var aliases []string
		if err := rows.Scan(&id, &name, &typ, &aliases); err != nil {
			return nil, err
		}
		probs := grCheckEntity(name, typ, aliases)
		if len(probs) == 0 {
			continue
		}
		w := int64(-1)
		kinds := make([]string, len(probs))
		for i, p := range probs {
			pw, ok := weight[p.Kind]
			if !ok {
				pw = 2
			}
			w = max(w, pw)
			kinds[i] = p.Kind
		}
		if w >= 2 {
			found = append(found, grMerge{id, deg[id] * w, strings.Join(kinds, "; ")})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].Score != found[j].Score {
			return found[i].Score > found[j].Score
		}
		return found[i].ID < found[j].ID
	})
	return found, nil
}

func (s *Server) grBridges(ctx context.Context) ([]grBridge, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, "SELECT to_regclass('public.entity_community') IS NOT NULL").Scan(&ok); err != nil || !ok {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT entity_id id, participation FROM entity_community
		WHERE run_id = (SELECT max(run_id) FROM entity_community) AND role = 'bridge'`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (grBridge, error) {
		var b grBridge
		var p *float64
		err := r.Scan(&b.ID, &p)
		if p != nil {
			b.Participation = *p
		}
		return b, err
	})
}

// grComputeOutliers is compute_outliers: every outlier list, with names and titles for the rows shown.
func (s *Server) grComputeOutliers(ctx context.Context) (*grOutliers, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL jit = off; SET LOCAL work_mem = '64MB'"); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, grOutlierSQL, grRecentDays)
	if err != nil {
		return nil, err
	}
	stats, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grStat, error) {
		var x grStat
		return x, r.Scan(&x.ID, &x.Type, &x.Dlen, &x.Naliases, &x.New, &x.Degree, &x.Nev, &x.Ndocs, &x.Ncoll,
			&x.Nrecent, &x.TopDoc, &x.Y0, &x.Y1, &x.Ny, &x.Nd)
	})
	if err != nil {
		return nil, err
	}
	tx.Rollback(ctx)
	merges, err := s.grMergeCandidates(ctx, stats)
	if err != nil {
		return nil, err
	}
	bridges, err := s.grBridges(ctx)
	if err != nil {
		return nil, err
	}
	lists := grCutOutliers(grRankOutliers(stats, merges, bridges))
	idset, docset := map[int64]bool{}, map[int64]bool{}
	for _, c := range lists {
		add := func(x grItem) {
			idset[x.ID] = true
			if x.Doc != 0 {
				docset[x.Doc] = true
			}
		}
		for _, x := range c.All {
			add(x)
		}
		for _, xs := range c.ByType {
			for _, x := range xs {
				add(x)
			}
		}
	}
	keys := func(m map[int64]bool) []int64 {
		out := []int64{}
		for k := range m {
			out = append(out, k)
		}
		return out
	}
	res := &grOutliers{Lists: lists, Ents: map[int64]grEnt{}, Titles: map[int64]string{}}
	erows, err := s.Pool.Query(ctx, "SELECT id, name, type, left(description, 160) description FROM entities WHERE id = ANY($1::int[])", keys(idset))
	if err != nil {
		return nil, err
	}
	ents, err := pgx.CollectRows(erows, func(r pgx.CollectableRow) (grEnt, error) {
		var e grEnt
		return e, r.Scan(&e.ID, &e.Name, &e.Type, &e.Description)
	})
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		res.Ents[e.ID] = e
	}
	trows, err := s.Pool.Query(ctx, "SELECT id, title FROM documents WHERE id = ANY($1::int[])", keys(docset))
	if err != nil {
		return nil, err
	}
	defer trows.Close()
	for trows.Next() {
		var id int64
		var t string
		if err := trows.Scan(&id, &t); err != nil {
			return nil, err
		}
		res.Titles[id] = t
	}
	res.At = time.Now()
	return res, trows.Err()
}

// grGetOutliers is outliers(): fresh lists from the cache; stale ones while a refresh runs in the background;
// with nothing cached, it waits for the first computation (at most timeout; with wait=false it only starts it)
// and returns nil when it isn't ready.
func (s *Server) grGetOutliers(wait bool, timeout time.Duration) *grOutliers {
	st := s.gr()
	st.mu.Lock()
	if st.out != nil && time.Since(st.outAt) < grOutlierTTL {
		o := st.out
		st.mu.Unlock()
		return o
	}
	ch := st.running
	if ch == nil {
		ch = make(chan struct{})
		st.running = ch
		go func() {
			defer close(ch)
			t0 := time.Now()
			res, err := s.grComputeOutliers(context.Background())
			st.mu.Lock()
			if err != nil {
				log.Printf("graph outliers: %v", err)
			} else {
				st.out, st.outAt = res, time.Now()
				log.Printf("graph outliers computed in %.1fs", time.Since(t0).Seconds())
			}
			st.running = nil
			st.mu.Unlock()
		}()
	}
	hit := st.out
	st.mu.Unlock()
	if hit != nil {
		return hit
	}
	if !wait {
		return nil
	}
	select {
	case <-ch:
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.out
	case <-time.After(timeout):
		return nil
	}
}

// ── HTML pieces ─────────────────────────────────────────────────────────────────────────────────────

func grTC(typ string) string {
	var b strings.Builder
	b.WriteString("tc-")
	for _, r := range strings.ToLower(typ) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func grType(typ string) string { return `<span class="type ` + grTC(typ) + `">` + H(typ) + `</span>` }

// grShell is _shell: the page frame for the graph pages and those that borrow it (timelines).
func (s *Server) grShell(w http.ResponseWriter, title, body, token, here string) {
	active := ""
	if here == "Graph" || here == "Communities" {
		active = "graph"
	} else if here == "Map" {
		active = "map"
	}
	page := "<title>" + H(title) + " · " + H(s.Title) + "</title><style>" + webassets.Get("style.css") +
		webassets.Get("graph.css") + "</style>" + webassets.Get("topbar.html") + s.Nav(token, here, active, "") +
		"<main>" + body + "</main>"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)))
}

func grElink(token string, eid int64, name, anchor string) string {
	return `<a href="/graph/entity/` + strconv.FormatInt(eid, 10) + `?t=` + H(token) + anchor + `">` + H(name) + `</a>`
}

// grGQ is _gq: "/graph?" + escaped urlencode(t, then the non-empty pairs).
func grGQ(token string, kv ...string) string { return H(Q(token, "/graph", kv...)) }

var grStatTypes = [][3]string{{"person", "People", "g1"}, {"org", "Organisations", "g3"}, {"program", "Programmes", "g4"},
	{"place", "Places", "g2"}}

func (s *Server) graphIndex(w http.ResponseWriter, r *http.Request) {
	qp := r.URL.Query()
	token := qp.Get("t")
	q := grCut(grStrip(qp.Get("q")), 200)
	typ := grStrip(qp.Get("type"))
	view := "top"
	if qp.Get("view") == "outliers" && q == "" {
		view = "outliers"
	}
	ctx := r.Context()
	types, err := s.grTypes(ctx)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var rows []entityHit
	searched := q != ""
	if searched {
		if rows, err = searchEntities(ctx, s.Pool, q, typ, 100); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	var top []grTop
	if !searched && view == "top" {
		per := 10
		if typ != "" {
			per = 30
		}
		if top, err = s.grTopPerType(ctx, per, typ); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	var out *grOutliers
	if view == "outliers" {
		out = s.grGetOutliers(true, 2*time.Second)
	} else if !searched {
		s.grGetOutliers(false, 0) // start working them out, so the Outliers tab opens at once
	}

	v := ""
	if view == "outliers" {
		v = "outliers"
	}
	var total int64
	counts := map[string]int64{}
	var opts strings.Builder
	for _, t := range types {
		total += t.N
		counts[t.Type] = t.N
		sel := ""
		if t.Type == typ {
			sel = " selected"
		}
		opts.WriteString(`<option value="` + H(t.Type) + `"` + sel + `>` + H(t.Type) + ` (` + N(t.N) + `)</option>`)
	}
	on := func(b bool) string {
		if b {
			return " class=on"
		}
		return ""
	}
	var b strings.Builder
	b.WriteString(`<div class="phead"><div><h1>Graph</h1><p>` + N(total) + ` people, organisations, places and cases. Each link shows ` +
		`the quotes that support it.</p></div><nav class="seg" aria-label="Views"><a href="` + grGQ(token, "type", typ) + `"` + on(v == "" && !searched) +
		`>Most connected</a><a href="` + grGQ(token, "view", "outliers", "type", typ) + `"` + on(v != "") + `>Outliers</a>` +
		`<a href="/graph/communities?t=` + H(token) + `">Communities</a><a href="/graph/explore?t=` + H(token) + `">Explorer</a>` +
		`<a href="/map?t=` + H(token) + `">Map</a></nav></div>`)
	b.WriteString(`<div class="statgrid"><a class="stat" href="` + grGQ(token, "view", v) + `"><span class="lab">Entities</span>` +
		`<span class="val">` + N(total) + `</span><span class="sub">` + strconv.Itoa(len(types)) + ` types</span></a>`)
	for _, st := range grStatTypes {
		t, lab, g := st[0], st[1], st[2]
		n, ok := counts[t]
		if !ok {
			continue
		}
		cls, ft, sub := "", t, "show only "+strings.ToLower(lab)
		if t == typ {
			cls, ft, sub = " on", "", "showing only these"
		}
		b.WriteString(`<a class="stat ` + g + cls + `" href="` + grGQ(token, "view", v, "type", ft) + `"><span class="lab">` + lab +
			`</span><span class="val">` + N(n) + `</span><span class="sub">` + sub + `</span></a>`)
	}
	b.WriteString(`</div>`)
	b.WriteString(`<form class="s filters" method="get" action="/graph" role="search"><input type="hidden" name="t" value="` + H(token) + `">` +
		`<input type="search" name="q" value="` + H(q) + `" placeholder="Name or alias: Hynek, Nimitz, Project Blue Book" ` +
		`aria-label="Search the graph"><select name="type" aria-label="type" title="Search only one type of entity"><option value="">All types</option>` + opts.String() +
		`</select><button class="btn" title="Find entities whose name or alias matches">Search</button></form>`)
	if searched {
		var trs strings.Builder
		for _, x := range rows {
			trs.WriteString(`<tr><td>` + grElink(token, x.ID, x.Name, ""))
			if x.Via != nil && *x.Via != "" {
				trs.WriteString(` <span class="k">as “` + H(*x.Via) + `”</span>`)
			}
			trs.WriteString(`</td><td>` + grType(x.Type) + `</td><td class="n">` + N(x.Degree) + `</td><td class="n">` + N(x.Aliases) + `</td></tr>`)
		}
		body := trs.String()
		if body == "" {
			body = "<tr><td colspan=4>nothing matches</td></tr>"
		}
		first := ""
		if len(rows) >= 100 {
			first = " (the first 100)"
		}
		b.WriteString(`<div class="k">` + strconv.Itoa(len(rows)) + ` match(es)` + first + `</div>` +
			`<div class="tblwrap"><table class="tbl"><thead><tr><th>Entity</th><th>Type</th><th class="n">Links</th>` +
			`<th class="n">Aliases</th></tr></thead><tbody>` + body + `</tbody></table></div>`)
		s.grShell(w, "Graph", b.String(), token, "Graph")
		return
	}
	b.WriteString(`<div class="chips" aria-label="Filter by type"><a href="` + grGQ(token, "view", v) + `"` + on(typ == "") + `>all types</a>`)
	for _, t := range types {
		cls := grTC(t.Type)
		if t.Type == typ {
			cls += " on"
		}
		b.WriteString(`<a class="` + cls + `" href="` + grGQ(token, "view", v, "type", t.Type) + `">` + H(t.Type) + ` <b>` + N(t.N) + `</b></a>`)
	}
	b.WriteString(`</div>`)
	switch {
	case v != "":
		b.WriteString(grOutliersHTML(token, typ, out))
	case typ != "":
		var trs strings.Builder
		for i, x := range top {
			trs.WriteString(`<tr><td class="rank">` + strconv.Itoa(i+1) + `</td><td>` + grElink(token, x.ID, x.Name, "") + `</td>` +
				`<td>` + grType(x.Type) + `</td><td class="n">` + N(x.Degree) + `</td></tr>`)
		}
		body := trs.String()
		if body == "" {
			body = "<tr><td colspan=4>none</td></tr>"
		}
		b.WriteString(`<p class="note">The entities of type ` + H(typ) + ` with the most links. To see the entities that this list hides, open ` +
			`<a href="` + grGQ(token, "view", "outliers", "type", typ) + `">Outliers</a>.</p>` +
			`<div class="tblwrap"><table class="tbl"><thead><tr><th>#</th><th>Entity</th><th>Type</th>` +
			`<th class="n">Links</th></tr></thead><tbody>` + body + `</tbody></table></div>`)
	default:
		var order []string
		by := map[string][]grTop{}
		for _, x := range top {
			if _, ok := by[x.Type]; !ok {
				order = append(order, x.Type)
			}
			by[x.Type] = append(by[x.Type], x)
		}
		var cards strings.Builder
		for _, t := range order {
			cards.WriteString(`<div class="panel ` + grTC(t) + `"><h2><a href="` + grGQ(token, "type", t) + `" style="color:inherit;text-decoration:none">` + H(t) + `</a>` +
				` <span class="k">` + N(counts[t]) + `</span></h2><ol>`)
			for _, x := range by[t] {
				cards.WriteString(`<li>` + grElink(token, x.ID, x.Name, "") + ` <span class="k">` + N(x.Degree) + ` links</span></li>`)
			}
			cards.WriteString("</ol></div>")
		}
		b.WriteString(`<p class="note">The entities of each type with the most links. To see the entities that these lists hide, open ` +
			`<a href="` + grGQ(token, "view", "outliers", "type", typ) + `">Outliers</a>.</p><div class="topgrid">` + cards.String() + `</div>`)
	}
	title := "Graph"
	if v != "" {
		title = "Graph outliers"
	}
	s.grShell(w, title, b.String(), token, "Graph")
}

func grOutliersHTML(token, typ string, out *grOutliers) string {
	if out == nil {
		return `<meta http-equiv="refresh" content="4"><div class="panel"><p>Calculating the outliers over the ` +
			`whole graph. The first time, this takes a few seconds. The page reloads by itself.</p></div>`
	}
	var cards, jump strings.Builder
	for _, m := range grMeasures {
		c := out.Lists[m.Key]
		xs := c.All
		if typ != "" {
			xs = c.ByType[typ]
		}
		var lis []string
		for _, x := range xs {
			e, ok := out.Ents[x.ID]
			if !ok {
				continue
			}
			why := H(x.Why)
			if x.Doc != 0 {
				t, ok := out.Titles[x.Doc]
				if !ok || t == "" {
					t = "document " + strconv.FormatInt(x.Doc, 10)
				}
				why = `all in <a href="/doc/` + strconv.FormatInt(x.Doc, 10) + `?t=` + H(token) + `">` + H(grCut(t, 90)) + `</a>`
			}
			if x.Desc && e.Description != "" {
				why += ` · <q>` + H(grCut(e.Description, 110)) + `</q>`
			}
			anchor := ""
			if x.Warn {
				anchor = "#warnings"
			}
			lis = append(lis, `<li><span>`+grElink(token, e.ID, e.Name, anchor)+` `+grType(e.Type)+`</span><span class="num">`+
				N(x.N)+`<small>`+H(x.Unit)+`</small></span><span class="why">`+why+`</span></li>`)
		}
		extra := ""
		if m.Key == "bridge" {
			extra = ` <a href="/graph/communities?t=` + H(token) + `">All brokers</a>.`
		}
		empty := "None."
		if m.Key == "bridge" && c.Total == 0 {
			empty = "Not calculated yet. Run the community analysis on System → Analyses."
		} else if typ != "" {
			empty = "None of this type."
		}
		cards.WriteString(`<section class="panel" style="--hue: var(` + m.Hue + `)" id="o-` + m.Key + `"><h2>` + H(m.Title) + `</h2>` +
			`<p class="k">` + H(m.What) + extra + `</p>`)
		if len(lis) > 0 {
			cards.WriteString(`<ol class="olist">` + strings.Join(lis, "") + `</ol>`)
		} else {
			cards.WriteString(`<p class="empty">` + empty + `</p>`)
		}
		if c.Total > len(lis) {
			cards.WriteString(`<div class="k" style="margin-top:8px">` + N(int64(c.Total)) + ` in all</div>`)
		}
		cards.WriteString(`</section>`)
		jump.WriteString(`<a href="#o-` + m.Key + `" style="--hue: var(` + m.Hue + `)">` + H(m.Title) + `</a>`)
	}
	return `<p class="note">Entities that the most-connected lists leave out but that may be worth a look. ` +
		`Last calculated at ` + out.At.Local().Format("15:04") + ` over the whole graph, and recalculated every ` +
		strconv.Itoa(int(grOutlierTTL/time.Minute)) + ` minutes.</p><p class="jump">` + jump.String() + `</p>` +
		`<div class="cols">` + cards.String() + `</div>`
}

// ── entity page ─────────────────────────────────────────────────────────────────────────────────────

type grEntity struct {
	ID                      int64
	Name, Type, Description string
	Aliases                 []string
	Attrs                   grObj
	Wikidata                *string
}

func (s *Server) grLoadEntity(ctx context.Context, id int64) (*grEntity, error) {
	var e grEntity
	var attrs []byte
	err := s.Pool.QueryRow(ctx, `SELECT id, name, type, aliases, description, attrs, wikidata_id FROM entities WHERE id=$1`, id).
		Scan(&e.ID, &e.Name, &e.Type, &e.Aliases, &e.Description, &attrs, &e.Wikidata)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if e.Aliases == nil {
		e.Aliases = []string{}
	}
	e.Attrs = grObjOf(grDecode(attrs))
	return &e, nil
}

type grRel struct {
	ID                         int64
	Rel, Dir                   string
	OtherID                    int64
	OtherName, OtherType, Note string
	DateFrom, DateTo           *string
	Sources                    int64
}

func (x grRel) obj() grObj {
	return grObj{{"id", x.ID}, {"rel", x.Rel}, {"dir", x.Dir}, {"other_id", x.OtherID}, {"other_name", x.OtherName},
		{"other_type", x.OtherType}, {"note", x.Note}, {"date_from", x.DateFrom}, {"date_to", x.DateTo}, {"sources", x.Sources}}
}

const grRelBase = `SELECT r.id, r.rel, CASE WHEN r.src_id=$1 THEN 'out' ELSE 'in' END dir, o.id other_id, o.name other_name,
	o.type other_type, r.note, r.date_from, r.date_to,
	(SELECT count(*) FROM evidence v WHERE v.relation_id=r.id) sources
	FROM relations r JOIN entities o ON o.id = CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END
	WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id`

func grScanRels(rows pgx.Rows, extra bool) ([]grRel, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (grRel, error) {
		var x grRel
		dst := []any{&x.ID, &x.Rel, &x.Dir, &x.OtherID, &x.OtherName, &x.OtherType, &x.Note, &x.DateFrom, &x.DateTo, &x.Sources}
		if extra {
			var k int64
			dst = append(dst, &k)
		}
		return x, r.Scan(dst...)
	})
}

func (s *Server) grRelRows(ctx context.Context, eid int64, rel, dir string, offset, limit int) ([]grRel, error) {
	rows, err := s.Pool.Query(ctx, "SELECT * FROM ("+grRelBase+") x WHERE rel=$2 AND dir=$3 ORDER BY sources DESC, other_name OFFSET $4 LIMIT $5",
		eid, rel, dir, offset, limit)
	if err != nil {
		return nil, err
	}
	return grScanRels(rows, false)
}

type grGroup struct {
	Rel, Dir string
	N        int64
	Rows     []grRel
}

func (s *Server) grRelationGroups(ctx context.Context, eid int64) ([]grGroup, error) {
	rows, err := s.Pool.Query(ctx, `SELECT rel, CASE WHEN src_id=$1 THEN 'out' ELSE 'in' END dir, count(*) n FROM relations
		WHERE (src_id=$1 OR dst_id=$1) AND src_id <> dst_id GROUP BY 1, 2 ORDER BY 3 DESC, 1`, eid)
	if err != nil {
		return nil, err
	}
	groups, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grGroup, error) {
		var g grGroup
		return g, r.Scan(&g.Rel, &g.Dir, &g.N)
	})
	if err != nil {
		return nil, err
	}
	rows, err = s.Pool.Query(ctx, `SELECT * FROM (SELECT x.*, row_number() OVER (PARTITION BY rel, dir ORDER BY sources DESC,
		other_name) k FROM (`+grRelBase+`) x) y WHERE k <= $2`, eid, grGroupRows)
	if err != nil {
		return nil, err
	}
	rels, err := grScanRels(rows, true)
	if err != nil {
		return nil, err
	}
	by := map[[2]string][]grRel{}
	for _, x := range rels {
		k := [2]string{x.Rel, x.Dir}
		by[k] = append(by[k], x)
	}
	for i := range groups {
		groups[i].Rows = by[[2]string{groups[i].Rel, groups[i].Dir}]
	}
	return groups, nil
}

type grEv struct {
	ID                         int64
	Quote                      string
	URL                        *string
	DocumentID, PageIdx, RelID *int64
	DocTitle, PageLabel        *string
	Rel, SrcName, DstName      *string
}

func (s *Server) grEvidence(ctx context.Context, eid int64, offset, limit int, relation int64) (int64, []grEv, error) {
	cond, args := `(v.entity_id=$1 OR v.relation_id IN (SELECT id FROM relations WHERE src_id=$1 OR dst_id=$1))`, []any{eid}
	if relation >= 0 {
		cond = `v.relation_id=$1 AND EXISTS (SELECT 1 FROM relations r WHERE r.id=$1 AND (r.src_id=$2 OR r.dst_id=$2))`
		args = []any{relation, eid}
	}
	var n int64
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM evidence v WHERE "+cond, args...).Scan(&n); err != nil {
		return 0, nil, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT v.id, v.quote, v.url, v.document_id, v.page_idx, v.relation_id, d.title doc_title, p.label page_label,
		r.rel, s.name src_name, t.name dst_name
		FROM evidence v LEFT JOIN documents d ON d.id=v.document_id
		LEFT JOIN doc_pages p ON p.document_id=v.document_id AND p.idx=v.page_idx
		LEFT JOIN relations r ON r.id=v.relation_id LEFT JOIN entities s ON s.id=r.src_id
		LEFT JOIN entities t ON t.id=r.dst_id WHERE `+cond+`
		ORDER BY (v.quote <> '') DESC, (v.entity_id IS NOT NULL) DESC, v.document_id NULLS LAST, v.page_idx NULLS LAST, v.id
		OFFSET `+strconv.Itoa(offset)+` LIMIT `+strconv.Itoa(limit), args...)
	if err != nil {
		return 0, nil, err
	}
	evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grEv, error) {
		var x grEv
		return x, r.Scan(&x.ID, &x.Quote, &x.URL, &x.DocumentID, &x.PageIdx, &x.RelID, &x.DocTitle, &x.PageLabel,
			&x.Rel, &x.SrcName, &x.DstName)
	})
	return n, evs, err
}

func grDeref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// grQuoteLink is _quote_link: the link from a quote to its page in the page view (or its URL).
func grQuoteLink(token string, docID, pageIdx *int64, quote, docTitle, pageLabel, u string) string {
	if docID == nil {
		if u != "" {
			return `<a href="` + H(u) + `" rel="noreferrer" target="_blank">` + H(grCut(u, 80)) + `</a>`
		}
		return "no source recorded"
	}
	words := pyFields(quote)
	if len(words) > 12 {
		words = words[:12]
	}
	ws := strings.Join(words, " ")
	kv := []string{"t", token}
	if pageIdx != nil {
		kv = append(kv, "p", strconv.FormatInt(*pageIdx, 10))
	}
	if ws != "" {
		kv = append(kv, "q", ws)
	}
	where := ""
	if pageLabel != "" {
		where = pageLabel
		if grIsDigits(pageLabel) {
			where = "p. " + pageLabel
		}
	} else if pageIdx != nil {
		where = "page " + strconv.FormatInt(*pageIdx+1, 10)
	}
	title := docTitle
	if title == "" {
		title = "doc " + strconv.FormatInt(*docID, 10)
	}
	out := `<a href="/doc/` + strconv.FormatInt(*docID, 10) + `?` + H(grEnc(kv...)) + `">` + H(title)
	if where != "" {
		out += ", " + H(where)
	}
	return out + `</a>`
}

func grEvidenceItems(token string, evs []grEv) string {
	var b strings.Builder
	for _, ev := range evs {
		about := ""
		if grDeref(ev.Rel) != "" {
			about = H(grDeref(ev.SrcName)) + ` <b>` + H(grDeref(ev.Rel)) + `</b> ` + H(grDeref(ev.DstName)) + ` · `
		}
		q := grJoinWords(ev.Quote)
		b.WriteString(`<li>`)
		if q != "" {
			b.WriteString(`<q>` + H(grCut(q, 600)) + `</q>`)
		} else {
			b.WriteString(`<span class=k>(no quote)</span>`)
		}
		b.WriteString(`<div class="k">` + about + grQuoteLink(token, ev.DocumentID, ev.PageIdx, ev.Quote, grDeref(ev.DocTitle),
			grDeref(ev.PageLabel), grDeref(ev.URL)) + `</div></li>`)
	}
	return b.String()
}

func grRelLi(token string, x grRel) string {
	var parts []string
	for _, d := range []*string{x.DateFrom, x.DateTo} {
		if d != nil && *d != "" {
			parts = append(parts, *d)
		}
	}
	id := strconv.FormatInt(x.ID, 10)
	out := `<li data-rid="` + id + `">` + grElink(token, x.OtherID, x.OtherName, "") + ` ` + grType(x.OtherType)
	if when := strings.Join(parts, " – "); when != "" {
		out += ` <span class="k">` + H(when) + `</span>`
	}
	if x.Note != "" {
		out += ` <span class="k">· ` + H(grCut(x.Note, 120)) + `</span>`
	}
	if x.Sources != 0 {
		out += ` <a class="k evq" href="#" data-rid="` + id + `">` + strconv.FormatInt(x.Sources, 10) + ` quote(s)</a>`
	}
	return out + "</li>"
}

type grHood struct {
	Nodes []grObj
	Links []grObj
	types []string
}

func (s *Server) grNeighbourhood(ctx context.Context, eid int64) (*grHood, error) {
	rows, err := s.Pool.Query(ctx, `SELECT o.id, o.name, o.type, count(*) n, array_agg(DISTINCT r.rel) rels
		FROM relations r JOIN entities o ON o.id = CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END
		WHERE (r.src_id=$1 OR r.dst_id=$1) AND r.src_id <> r.dst_id GROUP BY o.id, o.name, o.type
		ORDER BY count(*) DESC, o.name LIMIT $2`, eid, grNeighbours)
	if err != nil {
		return nil, err
	}
	type nb struct {
		id        int64
		name, typ string
		n         int64
		rels      []string
	}
	nbs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (nb, error) {
		var x nb
		return x, r.Scan(&x.id, &x.name, &x.typ, &x.n, &x.rels)
	})
	if err != nil {
		return nil, err
	}
	ids := []int64{}
	for _, x := range nbs {
		ids = append(ids, x.id)
	}
	degree := map[int64]int64{}
	drows, err := s.Pool.Query(ctx, `SELECT id, (SELECT count(*) FROM relations r WHERE r.src_id=x.id) +
		(SELECT count(*) FROM relations r WHERE r.dst_id=x.id) d FROM unnest($1::int[]) AS x(id)`, append(append([]int64{}, ids...), eid))
	if err != nil {
		return nil, err
	}
	for drows.Next() {
		var id, d int64
		if err := drows.Scan(&id, &d); err != nil {
			drows.Close()
			return nil, err
		}
		degree[id] = d
	}
	drows.Close()
	arows, err := s.Pool.Query(ctx, `SELECT src_id, dst_id, min(rel) rel, count(*) n FROM relations WHERE src_id = ANY($1::int[]) AND
		dst_id = ANY($1::int[]) AND src_id <> dst_id GROUP BY src_id, dst_id`, ids)
	if err != nil {
		return nil, err
	}
	type am struct {
		src, dst int64
		rel      string
		n        int64
	}
	among, err := pgx.CollectRows(arows, func(r pgx.CollectableRow) (am, error) {
		var x am
		return x, r.Scan(&x.src, &x.dst, &x.rel, &x.n)
	})
	if err != nil {
		return nil, err
	}
	var me struct {
		id        int64
		name, typ string
	}
	if err := s.Pool.QueryRow(ctx, "SELECT id, name, type FROM entities WHERE id=$1", eid).Scan(&me.id, &me.name, &me.typ); err != nil {
		return nil, err
	}
	h := &grHood{Nodes: []grObj{{{"id", me.id}, {"name", me.name}, {"type", me.typ}, {"degree", degree[eid]}, {"center", true}}},
		Links: []grObj{}, types: []string{me.typ}}
	for _, x := range nbs {
		h.Nodes = append(h.Nodes, grObj{{"id", x.id}, {"name", x.name}, {"type", x.typ}, {"degree", degree[x.id]}})
		h.types = append(h.types, x.typ)
	}
	for _, x := range nbs {
		rels := append([]string{}, x.rels...)
		sort.Strings(rels)
		if len(rels) > 4 {
			rels = rels[:4]
		}
		h.Links = append(h.Links, grObj{{"source", eid}, {"target", x.id}, {"n", x.n}, {"rel", strings.Join(rels, ", ")}})
	}
	for _, x := range among {
		h.Links = append(h.Links, grObj{{"source", x.src}, {"target", x.dst}, {"n", x.n}, {"rel", x.rel}, {"among", true}})
	}
	return h, nil
}

type grNews struct {
	Title, Feed string
	Link        *string
	At          time.Time
}

func (s *Server) grNews(ctx context.Context, eid int64) ([]grNews, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, "SELECT to_regclass('public.rss_item_entities') IS NOT NULL").Scan(&ok); err != nil || !ok {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT i.title, i.link, coalesce(i.published, i.created_at) at, f.title feed
		FROM rss_item_entities x JOIN rss_items i ON i.id=x.item_id JOIN rss_feeds f ON f.id=i.feed_id
		WHERE x.entity_id=$1 ORDER BY coalesce(i.published, i.created_at) DESC LIMIT $2`, eid, 12)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (grNews, error) {
		var x grNews
		return x, r.Scan(&x.Title, &x.Link, &x.At, &x.Feed)
	})
}

// grComm is graph_analysis.entity_info: the entity's community in the latest run.
type grComm struct {
	Cid                        int64
	Role                       string
	Cname                      *string
	Size                       int64
	Participation, Betweenness float64
	Bridges                    []any
}

func (s *Server) grEntityComm(ctx context.Context, eid int64) (*grComm, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, "SELECT to_regclass('graph_community_runs') IS NOT NULL").Scan(&ok); err != nil || !ok {
		return nil, err
	}
	var run int64
	if err := s.Pool.QueryRow(ctx, "SELECT id FROM graph_community_runs ORDER BY id DESC LIMIT 1").Scan(&run); err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	var c grComm
	var part, btw *float64
	var bridges []byte
	err := s.Pool.QueryRow(ctx, `SELECT ec.cid, ec.role, ec.participation, ec.betweenness, ec.bridges, gc.name AS cname, gc.size
		FROM entity_community ec JOIN graph_communities gc ON gc.run_id=ec.run_id AND gc.cid=ec.cid
		WHERE ec.run_id=$1 AND ec.entity_id=$2`, run, eid).Scan(&c.Cid, &c.Role, &part, &btw, &bridges, &c.Cname, &c.Size)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if part != nil {
		c.Participation = *part
	}
	if btw != nil {
		c.Betweenness = *btw
	}
	c.Bridges = grList(grDecode(bridges))
	if len(c.Bridges) > 0 {
		var cids []int64
		for _, b := range c.Bridges {
			cids = append(cids, grInt(grObjOf(b).get("to_cid")))
		}
		names, err := s.grCommNames(ctx, run, cids)
		if err != nil {
			return nil, err
		}
		for i, b := range c.Bridges {
			o := grObjOf(b)
			c.Bridges[i] = append(o, grKV{"to_name", names[grInt(o.get("to_cid"))]})
		}
	}
	return &c, nil
}

// grCommNames: community names of a run (all of them when cids is nil); a missing or NULL name is nil.
func (s *Server) grCommNames(ctx context.Context, run int64, cids []int64) (map[int64]any, error) {
	sql, args := "SELECT cid, name FROM graph_communities WHERE run_id=$1", []any{run}
	if cids != nil {
		sql, args = sql+" AND cid = ANY($2::int[])", append(args, cids)
	}
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]any{}
	for rows.Next() {
		var cid int64
		var name *string
		if err := rows.Scan(&cid, &name); err != nil {
			return nil, err
		}
		if name != nil {
			out[cid] = *name
		} else {
			out[cid] = nil
		}
	}
	return out, rows.Err()
}

var grRoleText = map[string]string{"core": "one of its most connected members", "bridge": "a bridge to other communities",
	"member": "a member"}

func grRoleOf(role string) string {
	if t, ok := grRoleText[role]; ok {
		return t
	}
	return role
}

// grOr is Python's `a or b` for a JSON value shown as text.
func grOr(v any, def string) string {
	if grTruthy(v) {
		return grStr(v)
	}
	return def
}

func grBridgeQuote(token string, ev any) string {
	o := grObjOf(ev)
	if !grTruthy(ev) || o == nil {
		return ""
	}
	q := grJoinWords(grStrOf(o.get("quote")))
	link := ""
	if grTruthy(o.get("document_id")) {
		d := grInt(o.get("document_id"))
		var p *int64
		if pv := o.get("page_idx"); pv != nil {
			n := grInt(pv)
			p = &n
		}
		link = grQuoteLink(token, &d, p, q, grStrOf(o.get("title")), "", "")
	}
	get := func(k string) string {
		if v := o.get(k); v != nil {
			return grStr(v)
		}
		return ""
	}
	out := ` <span class="k">(` + H(get("src")) + ` <b>` + H(get("rel")) + `</b> ` + H(get("dst"))
	if q != "" {
		out += `: “` + H(grCut(q, 140)) + `”`
	}
	if link != "" {
		out += ` — ` + link
	}
	return out + `)</span>`
}

func grCommunityPanel(token string, c *grComm) string {
	if c == nil {
		return ""
	}
	cid := strconv.FormatInt(c.Cid, 10)
	name := "community " + cid
	if c.Cname != nil && *c.Cname != "" {
		name = *c.Cname
	}
	out := `<div class="panel"><h2>Community <span class="pill h3">` + N(c.Size) + ` members</span></h2>` +
		`<p style="margin:0"><a href="/graph/communities?t=` + H(token) + `#c` + cid + `">` + H(name) + `</a> · ` +
		H(grRoleOf(c.Role)) + `</p><div class="k">participation across communities ` +
		fmt.Sprintf("%.2f", c.Participation) + ` · betweenness ` + fmt.Sprintf("%.4f", c.Betweenness) + `</div>`
	if len(c.Bridges) > 0 {
		out += `<ul style="margin:8px 0 0">`
		for _, bv := range c.Bridges {
			b := grObjOf(bv)
			to := grStr(b.get("to_cid"))
			out += `<li>to <a href="/graph/communities?t=` + H(token) + `#c` + to + `">` + H(grOr(b.get("to_name"), "community "+to)) + `</a>` +
				` via ` + grElink(token, grInt(b.get("via")), grStr(b.get("via_name")), "") + grBridgeQuote(token, b.get("evidence")) + `</li>`
		}
		out += "</ul>"
	}
	return out + "</div>"
}

var grSplitTypes = []string{"person", "org", "program", "place", "event", "artifact", "document", "concept", "claim"}

func (s *Server) graphEntityRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/graph/entity/")
	idPart, tail, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseInt(idPart, 10, 64)
	ok := err == nil && idPart != "" && strings.Trim(idPart, "0123456789") == "" && r.Method == http.MethodGet
	if ok {
		switch tail {
		case "":
			if !strings.HasSuffix(r.URL.Path, "/") {
				s.graphEntity(w, r, id)
				return
			}
		case "rel.json":
			s.graphRelJSON(w, r, id)
			return
		case "evidence.json":
			s.graphEvidenceJSON(w, r, id)
			return
		}
	}
	if err == nil && idPart != "" && strings.Trim(idPart, "0123456789") == "" && id <= 1<<31-1 {
		switch tail {
		case "split/suggest", "split/preview", "split/apply":
			s.graphSplit(w, r, id, strings.TrimPrefix(tail, "split/"))
			return
		}
	}
	s.notServed(w, r) // no such route, or another method

}

func grWriteJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(grDumps(v)))
}

func (s *Server) graphRelJSON(w http.ResponseWriter, r *http.Request, eid int64) {
	qp := r.URL.Query()
	dir := "out"
	if qp.Get("dir") == "in" {
		dir = "in"
	}
	rels, err := s.grRelRows(r.Context(), eid, qp.Get("rel"), dir, max(0, grAtoi(qp.Get("offset"), 0)), 100)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	out := []grObj{}
	for _, x := range rels {
		out = append(out, x.obj())
	}
	grWriteJSON(w, out)
}

func (s *Server) graphEvidenceJSON(w http.ResponseWriter, r *http.Request, eid int64) {
	qp := r.URL.Query()
	rel := grAtoi(qp.Get("relation"), -1)
	n, evs, err := s.grEvidence(r.Context(), eid, max(0, grAtoi(qp.Get("offset"), 0)), 50, int64(max(rel, -1)))
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	grWriteJSON(w, grObj{{"total", n}, {"count", len(evs)}, {"html", grEvidenceItems(qp.Get("t"), evs)}})
}

func (s *Server) graphEntity(w http.ResponseWriter, r *http.Request, eid int64) {
	ctx := r.Context()
	token := r.URL.Query().Get("t")
	e, err := s.grLoadEntity(ctx, eid)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if e == nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(fmt.Sprintf("no entity %d", eid)))
		return
	}
	groups, err := s.grRelationGroups(ctx, eid)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	evN, evs, err := s.grEvidence(ctx, eid, 0, grEvidenceRows, -1)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	hood, err := s.grNeighbourhood(ctx, eid)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	items, err := s.grNews(ctx, eid)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	comm, err := s.grEntityComm(ctx, eid)
	if err != nil {
		comm = nil
	}
	warns := grCheckEntity(e.Name, e.Type, e.Aliases)
	s.grShell(w, e.Name, grEntityHTML(token, e, groups, warns, evN, evs, hood, items, comm), token, "Graph")
}

func grEntityHTML(token string, e *grEntity, groups []grGroup, warns []grProblem, evN int64, evs []grEv, hood *grHood,
	items []grNews, comm *grComm) string {
	var total int64
	for _, g := range groups {
		total += g.N
	}
	id := strconv.FormatInt(e.ID, 10)
	desc := "entity " + id
	if e.Description != "" {
		desc = H(e.Description)
	}
	var b strings.Builder
	b.WriteString(`<div class="phead"><div><h1>` + H(e.Name) + ` ` + grType(e.Type) + `</h1><p>` + desc + `</p></div>` +
		`<div class="acts"><a class="btn ghost" href="/graph/explore?t=` + H(token) + `&amp;entity=` + id + `" title="Open this entity and its neighbours in the graph explorer">Explore around this</a>` +
		`<a class="btn ghost" href="/timelines?t=` + H(token) + `&amp;e=` + id + `" title="See this entity's dated facts on a time axis">Timeline</a>`)
	if len(e.Aliases) > 0 {
		b.WriteString(`<a class="btn ghost" href="#split" title="Jump to the form for splitting one entity into several">Split</a>`)
	}
	if n, ok := e.Attrs.get("creature_id").(json.Number); ok && e.Type == "creature" { // its creature register entry
		b.WriteString(`<a class="btn ghost" href="/creatures/` + H(n.String()) + `?t=` + H(token) + `" title="Open this creature's entry in the creature register">Register entry</a>`)
	}
	b.WriteString(`</div></div>`)
	gs := "s"
	if len(groups) == 1 {
		gs = ""
	}
	type card struct{ lab, v, sub, href, g string }
	aliasHref := ""
	if len(e.Aliases) > 0 {
		aliasHref = "#aliases"
	}
	cards := []card{{"Links", N(total), "in " + strconv.Itoa(len(groups)) + " relation group" + gs, "#relations", "g2"},
		{"Quotes", N(evN), "evidence behind the links", "#evidence", "g1"},
		{"Aliases", N(int64(len(e.Aliases))), "other names merged in", aliasHref, "g4"}}
	if comm != nil {
		cid := strconv.FormatInt(comm.Cid, 10)
		name := "community " + cid
		if comm.Cname != nil && *comm.Cname != "" {
			name = *comm.Cname
		}
		cards = append(cards, card{"Community", H(name), H(grRoleOf(comm.Role)), `/graph/communities?t=` + H(token) + `#c` + cid, "g3"})
	}
	b.WriteString(`<div class="statgrid">`)
	for _, c := range cards {
		if c.href != "" {
			b.WriteString(`<a class="stat ` + c.g + `" href="` + c.href + `">`)
		} else {
			b.WriteString(`<div class="stat ` + c.g + `">`)
		}
		txt := ""
		if c.lab == "Community" {
			txt = " txt"
		}
		b.WriteString(`<span class="lab">` + c.lab + `</span><span class="val` + txt + `">` + c.v + `</span><span class="sub">` + c.sub + `</span>`)
		if c.href != "" {
			b.WriteString("</a>")
		} else {
			b.WriteString("</div>")
		}
	}
	b.WriteString("</div>")
	if len(warns) > 0 {
		b.WriteString(`<div class="panel warn" id="warnings"><h2>Possible bad merge</h2><ul style="margin:0">`)
		for _, wn := range warns {
			b.WriteString(`<li><b>` + H(wn.Kind) + `</b>: ` + H(wn.Detail) + `</li>`)
		}
		b.WriteString(`</ul><div class="k">The graph audit found this. To sort the names into separate entities, use ` +
			`<a href="#split">Split this entity</a> below.</div></div>`)
	}
	var extra []string
	for _, kv := range e.Attrs {
		switch x := kv.V.(type) {
		case nil:
			continue
		case string:
			if x == "" {
				continue
			}
		case []any:
			if len(x) == 0 {
				continue
			}
		case grObj:
			if len(x) == 0 {
				continue
			}
		}
		if len(extra) == 12 {
			break
		}
		v, isStr := kv.V.(string)
		if !isStr {
			v = grDumps(kv.V)
		}
		extra = append(extra, H(kv.K)+": "+grCut(H(v), 160))
	}
	wd := grDeref(e.Wikidata)
	if len(extra) > 0 || wd != "" {
		if wd != "" {
			extra = append(extra, `<a href="https://www.wikidata.org/wiki/`+H(wd)+`" rel="noreferrer" target="_blank">wikidata `+H(wd)+`</a>`)
		}
		b.WriteString(`<div class="k">` + strings.Join(extra, " · ") + "</div>")
	}
	b.WriteString(grCommunityPanel(token, comm))
	if len(e.Aliases) > 0 {
		b.WriteString(`<div class="panel" id="aliases"><h2>Also known as <span class="pill muted">` + strconv.Itoa(len(e.Aliases)) +
			`</span></h2><div class="aliases">`)
		for _, a := range e.Aliases {
			b.WriteString("<span>" + H(a) + "</span>")
		}
		b.WriteString("</div></div>")
		open := ""
		if len(warns) > 0 {
			open = " open"
		}
		b.WriteString(strings.ReplaceAll(webassets.Get("graph_split.html"), "__OPEN__", open))
	}
	if len(hood.Nodes) > 1 {
		ts := append([]string{}, hood.types...)
		sort.Strings(ts)
		var legend strings.Builder
		for i, t := range ts {
			if i > 0 && ts[i-1] == t {
				continue
			}
			legend.WriteString(`<span class="` + grTC(t) + `"><i></i>` + H(t) + `</span>`)
		}
		b.WriteString(`<div class="panel"><h2>Neighbourhood</h2><div class="k">The ` + strconv.Itoa(len(hood.Nodes)-1) +
			` entities with the strongest ties to this one. A thicker line means more links between two entities. ` +
			`A larger circle means more links in total. Lines between neighbours show their links to each other. ` +
			`Click a circle to open the entity. Drag to move the view. Scroll to zoom.</div><div id="hood"><svg role="img" aria-label="network of ` + H(e.Name) +
			` and its neighbours"></svg><div id="tip"></div></div><div class="legend">` + legend.String() + `</div></div>`)
	}
	var grp strings.Builder
	for _, g := range groups {
		var lab string
		if g.Dir == "out" {
			lab = H(e.Name) + ` <b>` + H(g.Rel) + `</b> →`
		} else {
			lab = `← <b>` + H(g.Rel) + `</b> ` + H(e.Name)
		}
		grp.WriteString(`<div class="grp"><h3>` + lab + ` <span class="k">` + N(g.N) + `</span></h3><ul>`)
		for _, x := range g.Rows {
			grp.WriteString(grRelLi(token, x))
		}
		grp.WriteString("</ul>")
		if g.N > int64(len(g.Rows)) {
			grp.WriteString(`<button class="more" data-rel="` + H(g.Rel) + `" data-dir="` + g.Dir + `" data-off="` + strconv.Itoa(len(g.Rows)) +
				`" data-n="` + strconv.FormatInt(g.N, 10) + `" title="Load more links of this kind">show more (` + N(g.N-int64(len(g.Rows))) + `)</button>`)
		}
		grp.WriteString("</div>")
	}
	rels := grp.String()
	if rels == "" {
		rels = `<span class="k">no relations</span>`
	}
	b.WriteString(`<div class="panel" id="relations"><h2>Relations <span class="pill h2">` + N(total) + `</span></h2><div class="rels">` +
		rels + `</div></div>` +
		`<div class="panel" id="evidence"><h2>Evidence <span class="pill h1">` + N(evN) + `</span></h2><ul class="ev" id="ev">` +
		grEvidenceItems(token, evs) + `</ul>`)
	if evN > int64(len(evs)) {
		b.WriteString(`<button class="more" id="evmore" data-off="` + strconv.Itoa(len(evs)) + `" title="Load more quotes about this entity">show more (` + N(evN-int64(len(evs))) + `)</button>`)
	}
	if len(items) > 0 {
		b.WriteString(`<h2 style="margin-top:16px">In the news</h2><ul>`)
		for _, it := range items {
			b.WriteString(`<li><a href="` + H(grDeref(it.Link)) + `" rel="noreferrer" target="_blank">` + H(it.Title) + `</a> ` +
				`<span class="k">` + H(it.Feed) + ` · ` + it.At.UTC().Format("2006-01-02") + `</span></li>`)
		}
		b.WriteString("</ul>")
	}
	b.WriteString("</div>")
	script := webassets.Get("graph_entity.js.html")
	script = strings.ReplaceAll(script, "__TOKEN__", grJS(token))
	script = strings.ReplaceAll(script, "__EID__", id)
	script = strings.ReplaceAll(script, "__HOOD__", grJS(grObj{{"nodes", hood.Nodes}, {"links", hood.Links}}))
	b.WriteString(script)
	if len(e.Aliases) > 0 {
		sp := webassets.Get("graph_split.js.html")
		sp = strings.ReplaceAll(sp, "__TOKEN__", grJS(token))
		sp = strings.ReplaceAll(sp, "__EID__", id)
		sp = strings.ReplaceAll(sp, "__ALIASES__", grJS(e.Aliases))
		sp = strings.ReplaceAll(sp, "__TYPE__", grJS(e.Type))
		sp = strings.ReplaceAll(sp, "__TYPES__", grJS(grSplitTypes))
		b.WriteString(sp)
	}
	return b.String()
}

// ── communities ─────────────────────────────────────────────────────────────────────────────────────

func grLabel(cm grObj) string {
	if grTruthy(cm.get("name")) {
		return grStr(cm.get("name"))
	}
	if tm := grList(cm.get("top_members")); len(tm) > 0 {
		var ns []string
		for i, m := range tm {
			if i == 3 {
				break
			}
			ns = append(ns, grStr(grObjOf(m).get("name")))
		}
		return strings.Join(ns, ", ")
	}
	return "community " + grStr(cm.get("cid"))
}

func (s *Server) graphCommunities(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := r.URL.Query().Get("t")
	page, err := s.grCommunitiesHTML(ctx, token)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if !strings.Contains(page, "<!--an-empty:") { // built: the Rebuild bar under the heading
		if i := strings.Index(page, "</div></div>"); i >= 0 {
			page = page[:i+12] + anBar("graph-communities") + page[i+12:]
		}
	}
	page = s.anMarkers(ctx, token, "/graph/communities", page)
	s.grShell(w, "Communities", page, token, "Communities")
}

func (s *Server) grCommunitiesHTML(ctx context.Context, token string) (string, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, "SELECT to_regclass('graph_community_runs') IS NOT NULL").Scan(&ok); err != nil {
		return "", err
	}
	var run struct {
		id                    int64
		at                    time.Time
		modularity, stability *float64
		nNodes, nEdges        *int64
		params, excluded      []byte
	}
	notYet := `<div class="phead"><div><h1>Communities</h1><p>Groups of entities that are closely linked ` +
		`to each other, and the entities that connect the groups</p></div></div><div class="panel">Not ` +
		`computed yet.</div>` + anEmpty("graph-communities")
	if !ok {
		return notYet, nil
	}
	err := s.Pool.QueryRow(ctx, `SELECT id, created_at, modularity, stability, n_nodes, n_edges, params, excluded
		FROM graph_community_runs ORDER BY id DESC LIMIT 1`).Scan(&run.id, &run.at, &run.modularity, &run.stability,
		&run.nNodes, &run.nEdges, &run.params, &run.excluded)
	if err == pgx.ErrNoRows {
		return notYet, nil
	}
	if err != nil {
		return "", err
	}
	crows, err := s.Pool.Query(ctx, `SELECT jsonb_build_object('cid', cid, 'name', name, 'summary', summary, 'size', size,
		'top_members', top_members, 'key_docs', key_docs, 'links', links, 'stability', stability::float8)
		FROM graph_communities WHERE run_id=$1 ORDER BY size DESC LIMIT $2`, run.id, 60)
	if err != nil {
		return "", err
	}
	raws, err := pgx.CollectRows(crows, pgx.RowTo[[]byte])
	if err != nil {
		return "", err
	}
	var comms []grObj
	for _, raw := range raws {
		comms = append(comms, grObjOf(grDecode(raw)))
	}
	names, err := s.grCommNames(ctx, run.id, nil)
	if err != nil {
		return "", err
	}
	brows, err := s.Pool.Query(ctx, `SELECT e.id, e.name, e.type, ec.cid, ec.betweenness, ec.participation, ec.bridges
		FROM entity_community ec JOIN entities e ON e.id=ec.entity_id
		WHERE ec.run_id=$1 AND ec.role='bridge' ORDER BY ec.betweenness DESC LIMIT $2`, run.id, 40)
	if err != nil {
		return "", err
	}
	type broker struct {
		id, cid   int64
		name, typ string
		btw, part *float64
		bridges   []any
	}
	brokers, err := pgx.CollectRows(brows, func(r pgx.CollectableRow) (broker, error) {
		var b broker
		var raw []byte
		err := r.Scan(&b.id, &b.name, &b.typ, &b.cid, &b.btw, &b.part, &raw)
		b.bridges = grList(grDecode(raw))
		return b, err
	})
	if err != nil {
		return "", err
	}
	nameOr := func(cid int64) string {
		if v, ok := names[cid]; ok && grTruthy(v) {
			return grStr(v)
		}
		return "community " + strconv.FormatInt(cid, 10)
	}
	f := func(p *float64) float64 {
		if p == nil {
			return 0
		}
		return *p
	}
	i64 := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	pr := grObjOf(grDecode(run.params))
	var types []string
	for _, t := range grList(pr.get("types")) {
		types = append(types, grStr(t))
	}
	typesS := H(strings.Join(types, ", "))
	var b strings.Builder
	b.WriteString(`<div class="phead"><div><h1>Communities</h1><p>Groups of entities that are closely linked to each other, and the entities that connect the ` +
		`groups · run ` + strconv.FormatInt(run.id, 10) + `, ` + run.at.UTC().Format("2006-01-02 15:04") + `</p></div>` +
		`<nav class="seg" aria-label="Views"><a href="/graph?t=` + H(token) + `">Most connected</a>` +
		`<a href="/graph?t=` + H(token) + `&amp;view=outliers">Outliers</a><a class="on" href="/graph/communities?t=` + H(token) + `">` +
		`Communities</a><a href="/graph/explore?t=` + H(token) + `">Explorer</a><a href="/map?t=` + H(token) + `">Map</a></nav></div>` +
		`<div class="statgrid">` +
		`<a class="stat g3" href="#list"><span class="lab">Communities</span><span class="val">` + N(int64(len(names))) + `</span>` +
		`<span class="sub">largest first below</span></a>` +
		`<div class="stat"><span class="lab">Entities</span><span class="val">` + N(i64(run.nNodes)) + `</span>` +
		`<span class="sub">` + typesS + `</span></div>` +
		`<div class="stat"><span class="lab">Ties</span><span class="val">` + N(i64(run.nEdges)) + `</span>` +
		`<span class="sub">quoted relations</span></div>` +
		`<a class="stat g1" href="#brokers"><span class="lab">Brokers</span><span class="val">` + N(int64(len(brokers))) + `</span>` +
		`<span class="sub">between communities</span></a>` +
		`<div class="stat g2"><span class="lab">Modularity</span><span class="val">` + fmt.Sprintf("%.3f", f(run.modularity)) + `</span>` +
		`<span class="sub">stability ` + fmt.Sprintf("%.2f", f(run.stability)) + `</span></div></div>` +
		`<details class="note"><summary>How this is worked out</summary>The analysis uses the people, organisations and ` +
		`programmes in the graph (` + typesS + `) and the relations between them that documents quote. A tie counts for more ` +
		`when it has more relations and more documents behind it. The Louvain method then divides the entities into communities ` +
		`(seed ` + grStr(pr.get("louvain_seed")) + `). Modularity is ` + fmt.Sprintf("%.3f", f(run.modularity)) + `: the higher it is, ` +
		`the more the ties stay inside communities. Stability is ` + fmt.Sprintf("%.2f", f(run.stability)) + `: how closely the ` +
		`communities match when the method is run with ` + strconv.Itoa(len(grList(pr.get("stability_seeds")))) + ` other seeds ` +
		`(1 means identical). A language model named each community from its main members and documents, so check each name ` +
		`against the members. Brokers are entities that many shortest paths between communities run through (estimated from ` +
		grStr(pr.get("betweenness_k")) + ` starting points) and whose ties are spread across several communities ` +
		`(participation, from 0 to 1).</details>`)
	nodes := []grObj{}
	shown := map[int64]bool{}
	for _, c := range comms {
		nodes = append(nodes, grObj{{"id", c.get("cid")}, {"name", grLabel(c)}, {"size", c.get("size")}})
		shown[grInt(c.get("cid"))] = true
	}
	links := []grObj{}
	seen := map[[2]int64]bool{}
	for _, c := range comms {
		cid := grInt(c.get("cid"))
		for _, lv := range grList(c.get("links")) {
			l := grObjOf(lv)
			lc := grInt(l.get("cid"))
			k := [2]int64{min(cid, lc), max(cid, lc)}
			if shown[lc] && !seen[k] {
				seen[k] = true
				links = append(links, grObj{{"source", k[0]}, {"target", k[1]}, {"weight", l.get("weight")}})
			}
		}
	}
	b.WriteString(`<div class="panel"><h2>Community map</h2><div class="k">The largest communities. The size of a circle ` +
		`shows its members, and the width of a line the ties between two communities. Click a circle to go to its list.</div><div id="hood">` +
		`<svg role="img" aria-label="map of communities and the ties between them"></svg><div id="tip"></div>` +
		`</div></div>`)
	var brk strings.Builder
	for _, x := range brokers {
		var via []string
		for _, bv := range x.bridges {
			o := grObjOf(bv)
			to := grInt(o.get("to_cid"))
			via = append(via, `<a href="#c`+strconv.FormatInt(to, 10)+`">`+H(nameOr(to))+`</a> via `+
				grElink(token, grInt(o.get("via")), grStr(o.get("via_name")), "")+grBridgeQuote(token, o.get("evidence")))
		}
		brk.WriteString(`<tr data-type="` + H(x.typ) + `"><td>` + grElink(token, x.id, x.name, "") + ` ` + grType(x.typ) +
			`</td><td><a href="#c` + strconv.FormatInt(x.cid, 10) + `">` + H(nameOr(x.cid)) + `</a></td>` +
			`<td class="n">` + fmt.Sprintf("%.4f", f(x.btw)) + `</td><td class="n">` + fmt.Sprintf("%.2f", f(x.part)) + `</td><td>` +
			strings.Join(via, "; ") + `</td></tr>`)
	}
	b.WriteString(`<section id="brokers" style="display:grid;gap:10px"><div class="phead"><div><h2 style="margin:0">Brokers</h2>` +
		`<p class="k" style="font-size:13px">Entities that connect communities: many shortest paths run through them, ` +
		`and their ties are spread across several communities. Each one shows its strongest tie to the other community, ` +
		`with a quote behind it.</p></div>` +
		`<span class="seg" role="radiogroup" aria-label="Broker type">` +
		`<label><input type="radio" name="bt" value="" checked>All</label>` +
		`<label><input type="radio" name="bt" value="person">People</label>` +
		`<label><input type="radio" name="bt" value="org">Organisations</label>` +
		`<label><input type="radio" name="bt" value="program">Programmes</label></span></div>` +
		`<div class="tblwrap"><table class="tbl" id="brk"><thead><tr><th>Entity</th><th>Own community</th>` +
		`<th class="n">Betweenness</th><th class="n">Participation</th><th>Bridges to</th></tr></thead><tbody>` +
		brk.String() + `</tbody></table></div></section>`)
	b.WriteString(`<div class="panel" id="list"><h2>Communities, largest first</h2>`)
	for _, c := range comms {
		cid := grStr(c.get("cid"))
		var members []string
		for i, m := range grList(c.get("top_members")) {
			if i == 12 {
				break
			}
			o := grObjOf(m)
			members = append(members, grElink(token, grInt(o.get("id")), grStr(o.get("name")), ""))
		}
		var docs []string
		for i, d := range grList(c.get("key_docs")) {
			if i == 5 {
				break
			}
			o := grObjOf(d)
			docs = append(docs, `<a href="/doc/`+grStr(o.get("id"))+`?t=`+H(token)+`">`+H(grCut(grStr(o.get("title")), 70))+`</a> `+
				`<span class="k">(`+grStr(o.get("links"))+`)</span>`)
		}
		var tied []string
		for i, lv := range grList(c.get("links")) {
			if i == 4 {
				break
			}
			lc := grInt(grObjOf(lv).get("cid"))
			tied = append(tied, `<a href="#c`+strconv.FormatInt(lc, 10)+`">`+H(nameOr(lc))+`</a>`)
		}
		b.WriteString(`<div class="grp" id="c` + cid + `"><h3>` + H(grLabel(c)) + ` <span class="pill h3">` + N(grInt(c.get("size"))) + ` members</span>` +
			` <a class="k" href="/graph/explore?t=` + H(token) + `&amp;community=` + cid + `">explore</a>`)
		if st := c.get("stability"); st != nil {
			v := grFloatOf(st)
			cls, uns := "muted", ""
			if v < 0.5 {
				cls, uns = "warn", " (unstable)"
			}
			b.WriteString(` <span class="pill ` + cls + `">stability ` + fmt.Sprintf("%.2f", v) + uns + `</span>`)
		}
		b.WriteString(`</h3>`)
		if grTruthy(c.get("summary")) {
			b.WriteString(`<div>` + H(grStr(c.get("summary"))) + `</div>`)
		}
		b.WriteString(`<div class="k">top members:</div><div>` + strings.Join(members, ", ") + `</div>`)
		if len(docs) > 0 {
			b.WriteString(`<div class="k">documents that tie them:</div><div>` + strings.Join(docs, "; ") + `</div>`)
		}
		if len(tied) > 0 {
			b.WriteString(`<div class="k">most tied to: ` + strings.Join(tied, ", ") + `</div>`)
		}
		b.WriteString("</div>")
	}
	b.WriteString("</div>")
	excl := grList(grDecode(run.excluded))
	b.WriteString(`<details class="panel"><summary><h2 style="display:inline">Left out of the analysis ` +
		`(` + N(int64(len(excl))) + ` shown)</h2></summary><div class="k">Catch-alls, descriptions ("the committee", ` +
		`"Subject (interrogated pilot)") and single short names ("Al", "Jose") would join unrelated ` +
		`communities, so they are not in the analysis graph. Their links are still in the graph.</div><div class="tblwrap"><table>` +
		`<thead><tr><th>entity</th><th>links</th><th>why</th></tr></thead><tbody>`)
	for i, xv := range excl {
		if i == 200 {
			break
		}
		x := grObjOf(xv)
		b.WriteString(`<tr><td>` + grElink(token, grInt(x.get("id")), grStr(x.get("name")), "") + `</td><td class="n">` +
			N(grInt(x.get("degree"))) + `</td><td>` + H(grStr(x.get("why"))) + `</td></tr>`)
	}
	b.WriteString(`</tbody></table></div></details>`)
	script := webassets.Get("graph_communities.js.html")
	script = strings.ReplaceAll(script, "__TOKEN__", grJS(token))
	script = strings.ReplaceAll(script, "__DATA__", grJS(grObj{{"nodes", nodes}, {"links", links}}))
	b.WriteString(script)
	return b.String(), nil
}
