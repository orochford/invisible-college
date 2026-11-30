package agent

// Install tidying that follows SeedDefaults (cmd/dixie runs it on every start; each step runs once per
// database):
//
//   - an installed app shows only the research area's own agents: the generic stock agents an older version
//     seeded (dixie, researcher, coder, grunt, osint, analyst, admin) are hidden (agents.archived), not deleted;
//   - in an installed app, the shipped profiles no longer give their agents run_shell, run_python, write_file,
//     delete_document or the graph_admin tools, and the curators lost integrations, jobs and models: agents
//     whose tools are still exactly what their profile seeded lose them too (an agent someone edited keeps its
//     tools). The development box keeps its agents' tools as they are;
//   - the chat's current agent, when it is a generic stock agent, becomes the area's default agent (on the
//     development box too).
//
// The profiles are where an install's agents come from (profile.toml [[agents]]); seed_defaults.json is kept
// to migrate older databases and for the development harness (docs/porting.md).

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// trimmedTools are the tools (as listed in profile.toml, presets unexpanded) each shipped profile agent lost
// in 2026-11 (profile -> agent -> tools).
var trimmedTools = map[string]map[string][]string{
	"invisible-college": {
		"curator":      {"graph_admin", "models", "jobs", "integrations"},
		"statistician": {"run_python"},
	},
	"cryptozoology": {
		"curator":      {"graph_admin", "models", "jobs", "integrations"},
		"statistician": {"run_python"},
	},
	"esoteric": {
		"scribe":      {"graph_admin", "delete_document"},
		"philologist": {"run_python"},
	},
}

// promptChanges: sentences of the seeded prompts that named a removed tool, and what replaced them.
var promptChanges = [][2]string{
	{"Use run_python for anything beyond a count.",
		"Use sighting_stats for counts, rates and breakdowns, and sighting_search and event_search for the rows behind them."},
	{"Use run_python for anything beyond a count.",
		"Use sighting_stats for counts, rates and breakdowns, and sighting_search and creature_search for the rows behind them."},
}

// GenericAgents are the stock agents of seed_defaults.json (the development harness's set).
func GenericAgents() []string {
	var out []string
	for _, a := range Stock.Agents {
		out = append(out, a.Name)
	}
	return out
}

// Tidy is the install tidying above for one research area's database. conversation is the profile's (its
// settings keys are suffixed ":<conversation>" unless it is "" or "console").
func Tidy(ctx context.Context, pool *pgxpool.Pool, profileAgents []map[string]any, profileName, defaultAgent, conversation string, app bool) error {
	own := ProfileAgents(profileAgents)
	ownNames := map[string]bool{}
	for _, a := range own {
		ownNames[a.Name] = true
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		done := func(key string) bool {
			var v string
			return tx.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", key).Scan(&v) == nil
		}
		mark := func(key string) error {
			_, err := tx.Exec(ctx, "INSERT INTO settings(key, value) VALUES($1, '1') ON CONFLICT (key) DO NOTHING", key)
			return err
		}
		var generic []string
		for _, n := range GenericAgents() {
			if !ownNames[n] {
				generic = append(generic, n)
			}
		}
		// 1. the generic agents, hidden in an installed app whose area has its own
		if app && len(own) > 0 && !done("generic_agents_hidden") {
			if _, err := tx.Exec(ctx, "UPDATE agents SET archived=true WHERE name = ANY($1)", generic); err != nil {
				return err
			}
			if err := mark("generic_agents_hidden"); err != nil {
				return err
			}
		}
		// 2. the seeded powers
		key := "agent_tools_trimmed:2026-11:" + profileName
		if cut := trimmedTools[profileName]; app && len(cut) > 0 && !done(key) {
			for _, a := range own {
				removed := cut[a.Name]
				if len(removed) == 0 {
					continue
				}
				var id int64
				var tools []string
				var prompt string
				err := tx.QueryRow(ctx, "SELECT id, coalesce(tools,'{}'), system_prompt FROM agents WHERE name=$1", a.Name).Scan(&id, &tools, &prompt)
				if err == pgx.ErrNoRows {
					continue
				}
				if err != nil {
					return err
				}
				var listed []string
				for _, t := range profileAgents {
					if t["name"] == a.Name {
						listed = anyStrings(t["tools"])
					}
				}
				old := ExpandToolPresets(append(append([]string{}, listed...), removed...))
				if !sameToolSet(tools, old) {
					continue // edited by someone: kept
				}
				newPrompt := prompt
				for _, pc := range promptChanges {
					if c := strings.Replace(prompt, pc[0], pc[1], 1); c == a.SystemPrompt {
						newPrompt = c
					}
				}
				if _, err := tx.Exec(ctx, `INSERT INTO agent_versions(agent_id, name, model, system_prompt, temperature, use_rag, tools, note)
					SELECT id, name, model, system_prompt, temperature, use_rag, tools, $2 FROM agents WHERE id=$1`, id,
					"before the default tools were trimmed (no shell, Python, file writing or graph deletion by default)"); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, "UPDATE agents SET tools=$2, system_prompt=$3 WHERE id=$1", id, a.Tools, newPrompt); err != nil {
					return err
				}
			}
			if err := mark(key); err != nil {
				return err
			}
		}
		// 3. the current agent
		curKey := "current_agent"
		if conversation != "" && conversation != "console" {
			curKey += ":" + conversation
		}
		if defaultAgent != "" && len(own) > 0 && !done("current_agent_follows_profile:"+curKey) {
			var cur string
			tx.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", curKey).Scan(&cur)
			if cur != "" && slices.Contains(generic, cur) {
				if _, err := tx.Exec(ctx, "UPDATE settings SET value=$2 WHERE key=$1", curKey, defaultAgent); err != nil {
					return err
				}
			}
			if err := mark("current_agent_follows_profile:" + curKey); err != nil {
				return err
			}
		}
		return nil
	})
}

func sameToolSet(a, b []string) bool {
	set := map[string]bool{}
	for _, x := range a {
		set[x] = true
	}
	other := map[string]bool{}
	for _, x := range b {
		other[x] = true
	}
	if len(set) != len(other) {
		return false
	}
	for x := range other {
		if !set[x] {
			return false
		}
	}
	return true
}
