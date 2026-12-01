package web

// System › Agents: a card grid of the agents and a tabbed editor (prompt, model & behaviour, tools, MCP servers,
// version history). Built-in agents are the ones seeded into the database (the profile's [[agents]] and the
// stock set, agent.SeedDefaults); their defaults (agent.AgentDefaults) let the prompt be compared with and restored.
// Every save keeps the agent as it was before in agent_versions.

import (
	"context"
	"dixie/internal/agent"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/mcp"
	"dixie/internal/paths"
	"dixie/internal/profile"
)

const agentCSS = `
.sys .lhead { display: flex; align-items: baseline; gap: 10px; flex-wrap: wrap; margin-bottom: 12px }
.sys .lhead h2 { margin: 0 }
.sys .agrid { display: grid; gap: 12px; grid-template-columns: repeat(auto-fill, minmax(min(100%, 300px), 1fr)) }
.sys .acard { position: relative; display: grid; gap: 8px; align-content: start; padding: 14px 16px; border: 1px solid var(--rule);
  border-radius: 10px; background: var(--surface) }
.sys .acard:hover, .sys .acard:focus-within { border-color: var(--accent) }
.sys .atop { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; min-width: 0 }
.sys .aicon { display: inline-grid; place-items: center; width: 26px; height: 26px; border-radius: 7px; flex: none;
  color: var(--ink-2); background: var(--paper); border: 1px solid var(--rule) }
.sys .aname { font-weight: 600; color: var(--ink); text-decoration: none; overflow-wrap: anywhere }
.sys .aname::after { content: ""; position: absolute; inset: 0; border-radius: 10px }
.sys .slug { color: var(--ink-3) }
.sys .adesc { margin: 0; color: var(--ink-2); font-size: 13px; line-height: 1.45; display: -webkit-box; -webkit-line-clamp: 2;
  -webkit-box-orient: vertical; overflow: hidden }
.sys .abadges { display: flex; gap: 6px; flex-wrap: wrap }
.sys .cnt { font-size: 11.5px; line-height: 1.7; padding: 0 7px; border: 1px solid var(--rule); border-radius: 5px; color: var(--ink-2);
  white-space: nowrap; font-variant-numeric: tabular-nums }
.sys .cnt.off { color: var(--ink-3); border-style: dashed }
.sys .aacts { position: relative; z-index: 1; display: flex; gap: 12px; flex-wrap: wrap; align-items: center; justify-self: start }
.sys .missing { margin-top: 12px }
.sys .tabs.seg { display: flex; flex-wrap: wrap; width: fit-content; max-width: 100% }
.sys .tabs .n { color: var(--ink-3); font-weight: 400; margin-left: 3px }
.sys .panel[hidden] { display: none }
.sys .panel { display: grid; gap: 12px }
.sys .namerow { display: flex; gap: 12px; flex-wrap: wrap; align-items: end }
.sys .namerow label { flex: 1 1 220px }
.sys .pgrid { display: grid; gap: 14px; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) }
@media (max-width: 900px) { .sys .pgrid { grid-template-columns: minmax(0, 1fr) } }
.sys .pgrid textarea { min-height: 380px }
.sys .defbox { display: grid; gap: 6px; align-content: start; font-size: 13px; color: var(--ink-2) }
.sys .defbox pre { max-height: 380px; margin: 0; border: 1px dashed var(--rule) }
.sys .defbar { display: flex; gap: 10px; align-items: center; flex-wrap: wrap }
.sys .bar2 { position: sticky; bottom: 0; z-index: 2; display: flex; gap: 8px; align-items: center; flex-wrap: wrap;
  padding: 10px 0 2px; margin-top: 4px; background: var(--surface); border-top: 1px solid var(--rule) }
.sys .bar2 input[type=text] { flex: 1 1 220px }
@media (max-width: 900px) { .sys .bar2 { position: static } .sys .bar2 input[type=text] { flex-basis: 100% } }
.sys .mcplist { display: grid; gap: 8px }
.sys .mcplist label { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; color: var(--ink); font-size: 14px;
  padding: 8px 10px; border: 1px solid var(--rule); border-radius: 8px }
.sys .mcplist .mono { font-size: 13px }
.sys .facts { display: flex; gap: 6px 14px; flex-wrap: wrap; font-size: 13px; color: var(--ink-2) }
.sys .facts b { color: var(--ink); font-weight: 600 }
.sys pre.diff { max-height: 460px; padding: 8px 0 }
.sys pre.diff span { display: block; padding: 0 10px }
.sys pre.diff .add { background: color-mix(in srgb, var(--ok) 14%, transparent) }
.sys pre.diff .del { background: color-mix(in srgb, var(--bad) 14%, transparent); text-decoration: line-through;
  text-decoration-color: color-mix(in srgb, var(--bad) 50%, transparent) }
.sys pre.diff .gap { color: var(--ink-3) }
.sys .vbox { display: grid; gap: 10px; border: 1px solid var(--accent); border-radius: 10px; padding: 12px 14px }
.sys .vbox h3 { margin: 0; font-size: 14px }
.sys .tlist { display: flex; gap: 4px; flex-wrap: wrap }
.sys .loadnote { padding: 9px 12px; border-radius: 8px; border: 1px solid var(--accent); color: var(--ink);
  background: color-mix(in srgb, var(--accent) 8%, transparent); font-size: 14px }
.sys td .acts { display: flex; gap: 10px; flex-wrap: wrap }
`

// a small robot head, drawn here (stroke uses currentColor so it follows the theme)
const agentIcon = `<svg width="16" height="16" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" aria-hidden="true">` +
	`<rect x="2.5" y="5" width="11" height="8" rx="2"/><path d="M8 5V2.5M6.2 9h.01M9.8 9h.01M1 9v2M15 9v2"/></svg>`

var agentNameRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type agentRow struct {
	ID          int64
	Name        string
	Model       *string
	Prompt      string
	Temperature float64
	UseRAG      bool
	Tools       []string
}

func (a agentRow) model() string {
	if a.Model == nil {
		return ""
	}
	return *a.Model
}

// agentDefault is one built-in agent as it is seeded.
type agentDefault struct {
	Name        string   `json:"name"`
	Prompt      string   `json:"prompt"`
	Tools       []string `json:"tools"`
	Model       *string  `json:"model"`
	Temperature float64  `json:"temperature"`
	UseRAG      bool     `json:"use_rag"`
	Source      string   `json:"source"`
}

type mcpServer struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Approval  string `json:"approval"`
	Enabled   bool   `json:"enabled"`
}

type agentVersion struct {
	agentRow
	VID     int64
	Note    string
	Created time.Time
}

func (s *Server) agentDefaults(ctx context.Context, token string) (map[string]agentDefault, []string, error) {
	var resp struct {
		Agents []agentDefault `json:"agents"`
	}
	// tool_bridge.agent_defaults in Go (agent.AgentDefaults): the profile's own agents, then the stock ones
	for _, d := range agent.AgentDefaults(s.Profile.Agents) {
		resp.Agents = append(resp.Agents, agentDefault{Name: d.Name, Prompt: d.Prompt, Tools: d.Tools, Model: d.Model,
			Temperature: d.Temperature, UseRAG: d.UseRAG, Source: d.Source})
	}
	m, order := map[string]agentDefault{}, []string{}
	for _, d := range resp.Agents {
		if _, dup := m[d.Name]; !dup {
			m[d.Name], order = d, append(order, d.Name)
		}
	}
	return m, order, nil
}

func (s *Server) mcpServers(ctx context.Context, token string) ([]mcpServer, error) {
	// mcp.json is read here (internal/mcp), as tool_bridge.mcp_servers did in the worker: names, transport,
	// approval and enabled only.
	var out []mcpServer
	for _, sv := range mcp.Servers() {
		out = append(out, mcpServer{Name: sv.Name, Transport: sv.Transport, Approval: sv.Approval, Enabled: sv.Enabled})
	}
	return out, nil
}

func (s *Server) loadAgents(ctx context.Context) ([]agentRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, name, model, system_prompt, temperature, use_rag, coalesce(tools, '{}')
		FROM agents WHERE NOT archived ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []agentRow
	for rows.Next() {
		var a agentRow
		if err := rows.Scan(&a.ID, &a.Name, &a.Model, &a.Prompt, &a.Temperature, &a.UseRAG, &a.Tools); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// hiddenAgents are the agents hidden from the lists (agent.Tidy: the generic agents in an installed app).
func (s *Server) hiddenAgents(ctx context.Context) []agentRow {
	rows, err := s.Pool.Query(ctx, "SELECT id, name FROM agents WHERE archived ORDER BY id")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []agentRow
	for rows.Next() {
		var a agentRow
		if rows.Scan(&a.ID, &a.Name) == nil {
			out = append(out, a)
		}
	}
	return out
}

func (s *Server) loadAgent(ctx context.Context, q pgx.Row) (agentRow, error) {
	var a agentRow
	err := q.Scan(&a.ID, &a.Name, &a.Model, &a.Prompt, &a.Temperature, &a.UseRAG, &a.Tools)
	return a, err
}

func (s *Server) agentVersions(ctx context.Context, id int64) ([]agentVersion, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, name, model, system_prompt, temperature, use_rag, coalesce(tools, '{}'), note, created_at
		FROM agent_versions WHERE agent_id=$1 ORDER BY id DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []agentVersion
	for rows.Next() {
		var v agentVersion
		if err := rows.Scan(&v.VID, &v.Name, &v.Model, &v.Prompt, &v.Temperature, &v.UseRAG, &v.Tools, &v.Note, &v.Created); err != nil {
			return nil, err
		}
		v.ID = id
		out = append(out, v)
	}
	return out, rows.Err()
}

// splitGrants separates single tool grants from whole-MCP-server grants ("mcp:<server>").
func splitGrants(tools []string) (plain, mcp []string) {
	for _, t := range tools {
		if strings.HasPrefix(t, "mcp:") {
			mcp = append(mcp, strings.TrimPrefix(t, "mcp:"))
		} else {
			plain = append(plain, t)
		}
	}
	return
}

// firstSentence is the card description: the prompt's first sentence (or line), clipped.
func firstSentence(p string) string {
	p = strings.Join(strings.Fields(firstPara(p)), " ")
	for i := 0; i+1 < len(p); i++ {
		if (p[i] == '.' || p[i] == '?' || p[i] == '!') && p[i+1] == ' ' && i > 12 {
			p = p[:i+1]
			break
		}
	}
	return clipText(p, 170)
}

func firstPara(p string) string {
	p = strings.TrimSpace(p)
	if i := strings.Index(p, "\n\n"); i >= 0 {
		return p[:i]
	}
	return p
}

// titleName turns a slug into a display name: "deep_researcher" -> "Deep researcher".
func titleName(n string) string {
	n = strings.NewReplacer("_", " ", "-", " ").Replace(n)
	if n == "" {
		return n
	}
	r := []rune(n)
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

func fmtTemp(t float64) string { return strconv.FormatFloat(float64(float32(t)), 'f', -1, 32) }

func sameSet(a, b []string) bool {
	x, y := append([]string{}, a...), append([]string{}, b...)
	sort.Strings(x)
	sort.Strings(y)
	return strings.Join(x, "\x00") == strings.Join(y, "\x00")
}

func sameAgent(a, b agentRow) bool {
	return a.Name == b.Name && a.model() == b.model() && a.Prompt == b.Prompt && fmtTemp(a.Temperature) == fmtTemp(b.Temperature) &&
		a.UseRAG == b.UseRAG && sameSet(a.Tools, b.Tools)
}

func postButton(t, action, label, cls, confirm string, tip ...string) string {
	on, ti := "", ""
	if len(tip) > 0 && tip[0] != "" {
		ti = ` title="` + H(tip[0]) + `"`
	}
	if confirm != "" {
		on = ` onsubmit="return confirm('` + H(confirm) + `')"`
	}
	return `<form class="inline" method="post" action="` + H(Q(t, action)) + `"` + on + `><input type="hidden" name="t" value="` + H(t) +
		`"><button class="link` + cls + `"` + ti + `>` + H(label) + `</button></form>`
}

// ── list ──────────────────────────────────────────────────────────────────────────────────────────

func (s *Server) agentsPage(w http.ResponseWriter, r *http.Request) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	all, err := s.loadAgents(ctx)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var agents, offModule []agentRow // agents of a module that is off here are hidden with it (agent_modules.go)
	for _, a := range all {
		if s.agentOn(a.Name) {
			agents = append(agents, a)
		} else {
			offModule = append(offModule, a)
		}
	}
	defs, order, defErr := s.agentDefaults(ctx, t)
	cur := s.getSetting(ctx, s.settingKey("current_agent"), s.Profile.DefaultAgent)
	def := s.getSetting(ctx, "default_model", "")
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head("Agents", "Who answers in Chat and does delegated work: instructions, model, the tools and MCP servers each may use, and whether it reads the library first.",
		`<a class="btn" href="`+H(Q(t, "/system/agents/new"))+`">+ Create agent</a>`) + flashHTML(r))
	builtin := 0
	have := map[string]bool{}
	for _, a := range agents {
		have[a.Name] = true
		if _, ok := defs[a.Name]; ok {
			builtin++
		}
	}
	fmt.Fprintf(&b, `<section class="card"><div class="lhead"><h2>Agent list</h2><span class="note">%d total · %d built-in · %d custom</span></div>`,
		len(agents), builtin, len(agents)-builtin)
	if defErr != nil {
		b.WriteString(`<p class="flash err">Couldn't read the built-in defaults (` + H(defErr.Error()) + `), so every agent shows as custom.</p>`)
	}
	b.WriteString(`<div class="agrid">`)
	for _, a := range agents {
		link := Q(t, fmt.Sprintf("/system/agents/%d", a.ID))
		plain, mcp := splitGrants(a.Tools)
		badge := `<span class="pill muted">Custom</span>`
		if d, ok := defs[a.Name]; ok {
			badge = `<span class="pill h3" title="seeded by ` + H(map[string]string{"profile": "this profile", "stock": "Dixie"}[d.Source]) + `">Built-in</span>`
			if strings.TrimSpace(d.Prompt) != strings.TrimSpace(a.Prompt) {
				badge += `<span class="pill warn" title="the prompt differs from the built-in default">edited</span>`
			}
		}
		if a.Name == cur {
			badge += `<span class="pill dot info">answers in Chat</span>`
		}
		model := `<span class="cnt" title="no model of its own">model: default` + map[bool]string{true: " · " + H(def), false: ""}[def != ""] + `</span>`
		if a.model() != "" {
			model = `<span class="cnt">model: ` + H(a.model()) + `</span>`
		}
		lib := `<span class="cnt">Library on</span>`
		if !a.UseRAG {
			lib = `<span class="cnt off">Library off</span>`
		}
		fmt.Fprintf(&b, `<article class="acard"><div class="atop"><span class="aicon">%s</span><a class="aname" href="%s">%s</a><span class="mono slug">%s</span>%s</div>`,
			agentIcon, H(link), H(titleName(a.Name)), H(a.Name), badge)
		desc := firstSentence(a.Prompt)
		if desc == "" {
			desc = "No instructions yet."
		}
		b.WriteString(`<p class="adesc">` + H(desc) + `</p>`)
		fmt.Fprintf(&b, `<div class="abadges"><span class="cnt">Tools %d</span><span class="cnt">MCP %d</span>%s%s</div>`, len(plain), len(mcp), lib, model)
		b.WriteString(`<div class="aacts">`)
		if a.Name != cur {
			b.WriteString(postButton(t, fmt.Sprintf("/system/agents/%d/use", a.ID), "Make chat agent", "", "", "Let this agent answer your questions in Chat"))
		}
		b.WriteString(postButton(t, fmt.Sprintf("/system/agents/%d/duplicate", a.ID), "Duplicate", "", "", "Make a copy of this agent that you can change"))
		b.WriteString(`</div></article>`)
	}
	b.WriteString(`</div>`)
	hidden := s.hiddenAgents(ctx)
	if len(hidden) > 0 {
		var hs []string
		for _, h := range hidden {
			have[h.Name] = true
			hs = append(hs, H(h.Name)+" "+postButton(t, fmt.Sprintf("/system/agents/%d/unhide", h.ID), "Show again", "link", "", "Put this agent back on the list"))
		}
		b.WriteString(`<p class="note missing">Hidden: the generic agents of the development harness (kept with their conversations): ` + strings.Join(hs, " · ") + `</p>`)
	}
	if len(offModule) > 0 {
		var hs []string
		for _, h := range offModule {
			have[h.Name] = true
			hs = append(hs, H(h.Name)+` <span class="note">(needs the `+H(profile.ModuleLabel(profile.AgentModule(h.Name)))+` module)</span>`)
		}
		b.WriteString(`<p class="note missing">Hidden with a module that is off here (kept with their tools and conversations; switch the module on under <a href="` +
			H(Q(t, "/system/areas")) + `">Research areas</a>): ` + strings.Join(hs, " · ") + `</p>`)
	}
	var missing []string
	for _, n := range order {
		if d, ok := defs[n]; ok && d.Source == "stock" && paths.AppLayout() && len(s.Profile.Agents) > 0 {
			continue // an installed app offers its research area's agents only
		}
		if !have[n] && s.agentOn(n) {
			missing = append(missing, `<a href="`+H(Q(t, "/system/agents/new", "from", n))+`">`+H(n)+`</a>`)
		}
	}
	if len(missing) > 0 {
		b.WriteString(`<p class="note missing">Built-in agents not in this library: ` + strings.Join(missing, " · ") + `. Open one to add it with its default prompt and tools.</p>`)
	}
	b.WriteString(`</section></main>`)
	s.Page(w, r, "Agents", "Agents", "agents", sysCSS+agentCSS, b.String())
}

// ── detail ────────────────────────────────────────────────────────────────────────────────────────

var agentTabs = []struct{ ID, Label string }{
	{"prompt", "Prompt"}, {"model", "Model & behaviour"}, {"tools", "Tools"}, {"mcp", "MCP"}, {"versions", "Versions"},
}

func validTab(tab string) string {
	for _, x := range agentTabs {
		if x.ID == tab {
			return tab
		}
	}
	return "prompt"
}

func (s *Server) agentPage(w http.ResponseWriter, r *http.Request) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/system/agents/"), "/")
	idStr, action := parts[0], ""
	if len(parts) > 1 {
		action = parts[1]
	}
	id, _ := strconv.ParseInt(idStr, 10, 64)
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		if action == "triggers" {
			s.triggersPage(w, r, id)
			return
		}
		switch action {
		case "use":
			var name string
			if s.Pool.QueryRow(ctx, "SELECT name FROM agents WHERE id=$1", id).Scan(&name) != nil {
				http.NotFound(w, r)
				return
			}
			s.setSetting(ctx, s.settingKey("current_agent"), name)
			redirect(w, r, "/system/agents", name+" now answers in Chat")
		case "duplicate":
			s.duplicateAgent(w, r, id)
		case "unhide":
			s.Pool.Exec(ctx, "UPDATE agents SET archived=false WHERE id=$1", id)
			redirect(w, r, "/system/agents", "the agent shows again")
		case "delete":
			var n int
			s.Pool.QueryRow(ctx, "SELECT count(*) FROM agents").Scan(&n)
			if n <= 1 {
				redirect(w, r, "/system/agents", "!keep at least one agent")
				return
			}
			_, err := s.Pool.Exec(ctx, "DELETE FROM agents WHERE id=$1", id)
			if err != nil {
				redirect(w, r, fmt.Sprintf("/system/agents/%d", id), "!"+err.Error())
				return
			}
			redirect(w, r, "/system/agents", "agent deleted")
		case "":
			s.saveAgent(w, r, idStr, id)
		default:
			http.NotFound(w, r)
		}
		return
	}
	if action == "triggers" && id != 0 {
		s.triggersPage(w, r, id)
		return
	}
	if action != "" || (idStr != "new" && id == 0) {
		http.NotFound(w, r)
		return
	}
	qs := r.URL.Query()
	tab := validTab(qs.Get("tab"))
	defs, _, defErr := s.agentDefaults(ctx, t)
	var saved agentRow // the agent as stored (zero for a new one)
	a := agentRow{Temperature: 0.4, UseRAG: true}
	if idStr != "new" {
		var err error
		saved, err = s.loadAgent(ctx, s.Pool.QueryRow(ctx, `SELECT id, name, model, system_prompt, temperature, use_rag,
			coalesce(tools, '{}') FROM agents WHERE id=$1`, id))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		a = saved
	} else if d, ok := defs[qs.Get("from")]; ok { // add a built-in agent that isn't in this library
		a = agentRow{Name: d.Name, Model: d.Model, Prompt: d.Prompt, Temperature: d.Temperature, UseRAG: d.UseRAG, Tools: d.Tools}
	}
	var versions []agentVersion
	if idStr != "new" {
		versions, _ = s.agentVersions(ctx, id)
	}
	findVersion := func(k string) *agentVersion {
		vid, _ := strconv.ParseInt(qs.Get(k), 10, 64)
		for i := range versions {
			if versions[i].VID == vid {
				return &versions[i]
			}
		}
		return nil
	}
	note := ""
	loaded := findVersion("load")
	if loaded != nil { // "Load into editor": the form shows that version; saving is still explicit
		a = loaded.agentRow
		note = fmt.Sprintf("restored version #%d", loaded.VID)
	}
	cur := s.getSetting(ctx, s.settingKey("current_agent"), s.Profile.DefaultAgent)
	defName := a.Name
	if idStr != "new" {
		defName = saved.Name
	}
	d, isBuiltin := defs[defName]

	title := "New agent"
	if idStr != "new" {
		title = titleName(saved.Name)
	}
	sub := `<a href="` + H(Q(t, "/system/agents")) + `">← all agents</a>`
	if idStr != "new" {
		sub += ` · <span class="mono">` + H(saved.Name) + `</span> · `
		if isBuiltin {
			sub += `<span class="pill h3">Built-in</span>`
		} else {
			sub += `<span class="pill muted">Custom</span>`
		}
		if saved.Name == cur {
			sub += ` <span class="pill dot info">answers in Chat</span>`
		}
	}
	right := ""
	if idStr != "new" && saved.Name != cur {
		right = postButton(t, "/system/agents/"+idStr+"/use", "Make chat agent", "", "", "Let this agent answer your questions in Chat")
		right = strings.Replace(right, `<button class="link"`, `<button class="btn ghost"`, 1)
	}
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head(title, sub, right) + flashHTML(r))
	if loaded != nil {
		fmt.Fprintf(&b, `<div class="loadnote" role="status">Version #%d from %s is loaded into the editor. Nothing changes until you save; the agent as it is now is kept as a version. <a href="%s">Discard</a></div>`,
			loaded.VID, H(loaded.Created.Local().Format("2 Jan 2006 15:04")), H(Q(t, "/system/agents/"+idStr, "tab", "versions")))
	}
	// tabs
	plain, mcpGrants := splitGrants(a.Tools)
	counts := map[string]string{"tools": strconv.Itoa(len(plain)), "mcp": strconv.Itoa(len(mcpGrants)), "versions": strconv.Itoa(len(versions))}
	b.WriteString(`<nav class="seg tabs" role="tablist" aria-label="Agent settings">`)
	for _, x := range agentTabs {
		n := ""
		if c, ok := counts[x.ID]; ok {
			n = `<span class="n">` + c + `</span>`
		}
		kv := []string{"tab", x.ID}
		if loaded != nil {
			kv = append(kv, "load", qs.Get("load"))
		}
		fmt.Fprintf(&b, `<a role="tab" href="%s" data-tab="%s" aria-selected="%t">%s%s</a>`,
			H(Q(t, "/system/agents/"+idStr, kv...)), x.ID, x.ID == tab, H(x.Label), n)
	}
	if idStr != "new" {
		var nt int
		s.Pool.QueryRow(ctx, "SELECT count(*) FROM agent_triggers WHERE agent_id=$1", id).Scan(&nt)
		fmt.Fprintf(&b, `<a href="%s">Triggers<span class="n">%d</span></a>`, H(Q(t, "/system/agents/"+idStr+"/triggers")), nt)
	}
	b.WriteString(`</nav>`)

	b.WriteString(`<form class="card panel" id="agentform" method="post" action="` + H(Q(t, "/system/agents/"+idStr)) + `"><input type="hidden" name="t" value="` + H(t) + `">`)
	b.WriteString(`<input type="hidden" name="tab" value="` + H(tab) + `">`)
	fmt.Fprintf(&b, `<div class="namerow"><label>Name (letters, digits, - and _)<input type="text" name="name" value="%s" required pattern="[A-Za-z0-9_\-]+"></label></div>`, H(a.Name))

	panel := func(id string) string {
		return `<section class="panel" role="tabpanel" data-panel="` + id + `"` + map[bool]string{true: "", false: " hidden"}[id == tab] + `>`
	}

	// Prompt
	b.WriteString(panel("prompt"))
	b.WriteString(`<div class="pgrid"><label>Instructions (system prompt)<textarea name="prompt" id="prompt">` + H(a.Prompt) + `</textarea></label>`)
	switch {
	case isBuiltin:
		state := `<span class="pill ok">matches the editor</span>`
		if strings.TrimSpace(d.Prompt) != strings.TrimSpace(a.Prompt) {
			state = `<span class="pill warn">differs from the editor</span>`
		}
		src := map[string]string{"profile": "this profile's profile.toml", "stock": "Dixie's stock agents"}[d.Source]
		b.WriteString(`<div class="defbox"><div class="defbar"><b>Built-in default (read-only, for reference)</b>` + state + `</div>`)
		b.WriteString(`<pre id="defprompt">` + H(d.Prompt) + `</pre>`)
		b.WriteString(`<div class="defbar"><button type="button" class="btn ghost" data-restore="prompt" title="Copy the built-in instructions into the editor (nothing changes until you save)">Restore default</button><span class="note" data-restored hidden>Default copied into the editor. Save to keep it.</span></div>`)
		b.WriteString(`<p class="note">From ` + H(src) + `. Restoring fills the editor only; nothing changes until you save.</p></div>`)
	case defErr != nil:
		b.WriteString(`<div class="defbox"><p class="note">Couldn't read the built-in defaults: ` + H(defErr.Error()) + `.</p></div>`)
	default:
		b.WriteString(`<div class="defbox"><b>Custom agent</b><p class="note">No built-in default: this agent was created here. Its earlier prompts are under Versions.</p></div>`)
	}
	b.WriteString(`</div></section>`)

	// Model & behaviour
	b.WriteString(panel("model"))
	model := a.model()
	b.WriteString(modelsCSS + `<div class="grid" style="display:grid;gap:12px;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));align-items:start"><div>`)
	b.WriteString(`<div class="mx">` + s.agentField(ctx, model) + `</div>`)
	b.WriteString(`</div>`)
	fmt.Fprintf(&b, `<label>Temperature (0 = focused, 2 = loose)<input type="number" id="f-temp" name="temperature" min="0" max="2" step="0.05" value="%s"></label></div>`, fmtTemp(a.Temperature))
	b.WriteString(`<label class="check"><input type="checkbox" id="f-rag" name="use_rag" value="1"` + checked(a.UseRAG) + `> Search the library before answering (RAG): each turn starts with the passages that match the question</label>`)
	if isBuiltin {
		dm := "default model"
		if d.Model != nil && *d.Model != "" {
			dm = *d.Model
		}
		dmv := ""
		if d.Model != nil {
			dmv = *d.Model
		}
		dmJS, _ := json.Marshal(map[string]any{"model": dmv, "temperature": fmtTemp(d.Temperature), "use_rag": d.UseRAG})
		fmt.Fprintf(&b, `<div class="defbar note"><span>Built-in default: model <b class="mono">%s</b> · temperature <b>%s</b> · library <b>%s</b></span><button type="button" class="btn ghost" data-restore-model='%s' title="Put back the built-in model, temperature and library setting (nothing changes until you save)">Restore defaults</button></div>`,
			H(dm), fmtTemp(d.Temperature), map[bool]string{true: "on", false: "off"}[d.UseRAG], H(string(dmJS)))
	}
	b.WriteString(`<p class="note">Which model each job uses is set under <a href="` + H(Q(t, "/system/models")) + `">Models</a>; how many passages the library search brings is under <a href="` + H(Q(t, "/system/rag")) + `">Retrieval</a>.</p></section>`)

	// Tools
	b.WriteString(panel("tools"))
	have := map[string]bool{}
	for _, x := range plain {
		have[x] = true
	}
	cat, catErr := s.toolCatalog(ctx, t)
	if catErr != nil {
		b.WriteString(`<p class="flash err">Couldn't load the tool list: ` + H(catErr.Error()) + `. The current grants are kept.</p>`)
		for _, x := range plain {
			b.WriteString(`<input type="hidden" name="tool" value="` + H(x) + `">`)
		}
	} else {
		b.WriteString(`<p class="note">Presets tick a whole set: `)
		names := make([]string, 0, len(cat.Presets))
		for k := range cat.Presets {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			js, _ := json.Marshal(cat.Presets[k])
			b.WriteString(`<button type="button" class="link" data-preset='` + H(string(js)) + `' title="Also tick every tool in this set">` + H(k) + `</button> · `)
		}
		if isBuiltin {
			dt, _ := splitGrants(d.Tools)
			js, _ := json.Marshal(dt)
			b.WriteString(`<button type="button" class="link" data-preset='` + H(string(js)) + `' data-exact="1" title="Untick everything, then tick the built-in set">built-in default</button> · `)
		}
		b.WriteString(`<button type="button" class="link bad" data-preset="[]" title="Untick every tool">clear all</button></p>`)
		groups, by := groupTools(cat.Tools)
		for _, g := range groups {
			n := 0
			for _, x := range by[g] {
				if have[x.Name] {
					n++
				}
			}
			fmt.Fprintf(&b, `<details class="toolgrp"%s><summary title="Show or hide the tools in this group">%s <span class="note">%d of %d</span></summary><div class="opts">`,
				map[bool]string{true: " open"}[n > 0], H(g), n, len(by[g]))
			for _, x := range by[g] {
				warn := ""
				if x.ApprovalDefault {
					warn = ` <span class="pill warn" title="asks you before running">asks</span>`
				}
				if !x.Enabled {
					warn += ` <span class="pill muted" title="switched off under Tools">off</span>`
				}
				b.WriteString(`<label title="` + H(x.Description) + `"><input type="checkbox" name="tool" value="` + H(x.Name) + `"` + checked(have[x.Name]) + `>` + H(x.Name) + warn + `</label>`)
				delete(have, x.Name)
			}
			b.WriteString(`</div></details>`)
		}
		var rest []string
		needs := map[string][]string{} // module label -> granted tools of that module, which is off here
		for x := range have {          // grants for tools not registered here (single MCP tools, plugins): keep them
			if m := s.toolNeedsModule(x); m != "" {
				needs[m] = append(needs[m], x)
			} else {
				rest = append(rest, x)
			}
		}
		sort.Strings(rest)
		for _, x := range rest {
			b.WriteString(`<input type="hidden" name="tool" value="` + H(x) + `">`)
		}
		mods := make([]string, 0, len(needs))
		for m := range needs {
			mods = append(mods, m)
		}
		sort.Strings(mods)
		for _, m := range mods {
			sort.Strings(needs[m])
			for _, x := range needs[m] {
				b.WriteString(`<input type="hidden" name="tool" value="` + H(x) + `">`)
			}
			b.WriteString(`<p class="note needs-module">Granted, but needs the ` + H(m) + ` module, which is off in this research area: <span class="mono">` +
				H(strings.Join(needs[m], ", ")) + `</span>. Kept: switching the module on under <a href="` + H(Q(t, "/system/areas")) +
				`">Research areas</a> gives them back.</p>`)
		}
		if len(rest) > 0 {
			b.WriteString(`<p class="note">Also granted, not registered in the web process: <span class="mono">` + H(strings.Join(rest, ", ")) + `</span> (kept).</p>`)
		}
	}
	b.WriteString(`<p class="note">Switch a tool off for every agent, or change whether it asks first, under <a href="` + H(Q(t, "/system/tools")) + `">Tools</a>.</p></section>`)

	// MCP
	b.WriteString(panel("mcp"))
	servers, mcpErr := s.mcpServers(ctx, t)
	granted := map[string]bool{}
	for _, m := range mcpGrants {
		granted[m] = true
	}
	b.WriteString(`<p class="note">Grant a whole MCP server: the agent may call every tool it offers (<span class="mono">mcp:&lt;server&gt;</span>). Servers are configured in <span class="mono">~/.config/dixie/mcp.json</span>; their status and OAuth log in: <a href="` + H(Q(t, "/system/mcp")) + `">System › MCP</a>.</p>`)
	if mcpErr != nil {
		b.WriteString(`<p class="flash err">Couldn't read the MCP servers: ` + H(mcpErr.Error()) + `. The current grants are kept.</p>`)
		for _, m := range mcpGrants {
			b.WriteString(`<input type="hidden" name="tool" value="mcp:` + H(m) + `">`)
		}
	} else {
		b.WriteString(`<div class="mcplist">`)
		for _, sv := range servers {
			pills := `<span class="pill muted">` + H(sv.Transport) + `</span>`
			switch sv.Approval {
			case "ask":
				pills += `<span class="pill warn">asks before every call</span>`
			case "never":
				pills += `<span class="pill muted">never asks</span>`
			default:
				pills += `<span class="pill muted">asks unless read-only</span>`
			}
			if !sv.Enabled {
				pills += `<span class="pill bad">disabled</span>`
			}
			b.WriteString(`<label><input type="checkbox" name="tool" value="mcp:` + H(sv.Name) + `"` + checked(granted[sv.Name]) + `><span class="mono">` + H(sv.Name) + `</span>` + pills + `</label>`)
			delete(granted, sv.Name)
		}
		var gone []string
		for m := range granted {
			gone = append(gone, m)
		}
		sort.Strings(gone)
		for _, m := range gone {
			b.WriteString(`<label><input type="checkbox" name="tool" value="mcp:` + H(m) + `" checked><span class="mono">` + H(m) + `</span><span class="pill warn">not in mcp.json</span></label>`)
		}
		b.WriteString(`</div>`)
		if len(servers) == 0 && len(gone) == 0 {
			b.WriteString(`<p class="note">No MCP servers are configured yet.</p>`)
		}
	}
	b.WriteString(`</section>`)

	// Versions
	b.WriteString(panel("versions"))
	if idStr == "new" {
		b.WriteString(`<p class="note">Versions start with the first save.</p>`)
	} else {
		b.WriteString(`<p class="note">Each save keeps the agent as it was before, with the note given for that save. View one, compare it with the current agent, or load it into the editor and save it back.</p>`)
		if sel := findVersion("v"); sel != nil {
			if qs.Get("cmp") == "1" {
				b.WriteString(versionCompare(*sel, saved))
			} else {
				b.WriteString(versionView(t, idStr, *sel))
			}
		}
		if len(versions) == 0 {
			b.WriteString(`<p class="note">No earlier versions yet.</p>`)
		} else {
			b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th>Version</th><th>Saved over</th><th>Note</th><th>Model</th><th class="num">Tools</th><th></th></tr></thead><tbody>`)
			for _, v := range versions {
				vp, vm := splitGrants(v.Tools)
				m := v.model()
				if m == "" {
					m = "default"
				}
				noteTxt := v.Note
				if noteTxt == "" {
					noteTxt = "—"
				}
				vs := strconv.FormatInt(v.VID, 10)
				fmt.Fprintf(&b, `<tr><td class="mono">#%d</td><td>%s</td><td>%s</td><td class="mono">%s</td><td class="num">%d%s</td><td><div class="acts"><a href="%s">View version</a><a href="%s">Compare with current</a><a href="%s">Load into editor</a></div></td></tr>`,
					v.VID, H(v.Created.Local().Format("2 Jan 2006 15:04")), H(noteTxt), H(m), len(vp), map[bool]string{true: fmt.Sprintf(" + %d MCP", len(vm)), false: ""}[len(vm) > 0],
					H(Q(t, "/system/agents/"+idStr, "tab", "versions", "v", vs)), H(Q(t, "/system/agents/"+idStr, "tab", "versions", "v", vs, "cmp", "1")),
					H(Q(t, "/system/agents/"+idStr, "tab", "prompt", "load", vs)))
			}
			b.WriteString(`</tbody></table></div>`)
		}
	}
	b.WriteString(`</section>`)

	// save bar
	b.WriteString(`<div class="bar2"><input type="text" name="note" maxlength="200" value="` + H(note) + `" placeholder="Note for this change (optional, kept in Versions)" aria-label="Note for this change">`)
	b.WriteString(`<button class="btn" type="submit"` + map[bool]string{true: ` title="Create the agent with these settings"`, false: ` title="Save your changes (the agent as it was is kept under Versions)"`}[idStr == "new"] + `>` + map[bool]string{true: "Create agent", false: "Save"}[idStr == "new"] + `</button><a class="btn ghost" href="` + H(Q(t, "/system/agents")) + `">Cancel</a></div></form>`)
	if idStr != "new" {
		b.WriteString(`<div>` + postButton(t, "/system/agents/"+idStr+"/duplicate", "Duplicate this agent", "", "", "Make a copy of this agent that you can change") + ` · ` +
			postButton(t, "/system/agents/"+idStr+"/delete", "Delete this agent", " bad", "Delete this agent and its versions?", "Delete this agent and all its saved versions") + `</div>`)
	}
	b.WriteString(`<script>(function(){
var f=document.getElementById("agentform"),tabIn=f.querySelector("input[name=tab]");
document.querySelectorAll("[data-tab]").forEach(function(a){a.addEventListener("click",function(e){e.preventDefault();var id=a.getAttribute("data-tab");
document.querySelectorAll("[data-tab]").forEach(function(x){x.setAttribute("aria-selected",x===a?"true":"false")});
document.querySelectorAll("[data-panel]").forEach(function(p){p.hidden=p.getAttribute("data-panel")!==id});
tabIn.value=id;var u=new URL(location.href);u.searchParams.set("tab",id);history.replaceState(null,"",u)})});
document.querySelectorAll("[data-preset]").forEach(function(b){b.addEventListener("click",function(){var s=JSON.parse(b.getAttribute("data-preset"));
var all=document.querySelectorAll('[data-panel=tools] input[name=tool][type=checkbox]');
if(!s.length||b.hasAttribute("data-exact")){all.forEach(function(c){c.checked=false})}
s.forEach(function(n){all.forEach(function(c){if(c.value===n){c.checked=true;c.closest("details").open=true}})})})});
var r=document.querySelector("[data-restore=prompt]");if(r){r.addEventListener("click",function(){document.getElementById("prompt").value=document.getElementById("defprompt").textContent;
var n=document.querySelector("[data-restored]");if(n)n.hidden=false})}
var m=document.querySelector("[data-restore-model]");if(m){m.addEventListener("click",function(){var d=JSON.parse(m.getAttribute("data-restore-model"));
var fm=document.getElementById("f-model");if(window.mxSetField)mxSetField(fm,d.model||"role:chat");else fm.value=d.model||"role:chat";
document.getElementById("f-temp").value=d.temperature;document.getElementById("f-rag").checked=d.use_rag})}
})()</script>` + modelsJS + `</main>`)
	pageTitle := title
	s.Page(w, r, pageTitle, "Agents", "agents", sysCSS+agentCSS, b.String())
}

func versionFacts(a agentRow) string {
	plain, mcp := splitGrants(a.Tools)
	m := a.model()
	if m == "" {
		m = "default"
	}
	return fmt.Sprintf(`<div class="facts"><span>name <b class="mono">%s</b></span><span>model <b class="mono">%s</b></span><span>temperature <b>%s</b></span><span>library <b>%s</b></span><span>tools <b>%d</b></span><span>MCP <b>%d</b></span></div>`,
		H(a.Name), H(m), fmtTemp(a.Temperature), map[bool]string{true: "on", false: "off"}[a.UseRAG], len(plain), len(mcp))
}

func versionView(t, idStr string, v agentVersion) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<div class="vbox"><h3>Version #%d · saved over %s</h3>`, v.VID, H(v.Created.Local().Format("2 Jan 2006 15:04")))
	if v.Note != "" {
		b.WriteString(`<p class="note">Note: ` + H(v.Note) + `</p>`)
	}
	b.WriteString(versionFacts(v.agentRow))
	b.WriteString(`<pre>` + H(v.Prompt) + `</pre><div class="tlist">`)
	for _, x := range v.Tools {
		b.WriteString(`<span class="cnt mono">` + H(x) + `</span>`)
	}
	vs := strconv.FormatInt(v.VID, 10)
	fmt.Fprintf(&b, `</div><div class="defbar"><a class="btn ghost" href="%s">Compare with current</a><a class="btn ghost" href="%s">Load into editor</a></div></div>`,
		H(Q(t, "/system/agents/"+idStr, "tab", "versions", "v", vs, "cmp", "1")), H(Q(t, "/system/agents/"+idStr, "tab", "prompt", "load", vs)))
	return b.String()
}

// versionCompare lists what differs between a version and the agent as saved now: settings, tools and a line diff
// of the prompt (− only in the version, + only in the current agent).
func versionCompare(v agentVersion, cur agentRow) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<div class="vbox"><h3>Version #%d compared with the current agent</h3>`, v.VID)
	var rows []string
	diff := func(label, a, c string) {
		if a != c {
			rows = append(rows, `<tr><td>`+label+`</td><td class="mono">`+H(a)+`</td><td class="mono">`+H(c)+`</td></tr>`)
		}
	}
	dm := func(a agentRow) string {
		if a.model() == "" {
			return "default"
		}
		return a.model()
	}
	diff("Name", v.Name, cur.Name)
	diff("Model", dm(v.agentRow), dm(cur))
	diff("Temperature", fmtTemp(v.Temperature), fmtTemp(cur.Temperature))
	diff("Library", map[bool]string{true: "on", false: "off"}[v.UseRAG], map[bool]string{true: "on", false: "off"}[cur.UseRAG])
	in := func(xs []string) map[string]bool {
		m := map[string]bool{}
		for _, x := range xs {
			m[x] = true
		}
		return m
	}
	vt, ct := in(v.Tools), in(cur.Tools)
	var removed, added []string
	for x := range vt {
		if !ct[x] {
			removed = append(removed, x)
		}
	}
	for x := range ct {
		if !vt[x] {
			added = append(added, x)
		}
	}
	sort.Strings(removed)
	sort.Strings(added)
	if len(removed)+len(added) > 0 {
		rows = append(rows, `<tr><td>Tools</td><td class="mono">`+H(strings.Join(removed, ", "))+map[bool]string{true: "—", false: ""}[len(removed) == 0]+
			`</td><td class="mono">`+H(strings.Join(added, ", "))+map[bool]string{true: "—", false: ""}[len(added) == 0]+`</td></tr>`)
	}
	if len(rows) == 0 {
		b.WriteString(`<p class="note">Same name, model, temperature, library setting and tools.</p>`)
	} else {
		b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th></th><th>Version #` + strconv.FormatInt(v.VID, 10) + ` (only there)</th><th>Current (only here)</th></tr></thead><tbody>` +
			strings.Join(rows, "") + `</tbody></table></div>`)
	}
	if v.Prompt == cur.Prompt {
		b.WriteString(`<p class="note">The prompt is the same.</p>`)
	} else {
		b.WriteString(`<p class="note">Prompt: <span style="color:var(--bad)">− only in version #` + strconv.FormatInt(v.VID, 10) + `</span> · <span style="color:var(--ok)">+ only in the current agent</span></p>`)
		b.WriteString(`<pre class="diff">` + lineDiffHTML(v.Prompt, cur.Prompt) + `</pre>`)
	}
	b.WriteString(`</div>`)
	return b.String()
}

type diffOp struct {
	Kind byte // ' ', '-', '+'
	Line string
}

// lineDiff is a plain longest-common-subsequence diff of two texts' lines.
func lineDiff(a, b string) []diffOp {
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	if len(x)*len(y) > 4_000_000 { // too big to align: show it as a replacement
		var out []diffOp
		for _, l := range x {
			out = append(out, diffOp{'-', l})
		}
		for _, l := range y {
			out = append(out, diffOp{'+', l})
		}
		return out
	}
	n, m := len(x), len(y)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if x[i] == y[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	var out []diffOp
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case x[i] == y[j]:
			out = append(out, diffOp{' ', x[i]})
			i, j = i+1, j+1
		case lcs[i+1][j] >= lcs[i][j+1]:
			out = append(out, diffOp{'-', x[i]})
			i++
		default:
			out = append(out, diffOp{'+', y[j]})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, diffOp{'-', x[i]})
	}
	for ; j < m; j++ {
		out = append(out, diffOp{'+', y[j]})
	}
	return out
}

// lineDiffHTML renders the diff with two lines of context around each change.
func lineDiffHTML(a, b string) string {
	ops := lineDiff(a, b)
	keep := make([]bool, len(ops))
	for i, o := range ops {
		if o.Kind != ' ' {
			for k := max(0, i-2); k <= min(len(ops)-1, i+2); k++ {
				keep[k] = true
			}
		}
	}
	var out strings.Builder
	skipped := 0
	flush := func() {
		if skipped > 0 {
			fmt.Fprintf(&out, `<span class="gap">  … %d unchanged line%s</span>`, skipped, map[bool]string{true: "s", false: ""}[skipped != 1])
			skipped = 0
		}
	}
	for i, o := range ops {
		if !keep[i] {
			skipped++
			continue
		}
		flush()
		cls := map[byte]string{' ': "", '-': ` class="del"`, '+': ` class="add"`}[o.Kind]
		out.WriteString(`<span` + cls + `>` + string(o.Kind) + ` ` + H(o.Line) + `</span>`)
	}
	flush()
	return out.String()
}

// ── writes ────────────────────────────────────────────────────────────────────────────────────────

func agentRedirect(w http.ResponseWriter, r *http.Request, path, tab, flash string) {
	http.Redirect(w, r, Q(r.URL.Query().Get("t"), path, "tab", tab, "flash", flash), http.StatusSeeOther)
}

func (s *Server) saveAgent(w http.ResponseWriter, r *http.Request, idStr string, id int64) {
	ctx, f := r.Context(), r.PostForm
	tab := validTab(f.Get("tab"))
	name := strings.TrimSpace(f.Get("name"))
	temp, err := strconv.ParseFloat(f.Get("temperature"), 64)
	if !agentNameRE.MatchString(name) || err != nil || temp < 0 || temp > 2 {
		agentRedirect(w, r, "/system/agents/"+idStr, tab, "!a name (letters, digits, - and _) and a temperature between 0 and 2 are needed")
		return
	}
	next := agentRow{Name: name, Prompt: f.Get("prompt"), Temperature: temp, UseRAG: f.Get("use_rag") == "1"}
	if m := strings.TrimSpace(f.Get("model")); m != "" {
		m, err := s.agentModelValue(ctx, m)
		if err != nil {
			agentRedirect(w, r, "/system/agents/"+idStr, tab, "!"+err.Error())
			return
		}
		next.Model = &m
	}
	seen := map[string]bool{}
	next.Tools = []string{}
	for _, x := range f["tool"] {
		if x = strings.TrimSpace(x); x != "" && !seen[x] {
			seen[x] = true
			next.Tools = append(next.Tools, x)
		}
	}
	note := strings.TrimSpace(f.Get("note"))
	if len([]rune(note)) > 200 {
		note = string([]rune(note)[:200])
	}
	msg := "Changes saved: the next chat turn uses them"
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if idStr == "new" {
			msg = "Agent created"
			return tx.QueryRow(ctx, `INSERT INTO agents(name, model, system_prompt, temperature, use_rag, tools)
				VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, next.Name, next.Model, next.Prompt, next.Temperature, next.UseRAG, next.Tools).Scan(&id)
		}
		old, err := s.loadAgent(ctx, tx.QueryRow(ctx, `SELECT id, name, model, system_prompt, temperature, use_rag,
			coalesce(tools, '{}') FROM agents WHERE id=$1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if sameAgent(old, next) {
			msg = "No changes to save"
			return nil
		}
		var vid int64
		if err := tx.QueryRow(ctx, `INSERT INTO agent_versions(agent_id, name, model, system_prompt, temperature, use_rag, tools, note)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, id, old.Name, old.Model, old.Prompt, old.Temperature, old.UseRAG, old.Tools, note).Scan(&vid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE agents SET name=$2, model=$3, system_prompt=$4, temperature=$5, use_rag=$6, tools=$7
			WHERE id=$1`, id, next.Name, next.Model, next.Prompt, next.Temperature, next.UseRAG, next.Tools); err != nil {
			return err
		}
		if old.Name != next.Name { // a renamed chat agent keeps answering in Chat
			if _, err := tx.Exec(ctx, `UPDATE settings SET value=$2 WHERE key=$1 AND value=$3`,
				s.settingKey("current_agent"), next.Name, old.Name); err != nil {
				return err
			}
		}
		msg = fmt.Sprintf("Changes saved: the next chat turn uses them. The previous version is kept as #%d", vid)
		return nil
	})
	if err != nil {
		if err == pgx.ErrNoRows {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(err.Error(), "agents_name_key") {
			err = fmt.Errorf("another agent is already called %s", name)
		}
		agentRedirect(w, r, "/system/agents/"+idStr, tab, "!"+err.Error())
		return
	}
	agentRedirect(w, r, fmt.Sprintf("/system/agents/%d", id), tab, msg)
}

func (s *Server) duplicateAgent(w http.ResponseWriter, r *http.Request, id int64) {
	ctx := r.Context()
	var src string
	if s.Pool.QueryRow(ctx, "SELECT name FROM agents WHERE id=$1", id).Scan(&src) != nil {
		http.NotFound(w, r)
		return
	}
	name := src + "-copy"
	for i := 2; ; i++ {
		var n int
		s.Pool.QueryRow(ctx, "SELECT count(*) FROM agents WHERE name=$1", name).Scan(&n)
		if n == 0 {
			break
		}
		name = fmt.Sprintf("%s-copy-%d", src, i)
	}
	var nid int64
	err := s.Pool.QueryRow(ctx, `INSERT INTO agents(name, model, system_prompt, temperature, use_rag, tools)
		SELECT $2, model, system_prompt, temperature, use_rag, tools FROM agents WHERE id=$1 RETURNING id`, id, name).Scan(&nid)
	if err != nil {
		redirect(w, r, "/system/agents", "!"+err.Error())
		return
	}
	redirect(w, r, fmt.Sprintf("/system/agents/%d", nid), "Duplicated "+src+" as "+name+": rename it and save")
}
