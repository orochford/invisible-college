package webtools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"dixie/internal/agent"
	"dixie/internal/config"
)

// bridged are the tools of this package's presets that stay in Python for now.
var bridged = map[string]string{"deep_research": "the research command is still Python"}

// TestCatalogMatchesPython regenerates the catalog entries from the Python tools and compares them with the
// embedded ones: name, group, description, approval, source, parameters, summary keys, self-approval.
func TestCatalogMatchesPython(t *testing.T) {
	repo := config.FindRepo()
	py := filepath.Join(repo, ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv")
	}
	out := filepath.Join(t.TempDir(), "specs.json")
	names := make([]string, 0, len(specs))
	for n := range specs {
		names = append(names, n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, append([]string{"scripts/gen_tool_specs.py", out}, names...)...)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "DATABASE_URL=postgresql://nobody@127.0.0.1:1/dixie_gotest_none", "PYTHONDONTWRITEBYTECODE=1")
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v\n%s", err, errb.String())
	}
	raw, _ := os.ReadFile(out)
	fresh := agent.SpecsFromJSON(raw)
	if len(fresh) != len(specs) {
		t.Fatalf("%d entries, embedded %d", len(fresh), len(specs))
	}
	for n, s := range specs {
		f := fresh[n]
		var a, b any
		json.Unmarshal(s.Parameters, &a)
		json.Unmarshal(f.Parameters, &b)
		if s.Description != f.Description || s.ApprovalDefault != f.ApprovalDefault || s.Group != f.Group || s.Source != f.Source ||
			s.SelfApproves != f.SelfApproves || !reflect.DeepEqual(s.SummaryKeys, f.SummaryKeys) || !reflect.DeepEqual(a, b) {
			t.Errorf("%s: the embedded catalog entry differs from Python's (rerun scripts/gen_tool_specs.py)", n)
		}
	}
}

// TestEveryEntryIsGo: every catalog entry of the package has a Go tool, except the ones left bridged on purpose.
func TestEveryEntryIsGo(t *testing.T) {
	native := map[string]bool{}
	for _, n := range agent.Natives() {
		native[n.Spec.Name] = true
		if s, ok := specs[n.Spec.Name]; ok && !reflect.DeepEqual(s, n.Spec) {
			t.Errorf("%s: registered with a spec other than the catalog's", n.Spec.Name)
		}
	}
	for n := range specs {
		if !native[n] && bridged[n] == "" {
			t.Errorf("%s has no Go tool", n)
		}
	}
}

// TestPresetsMatchPython: agent.Presets is tools.PRESETS.
func TestPresetsMatchPython(t *testing.T) {
	repo := config.FindRepo()
	py := filepath.Join(repo, ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv")
	}
	cmd := exec.Command(py, "-c", "import os, json, dotenv\ndotenv.load_dotenv = lambda *a, **k: False\n"+
		"os.environ['DATABASE_URL']='postgresql://nobody@127.0.0.1:1/dixie_gotest_none'\nfrom dixie import tools\nprint(json.dumps(tools.PRESETS))")
	cmd.Dir = repo
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var want map[string][]string
	json.Unmarshal(out, &want)
	if !reflect.DeepEqual(want, agent.Presets) {
		t.Fatalf("agent.Presets differs from tools.PRESETS:\n%v", want)
	}
}
