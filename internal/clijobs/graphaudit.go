package clijobs

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// dixie graph-audit, listing mode (dixie/graph_audit.py audit/check_entity): entities whose names and aliases
// can't all be the same thing, worst first. The other modes (--fix, --assign, --match-names: a model; the
// --apply-* plan files) stay in Python.

func init() {
	register(&Command{
		Name: "graph-audit",
		Opts: []Opt{Int("--limit", 30), Str("--type", nil), Str("--fix", nil), Str("--apply-plan", nil),
			Str("--reassign", nil), Str("--assign", nil), Int("--sample", nil), Str("--match-names", nil),
			Str("--apply-match", nil), Bool("--page-candidates"), Str("--apply-assign", nil), Str("--model", "small")},
		Run: runGraphAudit,
	})
}

func set_(ws ...string) map[string]bool {
	m := map[string]bool{}
	for _, w := range ws {
		m[w] = true
	}
	return m
}

var (
	titles   = set_("the", "a", "an", "dr", "mr", "mrs", "ms", "prof", "professor", "col", "colonel", "maj", "major", "capt", "captain", "lt", "gen", "general", "sgt", "rev", "sir", "dame", "adm", "admiral", "cdr", "commander", "sen", "senator")
	titlesX  = union_(titles, set_("congressman", "congresswoman", "officer", "sheriff", "deputy", "agent", "father", "doctor", "brother", "sister", "mother", "lieutenant", "sergeant", "corporal", "private", "chief", "dt"))
	roleWords = set_("force", "navy", "army", "air", "police", "department", "committee", "office", "pilot", "pilots",
		"witness", "witnesses", "crew", "officer", "station", "base", "agency", "bureau", "project", "group",
		"team", "staff", "corps", "unit", "squadron", "command", "university", "institute", "society",
		"observer", "observers", "investigator", "author", "subject", "the", "of", "and", "unnamed", "anonymous")
	genericWords = set_("subject", "witness", "witnesses", "committee", "project", "program", "programme", "object", "person",
		"individual", "pilot", "group", "unknown", "unidentified", "unnamed", "anonymous", "observer",
		"interviewee", "source", "author", "narrator", "the", "a", "an", "this", "that", "redacted")
	pronouns   = set_("he", "she", "him", "her", "it", "they", "we", "i", "me", "us", "them", "my", "his", "hers", "you")
	keyGeneric = union_(genericWords, set_("sighting", "sightings", "incident", "encounter", "object", "objects", "craft",
		"light", "lights", "report", "case", "resolution", "event", "events", "video",
		"photo", "unidentified", "anomalous", "phenomena", "phenomenon", "flying"))

	reNameWord  = regexp.MustCompile(`[A-Za-zÀ-ÿ'-]+`)
	reKeyWord   = regexp.MustCompile(`[A-Za-zÀ-ÿ0-9'-]+`)
	reAcronym   = regexp.MustCompile(`^(?:[A-Z][A-Z0-9-]{2,})$`)
	reShortName = regexp.MustCompile(`^(?:[A-Z][A-Z0-9.&-]{1,7})$`)
	reParenLazy = regexp.MustCompile(`\(.*?\)`)
)

func union_(a, b map[string]bool) map[string]bool {
	m := map[string]bool{}
	for k := range a {
		m[k] = true
	}
	for k := range b {
		m[k] = true
	}
	return m
}

// fold is graph_audit.fold: NFKD, combining marks dropped, lower case.
func fold(text string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(text) {
		if norm.NFKD.PropertiesString(string(r)).CCC() != 0 {
			continue
		}
		b.WriteRune(r)
	}
	return PyLower(b.String())
}

func firstUpper(w string) bool {
	for _, r := range w {
		return unicode.IsUpper(r)
	}
	return false
}

func firstLower(w string) bool {
	for _, r := range w {
		return unicode.IsLower(r)
	}
	return false
}

func sameSurname(a, b string) bool {
	a, b = fold(a), fold(b)
	return a == b || (min(runeLen(a), runeLen(b)) >= 4 && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a))) ||
		strRatio(a, b) >= 0.75
}

type nameParts struct{ first, sur string }

// personName is graph_audit.person_name; ok=false for a description.
func personName(text string) (nameParts, bool) {
	t := PyStrip(text)
	for _, w := range reNameWord.FindAllString(t, -1) {
		if roleWords[PyLower(w)] {
			return nameParts{}, false
		}
	}
	if strings.Contains(t, ",") {
		last, first, _ := strings.Cut(t, ",")
		lw := reNameWord.FindAllString(last, -1)
		var fw []string
		for _, w := range reNameWord.FindAllString(first, -1) {
			if !titlesX[PyLower(w)] {
				fw = append(fw, w)
			}
		}
		if len(lw) == 1 && firstUpper(lw[0]) && len(fw) > 0 && firstUpper(fw[0]) {
			return nameParts{PyLower(fw[0]), PyLower(lw[0])}, true
		}
		return nameParts{}, false
	}
	raw := reNameWord.FindAllString(t, -1)
	if len(raw) == 0 || len(raw) > 4 {
		return nameParts{}, false
	}
	for _, w := range raw {
		if !(firstUpper(w) || titlesX[PyLower(w)] || runeLen(w) == 1) {
			return nameParts{}, false
		}
	}
	var words []string
	for _, w := range raw {
		if l := PyLower(w); !titlesX[l] {
			words = append(words, l)
		}
	}
	if len(words) == 0 || runeLen(words[len(words)-1]) < 2 {
		return nameParts{}, false
	}
	first := ""
	if len(words) > 1 {
		first = words[0]
	}
	return nameParts{first, words[len(words)-1]}, true
}

func isDescription(alias string) bool {
	a := PyStrip(alias)
	if pronouns[PyLower(a)] {
		return true
	}
	words := reNameWord.FindAllString(a, -1)
	if len(words) < 2 {
		return false
	}
	for _, w := range words {
		if firstUpper(w) {
			return false
		}
	}
	return true
}

func isProper(alias string) bool {
	n := 0
	for _, w := range reNameWord.FindAllString(alias, -1) {
		if l := PyLower(w); firstUpper(w) && l != "the" && l != "a" && l != "an" {
			n++
		}
	}
	return n >= 2
}

func auditKeys(name string) []string {
	out := map[string]bool{}
	for _, w := range reKeyWord.FindAllString(name, -1) {
		if reAcronym.MatchString(w) || (runeLen(w) >= 5 && !keyGeneric[PyLower(w)]) {
			out[PyLower(w)] = true
		}
	}
	return sortedKeys(out)
}

type problem struct {
	Kind   string     `json:"kind"`
	Detail string     `json:"detail"`
	Names  [][]string `json:"names"`
}

func joinFirst(xs []string, n int) string {
	if len(xs) > n {
		xs = xs[:n]
	}
	return strings.Join(xs, ", ")
}

// sortByLenDesc is sorted(groups, key=len, reverse=True): stable.
func sortByLenDesc(gs [][]string) [][]string {
	out := append([][]string(nil), gs...)
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

type auditEntity struct {
	name, typ string
	aliases   []string
}

// checkEntity is graph_audit.check_entity.
func checkEntity(e auditEntity) []problem {
	names := append([]string{e.name}, e.aliases...)
	out := []problem{}
	if e.typ == "person" {
		var pnames []string
		parsed := map[string]nameParts{}
		for _, n := range names {
			if p, ok := personName(n); ok && p.first != "" {
				if _, dup := parsed[n]; !dup {
					pnames = append(pnames, n)
				}
				parsed[n] = p
			}
		}
		var surKeys []string
		surnames := map[string][]string{}
		for _, n := range pnames {
			sur := parsed[n].sur
			key := sur
			for _, k := range surKeys {
				if sameSurname(k, sur) {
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
			var gs [][]string
			for _, k := range surKeys {
				gs = append(gs, surnames[k])
			}
			gs = sortByLenDesc(gs)
			var parts []string
			for i, g := range gs {
				if i == 5 {
					break
				}
				parts = append(parts, joinFirst(g, 3))
			}
			out = append(out, problem{"different surnames", strings.Join(parts, " | "), gs})
		}
		given := func(n string) map[string]bool {
			sur := parsed[n].sur
			g := map[string]bool{}
			for _, w := range reNameWord.FindAllString(n, -1) {
				if titlesX[PyLower(w)] {
					continue
				}
				fw := fold(w)
				if !sameSurname(fw, sur) {
					g[fw] = true
					for _, r := range fw {
						g[string(r)] = true
						break
					}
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
				gs := sortByLenDesc(groups)
				var parts []string
				for _, g := range gs {
					parts = append(parts, joinFirst(g, 3))
				}
				out = append(out, problem{fmt.Sprintf("different first names (%s)", sur), strings.Join(parts, " | "), gs})
			}
		}
		var desc []string
		for _, n := range names[1:] {
			if isDescription(n) {
				desc = append(desc, n)
			}
		}
		if len(desc) > 0 && (len(parsed) > 0 || !isDescription(e.name)) {
			d := joinFirst(desc, 8)
			if len(desc) > 8 {
				d += fmt.Sprintf(" (+%d)", len(desc)-8)
			}
			out = append(out, problem{"descriptions as aliases", d, [][]string{desc}})
		}
	}
	words := reNameWord.FindAllString(reParenLazy.ReplaceAllLiteralString(e.name, ""), -1)
	generic := len(words) > 0
	for _, w := range words {
		if !(genericWords[PyLower(w)] || firstLower(w)) {
			generic = false
		}
	}
	var distinct []string
	for _, n := range names[1:] {
		if !isProper(n) {
			continue
		}
		ok := true
		for _, d := range distinct {
			if strRatio(fold(n), fold(d)) >= 0.6 {
				ok = false
				break
			}
		}
		if ok {
			distinct = append(distinct, n)
		}
	}
	many := len(names) >= 40 && len(distinct) >= 10 && (e.typ == "person" || e.typ == "event" || e.typ == "artifact" || e.typ == "document")
	if e.typ != "person" && e.typ != "claim" && e.typ != "concept" && e.typ != "date" && !reShortName.MatchString(PyStrip(e.name)) {
		if keys := auditKeys(e.name); len(keys) > 0 {
			q := make([]string, len(keys))
			for i, k := range keys {
				q[i] = regexp.QuoteMeta(k)
			}
			rx := regexp.MustCompile(strings.Join(q, "|"))
			var stray []string
			for _, n := range names[1:] {
				if !rx.MatchString(PyLower(n)) && !reShortName.MatchString(PyStrip(n)) {
					stray = append(stray, n)
				}
			}
			if len(stray) >= 8 {
				d := fmt.Sprintf("%d of %d aliases don't mention %s: ", len(stray), len(names)-1, joinFirst(keys, 3)) + joinFirst(stray, 6)
				if len(stray) > 6 {
					d += " …"
				}
				out = append(out, problem{"unrelated aliases", d, [][]string{stray}})
			}
		}
	}
	if (generic && len(distinct) >= 2) || many {
		why := fmt.Sprintf("%d aliases spanning", len(names)-1)
		if generic {
			why = "generic name holding"
		}
		d := fmt.Sprintf("%s %d different names: ", why, len(distinct)) + joinFirst(distinct, 6)
		if len(distinct) > 6 {
			d += " …"
		}
		if distinct == nil {
			distinct = []string{}
		}
		out = append(out, problem{"catch-all", d, [][]string{distinct}})
	}
	return out
}

type auditFinding struct {
	ID       int       `json:"id"`
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	Degree   int       `json:"degree"`
	Sources  int       `json:"sources"`
	NAliases int       `json:"n_aliases"`
	Problems []problem `json:"problems"`
	Score    int       `json:"score"`
}

func graphAudit(ctx context.Context, env *Env, limit int, typ string) ([]auditFinding, error) {
	sql := `SELECT e.id, e.name, e.type, e.aliases,
		(SELECT count(*) FROM relations r WHERE r.src_id=e.id) + (SELECT count(*) FROM relations r WHERE r.dst_id=e.id) AS degree,
		(SELECT count(DISTINCT document_id) FROM evidence v WHERE v.entity_id=e.id) AS sources
		FROM entities e WHERE cardinality(e.aliases) >= 1`
	var args []any
	if typ != "" {
		sql += " AND e.type = ANY($1::text[])"
		args = append(args, []string{typ})
	}
	rs, err := env.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	weight := map[string]int{"different surnames": 3, "catch-all": 3, "unrelated aliases": 3, "descriptions as aliases": 1}
	found := []auditFinding{}
	for rs.Next() {
		var f auditFinding
		var aliases []string
		if err := rs.Scan(&f.ID, &f.Name, &f.Type, &aliases, &f.Degree, &f.Sources); err != nil {
			return nil, err
		}
		probs := checkEntity(auditEntity{f.Name, f.Type, aliases})
		if len(probs) == 0 {
			continue
		}
		w := 0
		for _, p := range probs {
			k, ok := weight[p.Kind]
			if !ok {
				k = 2
			}
			w = max(w, k)
		}
		f.NAliases, f.Problems, f.Score = len(aliases), probs, f.Degree*w
		found = append(found, f)
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].Score > found[j].Score })
	if limit >= 0 && len(found) > limit {
		found = found[:limit]
	} else if limit < 0 {
		found = found[:max(0, len(found)+limit)]
	}
	return found, nil
}

// graphAuditMode is the branch job_graph_audit takes (it tests the options' truthiness in this order, so an
// empty value falls through). Every mode runs in Go now.
func graphAuditMode(a Args) string {
	for _, k := range []string{"assign", "match_names", "apply_match", "apply_assign", "reassign", "apply_plan", "fix"} {
		if a.Str(k) != "" {
			return k
		}
	}
	return "list"
}

func runGraphAudit(ctx context.Context, env *Env, a Args) (any, error) {
	switch graphAuditMode(a) {
	case "assign":
		return graphAuditAssign(ctx, env, a)
	case "match_names":
		return graphAuditMatchNames(ctx, env, a)
	case "apply_match":
		return graphAuditApplyMatch(ctx, env, a.Str("apply_match"))
	case "apply_assign":
		return graphAuditApplyAssign(ctx, env, a.Str("apply_assign"))
	case "reassign":
		return graphAuditReassign(ctx, env, a.Str("reassign"))
	case "apply_plan":
		return graphAuditApplyPlan(ctx, env, a.Str("apply_plan"))
	case "fix":
		return graphAuditFix(ctx, env, a)
	}
	found, err := graphAudit(ctx, env, a.Int("limit"), a.Str("type"))
	if err != nil {
		return nil, err
	}
	env.Sayf("%d suspect entities (worst first):", len(found))
	for _, f := range found {
		env.Sayf("  %s %s %s %s links  %s aliases", Rjust(fmt.Sprint(f.ID), 6), Ljust(Trunc(f.Name, 50), 50),
			Ljust(f.Type, 8), Rjust(fmt.Sprint(f.Degree), 4), Rjust(fmt.Sprint(f.NAliases), 3))
		for _, p := range f.Problems {
			env.Sayf("         %s: %s", p.Kind, Trunc(p.Detail, 150))
		}
	}
	return found, nil
}
