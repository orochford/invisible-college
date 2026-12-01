package web

// System pages: agents, models, tools, retrieval, jobs, usage. They replace the terminal app's tabs and write
// the same tables and settings the Python agent reads on every turn.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"dixie/internal/modelroles"
	"dixie/internal/profile"
	"dixie/internal/rag"
)

const sysCSS = `
main.sys { max-width: 1240px; margin: 0 auto; padding: 22px 24px 56px; display: grid; gap: 16px }
@media (max-width: 900px) { main.sys { padding: 16px 14px 48px } }
.sys h2 { margin: 0 0 10px; font-size: 15px }
.sys .note { color: var(--ink-2); font-size: 13px; margin: 0 }
.sys .flash { padding: 9px 12px; border-radius: 8px; border: 1px solid var(--ok); color: var(--ok);
  background: color-mix(in srgb, var(--ok) 8%, transparent); font-size: 14px }
.sys .flash.err { border-color: var(--bad); color: var(--bad); background: color-mix(in srgb, var(--bad) 8%, transparent) }
.sys form.grid { display: grid; gap: 12px; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)) }
.sys label { display: grid; gap: 4px; font-size: 13px; color: var(--ink-2) }
.sys label.full, .sys div.full { grid-column: 1 / -1 }
.sys input[type=text], .sys input[type=number], .sys select, .sys textarea { font: inherit; font-size: 14px; color: var(--ink);
  background: var(--surface); border: 1px solid var(--rule); border-radius: 8px; padding: 7px 10px; min-width: 0 }
.sys textarea { font: 13px/1.5 ui-monospace, Menlo, monospace; min-height: 220px; resize: vertical }
.sys .actions { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; grid-column: 1 / -1 }
.sys .check { display: flex; align-items: center; gap: 6px; color: var(--ink); font-size: 14px }
.sys .toolgrp { border: 1px solid var(--rule); border-radius: 10px; padding: 10px 12px }
.sys .toolgrp summary { cursor: pointer; font-weight: 600; font-size: 14px }
.sys .toolgrp .opts { display: grid; gap: 4px 16px; grid-template-columns: repeat(auto-fill, minmax(220px, 1fr)); margin-top: 8px }
.sys .toolgrp .opts label { display: flex; gap: 6px; align-items: center; color: var(--ink); font: 13px ui-monospace, Menlo, monospace }
.sys td.mono, .sys .mono { font: 12.5px ui-monospace, Menlo, monospace }
.sys td.num, .sys th.num { text-align: right; font-variant-numeric: tabular-nums; white-space: nowrap }
.sys .bar { height: 8px; border-radius: 4px; background: var(--hue, var(--accent)); min-width: 2px }
.sys form.inline { display: inline }
.sys button.link { background: none; border: 0; padding: 0; color: var(--accent); cursor: pointer; font: inherit; font-size: 13px }
.sys button.link.bad { color: var(--bad) }
.sys pre { white-space: pre-wrap; overflow-wrap: anywhere; font: 12px/1.45 ui-monospace, Menlo, monospace; margin: 6px 0 0;
  max-height: 320px; overflow: auto; background: var(--paper); border-radius: 8px; padding: 8px }
`

// Profile bits the System pages need (set by main from the active profile).
type ProfileInfo struct {
	Name           string           // the profile (research area) name; sent to the worker's tool routes
	Features       profile.Features // its feature modules (nil: every module)
	Conversation   string           // settings keys are suffixed ":<conversation>" unless "console"
	DefaultAgent   string
	EmbeddingModel string
	EmbeddingDim   int
	Workspace      string // the profile's workspace (dossiers live in <workspace>/dossiers)
	// Agents are the profile's own [[agents]] (the built-in defaults the Agents page compares with)
	Agents []map[string]any
}

func (s *Server) settingKey(k string) string {
	if s.Profile.Conversation == "" || s.Profile.Conversation == "console" {
		return k
	}
	return k + ":" + s.Profile.Conversation
}

func (s *Server) getSetting(ctx context.Context, k, def string) string {
	var v string
	if s.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", k).Scan(&v) != nil {
		return def
	}
	return v
}

func (s *Server) setSetting(ctx context.Context, k, v string) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, k, v)
	return err
}

func (s *Server) registerSystem() {
	s.Handle("/system/agents", http.HandlerFunc(s.agentsPage))
	s.Handle("/system/agents/", http.HandlerFunc(s.agentPage))
	s.Handle("/system/models", http.HandlerFunc(s.modelsPage))
	s.Handle("/system/tools", http.HandlerFunc(s.toolsPage))
	s.Handle("/system/rag", http.HandlerFunc(s.ragPage))
	s.Handle("/system/jobs", http.HandlerFunc(s.jobsPage))
	s.Handle("/system/usage", http.HandlerFunc(s.usagePage))
}

func redirect(w http.ResponseWriter, r *http.Request, path, flash string) {
	http.Redirect(w, r, Q(r.URL.Query().Get("t"), path, "flash", flash), http.StatusSeeOther)
}

func flashHTML(r *http.Request) string {
	f := r.URL.Query().Get("flash")
	if f == "" {
		return ""
	}
	cls := "flash"
	if strings.HasPrefix(f, "!") {
		cls, f = "flash err", f[1:]
	}
	return `<div class="` + cls + `" role="status">` + H(f) + `</div>`
}

func head(title, sub, right string) string {
	return `<div class="phead"><div><h1>` + H(title) + `</h1><p>` + sub + `</p></div>` + right + `</div>`
}

func checked(b bool) string {
	if b {
		return " checked"
	}
	return ""
}

func selected(a, b string) string {
	if a == b {
		return " selected"
	}
	return ""
}

func postGuard(s *Server, w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form: "+err.Error(), http.StatusBadRequest)
		return false
	}
	if !s.SameOrigin(r) {
		http.Error(w, "forbidden: needs the token and this site's own page", http.StatusForbidden)
		return false
	}
	return true
}

// ── tools catalog (the Go catalog the chat uses, agent.GoCatalog) ──────────────────────────────────────────

type toolInfo struct {
	Name, Group, Description, Source string
	ApprovalDefault                  bool   `json:"approval_default"`
	Enabled                          bool   `json:"enabled"`
	Approval                         string `json:"approval"`
}

type catalog struct {
	Tools   []toolInfo          `json:"tools"`
	Presets map[string][]string `json:"presets"`
}

func (s *Server) toolCatalog(ctx context.Context, token string) (catalog, error) {
	st := s.chat()
	st.forgetRegistry() // this page shows the switches as stored now
	reg, err := st.registry(ctx, s)
	if err != nil {
		return catalog{}, err
	}
	c := catalog{Presets: map[string][]string{}}
	for _, n := range reg.Names() {
		t, _ := reg.Get(n)
		ti := toolInfo{Name: t.Name, Group: t.Group, Description: t.Description, Source: t.Source,
			ApprovalDefault: t.ApprovalDefault, Enabled: t.Enabled}
		if t.Approval != nil {
			ti.Approval = *t.Approval
		}
		c.Tools = append(c.Tools, ti)
	}
	for k, v := range reg.Presets {
		c.Presets[k] = append([]string(nil), v...)
	}
	return c, nil
}

func groupTools(ts []toolInfo) ([]string, map[string][]toolInfo) {
	by := map[string][]toolInfo{}
	for _, t := range ts {
		by[t.Group] = append(by[t.Group], t)
	}
	order := []string{"library", "library edit", "sources", "analysis", "graph", "verify", "osint", "recon", "jobs", "models",
		"integrations", "board", "other"}
	var groups []string
	seen := map[string]bool{}
	for _, g := range order {
		if len(by[g]) > 0 {
			groups, seen[g] = append(groups, g), true
		}
	}
	var rest []string
	for g := range by {
		if !seen[g] {
			rest = append(rest, g)
		}
	}
	sort.Strings(rest)
	return append(groups, rest...), by
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimRight(string(r[:n]), " ,;:.") + "…"
}

// ── Models ─────────────────────────────────────────────────────────────────────────────────────────

func (s *Server) modelsPage(w http.ResponseWriter, r *http.Request) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		if s.rolesPost(w, r) || s.localPost(w, r, "/system/models") {
			return
		}
		f := r.PostForm
		switch f.Get("do") {
		case "default": // the chat model, typed (an alias or a model string): the chat role pinned to it
			v := strings.TrimSpace(f.Get("default_model"))
			if v == "" {
				redirect(w, r, "/system/models", "!a model name is needed")
				return
			}
			m := modelroles.Model{Model: v, ToolMode: "native"}
			var base string
			if s.Pool.QueryRow(ctx, "SELECT model, coalesce(api_base,''), tool_mode FROM model_aliases WHERE alias=$1", v).Scan(&m.Model, &base, &m.ToolMode) == nil {
				m.APIBase = base
			}
			if err := s.forEachPool(func(sv *Server) error { return modelroles.Pin(ctx, sv.Pool, "chat", m) }); err != nil {
				redirect(w, r, "/system/models", "!"+err.Error())
				return
			}
			redirect(w, r, "/system/models", "the chat role now uses "+v+" (pinned)")
		case "delete":
			s.Pool.Exec(ctx, "DELETE FROM model_aliases WHERE alias=$1", f.Get("alias"))
			redirect(w, r, "/system/models", "alias deleted")
		default:
			alias, model := strings.TrimSpace(f.Get("alias")), strings.TrimSpace(f.Get("model"))
			pin, err1 := strconv.ParseFloat(orZero(f.Get("price_in")), 64)
			pout, err2 := strconv.ParseFloat(orZero(f.Get("price_out")), 64)
			mode := f.Get("tool_mode")
			if alias == "" || model == "" || err1 != nil || err2 != nil || (mode != "native" && mode != "json") {
				redirect(w, r, "/system/models", "!alias, model, numeric prices and a tool mode are needed")
				return
			}
			var base any
			if b := strings.TrimSpace(f.Get("api_base")); b != "" {
				base = b
			}
			old := f.Get("old")
			if old != "" && old != alias {
				s.Pool.Exec(ctx, "DELETE FROM model_aliases WHERE alias=$1", old)
			}
			_, err := s.Pool.Exec(ctx, `INSERT INTO model_aliases(alias, model, api_base, tool_mode, price_in, price_out, description)
				VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (alias) DO UPDATE SET model=EXCLUDED.model, api_base=EXCLUDED.api_base,
				tool_mode=EXCLUDED.tool_mode, price_in=EXCLUDED.price_in, price_out=EXCLUDED.price_out, description=EXCLUDED.description`,
				alias, model, base, mode, pin, pout, f.Get("description"))
			if err != nil {
				redirect(w, r, "/system/models", "!"+err.Error())
				return
			}
			redirect(w, r, "/system/models", "saved "+alias)
		}
		return
	}
	rows, err := s.Pool.Query(ctx, `SELECT alias, model, coalesce(api_base, ''), tool_mode, coalesce(price_in, 0), coalesce(price_out, 0),
		description FROM model_aliases ORDER BY alias`)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	type al struct {
		Alias, Model, Base, Mode, Desc string
		In, Out                        float64
	}
	var list []al
	for rows.Next() {
		var a al
		rows.Scan(&a.Alias, &a.Model, &a.Base, &a.Mode, &a.In, &a.Out, &a.Desc)
		list = append(list, a)
	}
	rows.Close()
	def := s.getSetting(ctx, "default_model", "")
	snap := Roles.Snap(ctx)
	if s.refreshFailed(ctx, snap) {
		snap = Roles.Snap(ctx)
	}
	var b strings.Builder
	b.WriteString(`<main class="sys mx">` + modelsCSS + head("Models", "Which model does what, and the models you have.", "") + flashHTML(r))
	b.WriteString(`<section class="card" id="roles"><h2>Which model does what</h2><p class="mx-note">Pick who runs each job. Automatic lets the app pick the best model you have.</p>` + s.jobsSection(ctx, t, snap, "") + `</section>`)
	if !s.workerMode() {
		b.WriteString(s.localSection(ctx, t, snap))
	}
	b.WriteString(s.keysSection(t, snap))
	b.WriteString(s.integrationKeysSection(ctx, t))
	b.WriteString(`<details class="card mx-adv" id="advanced"><summary title="Show or hide the advanced model settings"><b>Advanced</b> <span class="mx-note">every model, the hardware, the search models and the model aliases</span></summary>`)
	b.WriteString(s.availableCard(ctx, t, snap))
	if !s.workerMode() {
		b.WriteString(s.localMachineCard(ctx)) // where the local models run, with the GPU plan
	} else {
		b.WriteString(localDeviceHTML())
	}
	b.WriteString(`<h2 style="margin:6px 0 0">Aliases</h2><div class="tblwrap"><table class="tbl"><thead><tr><th>Alias</th><th>Model</th><th>Runs at</th><th>Tool calls</th><th class="num">$ in / 1M</th><th class="num">$ out / 1M</th><th></th></tr></thead><tbody>`)
	for _, a := range list {
		where := `<span class="pill muted">provider</span>`
		if a.Base != "" {
			where = `<span class="pill h2 mono">` + H(a.Base) + `</span>`
		}
		if strings.HasPrefix(a.Model, "local/") {
			where = `<span class="pill ok">this computer</span>`
		}
		mark := ""
		if a.Alias == def {
			mark = ` <span class="pill dot info">default</span>`
		}
		fmt.Fprintf(&b, `<tr><td><b>%s</b>%s<div class="note">%s</div></td><td class="mono">%s</td><td>%s</td><td>%s</td><td class="num">%.2f</td><td class="num">%.2f</td><td><details><summary class="note" title="Show or hide the form for this alias">edit</summary>%s</details></td></tr>`,
			H(a.Alias), mark, H(clipText(a.Desc, 90)), H(a.Model), where, H(a.Mode), a.In, a.Out, aliasForm(t, a.Alias, a.Alias, a.Model, a.Base, a.Mode, a.Desc, a.In, a.Out))
	}
	q := r.URL.Query()
	pm := q.Get("prefill_mode")
	if pm != "json" {
		pm = "native"
	}
	addTitle := "Add a model alias"
	if q.Get("prefill_model") != "" {
		addTitle = "Add a model alias: " + q.Get("prefill_desc") + " (check, then Save)"
	}
	b.WriteString(`</tbody></table></div><section class="card" id="addalias"><h2>` + H(addTitle) + `</h2>` +
		aliasForm(t, "", q.Get("prefill_alias"), q.Get("prefill_model"), q.Get("prefill_base"), pm, q.Get("prefill_desc"), 0, 0) + `</section>`)
	b.WriteString(`<p class="note">api_base may be <span class="mono">env:VAR</span> (read from the environment). Tool calls "json" is for local models without native tool calling.</p>`)
	if !s.workerMode() {
		b.WriteString(s.searchModelsCard(ctx, t, "/system/models"))
	}
	b.WriteString(`</details>` + modelsJS + `</main>`)
	s.Page(w, r, "Models", "Models", "models", sysCSS, b.String())
}

func aliasForm(t, old, alias, model, base, mode, desc string, in, out float64) string {
	del := ""
	if old != "" {
		del = `<button class="link bad" name="do" value="delete" title="Delete this alias" onclick="return confirm('Delete alias ` + H(alias) + `?')">delete</button>`
	}
	return fmt.Sprintf(`<form class="grid" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="old" value="%s">
<label>Alias<input type="text" name="alias" value="%s" required></label><label>Model<input type="text" name="model" value="%s" required></label>
<label>api_base<input type="text" name="api_base" value="%s"></label><label>Tool calls<select name="tool_mode" title="Whether the model calls tools itself (native) or through JSON in its answer"><option%s>native</option><option%s>json</option></select></label>
<label>$ in / 1M<input type="number" step="0.01" min="0" name="price_in" value="%.2f"></label><label>$ out / 1M<input type="number" step="0.01" min="0" name="price_out" value="%.2f"></label>
<label class="full">Description<input type="text" name="description" value="%s"></label><div class="actions"><button class="btn" name="do" value="save" title="Save this alias">Save</button>%s</div></form>`,
		H(Q(t, "/system/models")), H(t), H(old), H(alias), H(model), H(base), selected(mode, "native"), selected(mode, "json"), in, out, H(desc), del)
}

func orZero(s string) string {
	if strings.TrimSpace(s) == "" {
		return "0"
	}
	return s
}

// ── Tools ──────────────────────────────────────────────────────────────────────────────────────────

func (s *Server) toolsPage(w http.ResponseWriter, r *http.Request) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		f := r.PostForm
		name, enabled, approval := f.Get("name"), f.Get("enabled") == "1", f.Get("approval")
		if approval != "always" && approval != "never" {
			approval = ""
		}
		var err error
		if enabled && approval == "" {
			_, err = s.Pool.Exec(ctx, "DELETE FROM tool_settings WHERE name=$1", name)
		} else {
			var ap any
			if approval != "" {
				ap = approval
			}
			_, err = s.Pool.Exec(ctx, `INSERT INTO tool_settings(name, enabled, approval) VALUES($1,$2,$3)
				ON CONFLICT (name) DO UPDATE SET enabled=EXCLUDED.enabled, approval=EXCLUDED.approval`, name, enabled, ap)
		}
		if err != nil {
			redirect(w, r, "/system/tools", "!"+err.Error())
			return
		}
		s.chat().forgetRegistry()
		redirect(w, r, "/system/tools", "saved "+name)
		return
	}
	cat, err := s.toolCatalog(ctx, t)
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head("Tools", "What agents can do. Switch a tool off for every agent, or change whether it asks you first. Which agent may use which tool is set per agent.", "") + flashHTML(r))
	if err != nil {
		b.WriteString(`<p class="flash err">Couldn't load the tool list: ` + H(err.Error()) + `</p></main>`)
		s.Page(w, r, "Tools", "Tools", "tools", sysCSS, b.String())
		return
	}
	on, asks := 0, 0
	for _, x := range cat.Tools {
		if x.Enabled {
			on++
		}
		if x.Approval == "always" || (x.Approval == "" && x.ApprovalDefault) {
			asks++
		}
	}
	fmt.Fprintf(&b, `<div class="statgrid"><div class="stat g3"><span class="lab">Tools</span><span class="val">%d</span></div><div class="stat g2"><span class="lab">Switched on</span><span class="val">%d</span></div><div class="stat g1"><span class="lab">Ask before running</span><span class="val">%d</span></div></div>`, len(cat.Tools), on, asks)
	b.WriteString(s.offModuleToolsNote(t))
	groups, by := groupTools(cat.Tools)
	b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th>Tool</th><th>Group</th><th>On</th><th>Asks first</th><th>Source</th></tr></thead><tbody>`)
	for _, g := range groups {
		for _, x := range by[g] {
			form := func(inner string) string {
				return `<form class="inline" method="post" action="` + H(Q(t, "/system/tools")) + `"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="name" value="` + H(x.Name) + `">` + inner + `</form>`
			}
			en := map[bool]string{true: "1", false: "0"}
			ap := `<select name="approval" onchange="this.form.submit()" title="Whether an agent must ask you before it uses this tool (saved at once)"><option value=""` + selected(x.Approval, "") + `>default (` + map[bool]string{true: "asks", false: "doesn't ask"}[x.ApprovalDefault] + `)</option><option value="always"` + selected(x.Approval, "always") + `>always ask</option><option value="never"` + selected(x.Approval, "never") + `>never ask</option></select><input type="hidden" name="enabled" value="` + en[x.Enabled] + `">`
			tog := `<input type="hidden" name="enabled" value="` + en[!x.Enabled] + `"><input type="hidden" name="approval" value="` + H(x.Approval) + `"><button class="pill dot ` + map[bool]string{true: "ok", false: "muted"}[x.Enabled] + `" style="cursor:pointer" title="Switch this tool on or off for every agent">` + map[bool]string{true: "on", false: "off"}[x.Enabled] + `</button>`
			fmt.Fprintf(&b, `<tr><td class="mono"><b>%s</b><div class="note" style="font-family:inherit">%s</div></td><td><span class="pill muted">%s</span></td><td>%s</td><td>%s</td><td class="note">%s</td></tr>`,
				H(x.Name), H(clipText(x.Description, 140)), H(g), form(tog), form(ap), H(x.Source))
		}
	}
	b.WriteString(`</tbody></table></div></main>`)
	s.Page(w, r, "Tools", "Tools", "tools", sysCSS, b.String())
}

// ── Retrieval (RAG) ────────────────────────────────────────────────────────────────────────────────

var rerankers = []struct{ ID, Label string }{
	{"off", "off: embedding + keyword order only"},
	{"Xenova/ms-marco-MiniLM-L-12-v2", "MiniLM-L-12 (default, English, ~130 MB)"},
	{"Xenova/ms-marco-MiniLM-L-6-v2", "MiniLM-L-6 (about twice as fast)"},
	{"BAAI/bge-reranker-v2-m3-int8", "bge-reranker-v2-m3 int8 (multilingual, needs ~6 GB RAM)"},
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func (s *Server) ragPage(w http.ResponseWriter, r *http.Request) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		if s.localPost(w, r, "/system/rag") {
			return
		}
		f := r.PostForm
		if f.Get("do") == "warm" {
			s.warmWorker(ctx)
			redirect(w, r, "/system/rag", "loading the search models in the worker (about a minute the first time)")
			return
		}
		for _, k := range []string{"rag_top_k", "rag_candidates", "max_tool_steps"} {
			n, err := strconv.Atoi(f.Get(k))
			if err != nil || n < 1 || n > 200 {
				redirect(w, r, "/system/rag", "!"+k+" must be a number from 1 to 200")
				return
			}
			s.setSetting(ctx, k, strconv.Itoa(n))
		}
		s.setSetting(ctx, "rag_hybrid", map[bool]string{true: "on", false: "off"}[f.Get("rag_hybrid") == "1"])
		s.setSetting(ctx, "rerank_model", f.Get("rerank_model"))
		ids := []int{}
		for _, v := range f["scope"] {
			if n, err := strconv.Atoi(v); err == nil {
				ids = append(ids, n)
			}
		}
		js, _ := json.Marshal(ids)
		s.setSetting(ctx, "library_scope", string(js))
		redirect(w, r, "/system/rag", "saved: the next search uses these settings")
		return
	}
	topK := s.getSetting(ctx, "rag_top_k", envOr("DIXIE_RAG_TOP_K", "5"))
	cands := s.getSetting(ctx, "rag_candidates", envOr("DIXIE_RAG_CANDIDATES", "20"))
	hybridEnv := map[bool]string{true: "off", false: "on"}[strings.EqualFold(envOr("DIXIE_RAG_HYBRID", "true"), "false")]
	hybrid := s.getSetting(ctx, "rag_hybrid", hybridEnv)
	rerank := s.getSetting(ctx, "rerank_model", envOr("DIXIE_RERANK_MODEL", "Xenova/ms-marco-MiniLM-L-12-v2"))
	if rerank == "" {
		rerank = "off"
	}
	steps := s.getSetting(ctx, "max_tool_steps", envOr("DIXIE_MAX_TOOL_STEPS", "30"))
	scope := map[int]bool{}
	var scopeIDs []int
	json.Unmarshal([]byte(s.getSetting(ctx, "library_scope", "[]")), &scopeIDs)
	for _, id := range scopeIDs {
		scope[id] = true
	}
	var chunks, docs, embedded int64
	s.Pool.QueryRow(ctx, "SELECT count(*), count(DISTINCT document_id) FROM chunks").Scan(&chunks, &docs)
	s.Pool.QueryRow(ctx, "SELECT count(*) FROM chunks WHERE embedding IS NOT NULL").Scan(&embedded)
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head("Retrieval (RAG)", "How Chat and the agents search the library before answering: embedding and keyword search, fused, then re-ranked.", "") + flashHTML(r))
	embedModel := rag.EnvCfg().EmbeddingModel
	b.WriteString(s.embeddingNotice(ctx, t, embedded))
	var health map[string]any
	loaded, rss := "nothing loaded (models load on first search)", ""
	workerLab := "Worker"
	if !s.workerMode() {
		workerLab = "Search models"
		loaded, rss = ragLocalStat(ctx, embedModel)
	} else if health, _ = probe(ctx, s.Worker+"/health").(map[string]any); health == nil {
		loaded = "worker not answering at " + s.Worker
	} else {
		if l, ok := health["loaded"].([]any); ok && len(l) > 0 {
			var names []string
			for _, x := range l {
				names = append(names, fmt.Sprint(x))
			}
			loaded = strings.Join(names, ", ")
		}
		if v, ok := health["rss_mb"].(float64); ok {
			rss = fmt.Sprintf("%.0f MB in use", v)
		}
	}
	fmt.Fprintf(&b, `<div class="statgrid"><div class="stat g3"><span class="lab">Passages (chunks)</span><span class="val">%s</span><span class="sub">%s with embeddings</span></div><div class="stat g2"><span class="lab">Documents searchable</span><span class="val">%s</span></div><div class="stat g4"><span class="lab">Embedding model</span><span class="val" style="font-size:15px">%s</span><span class="sub">%d dimensions; changing it means re-embedding everything</span></div><div class="stat g1"><span class="lab">%s</span><span class="val" style="font-size:15px">%s</span><span class="sub">%s</span></div></div>`,
		N(chunks), N(embedded), N(docs), H(embedModel), s.Profile.EmbeddingDim, H(workerLab), H(loaded), H(rss))
	b.WriteString(`<form class="card grid" method="post" action="` + H(Q(t, "/system/rag")) + `"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="save">`)
	b.WriteString(`<label>Passages handed to the model (top k)<input type="number" name="rag_top_k" min="1" max="200" value="` + H(topK) + `"></label>`)
	b.WriteString(`<label>Candidates before re-ranking<input type="number" name="rag_candidates" min="1" max="200" value="` + H(cands) + `"></label>`)
	b.WriteString(`<label>Re-ranker<select name="rerank_model" title="The model that puts the candidate passages in order of relevance">`)
	known := false
	for _, x := range rerankers {
		b.WriteString(`<option value="` + H(x.ID) + `"` + selected(rerank, x.ID) + `>` + H(x.Label) + `</option>`)
		if x.ID == rerank {
			known = true
		}
	}
	if !known {
		b.WriteString(`<option value="` + H(rerank) + `" selected>` + H(rerank) + `</option>`)
	}
	b.WriteString(`</select></label><label>Tool steps per answer<input type="number" name="max_tool_steps" min="1" max="200" value="` + H(steps) + `"></label>`)
	b.WriteString(`<label class="check full"><input type="checkbox" name="rag_hybrid" value="1"` + checked(hybrid == "on") + `> Add keyword (full-text) hits to the embedding hits: finds names and rare words embeddings miss</label>`)
	b.WriteString(`<div class="full" style="grid-column:1/-1"><h2>Library scope</h2><p class="note">Collections Chat searches by default. None ticked = the whole library.</p><div class="toolgrp"><div class="opts">`)
	rows, err := s.Pool.Query(ctx, `SELECT c.id, c.name, count(d.id) FROM collections c LEFT JOIN documents d ON d.collection_id=c.id GROUP BY c.id ORDER BY c.name`)
	if err == nil {
		for rows.Next() {
			var id int
			var name string
			var n int64
			rows.Scan(&id, &name, &n)
			fmt.Fprintf(&b, `<label style="font-family:inherit"><input type="checkbox" name="scope" value="%d"%s>%s <span class="note">%s</span></label>`, id, checked(scope[id]), H(name), N(n))
		}
		rows.Close()
	}
	b.WriteString(`</div></div></div><div class="actions"><button class="btn" type="submit" title="Save the search settings and the library scope">Save</button></div></form>`)
	if s.workerMode() {
		b.WriteString(`<form class="card" method="post" action="` + H(Q(t, "/system/rag")) + `"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="warm"><h2>Search models</h2><p class="note">The embedder (~2 GB) and re-ranker load in the worker on the first search and unload after 10 idle minutes. Load them now to make the next search fast.</p><div class="actions" style="margin-top:8px"><button class="btn ghost" type="submit" title="Load the search models in the worker now, so the next search is fast">Load now</button></div></form></main>`)
	} else {
		b.WriteString(s.searchModelsCard(ctx, t, "/system/rag") + s.localMachineCard(ctx) + `</main>`)
	}
	s.Page(w, r, "Retrieval", "Retrieval (RAG)", "rag", sysCSS, b.String())
}

func (s *Server) warmWorker(ctx context.Context) {
	rerank := s.getSetting(ctx, "rerank_model", envOr("DIXIE_RERANK_MODEL", "Xenova/ms-marco-MiniLM-L-12-v2"))
	body := map[string]string{"embed": rag.EnvCfg().EmbeddingModel}
	if rerank != "" && rerank != "off" {
		body["rerank"] = rerank
	}
	js, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, s.Worker+"/warm", strings.NewReader(string(js)))
	req.Header.Set("Content-Type", "application/json")
	if tok := os.Getenv("DIXIE_WORKER_TOKEN"); tok != "" {
		req.Header.Set("X-Dixie-Worker-Token", tok)
	}
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

// ── Jobs ───────────────────────────────────────────────────────────────────────────────────────────

var schedules = []struct{ Key, Kind, Label, Every string }{
	{"news_schedule", "news.fetch", "News feeds", "every 5 minutes (each feed has its own interval)"},
	{"feeds_schedule", "feeds.check", "Release pages (watch)", "every 10 minutes"},
	{"backup_schedule", "backup.graph", "Graph backup", "daily"},
	{"analyses_nightly_schedule", "analyses.nightly", "Nightly analyses", "checked hourly; the analyses switched on in System → Analyses run once a night when stale, and the data sets set to keep up to date in System → Data sets when due"},
	{"chronicle_schedule", "chronicle.cycle", "Chronicle", "checked hourly; yesterday's entries after 01:00, weekly summaries on Mondays, monthly ones on the 1st"},
}

func (s *Server) jobsPage(w http.ResponseWriter, r *http.Request) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		f := r.PostForm
		switch f.Get("do") {
		case "toggle":
			for _, sc := range schedules {
				if sc.Key == f.Get("key") {
					s.setSetting(ctx, sc.Key, map[bool]string{true: "on", false: "off"}[f.Get("on") == "1"])
				}
			}
			redirect(w, r, "/system/jobs", "schedule saved")
		case "run":
			for _, sc := range schedules {
				if sc.Kind == f.Get("kind") {
					args := "{}"
					if sc.Kind == "backup.graph" {
						args = `{"force": true}`
					} else if sc.Kind == "news.fetch" {
						args = `{"all": true}`
					}
					var id int64
					err := s.Pool.QueryRow(ctx, `INSERT INTO jobs(kind, args, created_by) VALUES($1, $2::jsonb, 'web') RETURNING id`, sc.Kind, args).Scan(&id)
					if err == nil {
						s.Pool.Exec(ctx, "SELECT pg_notify('dixie_jobs', $1)", sc.Kind)
						redirect(w, r, "/system/jobs", fmt.Sprintf("queued job %d", id))
						return
					}
					redirect(w, r, "/system/jobs", "!"+err.Error())
					return
				}
			}
			redirect(w, r, "/system/jobs", "!unknown job kind")
		case "cancel":
			id, _ := strconv.ParseInt(f.Get("id"), 10, 64)
			s.Pool.Exec(ctx, `UPDATE jobs SET cancel_requested=true,
				status = CASE WHEN status='queued' THEN 'cancelled' ELSE status END,
				finished_at = CASE WHEN status='queued' THEN now() ELSE finished_at END WHERE id=$1`, id)
			redirect(w, r, "/system/jobs", fmt.Sprintf("cancel requested for job %d", id))
		}
		return
	}
	status, kind := r.URL.Query().Get("status"), r.URL.Query().Get("kind")
	jobID, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64) // one job (a link from System → Analyses)
	var queued, running, failed, done int64
	s.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status='queued'), count(*) FILTER (WHERE status='running'),
		count(*) FILTER (WHERE status='failed' AND finished_at > now()-interval '1 day'),
		count(*) FILTER (WHERE status='done' AND finished_at > now()-interval '1 day') FROM jobs`).Scan(&queued, &running, &failed, &done)
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head("Jobs", "Background work: the schedules that replaced the terminal app's timers, and every queued run with its outcome.", "") + flashHTML(r))
	fmt.Fprintf(&b, `<div class="statgrid"><a class="stat g3" href="%s"><span class="lab">Queued</span><span class="val">%s</span></a><a class="stat g2" href="%s"><span class="lab">Running</span><span class="val">%s</span></a><a class="stat g4" href="%s"><span class="lab">Failed (24 h)</span><span class="val">%s</span></a><a class="stat g1" href="%s"><span class="lab">Done (24 h)</span><span class="val">%s</span></a></div>`,
		H(Q(t, "/system/jobs", "status", "queued")), N(queued), H(Q(t, "/system/jobs", "status", "running")), N(running),
		H(Q(t, "/system/jobs", "status", "failed")), N(failed), H(Q(t, "/system/jobs", "status", "done")), N(done))
	b.WriteString(`<section class="card"><h2>Schedules</h2><div class="tblwrap"><table class="tbl"><thead><tr><th>What</th><th>How often</th><th>Status</th><th></th></tr></thead><tbody>`)
	for _, sc := range schedules {
		on := s.getSetting(ctx, sc.Key, "on") != "off"
		form := func(inner string) string {
			return `<form class="inline" method="post" action="` + H(Q(t, "/system/jobs")) + `"><input type="hidden" name="t" value="` + H(t) + `">` + inner + `</form>`
		}
		tog := form(`<input type="hidden" name="do" value="toggle"><input type="hidden" name="key" value="` + sc.Key + `"><input type="hidden" name="on" value="` + map[bool]string{true: "0", false: "1"}[on] + `"><button class="pill dot ` + map[bool]string{true: "ok", false: "muted"}[on] + `" style="cursor:pointer" title="Switch this schedule on or off">` + map[bool]string{true: "on", false: "off"}[on] + `</button>`)
		run := form(`<input type="hidden" name="do" value="run"><input type="hidden" name="kind" value="` + sc.Kind + `"><button class="btn ghost" title="Start this job now instead of waiting for its schedule">Run now</button>`)
		fmt.Fprintf(&b, `<tr><td><b>%s</b><div class="note mono">%s</div></td><td class="note">%s</td><td>%s</td><td>%s</td></tr>`, H(sc.Label), H(sc.Kind), H(sc.Every), tog, run)
	}
	b.WriteString(`</tbody></table></div></section>`)
	b.WriteString(`<div class="filters"><div class="seg">`)
	for _, st := range []string{"", "queued", "running", "done", "failed", "cancelled"} {
		label := st
		if label == "" {
			label = "all"
		}
		b.WriteString(`<a class="` + map[bool]string{true: "on", false: ""}[st == status] + `" href="` + H(Q(t, "/system/jobs", "status", st, "kind", kind)) + `">` + label + `</a>`)
	}
	b.WriteString(`</div></div>`)
	rows, err := s.Pool.Query(ctx, `SELECT id, kind, status, attempts, coalesce(created_by, ''), created_at, started_at, finished_at,
		coalesce(result->>'summary', ''), coalesce(error, ''), coalesce(jsonb_pretty(result), '') FROM jobs
		WHERE ($1 = '' OR status=$1) AND ($2 = '' OR kind=$2) AND ($3 = 0 OR id=$3) ORDER BY id DESC LIMIT 150`, status, kind, jobID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th class="num">#</th><th>Job</th><th>Status</th><th>Queued (UTC)</th><th class="num">Took</th><th>Outcome</th><th></th></tr></thead><tbody>`)
	n := 0
	for rows.Next() {
		var id int64
		var k, st, by, summary, jerr, pretty string
		var att int
		var created time.Time
		var started, finished *time.Time
		rows.Scan(&id, &k, &st, &att, &by, &created, &started, &finished, &summary, &jerr, &pretty)
		n++
		took := ""
		if started != nil && finished != nil {
			took = fmt.Sprintf("%.1fs", finished.Sub(*started).Seconds())
		}
		cls := map[string]string{"done": "ok", "failed": "bad", "running": "info", "queued": "muted", "cancelled": "muted"}[st]
		outcome := H(clipText(summary, 160))
		if jerr != "" {
			outcome += `<div style="color:var(--bad)">` + H(clipText(jerr, 200)) + `</div>`
		}
		if pretty != "" {
			outcome += `<details><summary class="note" title="Show or hide everything this job reported">details</summary><pre>` + H(pretty) + `</pre></details>`
		}
		cancel := ""
		if st == "queued" || st == "running" {
			cancel = `<form class="inline" method="post" action="` + H(Q(t, "/system/jobs")) + `"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="cancel"><input type="hidden" name="id" value="` + strconv.FormatInt(id, 10) + `"><button class="link bad" title="Stop this job">cancel</button></form>`
		}
		fmt.Fprintf(&b, `<tr><td class="num">%d</td><td><a class="mono" href="%s">%s</a><div class="note">by %s · attempt %d</div></td><td><span class="pill dot %s">%s</span></td><td class="note">%s</td><td class="num">%s</td><td>%s</td><td>%s</td></tr>`,
			id, H(Q(t, "/system/jobs", "kind", k)), H(k), H(by), att, cls, H(st), created.UTC().Format("2 Jan 15:04:05"), took, outcome, cancel)
	}
	rows.Close()
	if n == 0 {
		b.WriteString(`<tr><td colspan="7" class="note">No jobs match.</td></tr>`)
	}
	b.WriteString(`</tbody></table></div></main>`)
	s.Page(w, r, "Jobs", "Jobs", "jobs", sysCSS, b.String())
}

// ── Usage & cost ───────────────────────────────────────────────────────────────────────────────────

func (s *Server) usagePage(w http.ResponseWriter, r *http.Request) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days != 1 && days != 7 && days != 30 && days != 90 && days != 365 {
		days = 30
	}
	var calls, tin, tout, errs int64
	var cost float64
	s.Pool.QueryRow(ctx, `SELECT count(*), coalesce(sum(prompt_tokens),0), coalesce(sum(completion_tokens),0),
		count(*) FILTER (WHERE NOT ok), coalesce(sum(cost_usd),0) FROM llm_usage WHERE ts > now() - make_interval(days => $1)`, days).
		Scan(&calls, &tin, &tout, &errs, &cost)
	var b strings.Builder
	seg := `<div class="seg">`
	for _, d := range []int{1, 7, 30, 90, 365} {
		label := map[int]string{1: "24 h", 7: "7 days", 30: "30 days", 90: "90 days", 365: "year"}[d]
		seg += `<a class="` + map[bool]string{true: "on", false: ""}[d == days] + `" href="` + H(Q(t, "/system/usage", "days", strconv.Itoa(d))) + `">` + label + `</a>`
	}
	seg += `</div>`
	b.WriteString(`<main class="sys">` + head("Usage & cost", "Model calls recorded by Chat, the agents and the jobs, with cost from each alias's prices.", seg))
	fmt.Fprintf(&b, `<div class="statgrid"><div class="stat g1"><span class="lab">Cost</span><span class="val">$%.2f</span></div><div class="stat g3"><span class="lab">Model calls</span><span class="val">%s</span></div><div class="stat g2"><span class="lab">Tokens in / out</span><span class="val" style="font-size:18px">%s / %s</span></div><div class="stat g4"><span class="lab">Failed calls</span><span class="val">%s</span></div></div>`,
		cost, N(calls), N(tin), N(tout), N(errs))
	type agg struct {
		Key            string
		Calls, In, Out int64
		Cost           float64
	}
	query := func(col string) []agg {
		rows, err := s.Pool.Query(ctx, `SELECT coalesce(`+col+`::text, '—'), count(*), coalesce(sum(prompt_tokens),0),
			coalesce(sum(completion_tokens),0), coalesce(sum(cost_usd),0) FROM llm_usage
			WHERE ts > now() - make_interval(days => $1) GROUP BY 1 ORDER BY 5 DESC, 2 DESC LIMIT 40`, days)
		if err != nil {
			return nil
		}
		defer rows.Close()
		var out []agg
		for rows.Next() {
			var a agg
			rows.Scan(&a.Key, &a.Calls, &a.In, &a.Out, &a.Cost)
			out = append(out, a)
		}
		return out
	}
	table := func(title, col string, hue int) {
		list := query(col)
		maxCost := 0.0
		for _, a := range list {
			if a.Cost > maxCost {
				maxCost = a.Cost
			}
		}
		fmt.Fprintf(&b, `<section class="card g%d"><h2>%s</h2><div class="tblwrap"><table class="tbl" style="border:0"><thead><tr><th>%s</th><th class="num">Calls</th><th class="num">Tokens in</th><th class="num">Tokens out</th><th class="num">Cost</th><th style="width:22%%"></th></tr></thead><tbody>`, hue, H(title), H(col))
		for _, a := range list {
			wpct := 0.0
			if maxCost > 0 {
				wpct = a.Cost / maxCost * 100
			}
			fmt.Fprintf(&b, `<tr><td class="mono">%s</td><td class="num">%s</td><td class="num">%s</td><td class="num">%s</td><td class="num">$%.3f</td><td><div class="bar" style="width:%.1f%%"></div></td></tr>`,
				H(a.Key), N(a.Calls), N(a.In), N(a.Out), a.Cost, wpct)
		}
		if len(list) == 0 {
			b.WriteString(`<tr><td colspan="6" class="note">No calls in this period.</td></tr>`)
		}
		b.WriteString(`</tbody></table></div></section>`)
	}
	table("By model", "model", 3)
	table("By agent", "agent", 2)
	table("By kind of call", "kind", 4)
	table("By day (UTC)", "date_trunc('day', ts)::date", 1)
	b.WriteString(`</main>`)
	s.Page(w, r, "Usage", "Usage & cost", "usage", sysCSS, b.String())
}
