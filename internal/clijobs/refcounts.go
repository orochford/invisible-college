package clijobs

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// dixie refcounts (dixie/refcounts.py): load the official and survey report totals from
// data/reference_counts.json (in git, every figure cited, built into the program) into reference_counts; --list
// only shows them. SeedRefcounts loads them by itself when an area with the sky module starts.

//go:embed data/reference_counts.json
var refcountsData []byte

// refcountsSource names the list in the job's log line.
const refcountsSource = "the built-in list (internal/clijobs/data/reference_counts.json)"

func init() {
	register(&Command{Name: "refcounts", Opts: []Opt{Bool("--list")}, Run: runRefcounts})
}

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

// readRefcounts is refcounts.read: the built-in list, checked.
func readRefcounts() (refFile, error) {
	var f refFile
	d := json.NewDecoder(strings.NewReader(string(refcountsData)))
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

func loadRefcounts(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	f, err := readRefcounts()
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
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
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
	if !a.Bool("list") {
		n, err := loadRefcounts(ctx, env.Pool)
		if err != nil {
			return nil, err
		}
		if err := markRefcounts(ctx, env.Pool); err != nil {
			return nil, err
		}
		env.Sayf("%d reference figure(s) loaded from %s", n, refcountsSource)
	}
	rows, err := listRefcounts(ctx, env)
	if err != nil {
		return nil, err
	}
	f, err := readRefcounts()
	if err != nil {
		return nil, err
	}
	env.Say(describeRefcounts(rows, f.NotIncluded))
	return rows, nil
}

const refcountsKey = "refcounts_loaded_sha"

func refcountsSHA() string {
	h := sha256.Sum256(refcountsData)
	return hex.EncodeToString(h[:])
}

func markRefcounts(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, refcountsKey, refcountsSHA())
	return err
}

// SeedRefcounts loads the built-in figures when this area has not loaded this version of them yet (a new install,
// or an update that changed the list), so the Trends timeline has them without anyone running the job. It returns
// how many figures it loaded (0 = already current).
func SeedRefcounts(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var done string
	err := pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", refcountsKey).Scan(&done)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if done == refcountsSHA() {
		return 0, nil
	}
	n, err := loadRefcounts(ctx, pool)
	if err != nil {
		return 0, err
	}
	return n, markRefcounts(ctx, pool)
}
