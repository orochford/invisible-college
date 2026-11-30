package modelroles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/llm"
	"dixie/internal/localmodels"
)

// settingKey holds State in each research area's database.
const settingKey = "model_roles"

// RoleMode is a role's setting: Automatic, or Pinned to one model.
type RoleMode struct {
	Mode     string `json:"mode"` // auto | pinned
	Model    string `json:"model,omitempty"`
	APIBase  string `json:"api_base,omitempty"`
	ToolMode string `json:"tool_mode,omitempty"`
}

// Pinned reports whether the person chose the model.
func (r RoleMode) Pinned() bool { return r.Mode == "pinned" }

// State is the roles' settings in one database.
type State struct {
	Migrated bool                `json:"migrated"`
	Roles    map[string]RoleMode `json:"roles"`
	// Written: alias -> the model (Model.ID) the app last wrote there. An alias still holding it is the app's to
	// change; anything else in it was configured by someone and is kept while it works.
	Written map[string]string `json:"written"`
	Why     map[string]string `json:"why"`  // role -> why Automatic has what it has
	Seen    map[string]string `json:"seen"` // provider -> the key (KeyHash) whose suggestions were answered
}

func (s *State) init() {
	if s.Roles == nil {
		s.Roles = map[string]RoleMode{}
	}
	if s.Written == nil {
		s.Written = map[string]string{}
	}
	if s.Why == nil {
		s.Why = map[string]string{}
	}
	if s.Seen == nil {
		s.Seen = map[string]string{}
	}
}

// Mode is a role's mode (Automatic when never set).
func (s State) Mode(role string) RoleMode {
	if m, ok := s.Roles[role]; ok && m.Mode != "" {
		return m
	}
	return RoleMode{Mode: "auto"}
}

// Load reads the state ("" = a database the roles have not been set up in).
func Load(ctx context.Context, pool *pgxpool.Pool) State {
	var st State
	var raw string
	if pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", settingKey).Scan(&raw) == nil {
		json.Unmarshal([]byte(raw), &st)
	}
	st.init()
	return st
}

func save(ctx context.Context, q execer, st State) error {
	b, _ := json.Marshal(st)
	_, err := q.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
		settingKey, string(b))
	return err
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Snapshot is what is available now: every model, and the providers' keys.
type Snapshot struct {
	Models []Model
	Keys   map[string]KeyState
}

// Snap discovers what is available.
func (d *Discoverer) Snap(ctx context.Context) Snapshot {
	models := d.Discover(ctx)
	return Snapshot{Models: models, Keys: d.Keys(ctx)}
}

// Find is the model with this id (model string, "@base" when it has one).
func (s Snapshot) Find(id string) (Model, bool) {
	for _, m := range s.Models {
		if m.ID() == id || (m.APIBase == "" && m.Model == id) {
			return m, true
		}
	}
	return Model{}, false
}

// aliasRow is one model_aliases row.
type aliasRow struct {
	Alias, Model, APIBase, ToolMode, Desc string
}

func (a aliasRow) id() string {
	if a.APIBase != "" {
		return a.Model + "@" + a.APIBase
	}
	return a.Model
}

func getAlias(ctx context.Context, q pgx.Tx, alias string) (aliasRow, bool) {
	var r aliasRow
	err := q.QueryRow(ctx, `SELECT alias, model, coalesce(api_base,''), tool_mode, description FROM model_aliases WHERE alias=$1`, alias).
		Scan(&r.Alias, &r.Model, &r.APIBase, &r.ToolMode, &r.Desc)
	return r, err == nil
}

// Usable says whether what an alias row points at can run now ("" = yes, else why not).
func (s Snapshot) Usable(model, apiBase string) string {
	if strings.HasPrefix(apiBase, "env:") {
		if os.Getenv(apiBase[4:]) == "" {
			return "its server address (" + apiBase[4:] + ") is not set"
		}
		return ""
	}
	if apiBase != "" {
		return "" // a server someone pointed it at: assumed up
	}
	if llm.IsLocalModel(model) {
		m, ok := localmodels.LibraryModel(model)
		if !ok {
			return "the local model is not installed"
		}
		if _, err := os.Stat(m.Path); err != nil {
			return "the local model's file is gone"
		}
		return ""
	}
	if m, ok := s.Find(model); ok && !m.Available {
		return m.Status
	}
	prefix, _, _ := cutPrefix(model)
	for _, p := range Providers {
		if p.ID == prefix || (prefix == "" && p.ID == "openai") {
			ks := s.Keys[p.ID]
			if !ks.Set {
				return "needs " + article(p.Label) + " " + p.Label + " key (" + p.KeyVar + ")"
			}
			if ks.Status == "rejected" {
				return "the " + p.Label + " key was rejected"
			}
			return ""
		}
	}
	if v, err := llm.MissingKey(llm.Ref(model)); err != nil {
		return err.Error()
	} else if v != "" {
		return "needs " + v
	}
	return ""
}

func writeAlias(ctx context.Context, tx pgx.Tx, alias string, m Model, desc string) error {
	var base any
	if m.APIBase != "" {
		base = m.APIBase
	}
	var pin, pout any
	if m.PriceIn > 0 || m.PriceOut > 0 {
		pin, pout = m.PriceIn, m.PriceOut
	}
	mode := m.ToolMode
	if mode == "" {
		mode = "native"
	}
	_, err := tx.Exec(ctx, `INSERT INTO model_aliases(alias, model, api_base, tool_mode, price_in, price_out, description)
		VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (alias) DO UPDATE SET model=EXCLUDED.model, api_base=EXCLUDED.api_base,
		tool_mode=EXCLUDED.tool_mode, price_in=EXCLUDED.price_in, price_out=EXCLUDED.price_out, description=EXCLUDED.description`,
		alias, m.Model, base, mode, pin, pout, desc)
	return err
}

// Options are how Apply treats an install.
type Options struct {
	// App: an installed app (paths.AppLayout). The stock aliases' Docker endpoints (env:*_API_BASE) and
	// Hugging Face-only defaults are not kept as someone's configuration: roles fill them.
	App bool
}

// stockAlias is the stock definition of alias (seed_defaults.json).
func stockAlias(alias string) (agent.StockAlias, bool) {
	for _, a := range agent.Stock.Aliases {
		if a.Alias == alias {
			return a, true
		}
	}
	return agent.StockAlias{}, false
}

func isStock(r aliasRow) bool {
	a, ok := stockAlias(r.Alias)
	if !ok {
		return false
	}
	base := ""
	if a.APIBase != nil {
		base = *a.APIBase
	}
	return a.Model == r.Model && base == r.APIBase
}

// fromLocalButton: what AdoptLocalModel, the old "Roles for small models" card and the setup wizard wrote.
func fromLocalButton(r aliasRow) bool {
	return (strings.HasPrefix(r.Desc, "Local ") && strings.Contains(r.Desc, " on this computer: ")) ||
		r.Desc == "Found on this computer (setup wizard)"
}

// Apply fills the Automatic roles of one database from snap (migrating it first, once). Pinned roles are not
// touched. An alias someone configured (not written by the app) is kept while it works. It returns what changed.
func Apply(ctx context.Context, pool *pgxpool.Pool, snap Snapshot, o Options) ([]string, error) {
	var changes []string
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(7461001)"); err != nil {
			return err
		}
		st := loadTx(ctx, tx)
		if !st.Migrated {
			if err := migrate(ctx, tx, &st, snap, o); err != nil {
				return err
			}
		}
		for _, r := range Roles {
			if st.Mode(r.ID).Pinned() {
				continue
			}
			c := Pick(r.ID, snap.Models)
			st.Why[r.ID] = c.Why
			for i, alias := range r.Aliases {
				row, ok := getAlias(ctx, tx, alias)
				managed := ok && st.Written[alias] == row.id()
				keep := ok && !managed && snap.Usable(row.Model, row.APIBase) == "" && !(o.App && isStock(row))
				if keep {
					if i == 0 {
						st.Why[r.ID] = "the configured " + alias + " alias works"
					}
					continue
				}
				if c.Model == nil {
					continue // nothing better: what is there stays (and says why it cannot run)
				}
				if ok && row.id() == c.Model.ID() {
					st.Written[alias] = row.id()
					continue
				}
				desc := r.Label + " role, picked automatically: " + c.Model.Name + " (" + c.Why + ")"
				if err := writeAlias(ctx, tx, alias, *c.Model, desc); err != nil {
					return err
				}
				st.Written[alias] = c.Model.ID()
				changes = append(changes, fmt.Sprintf("%s → %s", alias, c.Model.Name))
			}
		}
		return save(ctx, tx, st)
	})
	return changes, err
}

func loadTx(ctx context.Context, tx pgx.Tx) State {
	var st State
	var raw string
	if tx.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", settingKey).Scan(&raw) == nil {
		json.Unmarshal([]byte(raw), &st)
	}
	st.init()
	return st
}

// migrate turns an install from before the roles into roles, once:
//   - aliases the "use this local model" buttons wrote (AdoptLocalModel, the old roles card, the wizard) go back
//     to their stock definition, and their roles are Automatic;
//   - the default chat model setting becomes the "chat" alias: Automatic when nobody chose it (unset, a local
//     model a button set, a model the wizard found), Pinned when someone set it on the Models page; on a
//     development box an unset default is pinned to DIXIE_DEFAULT_MODEL, so nothing changes there;
//   - in an installed app, the stock aliases that point at Docker endpoints (env:*_API_BASE) are removed:
//     roles fill them;
//   - agents with no model of their own use role:chat, and the stock and profile agents still on their seeded
//     "small" or "phi" alias use role:small.
func migrate(ctx context.Context, tx pgx.Tx, st *State, snap Snapshot, o Options) error {
	// the default chat model, before its alias may be restored
	var def string
	tx.QueryRow(ctx, "SELECT value FROM settings WHERE key='default_model'").Scan(&def)
	def = strings.TrimSpace(def)
	auto := def == "" || llm.IsLocalModel(def) || def == "chat" || def == llm.RolePrefix+"chat"
	var pin RoleMode
	if !auto {
		if row, ok := getAlias(ctx, tx, def); ok {
			if fromLocalButton(row) {
				auto = true
			} else {
				pin = RoleMode{Mode: "pinned", Model: row.Model, APIBase: row.APIBase, ToolMode: row.ToolMode}
			}
		} else {
			pin = RoleMode{Mode: "pinned", Model: def, ToolMode: "native"}
		}
	}
	if auto && def == "" && !o.App {
		pin = RoleMode{Mode: "pinned", Model: agent.DefaultModel(), ToolMode: "native"}
		auto = false
	}
	// the buttons' aliases
	rows, err := tx.Query(ctx, `SELECT alias, model, coalesce(api_base,''), tool_mode, description FROM model_aliases`)
	if err != nil {
		return err
	}
	var all []aliasRow
	for rows.Next() {
		var r aliasRow
		if err := rows.Scan(&r.Alias, &r.Model, &r.APIBase, &r.ToolMode, &r.Desc); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	rows.Close()
	for _, r := range all {
		stock, isStockAlias := stockAlias(r.Alias)
		if fromLocalButton(r) && isStockAlias {
			if _, err := tx.Exec(ctx, `UPDATE model_aliases SET model=$2, api_base=$3, tool_mode=$4, description=$5,
				price_in=NULL, price_out=NULL WHERE alias=$1`, r.Alias, stock.Model, stock.APIBase, stock.ToolMode, stock.Description); err != nil {
				return err
			}
			base := ""
			if stock.APIBase != nil {
				base = *stock.APIBase
			}
			r = aliasRow{Alias: r.Alias, Model: stock.Model, APIBase: base, ToolMode: stock.ToolMode}
		}
		if o.App && isStock(r) && strings.HasPrefix(r.APIBase, "env:") {
			if _, err := tx.Exec(ctx, "DELETE FROM model_aliases WHERE alias=$1", r.Alias); err != nil {
				return err
			}
		}
	}
	// the chat alias: the pinned model, or for now what chat used (Apply picks right after)
	if !auto {
		st.Roles["chat"] = pin
		if err := writeAlias(ctx, tx, "chat", Model{Model: pin.Model, APIBase: pin.APIBase, ToolMode: pin.ToolMode},
			"Chat role, pinned: "+pin.Model); err != nil {
			return err
		}
	} else {
		st.Roles["chat"] = RoleMode{Mode: "auto"}
		if _, ok := getAlias(ctx, tx, "chat"); !ok {
			placeholder := Model{Model: agent.DefaultModel(), ToolMode: "native"}
			if err := writeAlias(ctx, tx, "chat", placeholder, "Chat role, picked automatically"); err != nil {
				return err
			}
			st.Written["chat"] = placeholder.ID()
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO settings(key, value) VALUES('default_model', 'chat')
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`); err != nil {
		return err
	}
	// agents
	if _, err := tx.Exec(ctx, `UPDATE agents SET model=$1 WHERE model IS NULL OR model=''`, Ref("chat")); err != nil {
		return err
	}
	seeded := map[string]bool{}
	for _, a := range agent.Stock.Agents {
		if a.Model != nil && (*a.Model == "small" || *a.Model == "phi") {
			seeded[a.Name] = true
		}
	}
	names := make([]string, 0, len(seeded))
	for n := range seeded {
		names = append(names, n)
	}
	if _, err := tx.Exec(ctx, `UPDATE agents SET model=$1 WHERE model IN ('small', 'phi') AND (name = ANY($2) OR name='copyist')`,
		Ref("small"), names); err != nil {
		return err
	}
	st.Migrated = true
	return nil
}

// Pin sets role to model (Pinned): its aliases the app manages, and its primary alias, hold it from now on.
func Pin(ctx context.Context, pool *pgxpool.Pool, role string, m Model) error {
	r, ok := RoleByID(role)
	if !ok {
		return fmt.Errorf("no role %q", role)
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		st := loadTx(ctx, tx)
		st.Roles[role] = RoleMode{Mode: "pinned", Model: m.Model, APIBase: m.APIBase, ToolMode: m.ToolMode}
		st.Why[role] = "you chose it"
		name := m.Name
		if name == "" {
			name = m.Model
		}
		for i, alias := range r.Aliases {
			row, ok := getAlias(ctx, tx, alias)
			if i > 0 && ok && st.Written[alias] != row.id() {
				continue // configured by someone: kept
			}
			if err := writeAlias(ctx, tx, alias, m, r.Label+" role, pinned: "+name); err != nil {
				return err
			}
			st.Written[alias] = m.ID()
		}
		return save(ctx, tx, st)
	})
}

// SetAuto makes role Automatic again (Apply then picks its model).
func SetAuto(ctx context.Context, pool *pgxpool.Pool, role string) error {
	if _, ok := RoleByID(role); !ok {
		return fmt.Errorf("no role %q", role)
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		st := loadTx(ctx, tx)
		st.Roles[role] = RoleMode{Mode: "auto"}
		// what the pin wrote is the app's to change
		for _, alias := range mustRole(role).Aliases {
			if row, ok := getAlias(ctx, tx, alias); ok && strings.Contains(row.Desc, " role, pinned: ") {
				st.Written[alias] = row.id()
			}
		}
		return save(ctx, tx, st)
	})
}

func mustRole(id string) Role {
	r, _ := RoleByID(id)
	return r
}

// View is one role as the pages show it.
type View struct {
	Role    Role
	Mode    RoleMode
	Model   string // the model string its primary alias holds ("" = none)
	APIBase string
	Name    string // its display name
	Why     string
	Problem string // why it cannot run ("" = it can)
}

// Label is "Claude Sonnet 5.5", or the model string, or "nothing".
func (v View) Label() string {
	switch {
	case v.Name != "":
		return v.Name
	case v.Model != "":
		return v.Model
	}
	return "nothing yet"
}

// Views are the roles of one database, resolved against snap.
func Views(ctx context.Context, pool *pgxpool.Pool, snap Snapshot) []View {
	st := Load(ctx, pool)
	var out []View
	for _, r := range Roles {
		v := View{Role: r, Mode: st.Mode(r.ID), Why: st.Why[r.ID]}
		for _, alias := range llm.RoleAliases[r.ID] {
			var model, base string
			if pool.QueryRow(ctx, "SELECT model, coalesce(api_base,'') FROM model_aliases WHERE alias=$1", alias).Scan(&model, &base) == nil {
				v.Model, v.APIBase = model, base
				break
			}
		}
		if v.Model == "" {
			v.Problem = "no model"
			if v.Why != "" {
				v.Problem = v.Why
			}
		} else {
			id := v.Model
			if v.APIBase != "" {
				id += "@" + v.APIBase
			}
			if m, ok := snap.Find(id); ok {
				v.Name = m.Name
			} else if llm.IsLocalModel(v.Model) {
				if lm, ok := localmodels.LibraryModel(v.Model); ok {
					v.Name = lm.Label
				}
			}
			v.Problem = snap.Usable(v.Model, v.APIBase)
		}
		if v.Mode.Pinned() {
			v.Why = "you chose it"
		}
		out = append(out, v)
	}
	return out
}

// ViewOf finds a role in views.
func ViewOf(views []View, role string) View {
	for _, v := range views {
		if v.Role.ID == role {
			return v
		}
	}
	return View{}
}

// ── suggestions after a key is added ─────────────────────────────────────────────────────────────────────

// Suggestion is one role's suggested model from a provider whose key was just added.
type Suggestion struct {
	Role     Role
	Model    Model
	Current  string // the role's model now
	Pinned   bool   // the person chose the current model
	Replaces bool   // the suggestion differs from the current model
}

// Offer is a provider whose new key works, with its suggestions.
type Offer struct {
	Provider    Provider
	Hash        string
	Suggestions []Suggestion
}

// Offers are the providers whose key works and whose suggestions have not been answered for this key yet.
func Offers(ctx context.Context, pool *pgxpool.Pool, snap Snapshot) []Offer {
	st := Load(ctx, pool)
	views := Views(ctx, pool, snap)
	var out []Offer
	for _, p := range Providers {
		ks := snap.Keys[p.ID]
		if ks.Status != "ok" || st.Seen[p.ID] == ks.Hash {
			continue
		}
		o := Offer{Provider: p, Hash: ks.Hash}
		for _, r := range Roles {
			for _, m := range snap.Models {
				if m.Provider != p.ID || !m.Available || !contains(m.Suggest, r.ID) {
					continue
				}
				if ok, _ := m.Can(r.ID); !ok {
					continue
				}
				v := ViewOf(views, r.ID)
				o.Suggestions = append(o.Suggestions, Suggestion{Role: r, Model: m, Current: v.Label(), Pinned: v.Mode.Pinned(),
					Replaces: v.Model != m.Model || v.APIBase != m.APIBase})
				break
			}
		}
		if len(o.Suggestions) > 0 {
			out = append(out, o)
		}
	}
	return out
}

// Answer records that a provider's suggestions were answered (applied or "not now") for its current key.
func Answer(ctx context.Context, pool *pgxpool.Pool, provider, hash string) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		st := loadTx(ctx, tx)
		st.Seen[provider] = hash
		return save(ctx, tx, st)
	})
}

// ErrNoModel: the model is not in the list of available models.
var ErrNoModel = errors.New("that model is not available")

// PinID pins role to the available model with this id.
func PinID(ctx context.Context, pool *pgxpool.Pool, snap Snapshot, role, id string) error {
	m, ok := snap.Find(id)
	if !ok || !m.Available {
		return ErrNoModel
	}
	if ok, why := m.Can(role); !ok {
		return fmt.Errorf("%s cannot be the %s model: it %s", m.Name, role, why)
	}
	return Pin(ctx, pool, role, m)
}
