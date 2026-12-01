package web

// System → Research areas: the install's research areas (profiles) with their title, database and feature
// modules; switches for the optional modules, kept in the install's override file (profile.AreasFile, never
// the shipped profile.toml); and "Create" for a profile that is not set up yet (the wizard's step). The server
// (cmd/dixie) reopens the areas after a change, so the menu, routes, tools and jobs follow at once.
// Like Backups, it is a page of the whole install, served by whichever area a request picks.

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/profile"
)

// AreaProfile is one profile of the install.
type AreaProfile struct {
	Name, Title, Subtitle, Database string
	Features                        profile.Features // what the area has now (override included)
	ProfileFeatures                 profile.Features // what its profile says (Reset goes back to it)
	Overridden                      bool             // the override file sets its modules
	Served                          bool             // set up and open in this install
	Experimental                    bool             // the setup wizard doesn't offer it ([app] offer_in_setup = false)
	Err                             string
}

// AreaControl is what the page needs from the running server (cmd/dixie sets AreaCtl; nil: list and save only).
type AreaControl interface {
	Profiles() []AreaProfile
	// Reload reopens the served areas, so a change of modules applies without a restart.
	Reload(ctx context.Context) error
	// Create sets up a profile's area (its database, migrations, default feeds) and serves it from now on.
	Create(ctx context.Context, name string) error
}

var AreaCtl AreaControl

// optional modules, in the order the page shows them
func optionalModules() []profile.Module {
	var out []profile.Module
	for _, m := range profile.Modules {
		if m.Name != profile.Core {
			out = append(out, m)
		}
	}
	return out
}

func (s *Server) areaProfiles() []AreaProfile {
	if AreaCtl != nil {
		return AreaCtl.Profiles()
	}
	// no control (tests, a lone server): the served areas only
	var out []AreaProfile
	if s.Site == nil {
		return []AreaProfile{{Name: s.Profile.Name, Title: s.Title, Features: s.Profile.Features, ProfileFeatures: s.Profile.Features, Served: true}}
	}
	for _, a := range s.Site.Areas {
		out = append(out, AreaProfile{Name: a.Name, Title: a.Title, Subtitle: a.Subtitle, Features: a.Features,
			ProfileFeatures: a.Features, Served: a.Server != nil, Err: a.Err})
	}
	return out
}

const areasCSS = `
.sys .area h2 { display: flex; gap: 10px; align-items: baseline; flex-wrap: wrap }
.sys .area h2 .sub { font-weight: 400; color: var(--ink-2); font-size: 13px }
.sys .tag { font-size: 11px; font-weight: 600; padding: 1px 7px; border-radius: 99px; border: 1px solid var(--rule); color: var(--ink-2) }
.sys .tag.exp { border-color: var(--warn); color: var(--warn) }
.sys .tag.here { border-color: var(--accent); color: var(--accent) }
.sys .mods { display: grid; gap: 8px; grid-template-columns: repeat(auto-fill, minmax(260px, 1fr)); margin: 8px 0 }
.sys .mod { display: grid; grid-template-columns: auto 1fr; gap: 2px 10px; align-content: start; border: 1px solid var(--rule); border-radius: 10px; padding: 8px 10px }
.sys .mod > * { grid-column: 2 }
.sys .mod > input { grid-column: 1; grid-row: 1 / span 3; margin-top: 3px; align-self: start }
.sys .phead .mono { overflow-wrap: anywhere }
.sys .mod b { font-size: 14px }
.sys .mod span { font-size: 12.5px; color: var(--ink-2) }
.sys .mod.off { opacity: .55 }
.sys .mod .why { color: var(--warn) }
.sys dl.facts { display: grid; grid-template-columns: max-content 1fr; gap: 2px 12px; margin: 0 0 6px; font-size: 13px }
.sys .warn { padding: 9px 12px; border-radius: 8px; border: 1px solid var(--warn); background: color-mix(in srgb, var(--warn) 8%, transparent); font-size: 13px; margin: 0 }
.sys dl.facts dt { color: var(--ink-2) } .sys dl.facts dd { margin: 0 }
`

func (s *Server) areasPage(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		s.areasPost(w, r)
		return
	}
	t := r.URL.Query().Get("t")
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head("Research areas", `Each research area has its own database, library, agents and chat. `+
		`The optional modules below add pages, tools and jobs to an area; your choices are kept in `+
		`<span class="mono">`+H(profile.AreasFile())+`</span>, never in the area's shipped profile. `+
		`<b>Turning a module off only hides it: nothing is deleted</b>, and turning it back on shows the same data again.`, ""))
	b.WriteString(flashHTML(r))
	if _, _, err := profile.OverrideFeatures(""); err != nil {
		b.WriteString(`<div class="flash err">` + H(err.Error()) + ` (the areas use their profiles' modules until this is fixed)</div>`)
	}
	if AreaCtl == nil {
		b.WriteString(`<p class="note">This server can't reopen its areas: changes apply after a restart.</p>`)
	}
	running := s.runningJobs(r.Context())
	if running > 0 && AreaCtl != nil {
		b.WriteString(`<p class="warn">` + N(int64(running)) + ` job(s) are running. Applying a change now reopens the areas, which stops them ` +
			`(they can be run again from System → Jobs); “Save for the next start” waits for a restart instead.</p>`)
	}
	form := func(inner string) string {
		return `<form method="post" action="` + H(Q(t, "/system/areas")) + `"><input type="hidden" name="t" value="` + H(t) + `">` + inner + `</form>`
	}
	list := s.areaProfiles()
	sort.SliceStable(list, func(i, j int) bool { return list[i].Served && !list[j].Served }) // set-up areas first
	for _, a := range list {
		b.WriteString(`<section class="card area"><h2>` + H(a.Title) + ` <span class="sub mono">` + H(a.Name) + `</span>`)
		if a.Name == s.Profile.Name {
			b.WriteString(` <span class="tag here">this area</span>`)
		}
		if a.Experimental {
			b.WriteString(` <span class="tag exp" title="the setup wizard does not offer it yet">experimental</span>`)
		}
		if !a.Served {
			b.WriteString(` <span class="tag">not set up</span>`)
		}
		b.WriteString(`</h2>`)
		if a.Subtitle != "" {
			b.WriteString(`<p class="note">` + H(a.Subtitle) + `</p>`)
		}
		db := a.Database
		if db == "" {
			db = "(the database in DATABASE_URL)"
		}
		b.WriteString(`<dl class="facts"><dt>Database</dt><dd class="mono">` + H(db) + `</dd><dt>Modules</dt><dd>` +
			H(moduleLabels(a.Features)))
		if a.Overridden {
			b.WriteString(` <span class="note">(chosen here; the profile says ` + H(moduleLabels(a.ProfileFeatures)) + `)</span>`)
		}
		b.WriteString(`</dd></dl>`)
		if a.Err != "" {
			b.WriteString(`<p class="flash err">` + H(a.Err) + `</p>`)
		}
		if !a.Served {
			note := `Creates its database on this computer's Postgres and adds it to the area switcher.`
			if a.Experimental {
				note += ` This area is experimental: it works, but the setup wizard doesn't offer it yet.`
			}
			b.WriteString(form(`<input type="hidden" name="do" value="create"><input type="hidden" name="area" value="` + H(a.Name) + `">` +
				`<p class="note">` + note + `</p><p><button class="btn" title="Set up this research area on this computer">Create ` + H(a.Title) + `</button></p>`))
			b.WriteString(`</section>`)
			continue
		}
		var mods strings.Builder
		mods.WriteString(`<input type="hidden" name="do" value="modules"><input type="hidden" name="area" value="` + H(a.Name) + `"><div class="mods">`)
		mods.WriteString(`<label class="mod" title="The core pages are always on"><input type="checkbox" checked disabled><b>Core</b><span>always on: ` + H(profile.Modules[0].About) + `</span></label>`)
		for _, m := range optionalModules() {
			on := a.Features.Has(m.Name)
			var needs []string
			for _, n := range profile.Requires[m.Name] {
				needs = append(needs, n)
			}
			missing := false
			for _, n := range needs {
				if !a.Features.Has(n) {
					missing = true
				}
			}
			cls, why := "mod", ""
			if missing && !on {
				cls += " off"
			}
			if len(needs) > 0 {
				var labels []string
				for _, n := range needs {
					labels = append(labels, profile.ModuleLabel(n))
				}
				hide := ""
				if !missing {
					hide = " hidden"
				}
				why = `<span class="why" data-why` + hide + `>Needs ` + H(strings.Join(labels, ", ")) + `: switch it on first.</span>`
			}
			mods.WriteString(`<label class="` + cls + `" title="Switch this module on or off in this area"><input type="checkbox" name="m_` + H(m.Name) + `" value="1" data-mod="` + H(m.Name) +
				`" data-needs="` + H(strings.Join(needs, " ")) + `"` + checked(on))
			if missing && !on {
				mods.WriteString(` disabled`)
			}
			mods.WriteString(`><b>` + H(m.Label) + `</b><span>` + H(m.About) + `</span>`)
			if why != "" {
				mods.WriteString(why)
			}
			mods.WriteString(`</label>`)
		}
		mods.WriteString(`</div><div class="actions"><button class="btn" title="Switch the ticked modules on now">Apply</button>`)
		if running > 0 && AreaCtl != nil {
			mods.WriteString(`<button class="btn ghost" name="later" value="1" title="Keep these modules and switch them on when the app next starts">Save for the next start</button>`)
		}
		if a.Overridden {
			mods.WriteString(`<button class="btn ghost" name="do" value="reset" title="Undo your choices and use the modules this area came with">Back to the profile's modules</button>`)
		}
		mods.WriteString(`<span class="note">Applies at once: the menu, pages, tools and jobs of ` + H(a.Title) + ` follow. Other areas are not affected.</span></div>`)
		b.WriteString(form(mods.String()))
		b.WriteString(`</section>`)
	}
	b.WriteString(`</main><script>(function(){
document.querySelectorAll('form .mods').forEach(function(box){
 function sync(){
  box.querySelectorAll('input[data-needs]').forEach(function(i){
   var needs=i.dataset.needs?i.dataset.needs.split(' '):[],ok=true;
   needs.forEach(function(n){var d=box.querySelector('input[data-mod="'+n+'"]');if(d&&!d.checked)ok=false;});
   if(!ok){i.checked=false;}i.disabled=!ok;i.closest('label').classList.toggle('off',!ok);
   var w=i.closest('label').querySelector('[data-why]');if(w)w.hidden=ok;
  });
 }
 box.addEventListener('change',sync);sync();
});})();</script>`)
	s.Page(w, r, "Research areas", "Research areas", "areas", sysCSS+areasCSS, b.String())
}

// runningJobs counts the jobs running on the served areas' databases (a reopen stops them).
func (s *Server) runningJobs(ctx context.Context) int {
	pools := map[*pgxpool.Pool]bool{}
	if s.Site == nil {
		pools[s.Pool] = true
	} else {
		for _, a := range s.Site.Areas {
			if a.Server != nil && a.Server.Pool != nil {
				pools[a.Server.Pool] = true
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	n := 0
	for p := range pools {
		if p == nil {
			continue
		}
		var k int
		if p.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE status='running'").Scan(&k) == nil {
			n += k
		}
	}
	return n
}

func moduleLabels(f profile.Features) string {
	var l []string
	for _, m := range f.List() {
		l = append(l, profile.ModuleLabel(m))
	}
	return strings.Join(l, ", ")
}

func (s *Server) areasPost(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	name := f.Get("area")
	var target *AreaProfile
	all := s.areaProfiles()
	for i := range all {
		if all[i].Name == name {
			target = &all[i]
		}
	}
	if target == nil {
		redirect(w, r, "/system/areas", "!no research area "+name)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)
	defer cancel()
	apply := func(done string) {
		if f.Get("later") == "1" {
			redirect(w, r, "/system/areas", done+"; saved, applies at the next start")
			return
		}
		if AreaCtl == nil {
			redirect(w, r, "/system/areas", done+"; restart Dixie to apply it")
			return
		}
		if err := AreaCtl.Reload(ctx); err != nil {
			redirect(w, r, "/system/areas", "!"+done+", but reopening the areas failed: "+err.Error()+"; restart Dixie to apply it")
			return
		}
		redirect(w, r, "/system/areas", done+"; applied")
	}
	switch f.Get("do") {
	case "create":
		if target.Served {
			redirect(w, r, "/system/areas", target.Title+" is set up already")
			return
		}
		if AreaCtl == nil {
			redirect(w, r, "/system/areas", "!creating an area needs the app's server")
			return
		}
		if err := AreaCtl.Create(ctx, name); err != nil {
			redirect(w, r, "/system/areas", "!"+err.Error())
			return
		}
		redirect(w, r, "/system/areas", "created "+target.Title+"; switch to it from the menu header")
	case "reset":
		if err := profile.SetFeatures(name, nil); err != nil {
			redirect(w, r, "/system/areas", "!"+err.Error())
			return
		}
		apply(target.Title + ": back to its profile's modules")
	case "modules":
		var names []string
		for _, m := range optionalModules() {
			if f.Get("m_"+m.Name) == "1" {
				names = append(names, m.Name)
			}
		}
		feat, err := profile.ParseFeatures(names)
		if err == nil {
			err = profile.CheckDeps(feat)
		}
		if err != nil {
			redirect(w, r, "/system/areas", "!"+err.Error())
			return
		}
		store := feat
		if sameFeatures(feat, target.ProfileFeatures) {
			store = nil // what the profile says: no override needed
		}
		if err := profile.SetFeatures(name, store); err != nil {
			redirect(w, r, "/system/areas", "!"+err.Error())
			return
		}
		if sameFeatures(feat, target.Features) {
			redirect(w, r, "/system/areas", "no change")
			return
		}
		apply(target.Title + ": modules " + moduleLabels(feat))
	default:
		redirect(w, r, "/system/areas", "!unknown action")
	}
}

func sameFeatures(a, b profile.Features) bool {
	return strings.Join(a.List(), ",") == strings.Join(b.List(), ",")
}
