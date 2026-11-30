package web

// System > Models: the model roles (internal/modelroles). The Roles card (each role Automatic or Pinned, what it
// uses now and why, a Test button), the suggestions after a key is added, the list of every model this install
// could use (by provider, with why one is unavailable), and the model menus (roles, and an agent's model).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"dixie/internal/llm"
	"dixie/internal/modelroles"
	"dixie/internal/paths"
	"dixie/internal/setup"
)

// Roles is the discoverer the pages use (tests replace it with one pointed at fake providers).
var Roles = modelroles.Default

// ApplyRoles fills the Automatic roles of every area from what is available now (each database once).
func ApplyRoles(ctx context.Context, servers []*Server) ([]string, error) {
	snap := Roles.Snap(ctx)
	seen := map[any]bool{}
	var all []string
	for _, s := range servers {
		if s == nil || s.Pool == nil || seen[s.Pool] {
			continue
		}
		seen[s.Pool] = true
		ch, err := modelroles.Apply(ctx, s.Pool, snap, modelroles.Options{App: paths.AppLayout()})
		if err != nil {
			return all, err
		}
		all = append(all, ch...)
	}
	return all, nil
}

// forEachPool runs f on every area's database once.
func (s *Server) forEachPool(f func(*Server) error) error {
	seen := map[any]bool{}
	for _, sv := range s.allServers() {
		if sv == nil || sv.Pool == nil || seen[sv.Pool] {
			continue
		}
		seen[sv.Pool] = true
		if err := f(sv); err != nil {
			return err
		}
	}
	return nil
}

// roleChoices are the options of a model menu: every model by provider, those that cannot do role disabled
// with the reason. cur is the selected value ("" = none).
func roleChoices(snap modelroles.Snapshot, role, cur string, forAgent bool) string {
	var b strings.Builder
	groups := map[string][]modelroles.Model{}
	var order []string
	for _, m := range snap.Models {
		if _, ok := groups[m.ProviderLabel]; !ok {
			order = append(order, m.ProviderLabel)
		}
		groups[m.ProviderLabel] = append(groups[m.ProviderLabel], m)
	}
	for _, g := range order {
		b.WriteString(`<optgroup label="` + H(g) + `">`)
		for _, m := range groups[g] {
			why := ""
			switch ok, cant := m.Can(role); {
			case !m.Available:
				why = m.Status
			case !ok:
				why = cant
			}
			label := m.Name + " · " + m.Cost
			if m.FitNote != "" {
				label += " · " + m.FitNote
			}
			val := m.ID()
			if forAgent {
				val = m.Model
				if m.APIBase != "" {
					val = m.ID() // saved as an alias for the server (saveAgent)
				}
			}
			dis := ""
			if why != "" {
				label += " (" + why + ")"
				dis = " disabled"
			}
			b.WriteString(`<option value="` + H(val) + `"` + selected(cur, val) + dis + `>` + H(label) + `</option>`)
		}
		b.WriteString(`</optgroup>`)
	}
	return b.String()
}

var (
	roleTestMu  sync.Mutex
	roleTestRes = map[string]string{}
)

// rolesCard is the Roles card at the top of System > Models.
func (s *Server) rolesCard(ctx context.Context, t string, snap modelroles.Snapshot) string {
	views := modelroles.Views(ctx, s.Pool, snap)
	var b strings.Builder
	b.WriteString(`<style>.roles td:first-child{width:22%}.roles td:nth-child(2){width:30%}.rolef{display:flex;gap:6px;flex-wrap:wrap;align-items:center}.rolef select{max-width:100%;width:22rem}</style>`)
	b.WriteString(`<section class="card" id="roles"><h2>Roles</h2><p class="note">What each job uses. <b>Automatic</b> picks the best model available (a hosted model whose key works, else one that runs on this computer) and picks again when a model is added or stops working; a key you add is suggested first, and roles move to it when you say so. A model you choose stays until you change it.</p>`)
	b.WriteString(`<div class="tblwrap" style="margin-top:8px"><table class="tbl roles"><thead><tr><th>Role</th><th>Uses now</th><th>Change</th></tr></thead><tbody>`)
	for _, v := range views {
		now := `<b>` + H(v.Label()) + `</b>`
		if v.Model != "" {
			now += ` <span class="mono note">` + H(v.Model) + `</span>`
		}
		mode := `<span class="pill muted">Automatic</span>`
		if v.Mode.Pinned() {
			mode = `<span class="pill info">Pinned</span>`
		}
		state := `<span class="pill dot ok">ready</span>`
		if v.Problem != "" {
			state = `<span class="pill dot bad">nothing usable</span> <span class="note">` + H(v.Problem) + `</span>`
			if v.Role.ID == "vision" || v.Role.ID == "decision" {
				state = `<span class="pill warn">not set</span> <span class="note">` + H(v.Problem) + `</span>`
			}
		}
		roleTestMu.Lock()
		tr := roleTestRes[v.Role.ID]
		roleTestMu.Unlock()
		if tr != "" {
			state += `<div class="note">test: ` + H(tr) + `</div>`
		}
		why := ""
		if v.Why != "" {
			why = `<div class="note">` + H(v.Why) + `</div>`
		}
		auto := "Automatic"
		if !v.Mode.Pinned() {
			auto += " (now " + v.Label() + ")"
		}
		cur := "auto"
		if v.Mode.Pinned() {
			cur = v.Mode.Model
			if v.Mode.APIBase != "" {
				cur += "@" + v.Mode.APIBase
			}
		}
		fmt.Fprintf(&b, `<tr data-role="%s"><td><b>%s</b><div class="note">%s</div></td><td>%s %s %s%s</td><td><form class="rolef" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="role" value="%s"><select name="choice" aria-label="%s model"><option value="auto"%s>%s</option>%s</select> <button class="btn ghost" name="do" value="role_set">Save</button> <button class="btn ghost" name="do" value="role_test">Test</button></form></td></tr>`,
			H(v.Role.ID), H(v.Role.Label), H(v.Role.What), now, mode, state, why, H(Q(t, "/system/models")), H(t), H(v.Role.ID), H(v.Role.Label),
			selected(cur, "auto"), H(auto), roleChoices(snap, v.Role.ID, cur, false))
	}
	b.WriteString(`</tbody></table></div><p class="note" style="margin-top:6px">Embeddings and re-ranking for search run on this computer: see Search models below.</p></section>`)
	return b.String()
}

// offersCard: the suggestions for the roles after a key was added and checked ("" = none pending).
func (s *Server) offersCard(ctx context.Context, t string, snap modelroles.Snapshot) string {
	var b strings.Builder
	for _, o := range modelroles.Offers(ctx, s.Pool, snap) {
		note := "Nothing changes until you choose: your roles keep their models."
		if len(o.Filled) > 0 {
			note = "Only the roles that had nothing that could run were given its models (Undo below); the others keep theirs until you choose."
		}
		fmt.Fprintf(&b, `<section class="card offer" data-provider="%s"><h2>%s key works. Suggested models for your roles:</h2><p class="note">%s</p>`,
			H(o.Provider.ID), H(o.Provider.Label), H(note))
		for _, r := range modelroles.Roles {
			f, ok := o.Filled[r.ID]
			if !ok {
				continue
			}
			fmt.Fprintf(&b, `<form class="filled" method="post" action="%s" style="margin-top:6px"><input type="hidden" name="t" value="%s"><input type="hidden" name="role" value="%s"><span>Chosen for you: <b>%s</b> had no model that could run, so it now uses <b>%s</b>.</span> <button class="btn ghost" name="do" value="offer_undo">Undo</button></form>`,
				H(Q(t, "/system/models")), H(t), H(r.ID), H(r.Label), H(f.Name))
		}
		b.WriteString(`<div class="tblwrap" style="margin-top:8px"><table class="tbl"><tbody>`)
		for _, sg := range o.Suggestions {
			now := "now: " + sg.Current
			if sg.Pinned {
				now = "you chose " + sg.Current + "; switch?"
			}
			if !sg.Replaces {
				now = "already in use"
			}
			fmt.Fprintf(&b, `<tr><td><b>%s</b></td><td><b>%s</b> <span class="mono note">%s</span><div class="note">%s · %s · %s</div></td><td style="white-space:nowrap"><form class="inline" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="role" value="%s"><input type="hidden" name="choice" value="%s"><input type="hidden" name="provider" value="%s"><input type="hidden" name="hash" value="%s"><button class="btn ghost" name="do" value="offer_use">Use for this role</button> <button class="btn ghost" name="do" value="offer_auto">Let Automatic decide</button></form></td></tr>`,
				H(sg.Role.Label), H(sg.Model.Name), H(sg.Model.Model), H(sg.Model.Why), H(sg.Model.Cost), H(now), H(Q(t, "/system/models")), H(t),
				H(sg.Role.ID), H(sg.Model.ID()), H(o.Provider.ID), H(o.Hash))
		}
		fmt.Fprintf(&b, `</tbody></table></div><form class="actions" method="post" action="%s" style="margin-top:8px"><input type="hidden" name="t" value="%s"><input type="hidden" name="provider" value="%s"><input type="hidden" name="hash" value="%s"><button class="btn" name="do" value="offer_all">Apply all suggestions</button> <button class="btn ghost" name="do" value="offer_dismiss">Not now</button></form></section>`,
			H(Q(t, "/system/models")), H(t), H(o.Provider.ID), H(o.Hash))
	}
	return b.String()
}

// availableCard: every model this install could use, by provider, with its status; and a form to add a key.
func (s *Server) availableCard(ctx context.Context, t string, snap modelroles.Snapshot) string {
	var b strings.Builder
	b.WriteString(`<section class="card" id="available"><h2>Available models</h2><p class="note">Hosted models need their provider's key (checked with a free model-list call, again when the key changes). Models on this computer cost nothing per use.</p>`)
	b.WriteString(`<div class="tblwrap" style="margin-top:8px"><table class="tbl"><thead><tr><th>Provider</th><th>Model</th><th>Can</th><th>Cost</th><th>Status</th></tr></thead><tbody>`)
	for _, m := range snap.Models {
		var can []string
		if m.Tools {
			can = append(can, "tools")
		} else if m.Local() {
			can = append(can, "tools (json)")
		}
		if m.Vision {
			can = append(can, "images")
		}
		if m.Logprobs {
			can = append(can, "logprobs")
		}
		if m.JEV {
			can = append(can, "decisions (JEV)")
		}
		if m.Ctx > 0 {
			can = append(can, fmt.Sprintf("%dk context", m.Ctx/1000))
		}
		st := `<span class="pill ok">` + H(m.Status) + `</span>`
		if !m.Available {
			st = `<span class="pill muted">` + H(m.Status) + `</span>`
		}
		if m.FitNote != "" {
			st += ` <span class="note">` + H(m.FitNote) + `</span>`
		}
		fmt.Fprintf(&b, `<tr><td>%s</td><td><b>%s</b><div class="mono note">%s</div></td><td>%s</td><td>%s</td><td>%s</td></tr>`,
			H(m.ProviderLabel), H(m.Name), H(m.Model), H(strings.Join(can, ", ")), H(m.Cost), st)
	}
	b.WriteString(`</tbody></table></div>`)
	b.WriteString(`<form class="grid" method="post" action="` + H(Q(t, "/system/models")) + `" style="margin-top:12px"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="key_add"><label>Provider<select name="provider">`)
	for _, p := range modelroles.Providers {
		b.WriteString(`<option value="` + H(p.ID) + `">` + H(p.Label) + `</option>`)
	}
	b.WriteString(`</select></label><label>API key<input type="password" name="key" autocomplete="off" placeholder="paste the key"></label><div class="actions"><button class="btn" type="submit">Add key</button><span class="note">Stored only on this computer, in the settings file. Then you get suggestions for your roles.</span></div></form></section>`)
	return b.String()
}

// rolesPost handles the roles' actions on System > Models (true when it answered).
func (s *Server) rolesPost(w http.ResponseWriter, r *http.Request) bool {
	ctx, f := r.Context(), r.PostForm
	page := "/system/models"
	role, choice := f.Get("role"), f.Get("choice")
	switch f.Get("do") {
	case "role_set", "offer_use", "offer_auto":
		if _, ok := modelroles.RoleByID(role); !ok {
			redirect(w, r, page, "!no such role")
			return true
		}
		snap := Roles.Snap(ctx)
		var err error
		msg := ""
		if f.Get("do") == "offer_auto" || choice == "auto" {
			err = s.forEachPool(func(sv *Server) error {
				if err := modelroles.SetAuto(ctx, sv.Pool, role); err != nil {
					return err
				}
				if f.Get("do") == "offer_auto" { // Automatic may use the suggested key for this role now
					return modelroles.Allow(ctx, sv.Pool, f.Get("provider"), f.Get("hash"), role)
				}
				return nil
			})
			if err == nil {
				_, err = ApplyRoles(ctx, s.allServers())
			}
			msg = role + ": Automatic"
			if v := modelroles.ViewOf(modelroles.Views(ctx, s.Pool, snap), role); v.Model != "" {
				msg += " (now " + v.Label() + ")"
			}
		} else {
			err = s.forEachPool(func(sv *Server) error { return modelroles.PinID(ctx, sv.Pool, snap, role, choice) })
			if m, ok := snap.Find(choice); ok {
				msg = role + " now uses " + m.Name + " (pinned)"
			}
		}
		if err != nil {
			redirect(w, r, page, "!"+err.Error())
			return true
		}
		redirect(w, r, page, msg)
	case "role_test":
		if _, ok := modelroles.RoleByID(role); !ok {
			redirect(w, r, page, "!no such role")
			return true
		}
		roleTestMu.Lock()
		busy := roleTestRes[role] == "testing…"
		roleTestRes[role] = "testing…"
		roleTestMu.Unlock()
		if !busy {
			go func() {
				tctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
				defer cancel()
				res := s.testRole(tctx, role)
				roleTestMu.Lock()
				roleTestRes[role] = res
				roleTestMu.Unlock()
			}()
		}
		redirect(w, r, page, "testing the "+role+" role: the result shows beside it (reload)")
	case "offer_undo":
		if _, ok := modelroles.RoleByID(role); !ok {
			redirect(w, r, page, "!no such role")
			return true
		}
		if err := s.forEachPool(func(sv *Server) error {
			if err := modelroles.Undo(ctx, sv.Pool, role); err != nil && !errors.Is(err, modelroles.ErrNoFill) {
				return err
			}
			return nil
		}); err != nil {
			redirect(w, r, page, "!"+err.Error())
			return true
		}
		redirect(w, r, page, role+": undone; it has no model until you choose one")
	case "offer_all", "offer_dismiss":
		prov, hash := f.Get("provider"), f.Get("hash")
		n, err := s.answerOffer(ctx, f.Get("do") == "offer_all", prov, hash)
		if err != nil {
			redirect(w, r, page, "!"+err.Error())
			return true
		}
		if n > 0 {
			redirect(w, r, page, fmt.Sprintf("%d role(s) now use the suggested models", n))
		} else {
			redirect(w, r, page, "no changes")
		}
	case "key_add":
		p, ok := modelroles.ProviderByID(f.Get("provider"))
		key := strings.TrimSpace(f.Get("key"))
		if !ok || key == "" || strings.ContainsAny(key, "\r\n\"' ") || len(key) > 4096 {
			redirect(w, r, page, "!choose a provider and paste its key")
			return true
		}
		if err := setup.SaveKeys(map[string]string{p.KeyVar: key}); err != nil {
			redirect(w, r, page, "!"+err.Error())
			return true
		}
		os.Setenv(p.KeyVar, key)
		Roles.Forget()
		ks := Roles.Keys(ctx)[p.ID]
		if ks.Status == "rejected" {
			redirect(w, r, page, "!"+p.Label+" rejected the key ("+ks.Detail+"): check it and add it again")
			return true
		}
		changes, _ := ApplyRoles(ctx, s.allServers())
		msg := p.Label + " key saved"
		if filled := s.filledFrom(ctx, p.ID); len(filled) > 0 {
			msg += "; " + strings.Join(filled, ", ") + " had nothing that could run and now use it (Undo on its suggestions)"
		} else if len(changes) == 0 {
			msg += ": your roles keep their models; see its suggestions above"
		}
		redirect(w, r, page, msg)
	default:
		return false
	}
	return true
}

// answerOffer answers a provider's suggestions in every area: all (pin each suggested role to its model, and
// let Automatic use the key for the other roles) or "Not now". It returns how many roles were pinned.
func (s *Server) answerOffer(ctx context.Context, all bool, provider, hash string) (int, error) {
	n := 0
	if all {
		snap := Roles.Snap(ctx)
		for _, o := range modelroles.Offers(ctx, s.Pool, snap) {
			if o.Provider.ID != provider {
				continue
			}
			for _, sg := range o.Suggestions {
				if err := s.forEachPool(func(sv *Server) error { return modelroles.Pin(ctx, sv.Pool, sg.Role.ID, sg.Model) }); err != nil {
					return n, err
				}
				n++
			}
		}
		if err := s.forEachPool(func(sv *Server) error { return modelroles.Allow(ctx, sv.Pool, provider, hash, "") }); err != nil {
			return n, err
		}
	}
	if err := s.forEachPool(func(sv *Server) error { return modelroles.Answer(ctx, sv.Pool, provider, hash) }); err != nil {
		return n, err
	}
	if all {
		if _, err := ApplyRoles(ctx, s.allServers()); err != nil {
			return n, err
		}
	}
	return n, nil
}

// filledFrom are the roles (labels) filled from provider's key because they had nothing usable.
func (s *Server) filledFrom(ctx context.Context, provider string) []string {
	st := modelroles.Load(ctx, s.Pool)
	var out []string
	for _, r := range modelroles.Roles {
		if f, ok := st.Filled[r.ID]; ok && f.Provider == provider {
			out = append(out, r.Label)
		}
	}
	return out
}

// testRole sends a one-line prompt to the role's model and says how it went.
func (s *Server) testRole(ctx context.Context, role string) string {
	start := time.Now()
	ref, err := llm.Resolve(ctx, s.Pool, modelroles.Ref(role), "")
	if err != nil {
		return "failed: " + err.Error()
	}
	if p := ModelProblem(ref); p != "" {
		return "cannot run: " + p
	}
	c := s.chat().options().LLM
	if c == nil {
		c = llm.New(llm.PGRecorder{DB: s.Pool})
	}
	res, err := c.Complete(ctx, ref, []llm.Message{{Role: "user", Content: "In one short sentence: what is a research library for?"}},
		llm.Options{MaxTokens: 64, Meta: llm.Meta{Kind: "model_test"}})
	if err != nil {
		return "failed: " + clipText(err.Error(), 300)
	}
	return fmt.Sprintf("%.1f s: %s", time.Since(start).Seconds(), clipText(res.Text, 160))
}

// agentModelOptions is an agent's model menu: the roles first, then every model by provider (those an agent
// cannot use disabled, with the reason), then the other aliases.
func (s *Server) agentModelOptions(ctx context.Context, model string) string {
	snap := Roles.Snap(ctx)
	views := modelroles.Views(ctx, s.Pool, snap)
	var b strings.Builder
	in := false
	b.WriteString(`<optgroup label="Roles">`)
	for _, id := range []string{"chat", "small", "extraction", "offline"} {
		v := modelroles.ViewOf(views, id)
		val := modelroles.Ref(id)
		label := v.Role.Label + " role (currently " + v.Label() + ")"
		if v.Problem != "" {
			label += " (" + v.Problem + ")"
		}
		b.WriteString(`<option value="` + H(val) + `"` + selected(model, val) + `>` + H(label) + `</option>`)
		in = in || model == val
	}
	b.WriteString(`</optgroup>`)
	opts := roleChoices(snap, "chat", model, true)
	in = in || strings.Contains(opts, `value="`+H(model)+`" selected`)
	b.WriteString(opts)
	// the other aliases (ones someone added, and the roles' own)
	var aliases []string
	rows, err := s.Pool.Query(ctx, "SELECT alias FROM model_aliases ORDER BY alias")
	if err == nil {
		for rows.Next() {
			var a string
			rows.Scan(&a)
			aliases = append(aliases, a)
		}
		rows.Close()
	}
	sort.Strings(aliases)
	if len(aliases) > 0 {
		b.WriteString(`<optgroup label="Aliases">`)
		for _, a := range aliases {
			b.WriteString(`<option value="` + H(a) + `"` + selected(model, a) + `>` + H(a) + `</option>`)
			in = in || model == a
		}
		b.WriteString(`</optgroup>`)
	}
	if !in && model != "" {
		b.WriteString(`<option value="` + H(model) + `" selected>` + H(model) + ` (set before)</option>`)
	}
	return b.String()
}

// agentModelValue turns a menu value into an agent's model: a model on a local server ("model@base") gets an
// alias of its own.
func (s *Server) agentModelValue(ctx context.Context, v string) (string, error) {
	model, base, ok := strings.Cut(v, "@")
	if !ok || !strings.HasPrefix(base, "http") {
		return v, nil
	}
	snap := Roles.Snap(ctx)
	m, found := snap.Find(v)
	if !found {
		return "", fmt.Errorf("%s is not running on this computer now", model)
	}
	alias := aliasSuggestion("srv", strings.TrimPrefix(model, "openai/"))
	_, err := s.Pool.Exec(ctx, `INSERT INTO model_aliases(alias, model, api_base, tool_mode, description) VALUES($1,$2,$3,$4,$5)
		ON CONFLICT (alias) DO UPDATE SET model=EXCLUDED.model, api_base=EXCLUDED.api_base, tool_mode=EXCLUDED.tool_mode`,
		alias, m.Model, m.APIBase, m.ToolMode, m.Name+" on "+m.ProviderLabel)
	return alias, err
}

// roleSummary is one line per role, for the setup wizard and the dashboard.
type roleSummary struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	What    string `json:"what"`
	Mode    string `json:"mode"`
	Model   string `json:"model"`
	Name    string `json:"name"`
	Why     string `json:"why"`
	Problem string `json:"problem,omitempty"`
}

// RolesSummary is the roles of this area for the setup wizard, with the pending key suggestions.
func (s *Server) RolesSummary(ctx context.Context) map[string]any {
	snap := Roles.Snap(ctx)
	var out []roleSummary
	for _, v := range modelroles.Views(ctx, s.Pool, snap) {
		out = append(out, roleSummary{ID: v.Role.ID, Label: v.Role.Label, What: v.Role.What, Mode: v.Mode.Mode, Model: v.Model,
			Name: v.Label(), Why: v.Why, Problem: v.Problem})
	}
	type sug struct {
		Role, RoleLabel, Model, ID, Name, Why, Cost, Current string
		Pinned, Replaces                                     bool
	}
	type filled struct{ Role, RoleLabel, Name string }
	type offer struct {
		Provider, Label, Hash string
		Suggestions           []sug
		Filled                []filled
	}
	var offers []offer
	for _, o := range modelroles.Offers(ctx, s.Pool, snap) {
		of := offer{Provider: o.Provider.ID, Label: o.Provider.Label, Hash: o.Hash}
		for _, r := range modelroles.Roles {
			if f, ok := o.Filled[r.ID]; ok {
				of.Filled = append(of.Filled, filled{Role: r.ID, RoleLabel: r.Label, Name: f.Name})
			}
		}
		for _, sg := range o.Suggestions {
			of.Suggestions = append(of.Suggestions, sug{Role: sg.Role.ID, RoleLabel: sg.Role.Label, Model: sg.Model.Model, ID: sg.Model.ID(),
				Name: sg.Model.Name, Why: sg.Model.Why, Cost: sg.Model.Cost, Current: sg.Current, Pinned: sg.Pinned, Replaces: sg.Replaces})
		}
		offers = append(offers, of)
	}
	return map[string]any{"roles": out, "offers": offers, "pending": len(offers)}
}

// RoleAction is the wizard's role buttons: use (pin role to id), auto (Automatic, which may use the suggested
// key for the role), all (a provider's suggestions), dismiss, undo (a role filled from a new key).
func (s *Server) RoleAction(ctx context.Context, do, role, id, provider, hash string) error {
	snap := Roles.Snap(ctx)
	switch do {
	case "use":
		return s.forEachPool(func(sv *Server) error { return modelroles.PinID(ctx, sv.Pool, snap, role, id) })
	case "auto":
		if err := s.forEachPool(func(sv *Server) error {
			if err := modelroles.SetAuto(ctx, sv.Pool, role); err != nil {
				return err
			}
			if provider != "" && hash != "" {
				return modelroles.Allow(ctx, sv.Pool, provider, hash, role)
			}
			return nil
		}); err != nil {
			return err
		}
		_, err := ApplyRoles(ctx, s.allServers())
		return err
	case "undo":
		return s.forEachPool(func(sv *Server) error {
			if err := modelroles.Undo(ctx, sv.Pool, role); err != nil && !errors.Is(err, modelroles.ErrNoFill) {
				return err
			}
			return nil
		})
	case "all", "dismiss":
		_, err := s.answerOffer(ctx, do == "all", provider, hash)
		return err
	}
	return fmt.Errorf("unknown action %q", do)
}
