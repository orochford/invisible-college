package clijobs

// Parity harness: the same command run by the Python CLI (`.venv/bin/python -m dixie CMD` as a subprocess) and
// by Go, on throwaway databases (internal/testdb), and the resulting rows and printed lines compared. Skipped
// when the test Postgres or the venv is missing.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

type tdb struct {
	DSN  string
	Pool *pgxpool.Pool
	WS   string
}

// newDB is a migrated throwaway database (with the embedding dimension the Python side expects) and a workspace.
func newDB(t *testing.T) *tdb {
	t.Helper()
	ctx := context.Background()
	dsn := testdb.New(t)
	p, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	c, err := p.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, config.Load().EmbeddingDim, ""); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(t.TempDir(), "ws")
	os.MkdirAll(ws, 0o755)
	return &tdb{DSN: dsn, Pool: p, WS: ws}
}

func (d *tdb) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := d.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func repoDir() string { return config.FindRepo() }

func venvPython(t *testing.T) string {
	t.Helper()
	py := filepath.Join(repoDir(), ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv: Python side not run")
	}
	return py
}

// pyGuard stops the Python side from reading the checkout's .env (dixie/config.py loads it with override=True,
// which would point it at the real database) and refuses to run unless it sees the test database and workspace.
const pyGuard = `
import os, sys, runpy, dotenv
dotenv.load_dotenv = lambda *a, **k: False
from dixie.config import settings
if settings.database_url != os.environ["DATABASE_URL"] or not settings.database_url.split("/")[-1].startswith("dixie_gotest_"):
    sys.exit("refusing to run: database is " + settings.database_url)
if str(settings.workspace_path) != os.path.realpath(os.environ["DIXIE_WORKSPACE"]):
    sys.exit("refusing to run: workspace is " + str(settings.workspace_path))
`

func pyCmd(ctx context.Context, t *testing.T, d *tdb, code string) *exec.Cmd {
	py := venvPython(t)
	cmd := exec.CommandContext(ctx, py, "-c", pyGuard+code)
	cmd.Dir = repoDir()
	env := []string{}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "DIXIE_PROFILE=") || strings.HasPrefix(kv, "DATABASE_URL=") || strings.HasPrefix(kv, "DIXIE_FEATURES=") ||
			strings.HasPrefix(kv, "DIXIE_WORKSPACE=") {
			continue
		}
		env = append(env, kv)
	}
	// the stock profile with every module, so no command is refused as outside its research area
	cmd.Env = append(env, "DATABASE_URL="+d.DSN, "DIXIE_WORKSPACE="+d.WS, "PYTHONDONTWRITEBYTECODE=1",
		"DIXIE_FEATURES=sightings,uap-stats,sky,texts,creatures")
	return cmd
}

// runPython runs `python -m dixie argv...` against the test database and workspace; it returns stdout.
func runPython(t *testing.T, d *tdb, argv ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	js, _ := json.Marshal(argv)
	cmd := pyCmd(ctx, t, d, fmt.Sprintf("sys.argv = ['dixie'] + %s\nrunpy.run_module('dixie', run_name='__main__')\n", js))
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python %v: %v\n%s\n%s", argv, err, out.String(), errb.String())
	}
	return out.String()
}

// runGo runs the Go port; it returns the printed lines (joined like Python's print) and the job result.
func runGo(t *testing.T, d *tdb, argv ...string) (string, map[string]any) {
	t.Helper()
	var lines []string
	env := &Env{Pool: d.Pool, Workspace: d.WS, Repo: repoDir(), DSN: d.DSN, say: func(m string) { lines = append(lines, m) }}
	res, err := Run(context.Background(), env, argv)
	if err != nil {
		t.Fatalf("go %v: %v", argv, err)
	}
	out := ""
	for _, l := range lines {
		out += l + "\n"
	}
	return out, res
}

// rows reads a query as JSON-ish maps (via to_jsonb, so types compare by value).
func rows(t *testing.T, d *tdb, sql string) []map[string]any {
	t.Helper()
	rs, err := d.Pool.Query(context.Background(), "SELECT to_jsonb(x)::text FROM ("+sql+") x")
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	defer rs.Close()
	var out []map[string]any
	for rs.Next() {
		var s string
		rs.Scan(&s)
		var m map[string]any
		json.Unmarshal([]byte(s), &m)
		out = append(out, m)
	}
	return out
}

func sameLines(t *testing.T, what, py, gol string) {
	t.Helper()
	if py != gol {
		pl, gl := strings.Split(py, "\n"), strings.Split(gol, "\n")
		for i := 0; i < len(pl) || i < len(gl); i++ {
			var a, b string
			if i < len(pl) {
				a = pl[i]
			}
			if i < len(gl) {
				b = gl[i]
			}
			if a != b {
				t.Errorf("%s: output differs at line %d:\n py: %q\n go: %q", what, i+1, a, b)
				return
			}
		}
	}
}

// sameRows compares two row sets keyed by key(row), ignoring the columns in skip.
func sameRows(t *testing.T, what string, py, gol []map[string]any, key func(map[string]any) string, skip ...string) {
	t.Helper()
	index := func(rs []map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, r := range rs {
			c := map[string]any{}
			for k, v := range r {
				c[k] = v
			}
			for _, s := range skip {
				delete(c, s)
			}
			out[key(r)] = c
		}
		return out
	}
	a, b := index(py), index(gol)
	if len(py) != len(gol) {
		t.Errorf("%s: %d rows from Python, %d from Go", what, len(py), len(gol))
	}
	bad := 0
	keys := make([]string, 0, len(a))
	for k := range a {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		g, ok := b[k]
		if !ok {
			t.Errorf("%s: row %s only from Python: %v", what, k, a[k])
		} else if !reflect.DeepEqual(a[k], g) {
			t.Errorf("%s: row %s differs:\n py: %v\n go: %v", what, k, a[k], g)
		} else {
			continue
		}
		if bad++; bad > 10 {
			t.Fatalf("%s: too many differences", what)
		}
	}
	for k, g := range b {
		if _, ok := a[k]; !ok {
			t.Errorf("%s: row %s only from Go: %v", what, k, g)
		}
	}
}

// pyResult runs the Python command through the job runner's run_cli and returns the stored result, for
// comparing result JSON shapes.
func pyJobResult(t *testing.T, d *tdb, argv ...string) map[string]any {
	t.Helper()
	js, _ := json.Marshal(map[string]any{"argv": argv})
	var id int64
	if err := d.Pool.QueryRow(context.Background(), `INSERT INTO jobs(kind, args, max_attempts) VALUES('cli', $1, 1) RETURNING id`, js).Scan(&id); err != nil {
		t.Fatal(err)
	}
	script := `
import asyncio
from dixie import jobs_runner
from dixie.cli import _env
async def main():
    db, repo, rag, ws = await _env(None)
    try:
        await jobs_runner.run_one(repo, rag, ws, "py-test", ["cli"])
    finally:
        await db.close()
asyncio.run(main())
`
	cmd := pyCmd(context.Background(), t, d, script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("python job: %v\n%s", err, out)
	}
	var status string
	var res []byte
	var errText *string
	d.Pool.QueryRow(context.Background(), "SELECT status, result, error FROM jobs WHERE id=$1", id).Scan(&status, &res, &errText)
	if status != "done" {
		t.Fatalf("python job %s: %v", status, strp(errText))
	}
	var m map[string]any
	json.Unmarshal(res, &m)
	return m
}

// goJobResult stores the Go result as a job result would be stored (through jsonb) and reads it back.
func goJobResult(t *testing.T, d *tdb, res map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(res)
	var s string
	if err := d.Pool.QueryRow(context.Background(), "SELECT $1::jsonb::text", b).Scan(&s); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal([]byte(s), &m)
	return m
}

// sourceDB opens the real database read-only for copying a realistic sample, when DIXIE_PARITY_SOURCE names a
// profile database's DSN; otherwise the test uses its own seed.
func sourceDB(t *testing.T) *pgx.Conn {
	t.Helper()
	dsn := os.Getenv("DIXIE_PARITY_SOURCE")
	if dsn == "" {
		return nil
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	c, err := pgx.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}
