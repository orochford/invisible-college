package agent

import (
	"context"
	"slices"
	"testing"

	"dixie/internal/config"
	"dixie/internal/paths"
	"dixie/internal/profile"
)

func appLayout(t *testing.T) {
	paths.SetRoot(t.TempDir())
	t.Cleanup(func() { paths.SetRoot("") })
}

// An installed app is seeded from its profile only: the area's agents (the curator first), no generic agents,
// no stock aliases (no Docker endpoints, no Hugging Face-only defaults), and the profile's default is role:chat.
func TestSeedAppFromProfile(t *testing.T) {
	appLayout(t)
	ctx := context.Background()
	pool, _ := seedPool(t)
	p, err := profile.Load(config.Load(), "invisible-college")
	if err != nil {
		t.Fatal(err)
	}
	if err := SeedDefaults(ctx, pool, p.Agents, p.Aliases, p.Name, p.DefaultAgent); err != nil {
		t.Fatal(err)
	}
	if err := Tidy(ctx, pool, p.Agents, p.Name, p.DefaultAgent, p.Conversation, true); err != nil {
		t.Fatal(err)
	}
	var names []string
	rows, _ := pool.Query(ctx, "SELECT name FROM agents WHERE NOT archived ORDER BY id")
	for rows.Next() {
		var n string
		rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	want := []string{"curator", "archivist", "statistician", "skeptic", "copyist", "drop-desk", "source-builder"}
	if !slices.Equal(names, want) {
		t.Errorf("agents %v, want %v", names, want)
	}
	// the drop desk (and every agent without a model of its own) runs on the chat role
	var dropModel string
	pool.QueryRow(ctx, "SELECT coalesce(model,'') FROM agents WHERE name='drop-desk'").Scan(&dropModel)
	if dropModel != "role:chat" {
		t.Errorf("drop-desk model %q, want role:chat", dropModel)
	}
	if p.DefaultAgent != "curator" || p.DefaultModel != "role:chat" {
		t.Errorf("profile default agent %q, model %q", p.DefaultAgent, p.DefaultModel)
	}
	var n int
	pool.QueryRow(ctx, "SELECT count(*) FROM model_aliases").Scan(&n)
	if n != 0 {
		t.Errorf("%d stock aliases seeded in the app", n)
	}
	// the shipped agents have none of the dangerous tools
	for _, a := range ProfileAgents(p.Agents) {
		for _, bad := range []string{"run_shell", "run_python", "write_file", "delete_document", "graph_merge", "graph_delete", "call_api", "import_folder"} {
			if slices.Contains(a.Tools, bad) && !(bad == "call_api" && (a.Name == "archivist" || a.Name == "source-builder")) {
				t.Errorf("%s has %s", a.Name, bad)
			}
		}
	}
}

// An existing install: the generic agents hidden (not deleted), the seeded agents' powers trimmed unless someone
// edited their tools, the current agent following the profile's default when it was a generic one.
func TestTidyExistingInstall(t *testing.T) {
	ctx := context.Background()
	pool, _ := seedPool(t)
	p, _ := profile.Load(config.Load(), "invisible-college")
	// what an older version left: the generic agents, the curator as seeded then, the statistician edited
	for _, a := range Stock.Agents {
		pool.Exec(ctx, "INSERT INTO agents(name, model, system_prompt, tools) VALUES($1,$2,'x',$3)", a.Name, a.Model, DefaultToolsFor(a.Name))
	}
	oldCurator := ExpandToolPresets([]string{"read_only", "kb_write", "analysis", "graph", "graph_admin", "verify", "archives", "models",
		"jobs", "integrations", "web_search", "http_get", "delegate", "board"})
	var curPrompt, statPrompt string
	for _, a := range ProfileAgents(p.Agents) {
		switch a.Name {
		case "curator":
			curPrompt = a.SystemPrompt
		case "statistician":
			statPrompt = a.SystemPrompt
		}
	}
	pool.Exec(ctx, "INSERT INTO agents(name, system_prompt, tools) VALUES('curator',$1,$2)", curPrompt, oldCurator)
	edited := append(ExpandToolPresets([]string{"read_only", "analysis", "graph", "run_python", "save_note"}), "web_search")
	pool.Exec(ctx, "INSERT INTO agents(name, system_prompt, tools) VALUES('statistician',$1,$2)", statPrompt, edited)
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('current_agent:college', 'dixie')")
	pool.Exec(ctx, "INSERT INTO conversations(title) VALUES('kept')")
	for i := 0; i < 2; i++ { // idempotent
		if err := Tidy(ctx, pool, p.Agents, p.Name, p.DefaultAgent, "college", true); err != nil {
			t.Fatal(err)
		}
	}
	var hidden, total int
	pool.QueryRow(ctx, "SELECT count(*) FILTER (WHERE archived), count(*) FROM agents").Scan(&hidden, &total)
	if hidden != len(Stock.Agents) || total != len(Stock.Agents)+2 {
		t.Errorf("hidden %d of %d", hidden, total)
	}
	var tools []string
	pool.QueryRow(ctx, "SELECT tools FROM agents WHERE name='curator'").Scan(&tools)
	for _, bad := range []string{"graph_merge", "graph_delete", "list_models", "import_folder", "call_api"} {
		if slices.Contains(tools, bad) {
			t.Errorf("curator kept %s", bad)
		}
	}
	if !slices.Contains(tools, "graph_add") || !slices.Contains(tools, "delegate") {
		t.Errorf("curator lost too much: %v", tools)
	}
	var nv int
	pool.QueryRow(ctx, "SELECT count(*) FROM agent_versions").Scan(&nv)
	if nv != 1 {
		t.Errorf("%d versions kept (the curator's old tools: 1)", nv)
	}
	pool.QueryRow(ctx, "SELECT tools FROM agents WHERE name='statistician'").Scan(&tools)
	if !slices.Equal(tools, edited) {
		t.Errorf("an edited agent's tools changed: %v", tools)
	}
	var cur string
	pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='current_agent:college'").Scan(&cur)
	if cur != "curator" {
		t.Errorf("current agent %q", cur)
	}
	var conv int
	pool.QueryRow(ctx, "SELECT count(*) FROM conversations").Scan(&conv)
	if conv != 1 {
		t.Errorf("conversations %d", conv)
	}
}

// On the development box the generic agents stay; only a generic current agent moves to the profile's.
func TestTidyDevBox(t *testing.T) {
	ctx := context.Background()
	pool, _ := seedPool(t)
	p, _ := profile.Load(config.Load(), "invisible-college")
	if err := SeedDefaults(ctx, pool, p.Agents, p.Aliases, p.Name, p.DefaultAgent); err != nil {
		t.Fatal(err)
	}
	pool.Exec(ctx, "INSERT INTO agents(name, system_prompt) VALUES('dixie', 'x')")
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('current_agent:college', 'dixie')")
	if err := Tidy(ctx, pool, p.Agents, p.Name, p.DefaultAgent, "college", false); err != nil {
		t.Fatal(err)
	}
	var hidden int
	var cur string
	pool.QueryRow(ctx, "SELECT count(*) FROM agents WHERE archived").Scan(&hidden)
	pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='current_agent:college'").Scan(&cur)
	if hidden != 0 || cur != "curator" {
		t.Errorf("dev box: %d hidden, current %q", hidden, cur)
	}
}
