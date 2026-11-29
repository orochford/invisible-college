package sourcecheck

// tests/sourcecheck/test_store_sql.py on a throwaway database, and the Python harness the parity tests use.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func newPool(t *testing.T, migrate bool) (string, *pgxpool.Pool) {
	t.Helper()
	dsn := testdb.New(t)
	p, err := pgxpool.New(bg, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if migrate {
		c, err := p.Acquire(bg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Apply(bg, c.Conn(), migrations.FS, config.Load().EmbeddingDim, ""); err != nil {
			t.Fatal(err)
		}
		c.Release()
	}
	return dsn, p
}

func TestRowsCannotBeChangedOrDeleted(t *testing.T) {
	_, pool := newPool(t, false)
	if err := EnsureSchema(bg, pool); err != nil {
		t.Fatal(err)
	}
	h := makeHost(t)
	h.SetStore(NewSQLStore(pool))
	res := run(t, h, doc([]Citation{{Ref: "A1", URL: articleURL, ClaimText: "Oviva raised 60 million euros.",
		Quote: q("it had raised 60 million euros to extend")}}, ""))
	rid := *res.RunID
	for _, stmt := range []string{"UPDATE source_check_runs SET verdict='pass' WHERE id=$1", "DELETE FROM source_checks WHERE run_id=$1",
		"DELETE FROM page_captures WHERE $1 > 0", "UPDATE page_captures SET quality='usable' WHERE $1 > 0"} {
		_, err := pool.Exec(bg, stmt, rid)
		if err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	b, err := h.Store().RunBundle(bg, rid)
	if err != nil {
		t.Fatal(err)
	}
	if b.Get("run").(*Obj).Get("verdict") != "pass" || objStr(b.Get("checks").([]any)[0].(*Obj), "verdict") != "verified" ||
		len(b.Get("captures").([]any)) == 0 {
		t.Fatal(PyJSON(b))
	}
	// the second run reuses the capture and the check through SQL
	res2 := run(t, h, doc([]Citation{{Ref: "A1", URL: articleURL, ClaimText: "Oviva raised 60 million euros.",
		Quote: q("it had raised 60 million euros to extend")}}, ""))
	if !strings.HasPrefix(res2.Citations[0].Why, "Reused") || !res2.Pages[0].FromCache {
		t.Fatal(res2.Citations[0].Why)
	}
	// the reused findings are written back byte for byte
	var a, b2 string
	pool.QueryRow(bg, "SELECT findings::text FROM source_checks WHERE run_id=$1", rid).Scan(&a)
	pool.QueryRow(bg, "SELECT findings::text FROM source_checks WHERE run_id=$1", *res2.RunID).Scan(&b2)
	if a != b2 || a == "" {
		t.Fatalf("findings differ:\n%s\n%s", a, b2)
	}
	// EnsureSchema twice (another process) is harmless
	schemaMu.Lock()
	delete(schemaReady, pool)
	schemaMu.Unlock()
	if err := EnsureSchema(bg, pool); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------- Python harness

func repoDir() string { return config.FindRepo() }

// pyGuard is the clijobs harness guard: the checkout's .env is not loaded (dixie/config.py loads it with
// override=True, which would point Python at the real database), and the script refuses to run unless it sees a
// dixie_gotest_ database.
const pyGuard = `
import os, sys, json, asyncio, dotenv
dotenv.load_dotenv = lambda *a, **k: False
from dixie.config import settings
if settings.database_url != os.environ["DATABASE_URL"] or not settings.database_url.split("/")[-1].startswith("dixie_gotest_"):
    sys.exit("refusing to run: database is " + settings.database_url)
`

// runPy runs a Python script with the guard against the test database; stdout. stdin carries input.
func runPy(t *testing.T, dsn, code string, stdin []byte) string {
	t.Helper()
	py := filepath.Join(repoDir(), ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv: Python side not run")
	}
	ctx, cancel := context.WithTimeout(bg, 10*time.Minute)
	defer cancel()
	args := []string{"--user", "--scope", "-q", "-p", "MemoryMax=1500M", py, "-c", pyGuard + code}
	cmd := exec.CommandContext(ctx, "systemd-run", args...)
	if _, err := exec.LookPath("systemd-run"); err != nil {
		cmd = exec.CommandContext(ctx, py, "-c", pyGuard+code)
	}
	cmd.Dir = repoDir()
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "DATABASE_URL=") || strings.HasPrefix(kv, "DIXIE_PROFILE=") || strings.HasPrefix(kv, "DIXIE_WORKSPACE=") ||
			strings.HasPrefix(kv, "DIXIE_SOURCECHECK_BRIGHTDATA=") || strings.HasPrefix(kv, "JEV_API_BASE=") {
			continue
		}
		env = append(env, kv)
	}
	ws := t.TempDir()
	cmd.Env = append(env, "DATABASE_URL="+dsn, "DIXIE_WORKSPACE="+ws, "PYTHONDONTWRITEBYTECODE=1", "TZ="+os.Getenv("TZ"))
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s\n%s", err, out.String(), errb.String())
	}
	return out.String()
}
