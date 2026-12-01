package web

// "Which model does what": the model chooser. One row per job; in each row a Provider dropdown and a Model
// dropdown filled with that provider's models that can do the job, a status and Save / Test. The same two
// dropdowns are the agent editor's model field (agentField) and the setup wizard's roles step (RolesPanelHTML).
//
// The page carries every provider's models once (a JSON block, .mx-data), each with the jobs it can do and
// those it may do but nobody checked; the script fills a row's Model dropdown from it when the provider
// changes. The server renders the dropdowns as they are now, so the page reads right before the script runs.
//
// A choice is stored as before: Automatic (modelroles.SetAuto), or the job pinned to the model
// (modelroles.Pin: its aliases hold it; a model on a local server keeps its api_base). Saving posts the row's
// form; with the script, it is sent in the background (X-MX: 1) and the answer replaces the table.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"dixie/internal/llm"
	"dixie/internal/localmodels"
	"dixie/internal/modelroles"
	"dixie/internal/setup"
)

// chOpt is one model in a provider's list.
type chOpt struct {
	V  string `json:"v"`            // the value saved (a model string; model@base for a local server)
	L  string `json:"l"`            // what the dropdown says
	Ok string `json:"ok,omitempty"` // the jobs it can do, space-separated
	NC string `json:"nc,omitempty"` // the jobs it may do: nobody checked ("(not checked)")
}

// chProv is one entry of the Provider dropdown.
type chProv struct {
	ID     string  `json:"id"`
	Label  string  `json:"label"`             // "OpenAI (needs a key)"
	Name   string  `json:"name"`              // "OpenAI"
	Key    bool    `json:"key"`               // its key is there and not rejected (or it needs none)
	KeyURL string  `json:"key_url,omitempty"` // where to get a key
	Note   string  `json:"note,omitempty"`    // under the dropdown: "the app's suggestions: …"
	Other  string  `json:"other"`             // the free-text entry's label
	Opts   []chOpt `json:"opts"`
}

type chData struct {
	Provs []chProv `json:"provs"`
}

func (d chData) prov(id string) (chProv, bool) {
	for _, p := range d.Provs {
		if p.ID == id {
			return p, true
		}
	}
	return chProv{}, false
}

// mainProviders are always in the dropdown; the other services are added when they have a key.
var mainProviders = []string{"huggingface", "openai", "anthropic", "local"}

const otherValue = "__other"

func spaced(ids []string) string { return strings.Join(ids, " ") }

func allRoles() string {
	var ids []string
	for _, r := range modelroles.Roles {
		ids = append(ids, r.ID)
	}
	return spaced(ids)
}

// localLabel: "qwen3:14b · Ollama · fits your graphics card".
func localLabel(m modelroles.Model) string {
	parts := []string{m.Name}
	switch {
	case m.Source == "lmstudio":
		parts = append(parts, "LM Studio")
	case m.Source == "ollama":
		parts = append(parts, "Ollama")
	case m.Provider == "server":
		parts = append(parts, strings.TrimPrefix(m.Where(), "on this computer · "))
	case m.Source == "file":
		parts = append(parts, "a file you added")
	}
	switch {
	case m.FitNote == "":
	case m.Fits:
		parts = append(parts, "fits your graphics card")
	default:
		parts = append(parts, "slower")
	}
	return strings.Join(parts, " · ")
}

// chooserData is every provider's models with the jobs each can do. extra: providers to add even without a key
// (one a job uses now).
func (s *Server) chooserData(ctx context.Context, snap modelroles.Snapshot, extra ...string) chData {
	var d chData
	ids := append([]string{}, mainProviders...)
	for _, p := range modelroles.Providers {
		if p.ID == "huggingface" || p.ID == "openai" || p.ID == "anthropic" {
			continue
		}
		if snap.Keys[p.ID].Set || contains(extra, p.ID) {
			ids = append(ids, p.ID)
		}
	}
	for _, id := range ids {
		if id == "local" {
			d.Provs = append(d.Provs, s.localProv(snap))
			continue
		}
		p, ok := modelroles.ProviderByID(id)
		if !ok {
			continue
		}
		ks := snap.Keys[id]
		cp := chProv{ID: id, Name: p.Label, Label: p.Label, Key: ks.Works(), KeyURL: p.KeyURL, Other: "Other model id…"}
		switch {
		case !ks.Set:
			cp.Label += " (needs a key)"
		case ks.Status == "rejected":
			cp.Label += " (key not working)"
		}
		list := Roles.List(ctx, id)
		cp.Note = list.Note
		for _, l := range list.Models {
			var ok, nc []string
			for _, r := range modelroles.Roles {
				switch l.For(r.ID) {
				case "yes":
					ok = append(ok, r.ID)
				case "?":
					nc = append(nc, r.ID)
				}
			}
			label := l.Name
			if l.By != "" {
				label += " · " + l.By
			}
			if m, found := snap.Find(l.Model); found && m.Cost != "" {
				label += " · " + costWords(m.Cost)
			}
			cp.Opts = append(cp.Opts, chOpt{V: l.Model, L: label, Ok: spaced(ok), NC: spaced(nc)})
		}
		d.Provs = append(d.Provs, cp)
	}
	return d
}

// localProv: the models on this computer (the app's, LM Studio's and Ollama's files, running servers), those
// that fit the graphics card first.
func (s *Server) localProv(snap modelroles.Snapshot) chProv {
	cp := chProv{ID: "local", Name: "this computer", Label: "Local (this computer)", Key: true, Other: "A .gguf file on this computer…"}
	var local []modelroles.Model
	for _, m := range snap.Models {
		if m.Local() && m.Available {
			local = append(local, m)
		}
	}
	sort.SliceStable(local, func(i, j int) bool {
		if local[i].Fits != local[j].Fits {
			return local[i].Fits
		}
		return local[i].ParamsB > local[j].ParamsB
	})
	for _, m := range local {
		var ok []string
		for _, r := range modelroles.Roles {
			if can, _ := m.Can(r.ID); can {
				ok = append(ok, r.ID)
			}
		}
		cp.Opts = append(cp.Opts, chOpt{V: m.ID(), L: localLabel(m), Ok: spaced(ok)})
	}
	if len(local) == 0 {
		cp.Note = "No model on this computer yet: download one under Models on this computer."
	}
	return cp
}

// providerOf is the Provider dropdown's entry for a model string ("" = none of them).
func providerOf(model, base string) string {
	if base != "" || llm.IsLocalModel(model) {
		return "local"
	}
	prefix, _, ok := strings.Cut(model, "/")
	if !ok {
		return ""
	}
	if _, found := modelroles.ProviderByID(prefix); found {
		return prefix
	}
	return ""
}

// modelOptions are the <option>s of a row's Model dropdown for provider p and job role, cur selected
// (curLabel: what to call cur when the list lacks it).
func modelOptions(p chProv, role, cur, curLabel string) string {
	var b strings.Builder
	n, have := 0, false
	for _, o := range p.Opts {
		label := ""
		switch {
		case contains(strings.Fields(o.Ok), role):
			label = o.L
		case contains(strings.Fields(o.NC), role):
			label = o.L + " (not checked)"
		default:
			continue
		}
		sel := ""
		if o.V == cur {
			sel, have = " selected", true
		}
		n++
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, H(o.V), sel, H(label))
	}
	pre := ""
	if cur != "" && !have {
		pre = fmt.Sprintf(`<option value="%s" selected>%s</option>`, H(cur), H(orStr(curLabel, cur)))
	} else if n == 0 {
		pre = `<option value="" disabled selected>none of its models can do this</option>`
	}
	return pre + b.String() + `<option value="` + otherValue + `">` + H(p.Other) + `</option>`
}

// providerOptions are the <option>s of the Provider dropdown: first (Automatic, or the jobs' models in the
// agent editor), then the providers.
func providerOptions(first [][2]string, d chData, cur string) string {
	var b strings.Builder
	for _, f := range first {
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, H(f[0]), selected(f[0], cur), H(f[1]))
	}
	for _, p := range d.Provs {
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, H(p.ID), selected(p.ID, cur), H(p.Label))
	}
	return b.String()
}

// pickFields are a row's Model dropdown, its free-text entry, the inline key field and the provider's note.
func pickFields(d chData, prov, role, cur, curLabel string) string {
	p, ok := d.prov(prov)
	hide := ""
	if !ok {
		hide = " hidden"
	}
	keyHide := " hidden"
	if ok && !p.Key {
		keyHide = ""
	}
	note := ""
	opts := ""
	if ok {
		note, opts = p.Note, modelOptions(p, role, cur, curLabel)
	}
	return fmt.Sprintf(`<label class="mx-m"%s><span class="mx-lab">Model</span><select name="model" title="The model that does this job">%s</select></label>`+
		`<input type="text" name="other" class="mx-other" placeholder="model id, or the file's path" aria-label="Model id" hidden>`+
		`<div class="mx-key"%s><input type="password" name="key" autocomplete="off" placeholder="paste your %s key" aria-label="%s key"> <a class="mx-getkey" href="%s" target="_blank" rel="noopener" title="Open the service's page for API keys in a new tab">get a key</a></div>`+
		`<span class="mx-pnote">%s</span>`,
		hide, opts, keyHide, H(p.Name), H(p.Name), H(orStr(p.KeyURL, "#")), H(note))
}

// rowStatus: works / not working: why / not tested (and "not used" for the optional jobs with nothing).
func rowStatus(v modelroles.View, test string) (string, string) {
	switch {
	case test == "testing…":
		return "off", "testing…"
	case v.Model == "" && (v.Role.ID == "vision" || v.Role.ID == "decision"):
		return "off", "not used: " + plainProblem(v)
	case v.Model == "":
		return "bad", "not working: " + plainProblem(v)
	case v.Problem != "":
		return "bad", "not working: " + v.Problem
	case strings.HasPrefix(test, "works"):
		return "ok", "works"
	case strings.HasPrefix(test, "failed: "):
		return "bad", "not working: " + strings.TrimPrefix(test, "failed: ")
	case strings.HasPrefix(test, "cannot run: "):
		return "bad", "not working: " + strings.TrimPrefix(test, "cannot run: ")
	}
	return "off", "not tested"
}

// jobsSection is "Which model does what": the line about a key not used yet, the table, the models' data.
// back: where its forms return ("" = System → Models).
func (s *Server) jobsSection(ctx context.Context, t string, snap modelroles.Snapshot, back string) string {
	views := modelroles.Views(ctx, s.Pool, snap)
	var extra []string
	for _, v := range views {
		if v.Mode.Pinned() {
			extra = append(extra, providerOf(v.Mode.Model, v.Mode.APIBase))
		}
	}
	d := s.chooserData(ctx, snap, extra...)
	// a job set before to a service the dropdown does not know: offered as it is
	set := chProv{ID: "other", Name: "that service", Label: "Set before (another service)", Key: true, Other: "Other model id…"}
	for _, v := range views {
		if v.Mode.Pinned() && providerOf(v.Mode.Model, v.Mode.APIBase) == "" {
			set.Opts = append(set.Opts, chOpt{V: v.Mode.Model + atBase(v.Mode.APIBase), L: v.Label(), Ok: allRoles()})
		}
	}
	if len(set.Opts) > 0 {
		d.Provs = append(d.Provs, set)
	}
	hidden := `<input type="hidden" name="t" value="` + H(t) + `">`
	if back != "" {
		hidden += `<input type="hidden" name="back" value="` + H(back) + `">`
	}
	action := H(Q(t, "/system/models"))
	var b strings.Builder
	b.WriteString(`<div class="mx-jobs" id="jobs">`)
	b.WriteString(`<div class="mx-thead" aria-hidden="true"><span>Job</span><span>Provider</span><span>Model</span><span>Status</span><span></span></div>`)
	for _, v := range views {
		prov, cur, curLabel := "auto", "", ""
		if v.Mode.Pinned() {
			cur = v.Mode.Model + atBase(v.Mode.APIBase)
			prov = providerOf(v.Mode.Model, v.Mode.APIBase)
			curLabel = v.Label()
			if prov == "" {
				prov = "other"
			}
		}
		roleTestMu.Lock()
		tr := roleTestRes[v.Role.ID]
		if tr != "testing…" && roleTestFor[v.Role.ID] != v.Model+atBase(v.APIBase) {
			tr = "" // a test of the model the job used before
		}
		roleTestMu.Unlock()
		cls, st := rowStatus(v, tr)
		extraLines := ""
		if strings.HasPrefix(v.Why, modelroles.SwitchedPrefix) && !v.Mode.Pinned() {
			extraLines += `<span class="mx-state warn">` + H(switchedShort(v.Why)) + `</span>`
		}
		now := "now: " + plainNow(snap, v)
		nowHide := ""
		if prov != "auto" {
			nowHide = " hidden"
		}
		first := [][2]string{{"auto", "Automatic (the app picks)"}}
		fmt.Fprintf(&b, `<form class="mx-jrow mx-f" method="post" action="%s" data-role="%s" data-cur-prov="%s" data-cur="%s" data-cur-label="%s">%s<input type="hidden" name="role" value="%s">`+
			`<div class="mx-job"><b>%s</b><span>%s</span></div>`+
			`<label class="mx-p"><span class="mx-lab">Provider</span><select name="provider" aria-label="Provider for %s" title="Who runs this job: the app's own choice, a service, or this computer">%s</select></label>`+
			`<div class="mx-mcol">%s<span class="mx-now"%s>%s</span></div>`+
			`<div class="mx-st"><span class="mx-state %s" title="%s"><span class="mx-dot %s"></span>%s</span>%s</div>`+
			`<div class="mx-act"><button class="mx-btn mx-save" name="do" value="role_save" title="Use this choice for the job">Save</button><button class="mx-btn ghost" name="do" value="role_test" formnovalidate title="Try the model for this job and show whether it answers">Test</button><span class="mx-saved" role="status"></span></div></form>`,
			action, H(v.Role.ID), H(prov), H(cur), H(curLabel), hidden, H(v.Role.ID),
			H(v.Role.Label), H(capFirst(v.Role.What)),
			H(v.Role.Label), providerOptions(first, d, prov),
			pickFields(d, prov, v.Role.ID, cur, curLabel), nowHide, H(now),
			cls, H(orStr(tr, st)), cls, H(st), extraLines)
	}
	b.WriteString(s.keyOfferLine(ctx, t, snap, back))
	js, _ := json.Marshal(d)
	b.WriteString(`<script type="application/json" class="mx-data">` + string(js) + `</script></div>`)
	return b.String()
}

// switchedShort: "Switched from Claude Sonnet 5.5: Anthropic credit balance is too low" (the hint's advice is in
// Online services).
func switchedShort(why string) string {
	rest := strings.TrimPrefix(why, modelroles.SwitchedPrefix)
	name, reason, ok := strings.Cut(rest, ": ")
	if !ok {
		return capFirst(why)
	}
	reason, _, _ = strings.Cut(reason, ": ")
	return "Switched from " + name + ": " + reason
}

// plainNow is what an Automatic job uses now: "GLM-5.3 · Hugging Face", or "nothing yet".
func plainNow(snap modelroles.Snapshot, v modelroles.View) string {
	if v.Model == "" {
		return "nothing yet"
	}
	return viewWhat(snap, v)
}

// keyOfferLine: one line under the table when a key just added is not used yet ("Your OpenAI key works. [Use
// OpenAI for all jobs] [Not now]"), and the jobs it filled because they had nothing (each with Undo).
func (s *Server) keyOfferLine(ctx context.Context, t string, snap modelroles.Snapshot, back string) string {
	hidden := `<input type="hidden" name="t" value="` + H(t) + `">`
	if back != "" {
		hidden += `<input type="hidden" name="back" value="` + H(back) + `">`
	}
	action := H(Q(t, "/system/models"))
	var b strings.Builder
	for _, o := range modelroles.Offers(ctx, s.Pool, snap) {
		unused := false
		for _, sg := range o.Suggestions {
			unused = unused || sg.Replaces
		}
		for _, r := range modelroles.Roles {
			f, ok := o.Filled[r.ID]
			if !ok {
				continue
			}
			fmt.Fprintf(&b, `<form class="mx-offer mx-f" method="post" action="%s">%s<input type="hidden" name="role" value="%s"><span>%s had nothing that worked, so it now uses %s.</span> <button class="mx-btn link" name="do" value="offer_undo" title="Take this model off the job again">Undo</button></form>`,
				action, hidden, H(r.ID), H(r.Label), H(f.Name))
		}
		if !unused || llm.Failures.Get(o.Provider.ID) != "" { // never offer a provider that is out of credit
			continue
		}
		fmt.Fprintf(&b, `<form class="mx-offer mx-f" method="post" action="%s" data-provider="%s">%s<input type="hidden" name="provider" value="%s"><input type="hidden" name="hash" value="%s"><span>Your %s key works.</span> <button class="mx-btn" name="do" value="offer_all" title="Give every job a suggested model from this service">Use %s for all jobs</button> <button class="mx-btn ghost" name="do" value="offer_dismiss" title="Hide this suggestion and keep your models as they are">Not now</button></form>`,
			action, H(o.Provider.ID), hidden, H(o.Provider.ID), H(o.Hash), H(o.Provider.Label), H(o.Provider.Label))
	}
	return b.String()
}

// agentField is the agent editor's model field: the same two dropdowns, the jobs' models first ("Chat model"),
// then the providers. The script keeps the hidden field "model" in step with them.
func (s *Server) agentField(ctx context.Context, model string) string {
	snap := Roles.Snap(ctx)
	if model == "" {
		model = modelroles.Ref("chat")
	}
	views := modelroles.Views(ctx, s.Pool, snap)
	var first [][2]string
	for _, id := range []string{"chat", "small", "extraction", "offline"} {
		v := modelroles.ViewOf(views, id)
		first = append(first, [2]string{modelroles.Ref(id), v.Role.Label + " model (now " + plainNow(snap, v) + ")"})
	}
	d := s.chooserData(ctx, snap, providerOf(model, ""))
	// the names saved for models (made by hand, or by older versions)
	if rows, err := s.Pool.Query(ctx, "SELECT alias, model FROM model_aliases ORDER BY alias"); err == nil {
		saved := chProv{ID: "saved", Name: "saved", Label: "A saved model name", Key: true, Other: "Another name…"}
		for rows.Next() {
			var a, m string
			rows.Scan(&a, &m)
			saved.Opts = append(saved.Opts, chOpt{V: a, L: a + " (" + m + ")", Ok: "chat"})
		}
		rows.Close()
		if len(saved.Opts) > 0 {
			d.Provs = append(d.Provs, saved)
		}
	}
	prov, cur := "", model
	switch {
	case strings.HasPrefix(model, llm.RolePrefix):
		prov, cur = model, ""
	default:
		if m, ok := snap.Find(model); ok && m.Local() {
			prov, cur = "local", m.ID()
		} else if p := providerOf(model, ""); p != "" {
			prov = p
		} else {
			prov = "saved"
		}
	}
	if _, ok := d.prov(prov); !ok && !strings.HasPrefix(prov, llm.RolePrefix) {
		d.Provs = append(d.Provs, chProv{ID: "saved", Name: "saved", Label: "A saved model name", Key: true, Other: "Another name…"})
		prov = "saved"
	}
	js, _ := json.Marshal(d)
	return fmt.Sprintf(`<div class="mx-field" data-role="chat" data-cur-prov="%s" data-cur="%s" data-cur-label="%s"><input type="hidden" name="model" id="f-model" value="%s">`+
		`<label class="mx-p"><span class="mx-lab">Provider</span><select name="mx_provider" aria-label="Provider" title="Who runs this agent: the app's own choice, a service, or this computer">%s</select></label>`+
		`<div class="mx-mcol">%s</div><script type="application/json" class="mx-data">%s</script></div>`,
		H(prov), H(cur), H(cur), H(model), providerOptions(first, d, prov), fieldPick(pickFields(d, prov, "chat", cur, cur)), string(js))
}

// fieldPick renames a row's fields for the agent form (which saves only "model").
func fieldPick(h string) string {
	r := strings.NewReplacer(`name="model"`, `name="mx_model"`, `name="other"`, `name="mx_other"`, `name="key"`, `name="mx_key"`)
	return r.Replace(h)
}

// mxReply answers a chooser form: JSON with the table drawn again when the script sent it (X-MX), else a
// redirect with the message.
func (s *Server) mxReply(w http.ResponseWriter, r *http.Request, page, msg string, err error) {
	if r.Header.Get("X-MX") != "1" {
		if err != nil {
			redirect(w, r, page, "!"+err.Error())
			return
		}
		redirect(w, r, page, msg)
		return
	}
	ctx := r.Context()
	back := ""
	if page == "/setup" {
		back = "/setup"
	}
	out := map[string]any{"ok": err == nil, "msg": msg}
	if err != nil {
		out["msg"] = err.Error()
	}
	out["html"] = s.jobsSection(ctx, r.URL.Query().Get("t"), Roles.Snap(ctx), back)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// saveKey stores a provider's key (the settings file and this process) and checks it.
func saveKey(ctx context.Context, p modelroles.Provider, key string) (modelroles.KeyState, error) {
	if key == "" || strings.ContainsAny(key, "\r\n\"' ") || len(key) > 4096 {
		return modelroles.KeyState{}, fmt.Errorf("paste the %s key (one line, no spaces)", p.Label)
	}
	if err := setup.SaveKeys(map[string]string{p.KeyVar: key}); err != nil {
		return modelroles.KeyState{}, err
	}
	os.Setenv(p.KeyVar, key)
	Roles.Forget()
	ks := Roles.Keys(ctx)[p.ID]
	if ks.Status == "rejected" {
		return ks, fmt.Errorf("%s rejected the key (%s): check it and paste it again", p.Label, ks.Detail)
	}
	return ks, nil
}

// choiceModel is the model a row's dropdowns name for role: one of the lists, or typed ("other"); a .gguf
// path for Local is added to the library (it stays where it is).
func (s *Server) choiceModel(ctx context.Context, snap modelroles.Snapshot, prov, role, val string) (modelroles.Model, error) {
	val = strings.TrimSpace(val)
	if val == "" {
		return modelroles.Model{}, fmt.Errorf("choose a model")
	}
	can := func(m modelroles.Model) (modelroles.Model, error) {
		if ok, why := m.Can(role); !ok {
			return m, fmt.Errorf("%s cannot do this job: it %s", m.Name, why)
		}
		return m, nil
	}
	switch prov {
	case "local":
		if strings.HasSuffix(strings.ToLower(val), ".gguf") {
			lm, err := localmodels.AddChatFile(strings.Trim(val, `"`), "", "", "file")
			if err != nil {
				return modelroles.Model{}, err
			}
			snap = Roles.Snap(ctx)
			val = lm.Ref()
		}
		for _, id := range []string{val, "local/" + val} {
			if m, ok := snap.Find(id); ok && m.Local() {
				if !m.Available {
					return m, fmt.Errorf("%s: %s", m.Name, m.Status)
				}
				return can(m)
			}
		}
		return modelroles.Model{}, fmt.Errorf("%s is not on this computer", val)
	case "other":
		return modelroles.Model{Model: val, ToolMode: "native", Name: val}, nil
	}
	p, ok := modelroles.ProviderByID(prov)
	if !ok {
		return modelroles.Model{}, fmt.Errorf("choose a provider")
	}
	if !strings.HasPrefix(val, p.ID+"/") {
		val = p.ID + "/" + val
	}
	if m, ok := snap.Find(val); ok {
		if !m.Available && !strings.HasPrefix(m.Status, "not offered") {
			return m, fmt.Errorf("%s: %s", m.Name, m.Status)
		}
		return can(m)
	}
	m := modelroles.Model{Provider: p.ID, ProviderLabel: p.Label, Model: val, ToolMode: "native", Name: strings.TrimPrefix(val, p.ID+"/"),
		Available: true}
	for _, l := range Roles.List(ctx, p.ID).Models {
		if l.Model == val {
			m.Name = l.Name
			if l.For(role) == "no" {
				r, _ := modelroles.RoleByID(role)
				return m, fmt.Errorf("%s cannot do this job (%s)", l.Name, strings.ToLower(r.Label))
			}
		}
	}
	return m, nil
}

// roleSave is a row's Save: Automatic, or the job pinned to the chosen model (a key pasted in the row first).
func (s *Server) roleSave(ctx context.Context, f map[string][]string) (string, error) {
	get := func(k string) string {
		if v := f[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	role, prov := get("role"), get("provider")
	r, ok := modelroles.RoleByID(role)
	if !ok {
		return "", fmt.Errorf("no such job")
	}
	defer func() {
		roleTestMu.Lock()
		delete(roleTestRes, role) // a test said something about the model before
		roleTestMu.Unlock()
	}()
	if prov == "auto" || prov == "" {
		if err := s.forEachPool(func(sv *Server) error { return modelroles.SetAuto(ctx, sv.Pool, role) }); err != nil {
			return "", err
		}
		if _, err := ApplyRoles(ctx, s.allServers()); err != nil {
			return "", err
		}
		msg := r.Label + ": the app picks"
		if v := modelroles.ViewOf(modelroles.Views(ctx, s.Pool, Roles.Snap(ctx)), role); v.Model != "" {
			msg += " (now " + v.Label() + ")"
		}
		return msg, nil
	}
	keyNote := ""
	if p, hosted := modelroles.ProviderByID(prov); hosted {
		if key := strings.TrimSpace(get("key")); key != "" {
			if _, err := saveKey(ctx, p, key); err != nil {
				return "", err
			}
			ApplyRoles(ctx, s.allServers())
			keyNote = p.Label + " key saved; "
		}
		ks := Roles.Keys(ctx)[p.ID]
		if !ks.Set {
			return "", fmt.Errorf("paste your %s key in this row first (or choose another provider)", p.Label)
		}
		if ks.Status == "rejected" {
			return "", fmt.Errorf("the %s key was rejected: paste it again in this row", p.Label)
		}
	}
	val := get("model")
	if val == otherValue {
		val = get("other")
	}
	snap := Roles.Snap(ctx)
	m, err := s.choiceModel(ctx, snap, prov, role, val)
	if err != nil {
		return "", err
	}
	if err := s.forEachPool(func(sv *Server) error { return modelroles.Pin(ctx, sv.Pool, role, m) }); err != nil {
		return "", err
	}
	return keyNote + r.Label + " now uses " + orStr(m.Name, m.Model), nil
}

// testRoleNow runs a job's test and waits for it (the script's Test button).
func (s *Server) testRoleNow(ctx context.Context, role string) string {
	noteTested(ctx, s, role)
	tctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	res := s.testRole(tctx, role)
	roleTestMu.Lock()
	roleTestRes[role] = res
	roleTestMu.Unlock()
	return res
}

// noteTested records which model a job's test is about to try (a later result is shown only beside it).
func noteTested(ctx context.Context, s *Server, role string) {
	v := modelroles.ViewOf(modelroles.Views(ctx, s.Pool, Roles.Snap(ctx)), role)
	roleTestMu.Lock()
	roleTestFor[role] = v.Model + atBase(v.APIBase)
	roleTestMu.Unlock()
}

// chooserCSS styles the chooser (part of modelsCSS).
const chooserCSS = `
.mx .mx-jobs{display:flex;flex-direction:column}
.mx .mx-thead,.mx .mx-jrow{display:grid;grid-template-columns:minmax(120px,1fr) 215px minmax(180px,1.5fr) minmax(130px,1fr) 150px;gap:8px 14px;align-items:start}
.mx .mx-thead{font-size:12px;text-transform:uppercase;letter-spacing:.04em;color:var(--mx-muted);padding:0 0 6px;border-bottom:1px solid var(--mx-line)}
.mx .mx-jrow{padding:12px 0;border-bottom:1px solid var(--mx-line);margin:0}
.mx .mx-jrow select,.mx .mx-jrow input[type=text],.mx .mx-jrow input[type=password],.mx .mx-field select,.mx .mx-field input[type=text],.mx .mx-field input[type=password]{width:100%;box-sizing:border-box}
.mx .mx-lab{display:none;font-size:12px;color:var(--mx-muted)}
.mx .mx-mcol{display:flex;flex-direction:column;gap:6px;min-width:0}
.mx .mx-m{display:block;min-width:0}.mx .mx-m[hidden],.mx .mx-key[hidden],.mx .mx-other[hidden],.mx .mx-now[hidden]{display:none}
.mx .mx-now{color:var(--mx-muted);font-size:13px;padding-top:6px;overflow-wrap:anywhere}
.mx .mx-pnote{color:var(--mx-muted);font-size:12px}.mx .mx-pnote:empty{display:none}
.mx .mx-key{display:flex;gap:6px;align-items:center;flex-wrap:wrap}.mx .mx-key input{flex:1 1 160px}.mx .mx-key a{font-size:13px;color:var(--mx-acc)}
.mx .mx-st{min-width:0;overflow-wrap:anywhere;padding-top:6px;font-size:14px}
.mx .mx-jrow .mx-act{padding-top:2px}
.mx .mx-jrow .mx-act{flex-wrap:wrap}.mx .mx-saved{font-size:13px;color:var(--mx-ok);flex-basis:100%}.mx .mx-saved:empty{display:none}.mx .mx-saved.bad{color:var(--mx-bad)}
.mx .mx-btn[disabled]{opacity:.45;cursor:default}
.mx .mx-jrow:not([data-dirty]) .mx-save{background:transparent;color:var(--mx-acc);border-color:var(--mx-line)}
.mx .mx-offer{display:flex;gap:8px;align-items:center;flex-wrap:wrap;padding:10px 0 0;margin:0}
.mx .mx-field{display:flex;flex-direction:column;gap:8px}.mx .mx-field .mx-lab{display:block}
.mx .mx-jobs{container-type:inline-size}
@container (max-width:860px){
.mx .mx-thead{display:none}
.mx .mx-jrow{grid-template-columns:minmax(0,1fr) minmax(0,1.4fr);gap:8px 12px}
.mx .mx-job,.mx .mx-st,.mx .mx-jrow .mx-act{grid-column:1/-1}.mx .mx-st{padding-top:0}
.mx .mx-lab{display:block}.mx .mx-now{padding-top:20px}
}
@container (max-width:520px){.mx .mx-p,.mx .mx-mcol{grid-column:1/-1}.mx .mx-now{padding-top:0}}
`

// modelsJS runs the chooser: the Model dropdown follows the Provider, the key field shows for a provider
// without one, Save and Test are sent in the background, and the agent editor's hidden field follows the
// dropdowns. It runs once per page (the wizard runs it after inserting the component).
const modelsJS = `<script>(function(){
if(window.__mx)return;window.__mx=1;
function data(el){var c=el.closest('.mx-jobs,.mx-field');var d=c&&c.querySelector('script.mx-data');if(!d)return {provs:[]};if(!d._p){try{d._p=JSON.parse(d.textContent)}catch(e){d._p={provs:[]}}}return d._p}
function prov(D,id){for(var i=0;i<D.provs.length;i++)if(D.provs[i].id===id)return D.provs[i];return null}
function q(row,n){return row.querySelector((n==='model'?'select':'input')+'[name='+n+'],'+(n==='model'?'select':'input')+'[name=mx_'+n+']')}
function has(list,role){return (' '+(list||'')+' ').indexOf(' '+role+' ')>=0}
function fill(row,keep){
var D=data(row),ps=row.querySelector('select[name=provider],select[name=mx_provider]'),ms=q(row,'model'),role=row.getAttribute('data-role')||'chat';
var pv=ps.value,P=prov(D,pv),wrap=row.querySelector('.mx-m'),other=q(row,'other'),key=row.querySelector('.mx-key'),note=row.querySelector('.mx-pnote'),now=row.querySelector('.mx-now');
if(now)now.hidden=pv!=='auto';
if(!P){wrap.hidden=true;other.hidden=true;key.hidden=true;if(note)note.textContent='';sync(row);return}
var was=keep||ms.value,cur=row.getAttribute('data-cur')||'',html='',n=0,found=false;
P.opts.forEach(function(o){var l=null;if(has(o.ok,role))l=o.l;else if(has(o.nc,role))l=o.l+' (not checked)';if(l===null)return;n++;if(o.v===was)found=true;
html+='<option value="'+esc(o.v)+'">'+esc(l)+'</option>'});
if(pv===row.getAttribute('data-cur-prov')&&cur&&html.indexOf('value="'+esc(cur)+'"')<0){html='<option value="'+esc(cur)+'">'+esc(row.getAttribute('data-cur-label')||cur)+'</option>'+html;n++}
if(!n)html='<option value="" disabled>none of its models can do this</option>'+html;
html+='<option value="__other">'+esc(P.other)+'</option>';ms.innerHTML=html;
if(found)ms.value=was;else if(pv===row.getAttribute('data-cur-prov')&&cur)ms.value=cur;else if(n)ms.selectedIndex=0;else ms.value='';
wrap.hidden=false;other.hidden=ms.value!=='__other';key.hidden=!!P.key;
var gk=key.querySelector('a');if(gk&&P.key_url)gk.href=P.key_url;var ki=key.querySelector('input');if(ki)ki.placeholder='paste your '+P.name+' key';
if(note)note.textContent=P.note||'';sync(row)}
function esc(s){return String(s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;')}
function sync(row){if(!row.classList.contains('mx-field'))return;var h=row.querySelector('input[type=hidden][name=model]'),ps=row.querySelector('select[name=mx_provider]'),pv=ps.value;
if(pv.indexOf('role:')===0){h.value=pv;return}var ms=q(row,'model'),v=ms.value;
if(v==='__other'){v=q(row,'other').value.trim();if(v&&pv!=='local'&&pv!=='saved'&&v.indexOf(pv+'/')!==0)v=pv+'/'+v}
if(v)h.value=v}
window.mxSetField=function(h,v){var row=h.closest('.mx-field');if(!row)return;var ps=row.querySelector('select[name=mx_provider]');h.value=v;
if(v.indexOf('role:')===0){ps.value=v;fill(row);return}var D=data(row);
for(var i=0;i<D.provs.length;i++){var P=D.provs[i];for(var j=0;j<P.opts.length;j++){if(P.opts[j].v===v){ps.value=P.id;fill(row,v);return}}}
var p=v.split('/')[0];if(prov(D,p)){ps.value=p;fill(row);var ms=q(row,'model');ms.value='__other';q(row,'other').value=v;q(row,'other').hidden=false;h.value=v}};
function dirty(row){row.setAttribute('data-dirty','1');var s=row.querySelector('.mx-saved');if(s){s.textContent='';s.className='mx-saved'}}
document.addEventListener('change',function(e){var row=e.target.closest('.mx-jrow,.mx-field');if(!row)return;
if(e.target.matches('select[name=provider],select[name=mx_provider]'))fill(row);
else if(e.target.matches('select[name=model],select[name=mx_model]')){q(row,'other').hidden=e.target.value!=='__other';sync(row)}
else sync(row);dirty(row)});
document.addEventListener('input',function(e){var row=e.target.closest('.mx-jrow,.mx-field');if(row){sync(row);if(!row.classList.contains('mx-field'))dirty(row)}});
var last=null;document.addEventListener('click',function(e){var b=e.target.closest('.mx-f button');if(b)last=b});
document.addEventListener('submit',function(e){var f=e.target;if(!f.classList||!f.classList.contains('mx-f')||!window.fetch)return;e.preventDefault();
var b=e.submitter||last,fd=new URLSearchParams(new FormData(f));if(b&&b.name)fd.set(b.name,b.value);
var note=f.querySelector('.mx-saved'),btns=f.querySelectorAll('button');btns.forEach(function(x){x.disabled=true});
if(note){note.className='mx-saved';note.textContent=(b&&b.value==='role_test')?'testing…':'saving…'}
var box=f.closest('.mx-jobs'),role=f.getAttribute('data-role');
fetch(f.action,{method:'POST',body:fd,headers:{'X-MX':'1','Content-Type':'application/x-www-form-urlencoded'},credentials:'same-origin'}).then(function(r){return r.json()}).then(function(j){
if(!j.ok){btns.forEach(function(x){x.disabled=false});if(note){note.className='mx-saved bad';note.textContent=j.msg}else alert(j.msg);return}
var keep={};box.querySelectorAll('.mx-jrow[data-dirty]').forEach(function(r){var rr=r.getAttribute('data-role');if(rr!==role)keep[rr]={p:r.querySelector('select[name=provider]').value,m:q(r,'model').value,o:q(r,'other').value}});
var t=document.createElement('div');t.innerHTML=j.html;var nb=t.firstElementChild;box.replaceWith(nb);
Object.keys(keep).forEach(function(rr){var r=nb.querySelector('.mx-jrow[data-role="'+rr+'"]');if(!r)return;r.querySelector('select[name=provider]').value=keep[rr].p;fill(r,keep[rr].m);q(r,'other').value=keep[rr].o;q(r,'other').hidden=keep[rr].m!=='__other';dirty(r)});
var nr=role&&nb.querySelector('.mx-jrow[data-role="'+role+'"] .mx-saved');var msg=j.msg;
if(nr){nr.className='mx-saved';nr.textContent=(b&&b.value==='role_test')?'tested':'saved'}
if(!nr&&msg){var p=document.createElement('p');p.className='mx-note mx-flash';p.setAttribute('role','status');p.textContent=msg;nb.appendChild(p)}
}).catch(function(err){btns.forEach(function(x){x.disabled=false});if(note){note.className='mx-saved bad';note.textContent='could not save: '+err.message}})});
})();</script>`
