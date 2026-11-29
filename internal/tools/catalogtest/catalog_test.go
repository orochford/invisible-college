// Package catalogtest checks the tool catalog the Go server builds (agent.GoCatalog over every Go tool package)
// against the Python catalog (dixie/tool_bridge.tool_catalog), for several research areas and the operator's
// overrides: what the model and the approval check see must be byte-identical to what the chat used while the
// catalog came from the worker (the Python catalog with the Go tools installed over it, then the area's
// feature modules).
package catalogtest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/profile"
	"dixie/internal/testdb"
	_ "dixie/internal/tools/creatures"
	_ "dixie/internal/tools/library"
	_ "dixie/internal/tools/texts"
	_ "dixie/internal/tools/webtools"
	"dixie/migrations"
)

// pyCatalog is the worker's GET /tools body for a research area (name "" = the stock profile) with overrides.
func pyCatalog(t *testing.T, name, features string, ov map[string]any) []byte {
	t.Helper()
	repo := config.FindRepo()
	py := filepath.Join(repo, ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv")
	}
	ovj, _ := json.Marshal(ov)
	arg := "None"
	if name != "" {
		arg = "'" + name + "'"
	}
	code := `
import os, sys, json, dotenv
dotenv.load_dotenv = lambda *a, **k: False
os.environ["DATABASE_URL"] = "postgresql://nobody@127.0.0.1:1/dixie_gotest_none"
from dixie import tool_bridge
from dixie.profile import load_profile, load_plugins
prof = load_profile(` + arg + `)
load_plugins(prof.plugin_dirs or [])
cat = tool_bridge.tool_catalog(json.loads(` + "'''" + string(ovj) + "'''" + `), prof)
sys.stdout.write(json.dumps(cat, ensure_ascii=False, allow_nan=False, indent=None, separators=(",", ":")))
`
	cmd := exec.Command(py, "-I", "-c", code)
	cmd.Dir = repo
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); k != "DIXIE_PROFILE" && k != "DATABASE_URL" && k != "DIXIE_FEATURES" {
			env = append(env, kv)
		}
	}
	if features != "" {
		env = append(env, "DIXIE_FEATURES="+features)
	}
	cmd.Env = append(env, "PYTHONPATH="+repo)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python catalog: %v\n%s", err, errb.String())
	}
	if strings.Contains(errb.String(), "failed to import") { // a Python tool module missing: not a fair catalog
		t.Fatalf("python catalog incomplete:\n%s", errb.String())
	}
	return out.Bytes()
}

// snapshot is everything the model and the approval check see of the catalog, in the catalog's order.
func snapshot(t *testing.T, reg *agent.Registry) string {
	var b strings.Builder
	names := reg.Names()
	for _, n := range names {
		tl, _ := reg.Get(n)
		js, err := json.Marshal(tl.Schema())
		if err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(map[string]any{"group": tl.Group, "approval_default": tl.ApprovalDefault, "source": tl.Source,
			"summary_keys": tl.SummaryKeys, "self_approves": tl.SelfApproves, "enabled": tl.Enabled, "approval": tl.Approval,
			"params": string(tl.Parameters)})
		b.WriteString(string(js) + "\n" + string(meta) + "\n")
	}
	ps, _ := json.Marshal(reg.Presets)
	b.WriteString(string(ps) + "\n")
	all, _ := json.Marshal(reg.Schemas(names, agent.Overrides{}))
	b.WriteString(string(all))
	return b.String()
}

func newPool(t *testing.T) *pgxpool.Pool {
	ctx := context.Background()
	p, err := pgxpool.New(ctx, testdb.New(t))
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
	return p
}

func TestGoCatalogMatchesPython(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t)
	for _, q := range []string{"INSERT INTO tool_settings(name, enabled, approval) VALUES ('run_shell', false, NULL), " +
		"('web_search', true, 'always'), ('graph_merge', true, 'never'), ('gematria', false, 'always'), ('no_such_tool', false, NULL)"} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	ov, err := agent.LoadOverrides(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	pyOv := map[string]any{}
	for n, o := range ov {
		var ap any
		if o.Approval != "" {
			ap = o.Approval
		}
		pyOv[n] = map[string]any{"enabled": o.Enabled, "approval": ap}
	}
	cfg := config.Load()
	for _, c := range []struct{ name, features string }{{"", "sightings,uap-stats,sky,texts,creatures"}, {"", ""},
		{"invisible-college", ""}, {"esoteric", ""}, {"cryptozoology", ""}} {
		t.Run(c.name+"/"+c.features, func(t *testing.T) {
			t.Setenv("DIXIE_FEATURES", c.features)
			p, err := profile.Load(cfg, c.name)
			if err != nil {
				t.Fatal(err)
			}
			toolOK := func(n string) bool { return p.Features.Has(profile.ToolModule(n)) }
			presetOK := func(n string) bool { return p.Features.Has(profile.PresetModule(n)) }
			env := &agent.NativeEnv{DB: pool, Workspace: t.TempDir(), Profile: p.Name, Repo: config.FindRepo(), Has: p.Features.Has}
			gocat := agent.GoCatalog(ctx, env, ov, toolOK, presetOK)
			// what the chat used while the catalog came from the worker
			body := pyCatalog(t, c.name, c.features, pyOv)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write(body)
			}))
			defer srv.Close()
			old, err := agent.LoadRegistry(ctx, &agent.Bridge{Base: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			pyNames := old.Names()
			inPy := map[string]bool{}
			for _, n := range pyNames {
				inPy[n] = true
			}
			env2 := *env
			old.UseNatives(ctx, &env2)
			old.Keep(toolOK, presetOK)
			// a Go-only tool (gematria where Python has no plugin for it) took no overrides from the Python
			// catalog: the turn read them from tool_settings; the Go catalog records them on the entry
			for _, n := range old.Names() {
				if inPy[n] {
					continue
				}
				tl, _ := old.Get(n)
				spec := tl.Spec
				if o, ok := ov[n]; ok {
					spec.Enabled = o.Enabled
					if o.Approval != "" {
						a := o.Approval
						spec.Approval = &a
					}
				}
				old.Register(spec, tl.Exec)
			}
			// likewise the presets of Go-only module tools (agent.GoPresets), kept to the area's tools and modules
			for p, names := range agent.GoPresets {
				if !presetOK(p) {
					continue
				}
				var kept []string
				for _, n := range names {
					if _, ok := old.Get(n); ok {
						kept = append(kept, n)
					}
				}
				old.Presets[p] = kept
			}
			before, after := snapshot(t, old), snapshot(t, gocat)
			if before != after {
				bl, al := strings.Split(before, "\n"), strings.Split(after, "\n")
				for i := range bl {
					if i >= len(al) || bl[i] != al[i] {
						t.Fatalf("catalog differs at line %d:\n python: %s\n go:     %s", i+1, bl[i], al[min(i, len(al)-1)])
					}
				}
				t.Fatal("catalog differs")
			}
			// every Python tool is a Go tool now: nothing would still run through the bridge
			for _, n := range pyNames {
				if tl, ok := old.Get(n); ok && tl.Bridged {
					t.Errorf("%s has no Go tool", n)
				}
			}
			goNames := gocat.Names()
			var extra []string
			have := map[string]bool{}
			for _, n := range pyNames {
				have[n] = true
			}
			for _, n := range goNames {
				if !have[n] {
					extra = append(extra, n)
				}
			}
			t.Logf("%d tools (Python %d; Go only: %v), %d presets", len(goNames), len(pyNames), extra, len(gocat.Presets))
			for _, n := range extra {
				if n != "gematria" && profile.ToolModule(n) != profile.Creatures {
					t.Errorf("Go-only tool beyond gematria and the creatures module's: %s", n)
				}
			}
		})
	}
}
