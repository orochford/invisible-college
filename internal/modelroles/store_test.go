package modelroles

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/llm"
	"dixie/internal/localmodels"
	"dixie/internal/paths"
	"dixie/internal/profile"
	"dixie/internal/testdb"
	"dixie/migrations"
)

// seeded: a migrated, seeded research area (app layout when app), with these local models in its library.
func seeded(t *testing.T, app bool, lib []localmodels.ChatModel) *pgxpool.Pool {
	t.Helper()
	if app {
		paths.SetRoot(t.TempDir())
		t.Cleanup(func() { paths.SetRoot("") })
	} else {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	}
	os.MkdirAll(paths.Config(), 0o700)
	b, _ := json.Marshal(lib)
	os.WriteFile(filepath.Join(paths.Config(), "local_models.json"), b, 0o600)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	if err := agent.SeedDefaults(ctx, pool, nil, nil, "invisible-college", ""); err != nil {
		t.Fatal(err)
	}
	return pool
}

func aliasModel(t *testing.T, pool *pgxpool.Pool, alias string) string {
	var m string
	pool.QueryRow(context.Background(), "SELECT model FROM model_aliases WHERE alias=$1", alias).Scan(&m)
	return m
}

func setting(pool *pgxpool.Pool, k string) string {
	var v string
	pool.QueryRow(context.Background(), "SELECT value FROM settings WHERE key=$1", k).Scan(&v)
	return v
}

// Oliver's install: everything set to his local Qwen by AdoptLocalModel and the old roles card (jev included),
// an OpenJEV model in his library, and an Anthropic key.
func TestMigrateAllSetToLocal(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	lib := library(t, qwen4b, openjev)
	ctx := context.Background()
	pool := seeded(t, true, lib)
	// what the app's buttons left behind (the stock aliases were there from an older version)
	for _, a := range agent.Stock.Aliases {
		pool.Exec(ctx, "INSERT INTO model_aliases(alias,model,api_base,description,tool_mode) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING",
			a.Alias, a.Model, a.APIBase, a.Description, a.ToolMode)
	}
	pool.Exec(ctx, "INSERT INTO settings(key,value) VALUES('default_model','local/qwen3.5-4b')")
	for _, al := range []string{"offline", "jev", "small", "local", "phi", "decider"} {
		pool.Exec(ctx, "UPDATE model_aliases SET model='local/qwen3.5-4b', api_base=NULL, description='Local Qwen3.5 4B on this computer: x' WHERE alias=$1", al)
	}
	pool.Exec(ctx, "INSERT INTO agents(name, model, system_prompt) VALUES('mine', 'anthropic/claude-opus-5-5', 'x')")
	t.Setenv("ANTHROPIC_API_KEY", "good-a")
	d := f.discoverer(lib, 6144)
	if _, err := Apply(ctx, pool, d.Snap(ctx), Options{App: true}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"chat": "anthropic/claude-sonnet-5-5", "big": "anthropic/claude-sonnet-5-5",
		"small": "anthropic/claude-haiku-5-5", "phi": "anthropic/claude-haiku-5-5", "vision": "anthropic/claude-sonnet-5-5",
		"extraction": "anthropic/claude-sonnet-5-5", "offline": "local/qwen3.5-4b", "local": "local/qwen3.5-4b",
		"jev": "local/openjev-9b-q4", "decider": "local/openjev-9b-q4"}
	for a, m := range want {
		if got := aliasModel(t, pool, a); got != m {
			t.Errorf("%s = %q, want %q", a, got, m)
		}
	}
	st := Load(ctx, pool)
	for _, r := range Roles {
		if st.Mode(r.ID).Pinned() {
			t.Errorf("%s pinned after the migration", r.ID)
		}
	}
	if v := setting(pool, "default_model"); v != "chat" {
		t.Errorf("default_model %q", v)
	}
	ref, err := llm.Resolve(ctx, pool, "role:chat", "")
	if err != nil || ref.Model != "anthropic/claude-sonnet-5-5" || ref.Alias != "chat" {
		t.Errorf("role:chat → %+v %v", ref, err)
	}
	var mine, grunt string
	pool.QueryRow(ctx, "SELECT model FROM agents WHERE name='mine'").Scan(&mine)
	if mine != "anthropic/claude-opus-5-5" {
		t.Errorf("an agent's own model changed: %q", mine)
	}
	pool.QueryRow(ctx, "SELECT coalesce(model,'') FROM agents WHERE name='dixie'").Scan(&grunt)
	if grunt != "role:chat" {
		t.Errorf("a stock agent without a model: %q", grunt)
	}
	pool.QueryRow(ctx, "SELECT coalesce(model,'') FROM agents WHERE name='grunt'").Scan(&grunt)
	if grunt != "role:small" {
		t.Errorf("grunt: %q", grunt)
	}
	// no alias resolves to a Docker endpoint in the app
	var n int
	pool.QueryRow(ctx, "SELECT count(*) FROM model_aliases WHERE api_base LIKE 'env:%'").Scan(&n)
	if n != 0 {
		t.Errorf("%d env: aliases left in the app", n)
	}
}

// A model the person set on the Models page is pinned. A key added later is only suggested: Automatic roles that
// work keep their models until the person answers ("Let Automatic decide" for one role, "Apply all" for the
// key), and only a role with nothing usable is filled from it (Undo puts it back). A key rejected later moves
// the roles that used it back to what still works, and says why.
func TestApplyKeyAddedLaterAsksFirst(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	lib := library(t, qwen4b)
	ctx := context.Background()
	pool := seeded(t, true, lib)
	pool.Exec(ctx, "INSERT INTO settings(key,value) VALUES('default_model','openai/my-tuned-model')")
	d := f.discoverer(lib, 6144)
	if _, err := Apply(ctx, pool, d.Snap(ctx), Options{App: true}); err != nil {
		t.Fatal(err)
	}
	if m := Load(ctx, pool).Mode("chat"); !m.Pinned() || m.Model != "openai/my-tuned-model" {
		t.Errorf("chat %+v", m)
	}
	if aliasModel(t, pool, "small") != "local/qwen3.5-4b" || aliasModel(t, pool, "vision") != "" {
		t.Errorf("without keys: small %q vision %q", aliasModel(t, pool, "small"), aliasModel(t, pool, "vision"))
	}
	// the offline role pinned to the local model by hand, then a key is added
	snap := d.Snap(ctx)
	if err := PinID(ctx, pool, snap, "offline", "local/qwen3.5-4b"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HF_TOKEN", "good-hf")
	snap = d.Snap(ctx)
	if _, err := Apply(ctx, pool, snap, Options{App: true}); err != nil {
		t.Fatal(err)
	}
	// small works on the local model: it stays until the person answers; vision had nothing: filled, with Undo
	if aliasModel(t, pool, "small") != "local/qwen3.5-4b" {
		t.Errorf("small switched to the new key without asking: %q", aliasModel(t, pool, "small"))
	}
	if aliasModel(t, pool, "vision") != "huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct" {
		t.Errorf("vision (nothing usable) not filled: %q", aliasModel(t, pool, "vision"))
	}
	if aliasModel(t, pool, "chat") != "openai/my-tuned-model" || aliasModel(t, pool, "offline") != "local/qwen3.5-4b" {
		t.Errorf("pinned roles changed: chat %q offline %q", aliasModel(t, pool, "chat"), aliasModel(t, pool, "offline"))
	}
	offers := Offers(ctx, pool, snap)
	if len(offers) != 1 || offers[0].Filled["vision"].Name == "" || len(offers[0].Filled) != 1 {
		t.Fatalf("the card does not say what was filled: %+v", offers)
	}
	// applying again changes nothing (no creeping switch on the next check)
	if ch, _ := Apply(ctx, pool, snap, Options{App: true}); len(ch) != 0 || aliasModel(t, pool, "small") != "local/qwen3.5-4b" {
		t.Errorf("a second Apply changed %v", ch)
	}
	// "Let Automatic decide" for small: now it may use the key
	if err := Allow(ctx, pool, "huggingface", offers[0].Hash, "small"); err != nil {
		t.Fatal(err)
	}
	Apply(ctx, pool, snap, Options{App: true})
	if aliasModel(t, pool, "small") != "huggingface/baseten/zai-org/GLM-5.3-Flash" {
		t.Errorf("small after Let Automatic decide: %q", aliasModel(t, pool, "small"))
	}
	// the key is rejected later: Automatic falls back to the local model, and says why
	t.Setenv("HF_TOKEN", "revoked")
	d.Forget()
	if _, err := Apply(ctx, pool, d.Snap(ctx), Options{App: true}); err != nil {
		t.Fatal(err)
	}
	if aliasModel(t, pool, "small") != "local/qwen3.5-4b" {
		t.Errorf("after the rejection: small %q", aliasModel(t, pool, "small"))
	}
	if why := Load(ctx, pool).Why["small"]; !strings.Contains(why, "picked again because huggingface/baseten/zai-org/GLM-5.3-Flash can no longer run") {
		t.Errorf("small's why after the rejection: %q", why)
	}
	// back to Automatic
	if err := SetAuto(ctx, pool, "chat"); err != nil {
		t.Fatal(err)
	}
	Apply(ctx, pool, d.Snap(ctx), Options{App: true})
	if aliasModel(t, pool, "chat") != "local/qwen3.5-4b" {
		t.Errorf("chat back on Automatic: %q", aliasModel(t, pool, "chat"))
	}
}

// The first key on a fresh install: every role has nothing usable, so they are filled from it and the card says
// so; Undo puts a role back and Automatic does not fill it from that key again; "Apply all" lets Automatic use
// the key everywhere.
func TestFirstKeyFillsEmptyRolesWithUndo(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	ctx := context.Background()
	pool := seeded(t, true, nil)
	d := f.discoverer(nil, -1)
	Apply(ctx, pool, d.Snap(ctx), Options{App: true}) // the first start: nothing at all
	if p := d.Snap(ctx); Views(ctx, pool, p)[0].Problem == "" {
		t.Fatal("chat usable without anything")
	}
	t.Setenv("ANTHROPIC_API_KEY", "good-a")
	snap := d.Snap(ctx)
	if _, err := Apply(ctx, pool, snap, Options{App: true}); err != nil {
		t.Fatal(err)
	}
	ref, err := llm.Resolve(ctx, pool, "role:chat", "")
	if err != nil || ref.Model != "anthropic/claude-sonnet-5-5" {
		t.Errorf("chat after the first key: %+v %v", ref, err)
	}
	o := Offers(ctx, pool, snap)
	if len(o) != 1 || o[0].Filled["chat"].Model != "anthropic/claude-sonnet-5-5" || o[0].Filled["small"].Model != "anthropic/claude-haiku-5-5" {
		t.Fatalf("filled roles on the card: %+v", o)
	}
	if err := Undo(ctx, pool, "vision"); err != nil {
		t.Fatal(err)
	}
	Apply(ctx, pool, snap, Options{App: true})
	if aliasModel(t, pool, "vision") != "" {
		t.Errorf("vision refilled after Undo: %q", aliasModel(t, pool, "vision"))
	}
	if err := Undo(ctx, pool, "vision"); !errors.Is(err, ErrNoFill) {
		t.Errorf("a second Undo: %v", err)
	}
	// Apply all: the key is allowed; the card goes
	if err := Allow(ctx, pool, "anthropic", o[0].Hash, ""); err != nil {
		t.Fatal(err)
	}
	Answer(ctx, pool, "anthropic", o[0].Hash)
	if len(Offers(ctx, pool, snap)) != 0 || len(Load(ctx, pool).Filled) != 0 {
		t.Errorf("after the answer: offers %+v filled %+v", Offers(ctx, pool, snap), Load(ctx, pool).Filled)
	}
	if aliasModel(t, pool, "chat") != "anthropic/claude-sonnet-5-5" {
		t.Errorf("the answer changed chat: %q", aliasModel(t, pool, "chat"))
	}
}

// Oliver's development box: the generic agents with their seeded tools, the profile's curator as seeded
// before the trim, default_model set by hand to his "sonnet" alias, the stock aliases with their env
// endpoints (one set, two not). After the start (Tidy, then the roles' migration and Apply): no tool list and
// no existing alias changed, chat resolves to Sonnet (Pinned), extraction keeps the "small" model it used, and
// only the current agent moved from a generic agent to the profile's default.
func TestDevBoxUnchangedAfterMigration(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	ctx := context.Background()
	pool := seeded(t, false, nil)
	p, err := profile.Load(config.Load(), "invisible-college")
	if err != nil {
		t.Fatal(err)
	}
	oldCurator := agent.ExpandToolPresets([]string{"read_only", "kb_write", "analysis", "graph", "graph_admin", "verify", "archives", "models",
		"jobs", "integrations", "web_search", "http_get", "delegate", "board"})
	for _, a := range agent.ProfileAgents(p.Agents) {
		tools := a.Tools
		if a.Name == "curator" {
			tools = oldCurator
		}
		if _, err := pool.Exec(ctx, "INSERT INTO agents(name, model, system_prompt, tools) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING",
			a.Name, a.Model, a.SystemPrompt, tools); err != nil {
			t.Fatal(err)
		}
	}
	pool.Exec(ctx, "INSERT INTO model_aliases(alias, model, tool_mode, description) VALUES('sonnet', 'anthropic/claude-sonnet-5-5', 'native', 'set by hand')")
	pool.Exec(ctx, "INSERT INTO settings(key,value) VALUES('default_model','sonnet'), ('current_agent:college','dixie')")
	t.Setenv("JEV_API_BASE", "http://127.0.0.1:9/v1") // OFFLINE_API_BASE and PHI_API_BASE unset
	t.Setenv("HF_TOKEN", "good-hf")
	t.Setenv("ANTHROPIC_API_KEY", "good-a")
	tools := func() map[string]string {
		out := map[string]string{}
		rows, _ := pool.Query(ctx, "SELECT name, array_to_string(coalesce(tools,'{}'), ',') FROM agents")
		for rows.Next() {
			var n, ts string
			rows.Scan(&n, &ts)
			out[n] = ts
		}
		rows.Close()
		return out
	}
	aliases := func() map[string]string {
		out := map[string]string{}
		rows, _ := pool.Query(ctx, "SELECT alias, model||'|'||coalesce(api_base,'')||'|'||tool_mode||'|'||description FROM model_aliases")
		for rows.Next() {
			var a, v string
			rows.Scan(&a, &v)
			out[a] = v
		}
		rows.Close()
		return out
	}
	toolsBefore, aliasesBefore := tools(), aliases()
	if len(toolsBefore) < 8 || len(aliasesBefore) < 8 {
		t.Fatalf("fixture: %d agents, %d aliases", len(toolsBefore), len(aliasesBefore))
	}
	// what serve does: Tidy (development layout), then the roles
	if err := agent.Tidy(ctx, pool, p.Agents, p.Name, p.DefaultAgent, p.Conversation, false); err != nil {
		t.Fatal(err)
	}
	d := f.discoverer(nil, -1)
	for i := 0; i < 2; i++ {
		if _, err := Apply(ctx, pool, d.Snap(ctx), Options{}); err != nil {
			t.Fatal(err)
		}
	}
	for n, ts := range tools() {
		if toolsBefore[n] != ts {
			t.Errorf("%s's tools changed:\n%s\n→ %s", n, toolsBefore[n], ts)
		}
	}
	after := aliases()
	for a, v := range aliasesBefore {
		if after[a] != v {
			t.Errorf("alias %s changed: %q → %q", a, v, after[a])
		}
	}
	if m := Load(ctx, pool).Mode("chat"); !m.Pinned() || m.Model != "anthropic/claude-sonnet-5-5" {
		t.Errorf("chat %+v", m)
	}
	for _, name := range []string{"role:chat", "chat", setting(pool, "default_model")} {
		if ref, err := llm.Resolve(ctx, pool, name, ""); err != nil || ref.Model != "anthropic/claude-sonnet-5-5" {
			t.Errorf("%s → %+v %v", name, ref, err)
		}
	}
	var curator agent.Agent
	if curator, err = agent.GetAgentByName(ctx, pool, "curator"); err == nil {
		if ref, err := agent.ResolveModel(ctx, pool, curator, setting(pool, "default_model")); err != nil || ref.Model != "anthropic/claude-sonnet-5-5" {
			t.Errorf("the curator's model → %+v %v", ref, err)
		}
	} else {
		t.Fatal(err)
	}
	if ref, err := llm.Resolve(ctx, pool, "role:extraction", ""); err != nil || ref.Model != "huggingface/baseten/zai-org/GLM-5.3-Flash" {
		t.Errorf("role:extraction → %+v %v", ref, err)
	}
	if v := setting(pool, "current_agent:college"); v != "curator" {
		t.Errorf("current agent %q, want the profile's default", v)
	}
}

// On the development box an alias someone configured (the seed's, with its env endpoint set) is kept while it
// works, and an unset default stays what it was.
func TestApplyDevBoxKeepsConfigured(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	ctx := context.Background()
	pool := seeded(t, false, nil)
	t.Setenv("JEV_API_BASE", "http://127.0.0.1:9/v1")
	t.Setenv("HF_TOKEN", "good-hf")
	t.Setenv("ANTHROPIC_API_KEY", "good-a")
	d := f.discoverer(nil, -1)
	if _, err := Apply(ctx, pool, d.Snap(ctx), Options{}); err != nil {
		t.Fatal(err)
	}
	if aliasModel(t, pool, "jev") != "openai/minicpm5-2b" || aliasModel(t, pool, "small") != "huggingface/baseten/zai-org/GLM-5.3-Flash" {
		t.Errorf("configured aliases replaced: jev %q small %q", aliasModel(t, pool, "jev"), aliasModel(t, pool, "small"))
	}
	if m := Load(ctx, pool).Mode("chat"); !m.Pinned() || m.Model != agent.DefaultModel() || aliasModel(t, pool, "chat") != agent.DefaultModel() {
		t.Errorf("dev chat %+v %q", m, aliasModel(t, pool, "chat"))
	}
	ref, err := llm.Resolve(ctx, pool, "role:chat", "")
	if err != nil || ref.Model != agent.DefaultModel() {
		t.Errorf("role:chat %+v %v", ref, err)
	}
}

// After a key is added: its suggestions appear; one applied pins its role; "not now" changes nothing.
func TestOffers(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	lib := library(t, qwen4b)
	ctx := context.Background()
	pool := seeded(t, true, lib)
	d := f.discoverer(lib, 6144)
	Apply(ctx, pool, d.Snap(ctx), Options{App: true})
	if o := Offers(ctx, pool, d.Snap(ctx)); len(o) != 0 {
		t.Fatalf("offers without a key: %+v", o)
	}
	t.Setenv("HF_TOKEN", "good-hf")
	snap := d.Snap(ctx)
	offers := Offers(ctx, pool, snap)
	if len(offers) != 1 || offers[0].Provider.ID != "huggingface" {
		t.Fatalf("offers %+v", offers)
	}
	byRole := map[string]Suggestion{}
	for _, s := range offers[0].Suggestions {
		byRole[s.Role.ID] = s
	}
	if byRole["chat"].Model.Model != "huggingface/zai-org/GLM-5.3" || byRole["vision"].Model.Model != "huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct" ||
		byRole["small"].Model.Model != "huggingface/baseten/zai-org/GLM-5.3-Flash" || !byRole["chat"].Replaces {
		t.Errorf("suggestions %+v", byRole)
	}
	if _, ok := byRole["decision"]; ok {
		t.Errorf("a decision suggestion from a provider without logprobs")
	}
	before := aliasModel(t, pool, "chat")
	if err := Answer(ctx, pool, "huggingface", offers[0].Hash); err != nil { // "Not now"
		t.Fatal(err)
	}
	if len(Offers(ctx, pool, snap)) != 0 || aliasModel(t, pool, "chat") != before || Load(ctx, pool).Mode("chat").Pinned() {
		t.Errorf("not now changed something")
	}
	// a new key brings them back; "use for this role" pins it
	t.Setenv("HF_TOKEN", "good-hf-2")
	snap = d.Snap(ctx)
	offers = Offers(ctx, pool, snap)
	if len(offers) != 1 {
		t.Fatalf("a changed key: %+v", offers)
	}
	for _, s := range offers[0].Suggestions {
		if s.Role.ID == "small" {
			if err := Pin(ctx, pool, "small", s.Model); err != nil {
				t.Fatal(err)
			}
		}
	}
	if m := Load(ctx, pool).Mode("small"); !m.Pinned() || aliasModel(t, pool, "small") != "huggingface/baseten/zai-org/GLM-5.3-Flash" {
		t.Errorf("small after use: %+v %q", m, aliasModel(t, pool, "small"))
	}
	// a pinned role is offered as "you chose X; switch?"
	for _, s := range Offers(ctx, pool, snap)[0].Suggestions {
		if s.Role.ID == "small" && (!s.Pinned || s.Replaces) {
			t.Errorf("pinned small suggestion %+v", s)
		}
	}
}

// A fresh install whose first key is Hugging Face: the migration's stand-in for chat (GLM-5.3 on Hugging Face)
// is not a choice, so chat counts as filled from the new key (on the card, with Undo); Undo leaves chat with
// no model rather than the stand-in.
func TestFirstKeyHuggingFaceChatStandIn(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	ctx := context.Background()
	pool := seeded(t, true, nil)
	d := f.discoverer(nil, -1)
	Apply(ctx, pool, d.Snap(ctx), Options{App: true})
	t.Setenv("HF_TOKEN", "good-hf")
	snap := d.Snap(ctx)
	Apply(ctx, pool, snap, Options{App: true})
	st := Load(ctx, pool)
	if st.Filled["chat"].Model != "huggingface/zai-org/GLM-5.3" {
		t.Fatalf("chat not reported as filled: %+v", st.Filled)
	}
	if err := Undo(ctx, pool, "chat"); err != nil {
		t.Fatal(err)
	}
	Apply(ctx, pool, snap, Options{App: true})
	if _, err := llm.Resolve(ctx, pool, "role:chat", ""); err == nil {
		t.Errorf("role:chat resolves after Undo: %q %q", aliasModel(t, pool, "chat"), aliasModel(t, pool, "big"))
	}
}
