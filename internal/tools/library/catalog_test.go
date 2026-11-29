package library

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

	"dixie/internal/agent"
)

// pyCatalog is the worker's GET /tools body for the stock profile with every module, as Starlette renders it.
func pyCatalog(t *testing.T) []byte {
	t.Helper()
	py := filepath.Join(repoDir(), ".venv", "bin", "python")
	if _, err := os.Stat(py); err != nil {
		t.Skip("no .venv")
	}
	code := `
import os, sys, json, dotenv
dotenv.load_dotenv = lambda *a, **k: False
os.environ["DATABASE_URL"] = "postgresql://nobody@127.0.0.1:1/dixie_gotest_none"
os.environ["DIXIE_FEATURES"] = "sightings,uap-stats,sky,texts,creatures"
from dixie import tool_bridge
from dixie.profile import load_profile
prof = load_profile(None)
cat = tool_bridge.tool_catalog({}, prof)
sys.stdout.write(json.dumps(cat, ensure_ascii=False, allow_nan=False, indent=None, separators=(",", ":")))
`
	cmd := exec.Command(py, "-I", "-c", code)
	cmd.Dir = repoDir()
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); k != "DIXIE_PROFILE" && k != "DATABASE_URL" && k != "DIXIE_FEATURES" {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env, "PYTHONPATH="+repoDir())
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python catalog: %v\n%s", err, errb.String())
	}
	return out.Bytes()
}

// snapshot is everything the model and the approval check see of the catalog, in the catalog's order.
func snapshot(t *testing.T, reg *agent.Registry) string {
	var b strings.Builder
	names := reg.Names()
	for _, n := range names {
		tl, _ := reg.Get(n)
		js, err := json.Marshal(tl.Schema()) // what goes to the model
		if err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(map[string]any{"group": tl.Group, "approval_default": tl.ApprovalDefault, "source": tl.Source,
			"summary_keys": tl.SummaryKeys, "self_approves": tl.SelfApproves, "enabled": tl.Enabled, "approval": tl.Approval,
			"params": string(tl.Parameters)})
		b.WriteString(string(js) + "\n" + string(meta) + "\n")
	}
	ps, _ := json.Marshal(reg.Presets)
	b.WriteString(string(ps))
	// the order in which a grant list's schemas reach the model
	all, _ := json.Marshal(reg.Schemas(names, agent.Overrides{}))
	b.WriteString(string(all))
	return b.String()
}

// TestCatalogUnchanged: the catalog the model sees is byte-identical before and after the Go tools are
// installed, and every tool this package ports runs in Go afterwards.
func TestCatalogUnchanged(t *testing.T) {
	body := pyCatalog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}))
	defer srv.Close()
	ctx := context.Background()
	reg, err := agent.LoadRegistry(ctx, &agent.Bridge{Base: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, reg)
	d := newDB(t)
	env := goEnv(d)
	env.Registry = reg
	installed := reg.UseNatives(ctx, env)
	after := snapshot(t, reg)
	if before != after {
		bl, al := strings.Split(before, "\n"), strings.Split(after, "\n")
		for i := range bl {
			if i >= len(al) || bl[i] != al[i] {
				t.Fatalf("catalog changed at line %d:\n before: %s\n after:  %s", i+1, bl[i], al[min(i, len(al)-1)])
			}
		}
		t.Fatal("catalog changed")
	}
	if len(installed) != len(Ported()) {
		t.Errorf("installed %d Go tools, this package ports %d", len(installed), len(Ported()))
	}
	for _, n := range Ported() {
		if !reg.IsNative(n) {
			t.Errorf("%s still bridged", n)
		}
	}
	// the specs this package carries for tools still in Python match too
	var cat struct {
		Tools []json.RawMessage `json:"tools"`
	}
	json.Unmarshal(body, &cat)
	byName := map[string]agent.Spec{}
	for _, raw := range cat.Tools {
		var s agent.Spec
		json.Unmarshal(raw, &s)
		byName[s.Name] = s
	}
	for name, s := range Specs {
		p, ok := byName[name]
		if !ok {
			t.Errorf("%s: not in the Python catalog", name)
			continue
		}
		if p.Description != s.Description || string(p.Parameters) != string(s.Parameters) || p.ApprovalDefault != s.ApprovalDefault ||
			p.Group != s.Group || p.Source != s.Source || strings.Join(p.SummaryKeys, ",") != strings.Join(s.SummaryKeys, ",") ||
			p.SelfApproves != s.SelfApproves {
			t.Errorf("%s: spec differs from Python's", name)
		}
	}
	t.Logf("%d tools in the catalog, %d run in Go from this package", len(reg.Names()), len(installed))
}

// TestOverridesAndApprovals: a Go tool keeps the catalog's overrides, asks before running when its spec (or the
// operator) says so, and is refused when disabled or not granted, as the bridged one was.
func TestOverridesAndApprovals(t *testing.T) {
	body := pyCatalog(t)
	var cat map[string]any
	json.Unmarshal(body, &cat)
	for _, x := range cat["tools"].([]any) {
		m := x.(map[string]any)
		if m["name"] == "list_tags" {
			m["enabled"], m["approval"] = false, "always"
		}
	}
	body, _ = json.Marshal(cat)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	defer srv.Close()
	ctx := context.Background()
	reg, err := agent.LoadRegistry(ctx, &agent.Bridge{Base: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	d := newDB(t)
	seedLibrary(t, d)
	env := goEnv(d)
	env.Registry = reg
	reg.UseNatives(ctx, env)
	lt, _ := reg.Get("list_tags")
	if lt.Enabled || lt.Approval == nil || *lt.Approval != "always" || lt.Bridged {
		t.Fatalf("list_tags lost its overrides: enabled=%v approval=%v bridged=%v", lt.Enabled, lt.Approval, lt.Bridged)
	}
	ov := reg.CatalogOverrides()
	asked := 0
	deny := func(context.Context, agent.Agent, string, map[string]any) bool { asked++; return false }
	allow := func(context.Context, agent.Agent, string, map[string]any) bool { asked++; return true }
	a := agent.Agent{ID: d.AgentID, Name: "tester", Tools: []string{"read_only", "delete_document", "list_tags"}}
	a.Tools = reg.ExpandGrants(append(reg.Presets["read_only"], "delete_document", "list_tags"))
	run := func(name, args string, approve agent.ApproveFunc, o agent.Overrides) (bool, string) {
		ok, out, _ := agent.Execute(ctx, agent.Executing{Registry: reg, Overrides: o, Approve: approve}, a, name, args)
		return ok, out
	}
	if ok, out := run("list_tags", "{}", allow, ov); ok || out != "Error: tool 'list_tags' has been disabled by the operator." {
		t.Errorf("disabled: %v %q", ok, out)
	}
	if ok, out := run("delete_document", `{"document_id": 4}`, deny, agent.Overrides{}); ok || out != agent.DeniedText || asked != 1 {
		t.Errorf("denied: %v %q asked=%d", ok, out, asked)
	}
	if ok, out := run("delete_document", `{"document_id": 4}`, allow, agent.Overrides{}); !ok || out != "Deleted doc 4 'Ruppelt report'." || asked != 2 {
		t.Errorf("approved: %v %q asked=%d", ok, out, asked)
	}
	if ok, out := run("delete_document", `{"document_id": 3}`, deny, agent.Overrides{"delete_document": {Enabled: true, Approval: "never"}}); !ok || asked != 2 {
		t.Errorf("approval never: %v %q asked=%d", ok, out, asked)
	}
	if ok, _ := run("read_pages", `{"document_id": 1}`, deny, agent.Overrides{"read_pages": {Enabled: true, Approval: "always"}}); ok || asked != 3 {
		t.Errorf("approval always: asked=%d", asked)
	}
	if ok, out := run("graph_delete", `{"entity": "x"}`, allow, agent.Overrides{}); ok || out != "Error: tool 'graph_delete' is not available to this agent." {
		t.Errorf("not granted: %v %q", ok, out)
	}
	// the reader's agent: read-only tools that need no approval
	if r := reg.ReaderAgent(a, agent.Overrides{"read_pages": {Enabled: true, Approval: "always"}}); strings.Contains(strings.Join(r.Tools, ","), "read_pages") {
		t.Errorf("reader agent kept a tool that needs approval: %v", r.Tools)
	}
}

// TestFeatureModulesGateGoTools: a research area without the sightings and sky modules has none of their tools,
// Go or bridged, and the analysis preset is gone.
func TestFeatureModulesGateGoTools(t *testing.T) {
	body := pyCatalog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	defer srv.Close()
	ctx := context.Background()
	reg, err := agent.LoadRegistry(ctx, &agent.Bridge{Base: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	d := newDB(t)
	env := goEnv(d)
	env.Registry = reg
	reg.UseNatives(ctx, env)
	f, _ := profileFeatures(nil)
	reg.Keep(func(n string) bool { return f.Has(toolModule(n)) }, func(p string) bool { return f.Has(presetModule(p)) })
	for _, n := range []string{"sighting_search", "sighting_stats", "event_search", "event_get", "sky_check", "sighting_reprocess"} {
		if _, ok := reg.Get(n); ok {
			t.Errorf("%s kept in a core-only area", n)
		}
	}
	if _, ok := reg.Presets["analysis"]; ok {
		t.Error("analysis preset kept")
	}
	for _, n := range reg.Presets["read_only"] {
		if n == "sky_check" {
			t.Error("read_only still lists sky_check")
		}
	}
	if !reg.IsNative("graph_entity") {
		t.Error("graph_entity not native")
	}
}
