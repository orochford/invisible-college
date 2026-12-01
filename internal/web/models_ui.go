package web

// System → Models, for people who are not technical: one page, top to bottom.
//
//  1. Which model does what (models_chooser.go): a table, one row per job, each with a Provider dropdown
//     (Automatic, Hugging Face, OpenAI, Anthropic, Local (this computer), and other services that have a key),
//     a Model dropdown of that provider's models that can do the job, a status (works / not working: why /
//     not tested) and Save and Test. The agent editor and the setup wizard use the same dropdowns.
//  2. Models on this computer: one list (installed, found in LM Studio and Ollama, running servers) with Use
//     for…, Test and Remove; downloading from the catalog and adding a file are folded away under it.
//  3. Keys: each provider with its status; add, replace, remove.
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
` + chooserCSS + `</style>`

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

// RolesPanelHTML is "Which model does what", for the setup wizard (its forms come back to /setup). The wizard
// runs the component's script after inserting it.
func (s *Server) RolesPanelHTML(ctx context.Context, t string) string {
	snap := Roles.Snap(ctx)
	return modelsCSS + `<div class="mx">` + s.jobsSection(ctx, t, snap, "/setup") + `</div>` + modelsJS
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
			act = fmt.Sprintf(`<form class="mx-inline" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="choice" value="%s"><select name="role" aria-label="Use %s for" title="The job to give this model">%s</select><button class="mx-btn ghost" name="do" value="role_set" title="Use this model for the job you chose">Use for this</button></form>`,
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
	b.WriteString(`<details class="mx-more" id="catalog"><summary title="Show or hide the free models you can download">Download a model</summary><p class="mx-note">Free models, checked after download. Sizes are the download.</p><div class="mx-rows">`)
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
	b.WriteString(`<details class="mx-more"><summary title="Show or hide the form for a model file already on this computer">Add a model file (.gguf)</summary><form method="post" action="` + H(Q(t, page)) + `" style="margin-top:8px"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="chat_add_file">
<label class="mx-note" style="display:block">Where the file is on this computer<br><input type="text" name="path" placeholder="C:\Users\you\Models\model.Q4_K_M.gguf" required style="width:100%"></label>
<button class="mx-btn" type="submit" title="Make this model file available to the app">Add</button> <span class="mx-note">It stays where it is: nothing is copied.</span></form></details></section>`)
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
			remove = fmt.Sprintf(`<button class="mx-btn link bad" name="do" value="key_remove" formnovalidate title="Delete this key from this computer" onclick="return confirm('Remove the %s key?')">Remove</button>`, H(p.Label))
		}
		fmt.Fprintf(&b, `<div class="mx-row" data-provider="%s"><div class="mx-job"><b>%s</b><span><a href="%s" target="_blank" rel="noopener" title="Open the service's page for API keys in a new tab">get a key</a></span></div><div class="mx-use">%s</div><form class="mx-inline" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="provider" value="%s"><input type="password" name="key" autocomplete="off" placeholder="paste the key" aria-label="%s key"><button class="mx-btn ghost" name="do" value="key_add" title="Save the key you pasted">%s</button>%s</form></div>`,
			H(p.ID), H(p.Label), H(p.KeyURL), state, H(Q(t, "/system/models")), H(t), H(p.ID), H(p.Label), label, remove)
	}
	b.WriteString(`</div></section>`)
	return b.String()
}
