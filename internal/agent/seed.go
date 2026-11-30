package agent

// Seeding a research area's database (repo.Repo.seed_defaults): its agents (the profile's own [[agents]], else
// the stock set) and model aliases, and the versioned upgrades of an older database (seed_version). Also the
// built-in agents' defaults the System → Agents page compares with (tool_bridge.agent_defaults). The stock
// prompts, agents, aliases and versions are Python's, in seed_defaults.json (scripts/gen_seed_defaults.py).
//
// An install's agents come from its profiles (profile.toml [[agents]]) and its models from the model roles
// (internal/modelroles, which fill the aliases from what is available). seed_defaults.json only migrates older
// databases and seeds the development harness: an installed app (paths.AppLayout) gets none of its aliases,
// and Tidy hides its generic agents there (docs/porting.md).

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/paths"
)

//go:embed seed_defaults.json
var seedJSON []byte

// StockAgent is one of repo.DEFAULT_AGENTS with its default tools (tools.default_tools_for).
type StockAgent struct {
	Name         string   `json:"name"`
	Model        *string  `json:"model"`
	Temperature  float64  `json:"temperature"`
	UseRAG       bool     `json:"use_rag"`
	SystemPrompt string   `json:"system_prompt"`
	Tools        []string `json:"tools"`
}

// StockAlias is one of repo.DEFAULT_ALIASES.
type StockAlias struct {
	Alias       string  `json:"alias"`
	Model       string  `json:"model"`
	APIBase     *string `json:"api_base"`
	Description string  `json:"description"`
	ToolMode    string  `json:"tool_mode"`
}

// Seed is what seed_defaults works from.
type Seed struct {
	Version           int             `json:"seed_version"`
	DixiePrompt       string          `json:"dixie_prompt"`
	LegacyDixiePrompt string          `json:"legacy_dixie_prompt"`
	JevModel          string          `json:"jev_model"`
	JevDescription    string          `json:"jev_description"`
	Agents            []StockAgent    `json:"agents"`
	Aliases           []StockAlias    `json:"aliases"`
	ToolsIntroduced   [][2]any        `json:"-"`
	RawIntroduced     json.RawMessage `json:"tools_introduced"`
	ReadOnly          []string        `json:"read_only"`
	introduced        map[int][]string
}

// Stock is the stock seed.
var Stock = func() *Seed {
	var s Seed
	if err := json.Unmarshal(seedJSON, &s); err != nil {
		panic("agent: seed_defaults.json: " + err.Error())
	}
	var rows [][]json.RawMessage
	if err := json.Unmarshal(s.RawIntroduced, &rows); err != nil {
		panic("agent: seed_defaults.json tools_introduced: " + err.Error())
	}
	s.introduced = map[int][]string{}
	for _, r := range rows {
		var v int
		var names []string
		json.Unmarshal(r[0], &v)
		json.Unmarshal(r[1], &names)
		s.introduced[v] = names
	}
	return &s
}()

// DefaultToolsFor is tools.default_tools_for: a stock agent's tools, else the read-only set.
func DefaultToolsFor(name string) []string {
	for _, a := range Stock.Agents {
		if a.Name == name {
			return append([]string(nil), a.Tools...)
		}
	}
	return append([]string(nil), Stock.ReadOnly...)
}

// ExpandToolPresets is tools.expand_tool_presets: preset names expanded, duplicates dropped, order kept.
func ExpandToolPresets(names []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		list, ok := Presets[n]
		if !ok {
			list, ok = GoPresets[n]
		}
		if !ok {
			list = []string{n}
		}
		for _, t := range list {
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	return out
}

// ProfileAgent is one [[agents]] table of profile.toml as seed_defaults reads it.
type ProfileAgent struct {
	Name, SystemPrompt string
	Model              *string
	Temperature        float64
	UseRAG             bool
	Tools              []string // expanded
}

func seedFloat(v any, def float64) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return f
		}
	}
	return def
}

func pyTruthyAny(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int64:
		return x != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	}
	return true
}

func anyStrings(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			out = append(out, fmt.Sprint(e))
		}
		return out
	case []string:
		return x
	}
	return nil
}

// ProfileAgents reads a profile's [[agents]] tables (a.get("tools", ["read_only"]) expanded, temperature 0.5 and
// use_rag true by default).
func ProfileAgents(tables []map[string]any) []ProfileAgent {
	var out []ProfileAgent
	for _, t := range tables {
		a := ProfileAgent{Temperature: 0.5, UseRAG: true}
		a.Name, _ = t["name"].(string)
		a.SystemPrompt, _ = t["system_prompt"].(string)
		if m, ok := t["model"].(string); ok {
			a.Model = &m
		}
		if v, ok := t["temperature"]; ok {
			a.Temperature = seedFloat(v, 0.5)
		}
		if v, ok := t["use_rag"]; ok {
			a.UseRAG = pyTruthyAny(v)
		}
		tools := []string{"read_only"}
		if v, ok := t["tools"]; ok {
			tools = anyStrings(v)
		}
		a.Tools = ExpandToolPresets(tools)
		out = append(out, a)
	}
	return out
}

// AgentDefault is one built-in agent (tool_bridge.agent_defaults).
type AgentDefault struct {
	Name        string   `json:"name"`
	Prompt      string   `json:"prompt"`
	Tools       []string `json:"tools"`
	Model       *string  `json:"model"`
	Temperature float64  `json:"temperature"`
	UseRAG      bool     `json:"use_rag"`
	Source      string   `json:"source"` // profile | stock
}

// AgentDefaults is tool_bridge.agent_defaults: the profile's own agents first (they win on a shared name), then
// the stock ones.
func AgentDefaults(profileAgents []map[string]any) []AgentDefault {
	var out []AgentDefault
	seen := map[string]bool{}
	for _, a := range ProfileAgents(profileAgents) {
		if a.Name == "" || seen[a.Name] {
			continue
		}
		seen[a.Name] = true
		out = append(out, AgentDefault{Name: a.Name, Prompt: a.SystemPrompt, Tools: a.Tools, Model: a.Model,
			Temperature: a.Temperature, UseRAG: a.UseRAG, Source: "profile"})
	}
	for _, a := range Stock.Agents {
		if seen[a.Name] {
			continue
		}
		seen[a.Name] = true
		out = append(out, AgentDefault{Name: a.Name, Prompt: a.SystemPrompt, Tools: DefaultToolsFor(a.Name), Model: a.Model,
			Temperature: a.Temperature, UseRAG: a.UseRAG, Source: "stock"})
	}
	return out
}

var stockIntroduced = map[string]int{"grunt": 2, "osint": 2, "analyst": 2, "admin": 4}

// SeedDefaults is Repo.seed_defaults(profile_agents, profile_aliases, profile_key, profile_lead): a profile's own
// agents added once each (deleted ones stay deleted), its aliases if missing, then, below the seed version, the
// stock agents and aliases and the versioned upgrades, in one transaction.
func SeedDefaults(ctx context.Context, pool *pgxpool.Pool, profileAgents, profileAliases []map[string]any, profileKey, lead string) error {
	own := ProfileAgents(profileAgents)
	if len(own) > 0 {
		key := "profile_agents_seeded:" + profileKey
		var raw *string
		if err := pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", key).Scan(&raw); err != nil && err != pgx.ErrNoRows {
			return err
		}
		existing, err := agentNames(ctx, pool)
		if err != nil {
			return err
		}
		if lead == "" {
			lead = own[0].Name
		}
		seeded := map[string]bool{}
		if raw != nil && *raw != "" {
			var names []string
			if err := json.Unmarshal([]byte(*raw), &names); err != nil {
				return err
			}
			for _, n := range names {
				seeded[n] = true
			}
		} else if existing[lead] {
			for _, a := range own {
				seeded[a.Name] = true
			}
		}
		for _, a := range own {
			if seeded[a.Name] || existing[a.Name] {
				seeded[a.Name] = true
				continue
			}
			seeded[a.Name] = true
			if _, err := pool.Exec(ctx, "INSERT INTO agents(name,model,system_prompt,temperature,use_rag,tools) VALUES($1,$2,$3,$4,$5,$6)",
				a.Name, a.Model, a.SystemPrompt, a.Temperature, a.UseRAG, a.Tools); err != nil {
				return err
			}
		}
		names := make([]string, 0, len(seeded))
		for n := range seeded {
			names = append(names, n)
		}
		sort.Strings(names)
		js, _ := json.Marshal(names)
		if _, err := pool.Exec(ctx, "INSERT INTO settings(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value",
			key, pyJSONList(js)); err != nil {
			return err
		}
	}
	for _, al := range profileAliases {
		mode := "native"
		if m, ok := al["tool_mode"].(string); ok {
			mode = m
		}
		var base any
		if b, ok := al["api_base"]; ok {
			base = b
		}
		desc, _ := al["description"].(string)
		if _, err := pool.Exec(ctx, "INSERT INTO model_aliases(alias,model,api_base,description,tool_mode) VALUES($1,$2,$3,$4,$5) "+
			"ON CONFLICT(alias) DO NOTHING", al["alias"], al["model"], base, desc, mode); err != nil {
			return err
		}
	}
	var vs *string
	if err := pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='seed_version'").Scan(&vs); err != nil && err != pgx.ErrNoRows {
		return err
	}
	version := 0
	if vs != nil && *vs != "" {
		n, err := strconv.Atoi(*vs)
		if err != nil {
			return fmt.Errorf("ValueError: invalid literal for int() with base 10: '%s'", *vs)
		}
		version = n
	}
	if version >= Stock.Version {
		return nil
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	existing, err := agentNames(ctx, tx)
	if err != nil {
		return err
	}
	fresh := len(existing) == 0
	if len(own) == 0 {
		for _, a := range Stock.Agents {
			introduced := 1
			if v, ok := stockIntroduced[a.Name]; ok {
				introduced = v
			}
			if existing[a.Name] || (!fresh && introduced <= version) {
				continue
			}
			if _, err := tx.Exec(ctx, "INSERT INTO agents(name,model,system_prompt,temperature,use_rag,tools) VALUES($1,$2,$3,$4,$5,$6)",
				a.Name, a.Model, a.SystemPrompt, a.Temperature, a.UseRAG, DefaultToolsFor(a.Name)); err != nil {
				return err
			}
		}
	}
	rows, err := tx.Query(ctx, "SELECT id, name FROM agents WHERE tools IS NULL")
	if err != nil {
		return err
	}
	type idName struct {
		id   int64
		name string
	}
	var nulls []idName
	for rows.Next() {
		var r idName
		if err := rows.Scan(&r.id, &r.name); err != nil {
			rows.Close()
			return err
		}
		nulls = append(nulls, r)
	}
	rows.Close()
	for _, r := range nulls {
		if _, err := tx.Exec(ctx, "UPDATE agents SET tools=$2 WHERE id=$1", r.id, DefaultToolsFor(r.name)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE agents SET system_prompt=$1 WHERE name='dixie' AND system_prompt=$2",
		Stock.DixiePrompt, Stock.LegacyDixiePrompt); err != nil {
		return err
	}
	if !fresh {
		newTools := map[string]bool{}
		for v, names := range Stock.introduced {
			if v > version {
				for _, n := range names {
					newTools[n] = true
				}
			}
		}
		ownTools := map[string][]string{}
		for _, a := range own {
			ownTools[a.Name] = a.Tools
		}
		rows, err := tx.Query(ctx, "SELECT id, name, coalesce(tools, '{}') FROM agents ORDER BY id")
		if err != nil {
			return err
		}
		type row struct {
			id    int64
			name  string
			tools []string
		}
		var all []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.name, &r.tools); err != nil {
				rows.Close()
				return err
			}
			all = append(all, r)
		}
		rows.Close()
		for _, r := range all {
			defaults := ownTools[r.name]
			if len(defaults) == 0 {
				defaults = DefaultToolsFor(r.name)
			}
			have := map[string]bool{}
			for _, t := range r.tools {
				have[t] = true
			}
			var add []string
			for _, t := range defaults {
				if newTools[t] && !have[t] {
					add = append(add, t)
					have[t] = true
				}
			}
			if len(add) > 0 {
				if _, err := tx.Exec(ctx, "UPDATE agents SET tools=$2 WHERE id=$1", r.id, append(append([]string{}, r.tools...), add...)); err != nil {
					return err
				}
			}
		}
	}
	// v3: the 'jev' alias moved from an unreachable vLLM JEV-9B to the local decider
	if _, err := tx.Exec(ctx, "UPDATE model_aliases SET model=$1, description=$2 WHERE alias='jev' AND model='hosted_vllm/autotrust/JEV-9B'",
		Stock.JevModel, Stock.JevDescription); err != nil {
		return err
	}
	if version < 12 && !fresh {
		if err := migrateCollections(ctx, tx); err != nil {
			return err
		}
	}
	// v16: 'small' pinned to the baseten provider, if it still points at the old default
	if _, err := tx.Exec(ctx, "UPDATE model_aliases SET model='huggingface/baseten/zai-org/GLM-5.3-Flash' "+
		"WHERE alias='small' AND model='huggingface/zai-org/GLM-5.3-Flash'"); err != nil {
		return err
	}
	for _, al := range Stock.Aliases {
		if paths.AppLayout() {
			// an installed app: the model roles fill these aliases from what is available (internal/modelroles),
			// never the development box's Docker endpoints or Hugging Face-only defaults
			break
		}
		if _, err := tx.Exec(ctx, "INSERT INTO model_aliases(alias,model,api_base,description,tool_mode) VALUES($1,$2,$3,$4,$5) "+
			"ON CONFLICT(alias) DO NOTHING", al.Alias, al.Model, al.APIBase, al.Description, al.ToolMode); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "INSERT INTO settings(key,value) VALUES('seed_version',$1) ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value",
		strconv.Itoa(Stock.Version)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// pyJSONList is json.dumps(list of str): ", " between items, non-ASCII escaped.
func pyJSONList(goJSON []byte) string {
	var names []string
	json.Unmarshal(goJSON, &names)
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = pyJSONString(n)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func pyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r > 0x7e:
			if r > 0xffff {
				r -= 0x10000
				fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func agentNames(ctx context.Context, q Querier) (map[string]bool, error) {
	rows, err := q.Query(ctx, "SELECT name FROM agents")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// slugify is research.slugify(text, limit).
func slugify(text string, limit int) string {
	s := strings.Trim(slugRe.ReplaceAllString(strings.ToLower(text), "-"), "-")
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit])
	}
	s = strings.TrimRight(s, "-")
	if s == "" {
		return "topic"
	}
	return s
}

// normalizeTag is repo.normalize_tags([t])[0].
func normalizeTag(t string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimLeft(strings.TrimSpace(t), "#")), " ", "-")
}

// migrateCollections is Repo._migrate_collections (v12): documents that carried their collection as a tag and
// in meta get real collections; research sources and reports go under 'Research'.
func migrateCollections(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, "SELECT DISTINCT meta->>'collection' AS name FROM documents WHERE meta ? 'collection' AND collection_id IS NULL")
	if err != nil {
		return err
	}
	var names []*string
	for rows.Next() {
		var n *string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		names = append(names, n)
	}
	rows.Close()
	for _, n := range names {
		if n == nil {
			continue
		}
		var cid int64
		if err := tx.QueryRow(ctx, "INSERT INTO collections(name, slug) VALUES($1,$2) ON CONFLICT (slug) DO UPDATE SET slug=EXCLUDED.slug RETURNING id",
			*n, slugify(*n, 60)).Scan(&cid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE documents SET collection_id=$1, tags=array_remove(tags, $3) WHERE meta->>'collection'=$2 AND collection_id IS NULL",
			cid, *n, normalizeTag(*n)); err != nil {
			return err
		}
	}
	var k int64
	cond := "collection_id IS NULL AND (kind='report' OR EXISTS (SELECT 1 FROM unnest(tags) t WHERE t LIKE 'research-%'))"
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM documents WHERE "+cond).Scan(&k); err != nil {
		return err
	}
	if k > 0 {
		var cid int64
		if err := tx.QueryRow(ctx, "INSERT INTO collections(name, slug, kind, description) VALUES('Research', 'research', 'research', "+
			"'Research reports and the web sources they imported') ON CONFLICT (slug) DO UPDATE SET slug=EXCLUDED.slug RETURNING id").Scan(&cid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE documents SET collection_id=$1 WHERE "+cond, cid); err != nil {
			return err
		}
	}
	return nil
}
