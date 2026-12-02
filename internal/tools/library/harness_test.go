package library

// Test harness: throwaway databases (internal/testdb), a fake worker for embeddings and reranking, the Python
// tool run through the worker's bridge code (tool_bridge.call_tool) in a guarded subprocess, and the Go tool run
// through the registry as the chat runs it.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/llm"
	"dixie/internal/rag"
	"dixie/internal/testdb"
	"dixie/migrations"
)

const testEmbedModel = "fastembed/test-model"

type tdb struct {
	DSN     string
	Pool    *pgxpool.Pool
	WS      string
	Worker  *httptest.Server
	AgentID int64
}

func fakeVector(text string) []float32 {
	h := sha256.Sum256([]byte(text))
	v := make([]float32, 1024)
	var norm float64
	for i := range v {
		x := binary.LittleEndian.Uint32(append(h[(i*4)%32:], h[:4]...)[:4]) ^ uint32(i*2654435761)
		v[i] = float32(int32(x%2001)-1000) / 1000
		norm += float64(v[i]) * float64(v[i])
	}
	for i := range v {
		v[i] = float32(math.Round(float64(v[i])/math.Sqrt(norm)*1e4) / 1e4)
	}
	return v
}

// fakeRerank: the share of the query's words found in the passage, rounded (deterministic on both sides).
func fakeRerank(query, passage string) float64 {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return 0
	}
	p := strings.ToLower(passage)
	n := 0
	for _, w := range words {
		if strings.Contains(p, w) {
			n++
		}
	}
	return math.Round(float64(n)/float64(len(words))*1000) / 1000
}

func newWorker(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/embed":
			var body struct {
				Model string   `json:"model"`
				Texts []string `json:"texts"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			vs := make([][]float32, len(body.Texts))
			for i, s := range body.Texts {
				vs[i] = fakeVector(s)
			}
			json.NewEncoder(w).Encode(map[string]any{"model": body.Model, "dim": 1024, "vectors": vs})
		case "/rerank":
			var body struct {
				Query    string   `json:"query"`
				Passages []string `json:"passages"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			sc := make([]float64, len(body.Passages))
			for i, p := range body.Passages {
				sc[i] = fakeRerank(body.Query, p)
			}
			json.NewEncoder(w).Encode(map[string]any{"scores": sc})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newDB is a migrated throwaway database, a workspace, a fake worker and an agent to run tools as.
func newDB(t *testing.T) *tdb {
	t.Helper()
	ctx := context.Background()
	dim := config.Load().EmbeddingDim // loads the checkout's .env into the environment: undo what matters here
	for _, k := range []string{"DIXIE_RERANK_MODEL", "DIXIE_RAG_TOP_K", "DIXIE_RAG_CANDIDATES", "DIXIE_RAG_HYBRID",
		"DIXIE_CHUNK_SIZE", "DIXIE_CHUNK_OVERLAP", "DIXIE_WORKER_URL", "DIXIE_WORKER_TOKEN", "HF_TOKEN"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("DIXIE_EMBEDDING_MODEL", testEmbedModel)
	rag.ForgetConfig()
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
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, dim, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	ws := filepath.Join(t.TempDir(), "ws")
	os.MkdirAll(ws, 0o755)
	d := &tdb{DSN: dsn, Pool: p, WS: ws, Worker: newWorker(t)}
	if err := p.QueryRow(ctx, "INSERT INTO agents(name, model, system_prompt, temperature, use_rag, tools) "+
		"VALUES('tester', NULL, 'Test agent.', 0.5, false, '{}') RETURNING id").Scan(&d.AgentID); err != nil {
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

func (d *tdb) id(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := d.Pool.QueryRow(context.Background(), sql, args...).Scan(&id); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return id
}

// tcall is one tool call for both sides.
type tcall struct {
	Name  string          `json:"name"`
	Args  json.RawMessage `json:"args"`
	Scope []int64         `json:"library_scope,omitempty"`
}

type tout struct {
	OK     bool   `json:"ok"`
	Output string `json:"output"`
}

func call(name, args string, scope ...int64) tcall {
	if args == "" {
		args = "{}"
	}
	return tcall{Name: name, Args: json.RawMessage(args), Scope: scope}
}

func repoDir() string { return config.FindRepo() }

// pyGuard stops Python from reading the checkout's .env (dixie/config.py loads it with override=True, which would
// point it at the real database) and refuses to run unless it sees the test database and workspace.
const pyGuard = `
import os, sys, json, asyncio, dotenv
dotenv.load_dotenv = lambda *a, **k: False
from dixie.config import settings
if settings.database_url != os.environ["DATABASE_URL"] or not settings.database_url.split("/")[-1].startswith("dixie_gotest_"):
    sys.exit("refusing to run: database is " + settings.database_url)
if str(settings.workspace_path) != os.path.realpath(os.environ["DIXIE_WORKSPACE"]):
    sys.exit("refusing to run: workspace is " + str(settings.workspace_path))
if settings.dixie_embedding_model != "` + testEmbedModel + `":
    sys.exit("refusing to run: embedding model is " + settings.dixie_embedding_model)
`

// pyTools runs each call through tool_bridge.call_tool (what the worker's POST /tools/call does), one fresh RAG
// per call as the worker makes. pre is Python run first (e.g. fakes).
func pyTools(t *testing.T, d *tdb, calls []tcall, pre string) []tout {
	t.Helper()
	py := filepath.Join(repoDir(), ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv: Python side not run")
	}
	in, _ := json.Marshal(calls)
	f := filepath.Join(t.TempDir(), "calls.json")
	os.WriteFile(f, in, 0o644)
	code := pyGuard + pre + fmt.Sprintf(`
from dixie import tool_bridge
from dixie.worker_api import ToolEnv
async def main():
    env = ToolEnv(None, os.environ["DATABASE_URL"], settings.workspace_path)
    repo = await env.open()
    out = []
    for c in json.load(open(%q)):
        body = {"agent_id": %d, "name": c["name"], "args": c["args"], "approved": True, "tools": [c["name"]],
                "library_scope": c.get("library_scope")}
        r = await tool_bridge.call_tool(repo, env.rag(), env.workspace, body, env.load_profile())
        out.append({"ok": r["ok"], "output": r["output"]})
    await env.close()
    print("@@OUT@@" + json.dumps(out))
asyncio.run(main())
`, f, d.AgentID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemd-run", "--user", "--scope", "-q", "-p", "MemoryMax=1500M", py, "-I", "-c", code)
	if _, err := exec.LookPath("systemd-run"); err != nil {
		cmd = exec.CommandContext(ctx, py, "-I", "-c", code)
	}
	cmd.Dir = repoDir()
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "DIXIE_PROFILE", "DATABASE_URL", "DIXIE_FEATURES", "DIXIE_WORKSPACE", "DIXIE_WORKER_URL",
			"DIXIE_EMBEDDING_MODEL", "DIXIE_RERANK_MODEL", "DIXIE_WORKER_TOKEN", "HF_TOKEN":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "DATABASE_URL="+d.DSN, "DIXIE_WORKSPACE="+d.WS, "PYTHONDONTWRITEBYTECODE=1",
		"DIXIE_FEATURES=sightings,uap-stats,sky,texts,creatures", "DIXIE_WORKER_URL="+d.Worker.URL,
		"DIXIE_EMBEDDING_MODEL="+testEmbedModel, "PYTHONPATH="+repoDir())
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s\n%s", err, out.String(), errb.String())
	}
	_, js, ok := strings.Cut(out.String(), "@@OUT@@")
	if !ok {
		t.Fatalf("python printed no result:\n%s\n%s", out.String(), errb.String())
	}
	var res []tout
	if err := json.Unmarshal([]byte(strings.TrimSpace(js)), &res); err != nil {
		t.Fatalf("python result: %v\n%s", err, js)
	}
	return res
}

// goEnv is the research area the Go tools run in for a test.
func goEnv(d *tdb) *agent.NativeEnv {
	return &agent.NativeEnv{DB: d.Pool, Workspace: d.WS, Profile: "flatline", Repo: repoDir(),
		Models: &rag.Worker{URL: d.Worker.URL, Recorder: llm.PGRecorder{DB: d.Pool}}, Worker: d.Worker.URL}
}

// goTools runs each call through agent.Execute on a registry of this package's Go tools.
func goTools(t *testing.T, d *tdb, calls []tcall) []tout {
	t.Helper()
	return goToolsEnv(t, d, goEnv(d), calls)
}

func goToolsEnv(t *testing.T, d *tdb, env *agent.NativeEnv, calls []tcall) []tout {
	t.Helper()
	reg := agent.NewRegistry()
	for _, n := range Ported() {
		reg.Register(Specs[n], agent.ExecFunc(func(context.Context, agent.Call) (agent.Output, error) {
			return agent.Output{}, fmt.Errorf("bridged")
		}))
	}
	env.Registry = reg
	reg.UseNatives(context.Background(), env)
	var out []tout
	for _, c := range calls {
		a := agent.Agent{ID: d.AgentID, Name: "tester", Tools: []string{c.Name}}
		ex := agent.Executing{Registry: reg, Overrides: agent.Overrides{},
			Approve: func(context.Context, agent.Agent, string, map[string]any) bool { return true },
			Turn:    agent.TurnContext{Kind: "chat", Collections: c.Scope}}
		ok, o, _ := agent.Execute(context.Background(), ex, a, c.Name, string(c.Args))
		out = append(out, tout{ok, o})
	}
	return out
}

// same compares both sides call by call.
func same(t *testing.T, calls []tcall, py, gol []tout) {
	t.Helper()
	for i := range py { // Go words fetch errors plainly; Python printed httpx's exception text
		py[i].Output = pyHTTP404.ReplaceAllString(py[i].Output, "Nothing found at this address.")
	}
	if len(py) != len(gol) {
		t.Fatalf("%d Python results, %d Go", len(py), len(gol))
	}
	for i, c := range calls {
		if os.Getenv("LIB_DUMP") != "" {
			t.Logf("%s(%s) ok=%v\n%s", c.Name, c.Args, gol[i].OK, gol[i].Output)
		}
		if py[i] != gol[i] {
			t.Errorf("%s(%s):\n py (ok=%v): %q\n go (ok=%v): %q", c.Name, c.Args, py[i].OK, py[i].Output, gol[i].OK, gol[i].Output)
		}
	}
}

// sameRows compares a query's rows (as JSON) on the Python and the Go database.
func sameRows(t *testing.T, sql string, dp, dg *tdb) {
	t.Helper()
	get := func(d *tdb) string {
		var s *string
		if err := d.Pool.QueryRow(context.Background(), "SELECT json_agg(x)::text FROM ("+sql+") x").Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		if s == nil {
			return "null"
		}
		return *s
	}
	if a, b := get(dp), get(dg); a != b {
		t.Errorf("%s:\n py: %s\n go: %s", sql, a, b)
	}
}

// pyHTTP404 is httpx's text for a 404, which the Go app replaces with a plain sentence (internal/fetcherr).
var pyHTTP404 = regexp.MustCompile(`HTTPStatusError: Client error '404 Not Found' for url '[^'\n]*'(?:(?:\n|\\n)For more information check: [^\s"]*)?`)
