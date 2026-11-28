package clijobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// dixie refcounts (dixie/refcounts.py): load the official and survey report totals from
// dixie/data/reference_counts.json (in git, every figure cited) into reference_counts; --list only shows them.

func init() {
	register(&Command{Name: "refcounts", Opts: []Opt{Bool("--list")}, Run: runRefcounts})
}

func refcountsPath(repo string) string { return filepath.Join(repo, "dixie", "data", "reference_counts.json") }

type refFile struct {
	Counts      []map[string]any `json:"counts"`
	NotIncluded []map[string]any `json:"not_included"`
}

func pyTruthyMissing(v any) bool { // c.get(k) in (None, "")
	return v == nil || v == ""
}

// pyIntOf is int(v) for a JSON number or numeric string.
func pyIntOf(v any) (int, error) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n), nil
		}
		return 0, valueError("invalid literal for int() with base 10: %s", PyRepr(x.String()))
	case string:
		if n, ok := pyInt(x); ok {
			return n, nil
		}
		return 0, valueError("invalid literal for int() with base 10: %s", PyRepr(x))
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	}
	return 0, &PyError{"TypeError", fmt.Sprintf("int() argument must be a string, a bytes-like object or a real number, not '%T'", v)}
}

func pyStrOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case json.Number:
		return x.String()
	}
	return fmt.Sprint(v)
}

// readRefcounts is refcounts.read: the file, checked.
func readRefcounts(path string) (refFile, error) {
	var f refFile
	b, err := os.ReadFile(path)
	if err != nil {
		return f, &PyError{"FileNotFoundError", fmt.Sprintf("[Errno 2] No such file or directory: %s", PyRepr(path))}
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.UseNumber()
	if err := d.Decode(&f); err != nil {
		return f, &PyError{"JSONDecodeError", err.Error()}
	}
	for i, c := range f.Counts {
		var missing []string
		for _, k := range []string{"source", "year", "count", "kind"} {
			if pyTruthyMissing(c[k]) {
				missing = append(missing, k)
			}
		}
		if len(missing) > 0 {
			return f, valueError("reference count #%d lacks %s", i, strings.Join(missing, ", "))
		}
		if u, _ := c["url"].(string); u == "" && (c["url"] == nil || c["url"] == "" || c["url"] == false) {
			return f, valueError("reference count #%d (%s %s) has no citation url", i, pyStrOf(c["source"]), pyStrOf(c["year"]))
		}
		n, err := pyIntOf(c["count"])
		if err != nil {
			return f, err
		}
		if n < 0 {
			return f, valueError("reference count #%d is negative", i)
		}
	}
	return f, nil
}

type refRow struct {
	Source      string  `json:"source"`
	Year        int     `json:"year"`
	Count       int     `json:"count"`
	Scope       string  `json:"scope"`
	Kind        string  `json:"kind"`
	URL         *string `json:"url"`
	Note        string  `json:"note"`
	RetrievedAt *string `json:"retrieved_at"`
}

func orEmpty(v any) string {
	if v == nil || v == "" || v == false {
		return ""
	}
	return pyStrOf(v)
}

func loadRefcounts(ctx context.Context, env *Env, path string) (int, error) {
	f, err := readRefcounts(path)
	if err != nil {
		return 0, err
	}
	var rows [][]any
	for _, c := range f.Counts {
		year, err := pyIntOf(c["year"])
		if err != nil {
			return 0, err
		}
		count, _ := pyIntOf(c["count"])
		var retrieved any
		if s := orEmpty(c["retrieved_at"]); s != "" {
			t, err := time.Parse("2006-01-02", s)
			if err != nil {
				return 0, valueError("Invalid isoformat string: %s", PyRepr(s))
			}
			retrieved = t
		}
		rows = append(rows, []any{pyStrOf(c["source"]), year, count, orEmpty(c["scope"]), pyStrOf(c["kind"]),
			pyStrOf(c["url"]), orEmpty(c["note"]), retrieved})
	}
	err = pgx.BeginFunc(ctx, env.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM reference_counts"); err != nil {
			return err
		}
		for _, r := range rows {
			if _, err := tx.Exec(ctx, `INSERT INTO reference_counts(source,year,count,scope,kind,url,note,retrieved_at)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, r...); err != nil {
				return err
			}
		}
		return nil
	})
	return len(rows), err
}

func listRefcounts(ctx context.Context, env *Env) ([]refRow, error) {
	rs, err := env.Pool.Query(ctx, `SELECT source, year, count, scope, kind, url, note, retrieved_at::text
		FROM reference_counts ORDER BY source, year, kind`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []refRow{}
	for rs.Next() {
		var r refRow
		if err := rs.Scan(&r.Source, &r.Year, &r.Count, &r.Scope, &r.Kind, &r.URL, &r.Note, &r.RetrievedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// describeRefcounts is refcounts.describe.
func describeRefcounts(rows []refRow, notIncluded []map[string]any) string {
	type key struct{ src, kind, scope string }
	var order []key
	by := map[key][]refRow{}
	for _, r := range rows {
		k := key{r.Source, r.Kind, r.Scope}
		if _, ok := by[k]; !ok {
			order = append(order, k)
		}
		by[k] = append(by[k], r)
	}
	var lines []string
	for _, k := range order {
		rs := by[k]
		yrs := make([]int, len(rs))
		total := 0
		for i, r := range rs {
			yrs[i] = r.Year
			total += r.Count
		}
		sort.Ints(yrs)
		scope := ""
		if k.scope != "" {
			scope = " · " + k.scope
		}
		lines = append(lines, fmt.Sprintf("%s · %s%s: %d figure(s), %d–%d, total %s", k.src, k.kind, scope, len(rs),
			yrs[0], yrs[len(yrs)-1], Commas(total)))
		if len(rs) <= 3 {
			for _, r := range rs {
				lines = append(lines, "    "+strconv.Itoa(r.Year)+": "+Commas(r.Count)+" — "+Trunc(r.Note, 160))
			}
		}
	}
	for _, n := range notIncluded {
		lines = append(lines, fmt.Sprintf("not included: %s (%s)", pyStrOf(n["source"]), pyStrOf(n["why"])))
	}
	return strings.Join(lines, "\n")
}

func runRefcounts(ctx context.Context, env *Env, a Args) (any, error) {
	path := refcountsPath(env.Repo)
	if !a.Bool("list") {
		n, err := loadRefcounts(ctx, env, path)
		if err != nil {
			return nil, err
		}
		env.Sayf("%d reference figure(s) loaded from %s", n, path)
	}
	rows, err := listRefcounts(ctx, env)
	if err != nil {
		return nil, err
	}
	f, err := readRefcounts(path)
	if err != nil {
		return nil, err
	}
	env.Say(describeRefcounts(rows, f.NotIncluded))
	return rows, nil
}
