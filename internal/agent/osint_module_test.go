package agent_test

// The OSINT module (profile.OSINT): its tools are not in a research area's catalog, its presets or the schemas
// the loop offers while it is off, and are back when it is on; agents' saved grants are not changed.

import (
	"context"
	"slices"
	"testing"

	"dixie/internal/agent"
	"dixie/internal/profile"
	_ "dixie/internal/tools/webtools"
)

var osintTools = []string{"subdomains", "ip_info", "reverse_ip", "web_fingerprint", "js_secrets", "leak_check",
	"email_headers", "username_search", "dns_lookup", "rdap_lookup"}

var coreWebTools = []string{"web_search", "http_get", "archive_lookup", "archive_snapshots", "archive_save",
	"reddit_search", "reddit_user", "social_lookup", "check_page", "check_sources", "check_text"}

func catalogFor(t *testing.T, modules ...string) *agent.Registry {
	t.Helper()
	f, err := profile.ParseFeatures(modules)
	if err != nil {
		t.Fatal(err)
	}
	return agent.GoCatalog(context.Background(), &agent.NativeEnv{Has: f.Has}, agent.Overrides{},
		func(n string) bool { return f.Has(profile.ToolModule(n)) }, func(p string) bool { return f.Has(profile.PresetModule(p)) })
}

func TestOSINTModuleGatesTools(t *testing.T) {
	for _, n := range osintTools {
		if profile.ToolModule(n) != profile.OSINT {
			t.Errorf("%s is in module %q", n, profile.ToolModule(n))
		}
	}
	if profile.PresetModule("osint") != profile.OSINT || profile.AgentModule("osint") != profile.OSINT ||
		profile.PresetModule("recon") != profile.Core || profile.AgentModule("curator") != profile.Core {
		t.Error("preset or agent modules")
	}
	// a curator whose saved grants include OSINT tools (an older area, or one that had the module on)
	grants := append(append([]string{"search_knowledge"}, coreWebTools...), osintTools...)
	grants = append(grants, "osint", "recon")
	saved := slices.Clone(grants)
	a := agent.Agent{Name: "curator", Tools: grants}

	off := catalogFor(t, "sightings", "uap-stats", "sky") // the UAP area as shipped: OSINT off
	names := off.Names()
	for _, n := range osintTools {
		if slices.Contains(names, n) {
			t.Errorf("%s in the catalog with the module off", n)
		}
	}
	for _, n := range coreWebTools {
		if profile.ToolModule(n) != profile.Core {
			t.Errorf("%s is not core", n)
		}
		// the source checks need a database, which this catalog has none of
		if !slices.Contains(names, n) && n[:6] != "check_" {
			t.Errorf("core tool %s missing with the module off", n)
		}
	}
	if _, ok := off.Presets["osint"]; ok {
		t.Error("the osint preset is offered with the module off")
	}
	if got := off.Presets["recon"]; !slices.Equal(got, []string{"web_search", "http_get"}) {
		t.Errorf("recon with the module off = %v", got)
	}
	offered := func(r *agent.Registry) []string {
		var out []string
		for _, s := range r.Schemas(a.Tools, agent.Overrides{}) {
			out = append(out, s.Function.Name)
		}
		return out
	}
	for _, n := range offered(off) {
		if slices.Contains(osintTools, n) {
			t.Errorf("the loop offers %s with the module off", n)
		}
	}
	// a call to one anyway is refused as not available
	ok, out, _ := agent.Execute(context.Background(), agent.Executing{Registry: off, Overrides: agent.Overrides{}}, a, "subdomains", `{"domain": "example.org"}`)
	if ok || out != "Error: tool 'subdomains' is not available to this agent." {
		t.Errorf("%v %s", ok, out)
	}

	on := catalogFor(t, "sightings", "uap-stats", "sky", "osint")
	for _, n := range osintTools {
		if _, ok := on.Get(n); !ok {
			t.Errorf("%s missing with the module on", n)
		}
		if !slices.Contains(offered(on), n) {
			t.Errorf("the loop doesn't offer %s with the module on", n)
		}
	}
	if !slices.Contains(on.Presets["osint"], "subdomains") || !slices.Contains(on.Presets["recon"], "dns_lookup") {
		t.Errorf("presets with the module on: %v %v", on.Presets["osint"], on.Presets["recon"])
	}
	if !slices.Equal(a.Tools, saved) {
		t.Error("the agent's saved grants changed")
	}
}

// Every shipped research area has the module off.
func TestOSINTOffInShippedAreas(t *testing.T) {
	for _, mods := range [][]string{nil, {"sightings", "uap-stats", "sky"}, {"texts"}, {"sightings", "creatures"}} {
		f, _ := profile.ParseFeatures(mods)
		if f.Has(profile.OSINT) {
			t.Errorf("%v has OSINT", mods)
		}
	}
}
