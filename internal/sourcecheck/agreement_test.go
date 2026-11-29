package sourcecheck

// Agreement of the text matcher and the date parsing with Python's over real library text: quotes and the pages
// they were located on, report summaries (dates, figures, names), and stored publication dates. Reads the real
// library on a read-only connection; nothing is written. Run with
//
//	SOURCECHECK_AGREEMENT_DSN=postgresql://…/dixie go test ./internal/sourcecheck -run TestAgreement -v

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type agreeIn struct {
	Quotes []struct {
		Page  string `json:"page"`
		Quote string `json:"quote"`
	} `json:"quotes"`
	Sentences []string `json:"sentences"`
	Published []string `json:"published"`
	Folds     []string `json:"folds"`
	Today     string   `json:"today"`
}

const pyAgree = `
import json, sys, datetime
import dixie.sourcecheck.textmatch as tm
d = json.loads(sys.stdin.read())
out = {"passages": [], "dates": [], "figures": [], "names": [], "values": [], "published": [], "folds": [], "terms": []}
for q in d["quotes"]:
    p = tm.find_passage(q["page"], q["quote"])
    out["passages"].append(None if p is None else [p["start"], p["end"], p["match"]])
for s in d["sentences"]:
    out["dates"].append([[r, x.isoformat() if x else None, h] for r, x, h in tm.dates_in(s)])
    out["figures"].append([[r, list(v) if isinstance(v, tuple) else v, k] for r, v, k in tm.figures_in(s)])
    out["names"].append(tm.names_in(s))
    out["values"].append(sorted([v, k] for v, k in tm.values_in(s)))
    out["terms"].append(tm.content_terms_missing(s, tm.fold(s[: len(s) // 2])))
for p in d["published"]:
    x = tm.published_date(p)
    out["published"].append(x.isoformat() if x else None)
for f in d["folds"]:
    out["folds"].append(tm.fold(f))
print(json.dumps(out))
`

func TestAgreement(t *testing.T) {
	dsn := os.Getenv("SOURCECHECK_AGREEMENT_DSN")
	if dsn == "" {
		t.Skip("SOURCECHECK_AGREEMENT_DSN not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(bg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var in agreeIn
	in.Today = time.Now().Format(time.DateOnly)
	rows, err := pool.Query(bg, `SELECT s.quote, p.text FROM sightings s JOIN doc_pages p ON p.document_id = s.document_id AND p.idx = s.page_idx
		WHERE coalesce(s.quote, '') <> '' AND length(p.text) < 20000 AND s.id % 97 = 0 ORDER BY s.id LIMIT 300`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var q, p string
		rows.Scan(&q, &p)
		add := func(quote string) {
			in.Quotes = append(in.Quotes, struct {
				Page  string `json:"page"`
				Quote string `json:"quote"`
			}{p, quote})
		}
		add(q)
		add(strings.Join(strings.Fields(q), " "))                          // whitespace tier
		add(strings.ReplaceAll(strings.ReplaceAll(q, "'", "’"), `"`, "“")) // typographic
		add(strings.ReplaceAll(q, "e", "é"))                               // a miss
		in.Folds = append(in.Folds, q)
	}
	rows.Close()
	rows, err = pool.Query(bg, `SELECT summary FROM sightings WHERE coalesce(summary, '') <> '' AND id % 89 = 0 ORDER BY id LIMIT 300`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		rows.Scan(&s)
		in.Sentences = append(in.Sentences, s)
	}
	rows.Close()
	rows, err = pool.Query(bg, `SELECT DISTINCT published FROM documents WHERE published IS NOT NULL ORDER BY 1 LIMIT 400`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		rows.Scan(&s)
		in.Published = append(in.Published, s)
	}
	rows.Close()
	// sentences with written-out dates, from page text
	rows, err = pool.Query(bg, `SELECT m[1] FROM (SELECT regexp_match(text, '([^.\n]{0,120}\m(?:January|February|March|April|May|June|July|August|September|October|November|December|Sept?\.?|Oct\.?)\s+\d{1,4}[^.\n]{0,80})') AS m
		FROM doc_pages WHERE document_id % 7 = 0 AND idx % 5 = 0) x WHERE m IS NOT NULL LIMIT 400`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		rows.Scan(&s)
		in.Sentences = append(in.Sentences, s)
	}
	rows.Close()
	// markdown pages (web documents): a window around a link, quoted without its markup
	rows, err = pool.Query(bg, `SELECT p.text FROM doc_pages p JOIN documents d ON d.id = p.document_id
		WHERE d.url IS NOT NULL AND p.text LIKE '%](%' AND length(p.text) < 30000 ORDER BY p.document_id, p.idx LIMIT 150`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p string
		rows.Scan(&p)
		i := strings.Index(p, "](")
		r := []rune(p)
		ri := runeIndex(p, i)
		seg := string(r[max(0, ri-50):min(len(r), ri+60)])
		v, _ := MarkdownView(seg, false)
		in.Quotes = append(in.Quotes, struct {
			Page  string `json:"page"`
			Quote string `json:"quote"`
		}{p, v})
	}
	rows.Close()
	// dates written the ways web pages write them
	for _, s := range []string{"Published September 10, 2024.", "On 3/4/2021 the board met.", "It happened on 12 Oct. 1957.",
		"Released 2026-09-17 by the agency.", "Seen on the 4th of July, 1947 near Roswell.", "Sep. 3, 2026", "1 January 1970"} {
		in.Sentences = append(in.Sentences, s)
	}
	b, _ := json.Marshal(in)
	os.MkdirAll("/tmp/claude-1000/sourcecheck", 0o755)
	var py struct {
		Passages  [][]any    `json:"passages"`
		Dates     [][][]any  `json:"dates"`
		Figures   [][][]any  `json:"figures"`
		Names     [][]string `json:"names"`
		Values    [][][]any  `json:"values"`
		Published []*string  `json:"published"`
		Folds     []string   `json:"folds"`
		Terms     [][]string `json:"terms"`
	}
	if err := json.Unmarshal([]byte(runPyPlain(t, pyAgree, b)), &py); err != nil {
		t.Fatal(err)
	}
	report := func(what string, agree, total int, examples []string) {
		t.Logf("%s: %d of %d agree (%.1f%%)", what, agree, total, 100*float64(agree)/float64(max(1, total)))
		for i, e := range examples {
			if i < 6 {
				t.Logf("   %s", e)
			}
		}
	}
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	// passages
	agree, ex := 0, []string(nil)
	tiers := map[string]int{}
	for i, q := range in.Quotes {
		p := FindPassage(q.Page, q.Quote, nil)
		var g any
		if p != nil {
			g = []any{p.Start, p.End, p.Match}
			tiers[p.Match]++
		}
		if js(g) == js(py.Passages[i]) {
			agree++
		} else {
			ex = append(ex, fmt.Sprintf("quote %q: py %s go %s", head(q.Quote, 60), js(py.Passages[i]), js(g)))
		}
	}
	report(fmt.Sprintf("find_passage (tiers found in Go: %v)", tiers), agree, len(in.Quotes), ex)
	// dates
	agree, ex = 0, nil
	nd, ndAgree := 0, 0
	for i, s := range in.Sentences {
		var g [][]any
		for _, d := range DatesIn(s) {
			var iso any
			if d.Date != nil {
				iso = d.Date.Format(time.DateOnly)
			}
			g = append(g, []any{d.Raw, iso, d.HasDay})
		}
		if g == nil {
			g = [][]any{}
		}
		gp := py.Dates[i]
		if gp == nil {
			gp = [][]any{}
		}
		nd += len(gp)
		if js(g) == js(gp) {
			agree++
			ndAgree += len(gp)
		} else {
			ex = append(ex, fmt.Sprintf("%q: py %s go %s", head(s, 80), js(gp), js(g)))
		}
	}
	report(fmt.Sprintf("dates_in (%d dates in Python's answers, %d in agreeing sentences)", nd, ndAgree), agree, len(in.Sentences), ex)
	// figures, names, values, terms
	type cmp struct {
		name string
		go_  func(s string) any
		py   func(i int) any
	}
	for _, c := range []cmp{
		{"figures_in", func(s string) any {
			out := [][]any{}
			for _, f := range FiguresIn(s) {
				var v any = f.Value
				if strings.HasPrefix(f.Kind, "range_") {
					v = []any{f.Lo, f.Hi}
				}
				out = append(out, []any{f.Raw, v, f.Kind})
			}
			return out
		}, func(i int) any { return orEmptyList(py.Figures[i]) }},
		{"names_in", func(s string) any { return orEmptyStrs(NamesIn(s)) }, func(i int) any { return orEmptyStrs(py.Names[i]) }},
		{"values_in", func(s string) any {
			out := [][]any{}
			for v := range ValuesIn(s) {
				out = append(out, []any{v.V, v.Kind})
			}
			sortPairs(out)
			return out
		}, func(i int) any { l := orEmptyList(py.Values[i]); sortPairs(l); return l }},
		{"content_terms_missing", func(s string) any { return orEmptyStrs(ContentTermsMissing(s, Fold(head(s, runeLen(s)/2)))) },
			func(i int) any { return orEmptyStrs(py.Terms[i]) }},
	} {
		agree, ex = 0, nil
		for i, s := range in.Sentences {
			g, p := js(c.go_(s)), js(c.py(i))
			if g == p {
				agree++
			} else {
				ex = append(ex, fmt.Sprintf("%q: py %s go %s", head(s, 80), p, g))
			}
		}
		report(c.name, agree, len(in.Sentences), ex)
	}
	// published dates
	agree, ex = 0, nil
	for i, s := range in.Published {
		var g *string
		if d := PublishedDate(s); d != nil {
			x := d.Format(time.DateOnly)
			g = &x
		}
		if js(g) == js(py.Published[i]) {
			agree++
		} else {
			ex = append(ex, fmt.Sprintf("%q: py %s go %s", s, js(py.Published[i]), js(g)))
		}
	}
	report("published_date", agree, len(in.Published), ex)
	agree, ex = 0, nil
	for i, s := range in.Folds {
		if Fold(s) == py.Folds[i] {
			agree++
		} else {
			ex = append(ex, fmt.Sprintf("%q", head(s, 60)))
		}
	}
	report("fold", agree, len(in.Folds), ex)
}

func orEmptyList(x [][]any) [][]any {
	if x == nil {
		return [][]any{}
	}
	return x
}

func orEmptyStrs(x []string) []string {
	if x == nil {
		return []string{}
	}
	return x
}

func sortPairs(l [][]any) {
	key := func(p []any) string { return fmt.Sprintf("%s|%020.6f", p[1], p[0]) }
	for i := 1; i < len(l); i++ {
		for j := i; j > 0 && key(l[j]) < key(l[j-1]); j-- {
			l[j], l[j-1] = l[j-1], l[j]
		}
	}
}

// runPyPlain runs a Python snippet that needs no database (dotenv blocked all the same).
func runPyPlain(t *testing.T, code string, stdin []byte) string {
	t.Helper()
	return runPy(t, "postgresql://none@127.0.0.1:1/dixie_gotest_none", code, stdin)
}
