package web

// System → MCP: the form that adds, changes and removes servers in mcp.json (internal/mcp/edit.go), and
// "Test connection". Secret values never come back to the page: a stored literal header or env value shows
// as "set" with an empty field to replace it; a ${NAME} reference shows as itself. Typed values can go to the
// app's .env instead of mcp.json ("keep in .env"). A stdio server runs a program on this computer: the form
// says so and wants a confirmation, and in the app only a request from this computer may save or test one.

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"dixie/internal/mcp"
	"dixie/internal/paths"
	"dixie/internal/setup"
)

const mcpEditCSS = `
.sys .kv, .sys .kv .rows { display: grid; gap: 8px }
.sys .phead .mono { overflow-wrap: anywhere }
.sys .kv .row { display: grid; grid-template-columns: minmax(120px, 1fr) minmax(160px, 2fr) 130px 210px; gap: 8px; align-items: center }
.sys form#mcpf label { align-content: start }
@media (max-width: 700px) { .sys .kv .row { grid-template-columns: 1fr 1fr } }
.sys .kv .state { font-size: 12px; color: var(--ink-2); white-space: nowrap }
.sys .warn { padding: 9px 12px; border-radius: 8px; border: 1px solid var(--warn); background: color-mix(in srgb, var(--warn) 8%, transparent); font-size: 13px }
.sys fieldset[hidden] { display: none }
.sys form#mcpf { grid-template-columns: repeat(auto-fit, minmax(300px, 1fr)) }
.sys fieldset { border: 1px solid var(--rule); border-radius: 10px; padding: 10px 12px; margin: 0; display: grid; gap: 10px; grid-column: 1 / -1 }
.sys legend { font-size: 13px; color: var(--ink-2); padding: 0 4px }
.sys .result { font-size: 13px }
.sys .result.ok { color: var(--ok) } .sys .result.bad { color: var(--bad) }
`

// mcpLocalOnly: in the app, saving or testing a stdio server (a program run on this computer) is allowed only
// from this computer, never through --lan.
func mcpLocalOnly(r *http.Request) bool {
	if !paths.AppLayout() {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// mcpEditForm reads the form into an edit.
func mcpEditForm(r *http.Request) (mcp.Edit, string) {
	f := r.PostForm
	e := mcp.Edit{Name: strings.TrimSpace(f.Get("name")), Transport: f.Get("transport"), URL: strings.TrimSpace(f.Get("url")),
		Command: strings.TrimSpace(f.Get("command")), Auth: f.Get("auth"), Scope: strings.TrimSpace(f.Get("scope")),
		Approval: f.Get("approval"), Enabled: f.Get("enabled") == "1"}
	if e.Auth == "none" {
		e.Auth = ""
	}
	for _, a := range strings.Split(strings.ReplaceAll(f.Get("args"), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(a) != "" {
			e.Args = append(e.Args, strings.TrimRight(a, " \t"))
		}
	}
	rows := func(p string) []mcp.Pair {
		var out []mcp.Pair
		for i := 0; i < 64; i++ {
			k := strings.TrimSpace(f.Get(p + strconv.Itoa(i) + "k"))
			if k == "" {
				continue
			}
			out = append(out, mcp.Pair{Key: k, Value: strings.TrimSpace(f.Get(p + strconv.Itoa(i) + "v")),
				Keep: f.Get(p + strconv.Itoa(i) + "o"), Secret: f.Get(p+strconv.Itoa(i)+"s") == "1"})
		}
		return out
	}
	if e.Transport == "stdio" {
		e.Env = rows("e")
	} else {
		e.Headers = rows("h")
	}
	return e, f.Get("old")
}

// mcpStdioCheck refuses a stdio server without the confirmation, or from another computer in the app.
func mcpStdioCheck(r *http.Request, e mcp.Edit) error {
	if e.Transport != "stdio" {
		return nil
	}
	if r.PostForm.Get("confirm_stdio") != "1" {
		return fmt.Errorf("a stdio server runs %q on this computer: tick the box to confirm", e.Command)
	}
	if !mcpLocalOnly(r) {
		return fmt.Errorf("stdio servers can only be added from this computer")
	}
	return nil
}

func (s *Server) mcpSave(w http.ResponseWriter, r *http.Request) {
	e, old := mcpEditForm(r)
	back := func(msg string) {
		http.Redirect(w, r, Q(r.URL.Query().Get("t"), "/system/mcp/edit", "server", old, "flash", msg), http.StatusSeeOther)
	}
	if err := mcpStdioCheck(r, e); err != nil {
		back("!" + err.Error())
		return
	}
	if err := mcp.Save(e, old, setup.SaveKeys); err != nil {
		back("!" + err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	mcp.Default.Sync(ctx, 10*time.Second)
	verb := "saved "
	if old == "" {
		verb = "added "
	}
	redirect(w, r, "/system/mcp", verb+e.Name)
}

func (s *Server) mcpTest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	e, old := mcpEditForm(r)
	fail := func(err error) { json.NewEncoder(w).Encode(mcp.TestResult{Tools: []string{}, Error: err.Error()}) }
	if err := e.Validate(); err != nil {
		fail(err)
		return
	}
	if err := mcpStdioCheck(r, e); err != nil {
		fail(err)
		return
	}
	cfg, err := e.Config(old)
	if err != nil {
		fail(err)
		return
	}
	login := old
	if login == "" {
		login = e.Name
	}
	json.NewEncoder(w).Encode(mcp.Test(r.Context(), login, cfg, 20*time.Second))
}

func (s *Server) mcpRemove(w http.ResponseWriter, r *http.Request) {
	name := r.PostForm.Get("server")
	if err := mcp.Remove(name); err != nil {
		redirect(w, r, "/system/mcp", "!"+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	mcp.Default.Sync(ctx, 0) // stops it (and its process)
	redirect(w, r, "/system/mcp", "removed "+name)
}

// mcpEditPage is the add/edit form (?server=NAME edits; none adds).
func (s *Server) mcpEditPage(w http.ResponseWriter, r *http.Request) {
	t := r.URL.Query().Get("t")
	name := r.URL.Query().Get("server")
	entries, err := mcp.Entries()
	if err != nil {
		redirect(w, r, "/system/mcp", "!"+err.Error())
		return
	}
	e := mcp.Entry{Transport: "http", Approval: "auto", Enabled: true}
	found := name == ""
	for _, x := range entries {
		if x.Name == name {
			e, found = x, true
		}
	}
	if !found {
		redirect(w, r, "/system/mcp", "!no MCP server "+name)
		return
	}
	title := "Add an MCP server"
	if name != "" {
		title = "Edit " + name
	}
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head(title, `Saved in <span class="mono">`+H(mcp.ConfigPath())+`</span>, shared by every research area. `+
		`Values may use <span class="mono">${NAME}</span> from the app's <span class="mono">.env</span>.`,
		`<a class="btn ghost" href="`+H(Q(t, "/system/mcp"))+`">Back</a>`))
	b.WriteString(flashHTML(r))
	b.WriteString(`<section class="card"><form class="grid" id="mcpf" method="post" action="` + H(Q(t, "/system/mcp/save")) + `">`)
	b.WriteString(`<input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="old" value="` + H(name) + `">`)
	b.WriteString(`<label>Name<input type="text" name="name" required pattern="[A-Za-z0-9_\-]{1,40}" value="` + H(e.Name) +
		`" placeholder="e.g. notion"><span class="note">Letters, digits, - and _. Its tools are called mcp__name__tool.</span></label>`)
	b.WriteString(`<label>Transport<select name="transport" id="transport" title="How the app talks to this server">`)
	for _, o := range [][2]string{{"http", "Streamable HTTP (a URL)"}, {"sse", "SSE (an older kind of URL)"}, {"stdio", "stdio (run a program on this computer)"}} {
		b.WriteString(`<option value="` + o[0] + `"` + selected(e.Transport, o[0]) + `>` + o[1] + `</option>`)
	}
	b.WriteString(`</select></label>`)

	// remote: url, headers, auth
	b.WriteString(`<fieldset data-for="http sse"><legend>Server address</legend>`)
	b.WriteString(`<label>URL<input type="text" name="url" value="` + H(e.URL) + `" placeholder="https://example.com/mcp"></label>`)
	b.WriteString(`<div><div class="note" style="margin-bottom:6px">Headers sent with every request (e.g. Authorization). ` +
		`Tick <b>keep in .env</b> to store a typed value in the app's <span class="mono">.env</span> and put only a reference in mcp.json.</div>`)
	b.WriteString(kvRows("h", e.Headers, true))
	b.WriteString(`</div>`)
	b.WriteString(`<div class="grid" style="display:grid;gap:12px;grid-template-columns:repeat(auto-fit,minmax(220px,1fr))">`)
	b.WriteString(`<label>Sign-in<select name="auth" title="Whether this server needs you to log in"><option value="none"` + selected(e.Auth, "") + `>None (or a header above)</option>` +
		`<option value="oauth"` + selected(e.Auth, "oauth") + `>OAuth (log in from this page after saving)</option></select></label>`)
	b.WriteString(`<label>OAuth scope<input type="text" name="scope" value="` + H(e.Scope) + `" placeholder="optional, space-separated"></label></div>`)
	b.WriteString(`</fieldset>`)

	// stdio: command, args, env
	b.WriteString(`<fieldset data-for="stdio"><legend>Program</legend>`)
	b.WriteString(`<p class="warn"><b>A stdio server is a program that runs on this computer</b>, with your user's rights, whenever Dixie connects to it ` +
		`(when you open this page or test it, and when an agent uses its tools). Add only programs you trust. Nothing is filled in or run for you: type the command yourself.</p>`)
	b.WriteString(`<label>Command<input type="text" name="command" value="` + H(e.Command) + `" placeholder="e.g. /usr/local/bin/my-mcp-server"></label>`)
	b.WriteString(`<label>Arguments<textarea name="args" style="min-height:70px" placeholder="one per line">` + H(strings.Join(e.Args, "\n")) + `</textarea></label>`)
	b.WriteString(`<div><div class="note" style="margin-bottom:6px">Environment variables for the program.</div>`)
	b.WriteString(kvRows("e", e.Env, false))
	b.WriteString(`</div>`)
	b.WriteString(`<label class="check"><input type="checkbox" name="confirm_stdio" value="1"> I understand this runs the command above on this computer</label>`)
	b.WriteString(`</fieldset>`)

	b.WriteString(`<label>Approval<select name="approval" title="When an agent must ask you before it uses one of this server's tools">`)
	for _, o := range [][2]string{{"auto", "auto: ask unless the tool is read-only"}, {"ask", "ask: before every call"}, {"never", "never ask"}} {
		b.WriteString(`<option value="` + o[0] + `"` + selected(e.Approval, o[0]) + `>` + o[1] + `</option>`)
	}
	b.WriteString(`</select></label>`)
	b.WriteString(`<label class="check" style="align-self:end"><input type="checkbox" name="enabled" value="1"` + checked(e.Enabled) + `> Enabled (offer its tools to agents)</label>`)
	b.WriteString(`<div class="actions"><button class="btn" type="submit" title="Save this server to mcp.json">Save</button><button class="btn ghost" type="button" id="mcptest" title="Connect with the settings above, without saving, and list the server's tools">Test connection</button>` +
		`<span class="result" id="mcpres" role="status"></span></div>`)
	b.WriteString(`</form></section>`)
	if name != "" {
		b.WriteString(`<section class="card"><h2>Remove</h2><form method="post" action="` + H(Q(t, "/system/mcp/remove")) +
			`" onsubmit="return confirm('Remove ` + H(name) + ` from mcp.json? Its login is forgotten too.')">` +
			`<input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="server" value="` + H(name) + `">` +
			`<p class="note">Takes the server out of mcp.json and forgets its login. Values kept in .env stay there.</p>` +
			`<p><button class="btn ghost" style="color:var(--bad)" title="Take this server out of mcp.json and forget its login">Remove ` + H(name) + `</button></p></form></section>`)
	}
	b.WriteString(`</main>`)
	b.WriteString(`<script>(function(){
var f=document.getElementById('mcpf'),sel=document.getElementById('transport');
function show(){f.querySelectorAll('fieldset[data-for]').forEach(function(fs){var on=fs.dataset.for.split(' ').indexOf(sel.value)>=0;fs.hidden=!on;fs.disabled=!on;});}
sel.addEventListener('change',show);show();
f.querySelectorAll('button.addrow').forEach(function(btn){btn.addEventListener('click',function(){
 var box=btn.parentNode.querySelector('.rows'),p=btn.dataset.p,i=+box.dataset.n;box.dataset.n=i+1;
 var row=document.createElement('div');row.className='row';
 row.innerHTML='<input type="text" name="'+p+i+'k" placeholder="name"><input type="text" name="'+p+i+'v" placeholder="value or ${NAME}" autocomplete="off">'+
  '<label class="check"><input type="checkbox" name="'+p+i+'s" value="1"'+(p==='h'?' checked':'')+'> keep in .env</label><button type="button" class="link" title="Delete this row" onclick="this.parentNode.remove()">remove</button>';
 box.appendChild(row);});});
var res=document.getElementById('mcpres');
document.getElementById('mcptest').addEventListener('click',function(){
 res.className='result';res.textContent='Connecting…';
 fetch(` + jsString(Q(t, "/system/mcp/test")) + `,{method:'POST',body:new URLSearchParams(new FormData(f))}).then(function(r){return r.json();}).then(function(d){
  if(d.ok){res.className='result ok';res.textContent='Connected'+(d.server?' to '+d.server:'')+': '+(d.tools.length?d.tools.length+' tools: '+d.tools.join(', '):'no tools');}
  else{res.className='result bad';res.textContent=d.error||'failed';}
 }).catch(function(e){res.className='result bad';res.textContent=String(e);});
});
})();</script>`)
	s.Page(w, r, "MCP", "MCP servers", "tools", sysCSS+mcpEditCSS, b.String())
}

// kvRows are a server's headers (p "h") or env (p "e") as editable rows; stored literal values are never
// written into the page.
func kvRows(p string, vals []mcp.ShownValue, secretDefault bool) string {
	var b strings.Builder
	b.WriteString(`<div class="kv"><div class="rows" data-n="` + strconv.Itoa(len(vals)+1) + `">`)
	for i, v := range vals {
		n := p + strconv.Itoa(i)
		val, ph, state := "", "", ""
		switch {
		case v.Ref != "":
			val = v.Ref
			state = "reference, set"
			if !v.RefSet {
				state = "reference, not set in .env"
			}
		case v.Set:
			ph, state = "stored, hidden: type to replace", "set (in mcp.json)"
		default:
			state = "unset"
		}
		b.WriteString(`<div class="row"><input type="text" name="` + n + `k" value="` + H(v.Key) + `">` +
			`<input type="text" name="` + n + `v" value="` + H(val) + `" placeholder="` + H(ph) + `" autocomplete="off">` +
			`<input type="hidden" name="` + n + `o" value="` + H(v.Key) + `">`)
		switch {
		case v.Ref != "": // a reference already: a value typed over it can still go to .env
			b.WriteString(`<label class="check"><input type="checkbox" name="` + n + `s" value="1"> keep in .env</label>`)
		case v.Set:
			b.WriteString(`<label class="check" title="Move the stored value out of mcp.json into .env"><input type="checkbox" name="` + n + `s" value="1"> move to .env</label>`)
		default:
			b.WriteString(`<label class="check"><input type="checkbox" name="` + n + `s" value="1"> keep in .env</label>`)
		}
		b.WriteString(`<span class="state">` + H(state) + ` · <button type="button" class="link" title="Delete this row" onclick="this.closest('.row').remove()">remove</button></span></div>`)
	}
	n := p + strconv.Itoa(len(vals))
	b.WriteString(`<div class="row"><input type="text" name="` + n + `k" placeholder="name"><input type="text" name="` + n + `v" placeholder="value or ${NAME}" autocomplete="off">` +
		`<label class="check"><input type="checkbox" name="` + n + `s" value="1"` + checked(secretDefault) + `> keep in .env</label><span></span></div>`)
	b.WriteString(`</div><button type="button" class="link addrow" data-p="` + p + `" title="Add an empty row for another name and value">+ add a row</button></div>`)
	return b.String()
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return strings.NewReplacer("<", `<`, ">", `>`, "&", `&`).Replace(string(b))
}
