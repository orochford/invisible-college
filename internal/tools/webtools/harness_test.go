package webtools

// Test harness: throwaway databases (internal/testdb), the Go tool run through agent.Execute, and the Python tool
// run through the worker's own entry point (tool_bridge.call_tool) in a guarded subprocess: the checkout's .env is
// not loaded (dixie/config.py loads it with override=True, which would point Python at the real database) and the
// script refuses to run on anything but a dixie_gotest_ database. Python's httpx requests to the hosts in rewrite
// are sent to the test servers instead.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

type tdb struct {
	DSN     string
	Pool    *pgxpool.Pool
	WS      string
	AgentID int64
}

var allTools = func() []string {
	var out []string
	for n := range specs {
		out = append(out, n)
	}
	return out
}()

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
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, config.Load().EmbeddingDim, ""); err != nil {
		c.Release()
		t.Fatal(err)
	}
	c.Release()
	ws := filepath.Join(t.TempDir(), "ws")
	os.MkdirAll(ws, 0o755)
	ws, _ = filepath.EvalSymlinks(ws)
	d := &tdb{DSN: dsn, Pool: p, WS: ws}
	if err := p.QueryRow(ctx, "INSERT INTO agents(name, model, system_prompt, temperature, use_rag, tools) "+
		"VALUES('tester', NULL, 'You test.', 0.5, false, $1) RETURNING id", allTools).Scan(&d.AgentID); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *tdb) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := d.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (d *tdb) env() *agent.NativeEnv {
	return &agent.NativeEnv{DB: d.Pool, Workspace: d.WS, Profile: "flatline", Repo: config.FindRepo(), Extra: map[string]any{}}
}

// tcall is one tool call for both sides.
type tcall struct {
	Name     string `json:"name"`
	Args     string `json:"args"` // JSON object
	Approved bool   `json:"approved"`
}

type result struct {
	OK     bool   `json:"ok"`
	Output string `json:"output"`
}

// goRun runs the calls through the Go registry (natives only) and agent.Execute, as the chat loop does.
func goRun(t *testing.T, env *agent.NativeEnv, agentID int64, calls []tcall) []result {
	t.Helper()
	reg := agent.NewRegistry()
	for _, s := range specs {
		reg.Register(s, agent.ExecFunc(func(ctx context.Context, c agent.Call) (agent.Output, error) {
			return agent.Output{OK: false, Output: "bridged"}, nil
		}))
	}
	reg.UseNatives(context.Background(), env)
	var out []result
	for _, c := range calls {
		approved := c.Approved
		ex := agent.Executing{Registry: reg, Overrides: agent.Overrides{}, DB: env.DB,
			Approve: func(context.Context, agent.Agent, string, map[string]any) bool { return approved }}
		ag := agent.Agent{ID: agentID, Name: "tester", Tools: allTools}
		ok, o, _ := agent.Execute(context.Background(), ex, ag, c.Name, c.Args)
		out = append(out, result{ok, o})
	}
	return out
}

const pyGuard = `
import os, sys, json, asyncio, dotenv
dotenv.load_dotenv = lambda *a, **k: False
from dixie.config import settings
if settings.database_url != os.environ["DATABASE_URL"] or not settings.database_url.split("/")[-1].startswith("dixie_gotest_"):
    sys.exit("refusing to run: database is " + settings.database_url)
`

const pyCallTools = `
import httpx
_rw = json.loads(os.environ.get("DIXIE_TEST_REWRITE") or "{}") or {}
_send = httpx.AsyncClient.send
async def _rewrite_send(self, request, *a, **k):
    u = str(request.url)
    for src, dst in _rw.items():
        if u.startswith(src):
            request.url = httpx.URL(dst + u[len(src):])
    return await _send(self, request, *a, **k)
httpx.AsyncClient.send = _rewrite_send
for _k, _v in json.loads(os.environ.get("DIXIE_TEST_PATCH") or "{}").items():
    _mod, _name = _k.rsplit(".", 1)
    setattr(__import__(_mod, fromlist=["x"]), _name, _v)
exec(os.environ.get("DIXIE_TEST_PRELUDE") or "")
from pathlib import Path
from dixie.db import Database
from dixie.repo import Repo
from dixie import tool_bridge
async def main():
    db = Database(os.environ["DATABASE_URL"])
    await db.connect()
    repo = Repo(db)
    from dixie import usage
    await usage.attach(repo)
    out = []
    for c in json.load(sys.stdin):
        body = {"agent_id": int(os.environ["TEST_AGENT_ID"]), "name": c["name"], "args": json.loads(c["args"]),
                "approved": c["approved"]}
        r = await tool_bridge.call_tool(repo, None, Path(os.environ["DIXIE_WORKSPACE"]), body)
        out.append({"ok": r["ok"], "output": r["output"]})
    await db.close()
    print("\n@@RESULT@@" + json.dumps(out))
asyncio.run(main())
`

// pyRun runs the calls through Python's tool_bridge.call_tool on the same database (under the memory cap).
func pyRun(t *testing.T, d *tdb, calls []tcall, rewrite map[string]string, extraEnv ...string) []result {
	t.Helper()
	py := filepath.Join(config.FindRepo(), ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv: Python side not run")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	args := []string{"--user", "--scope", "-q", "-p", "MemoryMax=1500M", py, "-c", pyGuard + pyCallTools}
	cmd := exec.CommandContext(ctx, "systemd-run", args...)
	if _, err := exec.LookPath("systemd-run"); err != nil {
		cmd = exec.CommandContext(ctx, py, "-c", pyGuard+pyCallTools)
	}
	cmd.Dir = config.FindRepo()
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "DATABASE_URL=") || strings.HasPrefix(kv, "DIXIE_PROFILE=") || strings.HasPrefix(kv, "DIXIE_WORKSPACE=") ||
			strings.HasPrefix(kv, "DIXIE_FEATURES=") {
			continue
		}
		env = append(env, kv)
	}
	rw, _ := json.Marshal(rewrite)
	cmd.Env = append(append(env, "DATABASE_URL="+d.DSN, "DIXIE_WORKSPACE="+d.WS, "PYTHONDONTWRITEBYTECODE=1",
		"DIXIE_FEATURES=sightings,uap-stats,sky,texts,creatures", "DIXIE_TEST_REWRITE="+string(rw),
		"TEST_AGENT_ID="+itoa(d.AgentID)), extraEnv...)
	in, _ := json.Marshal(calls)
	cmd.Stdin = bytes.NewReader(in)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s\n%s", err, out.String(), errb.String())
	}
	s := out.String()
	i := strings.LastIndex(s, "\n@@RESULT@@")
	if i < 0 {
		t.Fatalf("python printed no result:\n%s\n%s", s, errb.String())
	}
	var res []result
	if err := json.Unmarshal([]byte(strings.TrimSpace(s[i+len("\n@@RESULT@@"):])), &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func itoa(n int64) string { return strings.TrimSpace(strings.Replace(jsonNum(n), "\n", "", -1)) }

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }

// same compares both sides call by call.
func same(t *testing.T, calls []tcall, py, gol []result) {
	t.Helper()
	for i, c := range calls {
		if py[i] != gol[i] {
			t.Errorf("%s %s:\n py: %v %q\n go: %v %q", c.Name, c.Args, py[i].OK, py[i].Output, gol[i].OK, gol[i].Output)
		}
	}
}

func replaceAll(s, old, new string) string { return strings.ReplaceAll(s, old, new) }
