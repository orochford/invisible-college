package agent

// Seeding in Go against Python's Repo.seed_defaults on throwaway databases: a fresh database (stock agents), a
// profile with its own agents and aliases (esoteric's profile.toml), a profile joining a database that already
// has its lead agent, and an old database (seed version 10) that gets the versioned upgrades. Agents, aliases,
// settings, collections and documents compared. And agent_defaults against tool_bridge.agent_defaults.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/profile"
	"dixie/internal/testdb"
	"dixie/migrations"
)

const seedPyGuard = `
import os, sys, json, asyncio, dotenv
dotenv.load_dotenv = lambda *a, **k: False
from dixie.config import settings
if settings.database_url != os.environ["DATABASE_URL"] or not settings.database_url.split("/")[-1].startswith("dixie_gotest_"):
    sys.exit("refusing to run: database is " + settings.database_url)
`

func seedPython(t *testing.T, dsn, code string) string {
	t.Helper()
	repo := config.FindRepo()
	py := filepath.Join(repo, ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv")
	}
	cmd := exec.Command(py, "-I", "-c", seedPyGuard+code)
	cmd.Dir = repo
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); k != "DIXIE_PROFILE" && k != "DATABASE_URL" && k != "DIXIE_FEATURES" {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env, "DATABASE_URL="+dsn, "PYTHONPATH="+repo, "PYTHONDONTWRITEBYTECODE=1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s\n%s", err, out.String(), errb.String())
	}
	return out.String()
}

func seedPool(t *testing.T) (*pgxpool.Pool, string) {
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
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	return p, dsn
}

func seedRows(t *testing.T, p *pgxpool.Pool) map[string]string {
	out := map[string]string{}
	for k, q := range map[string]string{
		"agents":      "SELECT name, model, system_prompt, temperature, use_rag, tools FROM agents ORDER BY name",
		"aliases":     "SELECT alias, model, api_base, description, tool_mode FROM model_aliases ORDER BY alias",
		"settings":    "SELECT key, value FROM settings ORDER BY key",
		"collections": "SELECT name, slug, kind, description FROM collections ORDER BY slug",
		"documents":   "SELECT title, tags, c.slug FROM documents d LEFT JOIN collections c ON c.id = d.collection_id ORDER BY title",
	} {
		var s *string
		if err := p.QueryRow(context.Background(), "SELECT json_agg(x)::text FROM ("+q+") x").Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if s != nil {
			out[k] = *s
		}
	}
	return out
}

// seedCase prepares both databases the same way, then seeds each side.
func seedCase(t *testing.T, name, prof string, prep []string) {
	t.Run(name, func(t *testing.T) {
		ctx := context.Background()
		pp, pdsn := seedPool(t)
		gp, _ := seedPool(t)
		for _, p := range []*pgxpool.Pool{pp, gp} {
			for _, q := range prep {
				if _, err := p.Exec(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
		}
		arg := "None"
		if prof != "" {
			arg = "'" + prof + "'"
		}
		seedPython(t, pdsn, fmt.Sprintf(`
from dixie.db import Database
from dixie.repo import Repo
from dixie.profile import load_profile
async def main():
    p = load_profile(%s)
    db = Database(os.environ["DATABASE_URL"])
    await db.connect()
    repo = Repo(db)
    await repo.seed_defaults(p.agents or None, p.aliases or None, p.name, p.default_agent)
    await repo.seed_defaults(p.agents or None, p.aliases or None, p.name, p.default_agent)   # idempotent
    await db.close()
asyncio.run(main())
`, arg))
		pr, err := profile.Load(config.Load(), prof)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if err := SeedDefaults(ctx, gp, pr.Agents, pr.Aliases, pr.Name, pr.DefaultAgent); err != nil {
				t.Fatal(err)
			}
		}
		py, gol := seedRows(t, pp), seedRows(t, gp)
		for k := range py {
			if py[k] != gol[k] {
				t.Errorf("%s:\n py: %s\n go: %s", k, py[k], gol[k])
			}
		}
		if py["agents"] == "" && name != "up to date" {
			t.Error("nothing seeded")
		}
	})
}

func TestSeedDefaultsParity(t *testing.T) {
	seedCase(t, "fresh stock", "", nil)
	seedCase(t, "fresh profile", "esoteric", nil)
	seedCase(t, "profile joins a database with its lead", "esoteric", []string{
		"INSERT INTO agents(name, system_prompt, tools) VALUES ('scribe', 'mine', '{read_document}'), ('dixie', 'x', NULL)"})
	seedCase(t, "profile with a seeded record", "esoteric", []string{
		`INSERT INTO settings(key, value) VALUES ('profile_agents_seeded:esoteric', '["historian", "scribe"]')`})
	seedCase(t, "old database", "", []string{
		"INSERT INTO settings(key, value) VALUES ('seed_version', '10')",
		"INSERT INTO agents(name, system_prompt, tools) VALUES ('dixie', '" + strings.ReplaceAll(Stock.LegacyDixiePrompt, "'", "''") +
			"', '{read_document,list_tags}'), ('researcher', 'r', NULL), ('mine', 'custom', '{web_search}')",
		"INSERT INTO model_aliases(alias, model, description) VALUES ('jev', 'hosted_vllm/autotrust/JEV-9B', 'old'), " +
			"('small', 'huggingface/zai-org/GLM-5.3-Flash', 'old small')",
		`INSERT INTO documents(title, source, tags, meta, kind) VALUES ('In a coll', 's1', '{uap-drop,other}', '{"collection": "UAP drop"}', 'pdf'),
			('A report', 's2', '{}', '{}', 'report'), ('A source', 's3', '{research-x}', '{}', 'web'), ('Loose', 's4', '{}', '{}', 'pdf')`,
	})
	seedCase(t, "up to date", "", []string{"INSERT INTO settings(key, value) VALUES ('seed_version', '99')"})
}

func TestAgentDefaultsMatchPython(t *testing.T) {
	for _, prof := range []string{"", "esoteric", "invisible-college"} {
		arg := "None"
		if prof != "" {
			arg = "'" + prof + "'"
		}
		out := seedPython(t, "postgresql://nobody@127.0.0.1:1/dixie_gotest_none", fmt.Sprintf(`
from dixie import tool_bridge
from dixie.profile import load_profile
print("@@" + json.dumps(tool_bridge.agent_defaults(load_profile(%s))))
`, arg))
		_, js, _ := strings.Cut(out, "@@")
		var want []AgentDefault
		if err := json.Unmarshal([]byte(js), &want); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		p, err := profile.Load(config.Load(), prof)
		if err != nil {
			t.Fatal(err)
		}
		got := AgentDefaults(p.Agents)
		// The Source builder's own tools (source_probe, source_subscribe, …) exist only in Go: they were built after
		// the Python app was retired, so Python still lists the older "sources" group for it.
		for i := range want {
			if want[i].Name == "source-builder" && i < len(got) && got[i].Name == "source-builder" {
				want[i].Tools = got[i].Tools
			}
		}
		if !reflect.DeepEqual(want, got) {
			a, _ := json.Marshal(want)
			b, _ := json.Marshal(got)
			t.Errorf("%s:\n py: %s\n go: %s", prof, a, b)
		}
	}
}

// TestSeedJSONIsCurrent: seed_defaults.json is what scripts/gen_seed_defaults.py writes now.
func TestSeedJSONIsCurrent(t *testing.T) {
	repo := config.FindRepo()
	py := filepath.Join(repo, ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv")
	}
	out := filepath.Join(t.TempDir(), "seed.json")
	cmd := exec.Command(py, "scripts/gen_seed_defaults.py", out)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "DATABASE_URL=postgresql://nobody@127.0.0.1:1/dixie_gotest_none")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	fresh, _ := os.ReadFile(out)
	if !bytes.Equal(fresh, seedJSON) {
		t.Error("internal/agent/seed_defaults.json is stale: rerun scripts/gen_seed_defaults.py")
	}
}
