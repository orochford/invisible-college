package web

// System → Models, for people who are not technical: one page, top to bottom.
//
//  1. Which model does what: one row per role in plain words, the model in use and where it runs, a status
//     dot (works / not working: why) and one Change button that opens the picker.
//  2. The picker (a <dialog>): "Let the app choose", then "On this computer" (the app's models, LM Studio's
//     and Ollama's, files added, each with whether it fits the graphics card), then "Online services" (only
//     providers with a key, and "Add a key"). A model that cannot do the job is greyed out with one reason.
//     The agent editor and the setup wizard use the same picker.
//  3. Models on this computer: one list (installed, found in LM Studio and Ollama, running servers) with Use
//     for…, Test and Remove; downloading from the catalog and adding a file are folded away under it.
//  4. Keys: each provider with its status; add, replace, remove.
//
// The jargon (aliases, every model by provider, the search models, the hardware) is in "Advanced", folded.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"dixie/internal/localmodels"
	"dixie/internal/modelroles"
)

// modelsCSS styles the components; self-contained (with fallbacks) so the setup wizard can show them too.
const modelsCSS = `<style>
.mx{--mx-line:var(--rule,var(--line,#ddd7cc));--mx-muted:var(--ink-3,var(--muted,#6b665d));--mx-card:var(--surface,var(--card,#fff));--mx-acc:var(--accent,#2b59c3);--mx-ok:var(--ok,#2e7d4f);--mx-bad:var(--bad,#b03a2e);--mx-warn:var(--warn,#b7791f)}
.mx .mx-rows{display:flex;flex-direction:column}
.mx .mx-row{display:flex;gap:10px 16px;align-items:center;flex-wrap:wrap;padding:12px 0;border-top:1px solid var(--mx-line)}
.mx .mx-row:first-child{border-top:0}
.mx .mx-job{flex:1 1 190px;min-width:0}.mx .mx-job b{display:block;font-size:15px}.mx .mx-job span{color:var(--mx-muted);font-size:13px}
.mx .mx-use{flex:2 1 260px;min-width:0;overflow-wrap:anywhere}.mx .mx-use .mx-name{font-weight:600}
.mx .mx-src{color:var(--mx-muted)}.mx .mx-state{display:block;font-size:13px;margin-top:2px}
.mx .mx-dot{display:inline-block;width:9px;height:9px;border-radius:50%;margin-right:6px;vertical-align:1px;background:var(--mx-ok)}
.mx .mx-dot.bad{background:var(--mx-bad)}.mx .mx-dot.off{background:var(--mx-muted)}
.mx .mx-state.bad{color:var(--mx-bad)}.mx .mx-state.warn{color:var(--mx-warn)}.mx .mx-state.off{color:var(--mx-muted)}.mx .mx-state.ok{color:var(--mx-ok)}
.mx .mx-tag{display:inline-block;font-size:12px;border:1px solid var(--mx-line);border-radius:10px;padding:0 7px;margin-left:4px;color:var(--mx-muted);white-space:nowrap}
.mx .mx-tag.ok{color:var(--mx-ok);border-color:currentColor}.mx .mx-tag.warn{color:var(--mx-warn);border-color:currentColor}
.mx .mx-act{display:flex;gap:6px;flex-wrap:wrap;align-items:center}
.mx .mx-btn{font:inherit;font-size:14px;cursor:pointer;border-radius:6px;padding:6px 14px;border:1px solid var(--mx-acc);background:var(--mx-acc);color:#fff;text-decoration:none;display:inline-block;line-height:1.3}
.mx .mx-btn.ghost{background:transparent;color:var(--mx-acc);border-color:var(--mx-line)}
.mx .mx-btn.link{border:0;background:none;color:var(--mx-acc);padding:6px 4px}.mx .mx-btn.bad{color:var(--mx-bad)}
.mx form.mx-inline{display:inline-flex;gap:6px;align-items:center;margin:0;flex-wrap:wrap}
.mx select,.mx input[type=text],.mx input[type=password]{font:inherit;font-size:14px;padding:5px 8px;border:1px solid var(--mx-line);border-radius:6px;background:var(--mx-card);color:inherit;max-width:100%}
.mx .mx-note{color:var(--mx-muted);font-size:13px;margin:4px 0 8px}
.mx details.mx-more{margin-top:10px;border-top:1px solid var(--mx-line);padding-top:8px}.mx details.mx-more>summary{cursor:pointer;color:var(--mx-acc);font-size:14px}
.mx dialog.mx-pick{width:min(640px,calc(100vw - 24px));max-height:calc(100vh - 32px);padding:0;border:1px solid var(--mx-line);border-radius:12px;background:var(--mx-card);color:inherit}
.mx dialog.mx-pick::backdrop{background:rgba(0,0,0,.35)}
.mx .mx-pickin{padding:18px 18px 0}.mx .mx-pick h3{margin:0 0 2px;font-size:18px}.mx .mx-pick h4{margin:16px 0 4px;font-size:13px;text-transform:uppercase;letter-spacing:.04em;color:var(--mx-muted)}
.mx .mx-pick h5{margin:10px 0 2px;font-size:14px}
.mx label.mx-opt{display:flex;gap:10px;align-items:flex-start;padding:8px 6px;border-radius:8px;cursor:pointer}
.mx label.mx-opt:hover{background:rgba(127,127,127,.08)}.mx label.mx-opt input{margin-top:4px;flex:none}
.mx label.mx-opt>span{display:flex;flex-direction:column;min-width:0;overflow-wrap:anywhere}.mx label.mx-opt small{color:var(--mx-muted);font-size:13px}
.mx label.mx-opt.off{opacity:.5;cursor:default}.mx label.mx-opt.off:hover{background:none}
.mx .mx-why{color:var(--mx-bad);font-size:13px}
.mx .mx-pickbar{position:sticky;bottom:0;display:flex;gap:8px;justify-content:flex-end;padding:12px 18px;margin-top:12px;border-top:1px solid var(--mx-line);background:var(--mx-card)}
.mx .mx-offer{border:1px solid var(--mx-acc);border-radius:10px;padding:12px 14px;margin:0 0 14px}
.mx .mx-offer h3{margin:0 0 4px;font-size:16px}
</style>`

// modelsJS opens and closes the pickers; a picker in an editor (data-target) fills a field instead of posting.
const modelsJS = `<script>(function(){
document.addEventListener('click',function(e){var b=e.target.closest('[data-pick]');if(b){var d=document.getElementById('pick-'+b.getAttribute('data-pick'));if(d&&d.showModal){e.preventDefault();d.showModal();}}
var c=e.target.closest('[data-close]');if(c){var dl=c.closest('dialog');if(dl)dl.close();}
var a=e.target.closest('[data-apply]');if(a){var f=a.closest('[data-target]');var r=f&&f.querySelector('input[type=radio]:checked');if(r){
var t=document.getElementById(f.getAttribute('data-target'));if(t)t.value=r.value;var l=document.getElementById(f.getAttribute('data-target')+'-label');if(l)l.textContent=r.getAttribute('data-label')||r.value;}
var d2=a.closest('dialog');if(d2)d2.close();}});
})();</script>`

// costWords: "$" → "low cost".
func costWords(c string) string {
	switch c {
	case "$":
		return "low cost"
	case "$$":
		return "medium cost"
	case "$$$":
		return "higher cost"
	}
	return c
}

// fitTag is a local model's fit, as a tag ("" for hosted models).
func fitTag(m modelroles.Model) string {
	if !m.Local() || m.FitNote == "" {
		return ""
	}
	cls := "warn"
	if m.Fits {
		cls = "ok"
	}
	if m.Provider == "server" {
		cls = ""
	}
	return ` <span class="mx-tag ` + cls + `">` + H(m.FitNote) + `</span>`
}

// pickMode: how a picker answers.
type pickMode struct {
	role   string // the job whose model it picks ("" = an agent's model)
	cur    string // the value selected now ("auto" for a role on Automatic)
	t      string
	back   string // where a role picker returns after saving ("" = System → Models)
	target string // an agent picker: the id of the hidden field it fills
}

func (pm pickMode) radio() string {
	if pm.target != "" {
		return "pick_" + pm.target // inside the editor's form: not a field it saves
	}
	return "choice"
}

// pickerOptions are a picker's two sections: the models on this computer, then the online services with a key.
func pickerOptions(snap modelroles.Snapshot, pm pickMode) string {
	role := pm.role
	if role == "" {
		role = "chat"
	}
	value := func(m modelroles.Model) string {
		if pm.target == "" {
			return m.ID()
		}
		if m.APIBase != "" {
			return m.ID() // an agent's model on a server gets an alias of its own when saved (agentModelValue)
		}
		return m.Model
	}
	opt := func(m modelroles.Model, sub string) string {
		why := ""
		if ok, cant := m.Can(role); !m.Available {
			why = m.Status
		} else if !ok {
			why = cant
		}
		v := value(m)
		cls, dis := "mx-opt", ""
		if why != "" {
			cls, dis = "mx-opt off", " disabled"
		}
		chk := ""
		if v == pm.cur || (pm.target == "" && m.ID() == pm.cur) {
			chk = " checked"
		}
		w := ""
		if why != "" {
			w = `<small class="mx-why">` + H(why) + `</small>`
		}
		return `<label class="` + cls + `"><input type="radio" name="` + pm.radio() + `" value="` + H(v) + `" data-label="` + H(m.Name+" · "+m.Where()) + `"` +
			chk + dis + `><span><b>` + H(m.Name) + `</b><small>` + sub + `</small>` + w + `</span></label>`
	}
	var local, usable, other []modelroles.Model
	for _, m := range snap.Models {
		if m.Local() {
			local = append(local, m)
		}
	}
	for _, m := range local {
		if ok, _ := m.Can(role); ok && m.Available {
			usable = append(usable, m)
		} else {
			other = append(other, m)
		}
	}
	sort.SliceStable(usable, func(i, j int) bool {
		if usable[i].Fits != usable[j].Fits {
			return usable[i].Fits
		}
		return usable[i].ParamsB > usable[j].ParamsB
	})
	var b strings.Builder
	b.WriteString(`<h4>On this computer</h4>`)
	if len(local) == 0 {
		b.WriteString(`<p class="mx-note">None yet. Download one, or add LM Studio's and Ollama's under <a href="` + H(Q(pm.t, "/system/models")) + `#local">Models on this computer</a>.</p>`)
	}
	for _, m := range append(usable, other...) {
		b.WriteString(opt(m, H(m.Where())+fitTag(m)))
	}
	b.WriteString(`<h4>Online services</h4>`)
	any := false
	for _, p := range modelroles.Providers {
		if !snap.Keys[p.ID].Set {
			continue
		}
		any = true
		b.WriteString(`<h5>` + H(p.Label) + `</h5>`)
		for _, m := range snap.Models {
			if m.Provider == p.ID {
				b.WriteString(opt(m, H(costWords(m.Cost))))
			}
		}
	}
	if !any {
		b.WriteString(`<p class="mx-note">No online service yet: they need a key.</p>`)
	}
	b.WriteString(`<p class="mx-note"><a href="` + H(Q(pm.t, "/system/models")) + `#keys">Add a key</a> for another online service.</p>`)
	return b.String()
}

// rolePicker is the dialog that changes a job's model.
func rolePicker(snap modelroles.Snapshot, v modelroles.View, pm pickMode) string {
	var b strings.Builder
	auto := " checked"
	if v.Mode.Pinned() {
		auto = ""
	}
	now := ""
	if !v.Mode.Pinned() && v.Model != "" {
		now = "now: " + viewWhat(snap, v)
	}
	back := ""
	if pm.back != "" {
		back = `<input type="hidden" name="back" value="` + H(pm.back) + `">`
	}
	fmt.Fprintf(&b, `<dialog class="mx-pick" id="pick-%s" aria-label="Model for %s"><form method="post" action="%s"><div class="mx-pickin"><h3>Model for %s</h3><p class="mx-note">%s</p>
<input type="hidden" name="t" value="%s"><input type="hidden" name="role" value="%s">%s
<label class="mx-opt"><input type="radio" name="choice" value="auto"%s><span><b>Let the app choose (Automatic)</b><small>%s</small></span></label>`,
		H(v.Role.ID), H(v.Role.Label), H(Q(pm.t, "/system/models")), H(v.Role.Label), H(capFirst(v.Role.What)), H(pm.t), H(v.Role.ID), back, auto,
		H(orStr(now, "the best model you have; it changes when you add one")))
	b.WriteString(pickerOptions(snap, pm))
	b.WriteString(`</div><div class="mx-pickbar"><button type="button" class="mx-btn ghost" data-close>Cancel</button><button class="mx-btn" name="do" value="role_set">Use this model</button></div></form></dialog>`)
	return b.String()
}

func capFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func orStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// viewWhat is "Claude Sonnet 5.5 · Anthropic" or "Qwen3.5 4B · on this computer".
func viewWhat(snap modelroles.Snapshot, v modelroles.View) string {
	id := v.Model
	if v.APIBase != "" {
		id += "@" + v.APIBase
	}
	if m, ok := snap.Find(id); ok {
		return m.Name + " · " + m.Where()
	}
	if strings.HasPrefix(v.Model, "local/") {
		return v.Label() + " · on this computer"
	}
	return v.Label()
}

// jobsSection is "Which model does what" with its pickers; back = where its forms return ("" = this page).
func (s *Server) jobsSection(ctx context.Context, t string, snap modelroles.Snapshot, back string) string {
	views := modelroles.Views(ctx, s.Pool, snap)
	var b, dl strings.Builder
	b.WriteString(`<div class="mx-rows" id="jobs">`)
	for _, v := range views {
		what := viewWhat(snap, v)
		name, src, _ := strings.Cut(what, " · ")
		state := `<span class="mx-state ok"><span class="mx-dot"></span>works</span>`
		switch {
		case v.Model == "" && (v.Role.ID == "vision" || v.Role.ID == "decision"):
			name, src = "Not set", ""
			state = `<span class="mx-state off"><span class="mx-dot off"></span>` + H(plainProblem(v)) + `</span>`
		case v.Model == "":
			name, src = "Nothing yet", ""
			state = `<span class="mx-state bad"><span class="mx-dot bad"></span>not working: ` + H(plainProblem(v)) + `</span>`
		case v.Problem != "":
			state = `<span class="mx-state bad"><span class="mx-dot bad"></span>not working: ` + H(v.Problem) + `</span>`
		}
		if strings.HasPrefix(v.Why, modelroles.SwitchedPrefix) && !v.Mode.Pinned() {
			state += `<span class="mx-state warn">` + H(capFirst(v.Why)) + `</span>`
		}
		roleTestMu.Lock()
		tr := roleTestRes[v.Role.ID]
		roleTestMu.Unlock()
		if tr != "" {
			state += `<span class="mx-state">Test: ` + H(tr) + `</span>`
		}
		who := `<span class="mx-tag">chosen by the app</span>`
		if v.Mode.Pinned() {
			who = `<span class="mx-tag">your choice</span>`
		}
		if src != "" {
			src = ` <span class="mx-src">· ` + H(src) + `</span>`
		}
		backIn := ""
		if back != "" {
			backIn = `<input type="hidden" name="back" value="` + H(back) + `">`
		}
		test := ""
		if v.Model != "" {
			test = fmt.Sprintf(`<form class="mx-inline" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="role" value="%s">%s<button class="mx-btn link" name="do" value="role_test">Test</button></form>`,
				H(Q(t, "/system/models")), H(t), H(v.Role.ID), backIn)
		}
		fmt.Fprintf(&b, `<div class="mx-row" data-role="%s"><div class="mx-job"><b>%s</b><span>%s</span></div><div class="mx-use"><span class="mx-name">%s</span>%s %s%s</div><div class="mx-act"><button type="button" class="mx-btn ghost" data-pick="%s">Change</button>%s</div></div>`,
			H(v.Role.ID), H(v.Role.Label), H(capFirst(v.Role.What)), H(name), src, who, state, H(v.Role.ID), test)
		dl.WriteString(rolePicker(snap, v, pickMode{role: v.Role.ID, t: t, back: back, cur: map[bool]string{true: v.Mode.Model + atBase(v.Mode.APIBase), false: "auto"}[v.Mode.Pinned()]}))
	}
	b.WriteString(`</div>`)
	return b.String() + dl.String()
}

func atBase(base string) string {
	if base == "" {
		return ""
	}
	return "@" + base
}

// plainProblem: why a job has no model, in plain words.
func plainProblem(v modelroles.View) string {
	switch v.Role.ID {
	case "vision":
		return "nothing reads images yet: scans use the built-in text reader (OCR)"
	case "decision":
		return "no OpenJEV model yet: decisions use the Quick jobs model"
	case "offline":
		return "no model on this computer yet"
	}
	if v.Problem != "" && v.Problem != "no model" {
		return v.Problem
	}
	return "add a key or a model on this computer"
}

// RolesPanelHTML is "Which model does what" with its pickers and the key suggestions, for the setup wizard
// (its forms come back to /setup).
func (s *Server) RolesPanelHTML(ctx context.Context, t string) string {
	snap := Roles.Snap(ctx)
	return modelsCSS + `<div class="mx">` + s.offersCard(ctx, t, snap, "/setup") + s.jobsSection(ctx, t, snap, "/setup") + `</div>`
}

// localSection is "Models on this computer": one list, with downloading and adding a file folded under it.
func (s *Server) localSection(ctx context.Context, t string, snap modelroles.Snapshot) string {
	page := "/system/models"
	var b strings.Builder
	gpu := gpuDetect(ctx).Summary()
	b.WriteString(`<section class="card" id="local"><h2>Models on this computer</h2><p class="mx-note">Free to use, and nothing leaves the computer. Your graphics card: ` + H(gpu) + `.</p><div class="mx-rows">`)
	var local []modelroles.Model
	for _, m := range snap.Models {
		if m.Local() {
			local = append(local, m)
		}
	}
	sort.SliceStable(local, func(i, j int) bool {
		if (local[i].File == "") != (local[j].File == "") {
			return local[i].File == ""
		}
		return local[i].ParamsB > local[j].ParamsB
	})
	if len(local) == 0 {
		b.WriteString(`<p class="mx-note">None yet. Download one below, or start LM Studio or Ollama and click Look again.</p>`)
	}
	running := localmodels.Default.Running()
	for _, m := range local {
		where := "installed in the app"
		switch {
		case m.Provider == "server":
			where = strings.TrimPrefix(m.Where(), "on this computer · ") + " (running)"
		case m.File != "" && m.Source == "lmstudio":
			where = "in LM Studio's folder"
		case m.File != "" && m.Source == "ollama":
			where = "in Ollama's folder"
		case m.Source == "lmstudio":
			where = "LM Studio's file, added"
		case m.Source == "ollama":
			where = "Ollama's file, added"
		case m.Source == "file":
			where = "a file you added"
		}
		if m.SizeMB > 0 {
			where += " · " + gb(int64(m.SizeMB)<<20)
		}
		if port := running[m.Model]; port > 0 {
			where += " · running now"
		}
		if m.JEV {
			where += " · makes decisions"
		}
		state := ""
		if !m.Available {
			state = `<span class="mx-state bad"><span class="mx-dot bad"></span>` + H(m.Status) + `</span>`
		}
		id := strings.TrimPrefix(m.Model, "local/")
		testMu.Lock()
		if tr := testRes[id]; tr != "" && m.Provider == "local" {
			state += `<span class="mx-state">Test: ` + H(tr) + `</span>`
		}
		testMu.Unlock()
		// Use for…: the jobs it can do
		var opts strings.Builder
		for _, r := range modelroles.Roles {
			if ok, _ := m.Can(r.ID); ok {
				opts.WriteString(`<option value="` + H(r.ID) + `">` + H(r.Label) + `</option>`)
			}
		}
		act := ""
		if m.Available && opts.Len() > 0 {
			act = fmt.Sprintf(`<form class="mx-inline" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="choice" value="%s"><select name="role" aria-label="Use %s for">%s</select><button class="mx-btn ghost" name="do" value="role_set">Use for this</button></form>`,
				H(Q(t, page)), H(t), H(m.ID()), H(m.Name), opts.String())
		}
		if m.Provider == "local" && m.File == "" {
			if lm, ok := localmodels.LibraryModel(id); ok {
				act += lmButton(t, page, "chat_test", "Test", "mx-btn link", map[string]string{"id": id}) +
					lmButton(t, page, "chat_remove", "Remove", "mx-btn link bad", map[string]string{"id": id}, removeNote(lm))
			}
		}
		fmt.Fprintf(&b, `<div class="mx-row" data-local="%s"><div class="mx-use"><span class="mx-name">%s</span>%s<span class="mx-state off">%s</span>%s</div><div class="mx-act">%s</div></div>`,
			H(m.ID()), H(m.Name), fitTag(m), H(where), state, act)
	}
	b.WriteString(`</div><div class="mx-act" style="margin-top:8px">` + lmButton(t, page, "redetect", "Look again", "mx-btn ghost", nil) + `</div>`)
	// the catalog
	installed := map[string]bool{}
	for _, m := range localmodels.Library() {
		installed[m.ID] = true
	}
	b.WriteString(`<details class="mx-more" id="catalog"><summary>Download a model</summary><p class="mx-note">Free models, checked after download. Sizes are the download.</p><div class="mx-rows">`)
	for _, e := range localmodels.ChatCatalog {
		est := estimateFor(ctx, e.Size, e.ParamsB, "", e.Ctx)
		tag := `<span class="mx-tag warn">too big for your graphics card: slower</span>`
		switch {
		case est.GPUName == "":
			tag = `<span class="mx-tag warn">no graphics card: slower</span>`
		case est.FitsGPU:
			tag = `<span class="mx-tag ok">fits your graphics card</span>`
		}
		action := ""
		if installed[e.ID] {
			action = `<span class="mx-tag ok">installed</span>`
		} else if j, ok := localmodels.Downloads.Get("chat:" + e.ID); ok && j.Active() {
			action = jobNote("chat:" + e.ID)
		} else {
			action = lmButton(t, page, "chat_download", "Download", "mx-btn ghost", map[string]string{"id": e.ID},
				fmt.Sprintf("Download %s (%s)?\n\nLicence: %s", e.Label, gb(e.Size), e.Licence)) + jobNote("chat:"+e.ID)
		}
		fmt.Fprintf(&b, `<div class="mx-row"><div class="mx-use"><span class="mx-name">%s</span> %s<span class="mx-state off">%s · %s</span></div><div class="mx-act">%s</div></div>`,
			H(e.Label), tag, H(gb(e.Size)), H(e.Note), action)
	}
	b.WriteString(`</div></details>`)
	b.WriteString(`<details class="mx-more"><summary>Add a model file (.gguf)</summary><form method="post" action="` + H(Q(t, page)) + `" style="margin-top:8px"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="chat_add_file">
<label class="mx-note" style="display:block">Where the file is on this computer<br><input type="text" name="path" placeholder="C:\Users\you\Models\model.Q4_K_M.gguf" required style="width:100%"></label>
<button class="mx-btn" type="submit">Add</button> <span class="mx-note">It stays where it is: nothing is copied.</span></form></details></section>`)
	return b.String()
}

// keysSection: each online service with the state of its key; add, replace, remove.
func (s *Server) keysSection(t string, snap modelroles.Snapshot) string {
	var b strings.Builder
	b.WriteString(`<section class="card" id="keys"><h2>Online services</h2><p class="mx-note">A key lets the app use a service's models; you pay the service for what you use. Keys stay on this computer.</p><div class="mx-rows">`)
	for _, p := range modelroles.Providers {
		ks := snap.Keys[p.ID]
		state := `<span class="mx-state off"><span class="mx-dot off"></span>no key</span>`
		fail := ""
		for _, m := range snap.Models {
			if m.Provider == p.ID && !m.Available && ks.Works() && strings.Contains(m.Status, p.Label) && !strings.HasPrefix(m.Status, "not offered") {
				fail = m.Status
				break
			}
		}
		switch {
		case !ks.Set:
		case ks.Status == "rejected":
			state = `<span class="mx-state bad"><span class="mx-dot bad"></span>key rejected: check it, or paste it again</span>`
		case fail != "":
			state = `<span class="mx-state bad"><span class="mx-dot bad"></span>not working: ` + H(fail) + `</span>`
		case ks.Status == "unchecked":
			state = `<span class="mx-state"><span class="mx-dot off"></span>saved; not checked yet (` + H(ks.Detail) + `)</span>`
		default:
			state = `<span class="mx-state ok"><span class="mx-dot"></span>works</span>`
		}
		label, remove := "Add", ""
		if ks.Set {
			label = "Replace"
			remove = fmt.Sprintf(`<button class="mx-btn link bad" name="do" value="key_remove" formnovalidate onclick="return confirm('Remove the %s key?')">Remove</button>`, H(p.Label))
		}
		fmt.Fprintf(&b, `<div class="mx-row" data-provider="%s"><div class="mx-job"><b>%s</b><span><a href="%s" target="_blank" rel="noopener">get a key</a></span></div><div class="mx-use">%s</div><form class="mx-inline" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="provider" value="%s"><input type="password" name="key" autocomplete="off" placeholder="paste the key" aria-label="%s key"><button class="mx-btn ghost" name="do" value="key_add">%s</button>%s</form></div>`,
			H(p.ID), H(p.Label), H(p.KeyURL), state, H(Q(t, "/system/models")), H(t), H(p.ID), H(p.Label), label, remove)
	}
	b.WriteString(`</div></section>`)
	return b.String()
}

// agentPicker is the agent editor's model field: a button showing the choice, and the same picker, with the
// jobs' models first ("Use the Chat model (Claude Sonnet 5.5)"). It fills the hidden field "model".
func (s *Server) agentPicker(ctx context.Context, t, model string) string {
	snap := Roles.Snap(ctx)
	views := modelroles.Views(ctx, s.Pool, snap)
	if model == "" {
		model = modelroles.Ref("chat")
	}
	label := model
	var b strings.Builder
	b.WriteString(`<h4>Use a job's model</h4>`)
	in := false
	for _, id := range []string{"chat", "small", "extraction", "offline"} {
		v := modelroles.ViewOf(views, id)
		val := modelroles.Ref(id)
		what := v.Label()
		if v.Model != "" {
			what = viewWhat(snap, v)
		}
		l := "Use the " + v.Role.Label + " model (" + strings.Replace(what, " · ", ", ", 1) + ")"
		chk := ""
		if model == val {
			chk, label, in = " checked", l, true
		}
		sub := capFirst(v.Role.What) + "; follows your choice for that job"
		if v.Problem != "" {
			sub = "not working: " + v.Problem
		}
		fmt.Fprintf(&b, `<label class="mx-opt"><input type="radio" name="pick_f-model" value="%s" data-label="%s"%s><span><b>%s</b><small>%s</small></span></label>`,
			H(val), H(l), chk, H(l), H(sub))
	}
	b.WriteString(pickerOptions(snap, pickMode{target: "f-model", cur: model, t: t}))
	for _, m := range snap.Models {
		if v := m.Model; (m.APIBase == "" && v == model) || m.ID() == model {
			label, in = m.Name+" · "+m.Where(), true
		}
	}
	// the aliases (made by hand, or by older versions)
	var aliases []string
	if rows, err := s.Pool.Query(ctx, "SELECT alias FROM model_aliases ORDER BY alias"); err == nil {
		for rows.Next() {
			var a string
			rows.Scan(&a)
			aliases = append(aliases, a)
		}
		rows.Close()
	}
	b.WriteString(`<details class="mx-more"><summary>Advanced: a model alias</summary>`)
	for _, a := range aliases {
		chk := ""
		if a == model {
			chk, label, in = " checked", a, true
		}
		fmt.Fprintf(&b, `<label class="mx-opt"><input type="radio" name="pick_f-model" value="%s" data-label="%s"%s><span><b class="mono">%s</b></span></label>`, H(a), H(a), chk, H(a))
	}
	if !in {
		fmt.Fprintf(&b, `<label class="mx-opt"><input type="radio" name="pick_f-model" value="%s" data-label="%s" checked><span><b class="mono">%s</b><small>set before</small></span></label>`, H(model), H(model), H(model))
	}
	b.WriteString(`</details>`)
	return fmt.Sprintf(`<div class="mx"><input type="hidden" name="model" id="f-model" value="%s"><div class="mx-act"><span id="f-model-label" class="mx-name">%s</span> <button type="button" class="mx-btn ghost" data-pick="agent">Change</button></div>
<dialog class="mx-pick" id="pick-agent" aria-label="Model for this agent"><div data-target="f-model"><div class="mx-pickin"><h3>Model for this agent</h3>%s</div><div class="mx-pickbar"><button type="button" class="mx-btn ghost" data-close>Cancel</button><button type="button" class="mx-btn" data-apply>Use this model</button></div></div></dialog></div>`,
		H(model), H(label), b.String())
}
