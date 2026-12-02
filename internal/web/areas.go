package web

// Research areas: one Go process serves every profile of an install. Each area (profile) has its own *Server
// (its pool, title, caches and feature modules); Site picks the one a request is for and hands it over, so no
// page code needs to know there are several.
//
// Which area a request is for, first match wins:
//  1. the X-Dixie-Profile header or the _profile query parameter: set by the app shell (webassets/nav.html) on
//     every fetch and form post a page makes, so a page's writes go to the area it was rendered for even when
//     another tab has switched the browser to a different one since;
//  2. the dixie_profile cookie: the browser's active area, set by a switch link (?profile=NAME);
//  3. the default area (`dixie -p NAME serve`).
//
// One web token serves every area: the default area's settings.web_token (Server.TokenSource).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"dixie/internal/profile"
)

const (
	profileCookie = "dixie_profile"
	profileHeader = "X-Dixie-Profile"
)

// Area is one research area of the install.
type Area struct {
	Name, Title, Subtitle, Accent string
	Features                      profile.Features
	Server                        *Server // nil when its database can't be used; Err says why
	Err                           string
}

// Site is the install's research areas, served as one http.Handler.
type Site struct {
	Areas   []*Area
	Default string
	byName  map[string]*Area
	stub    map[string]*Server // the shell for areas without a server (their error page)
}

// NewSite ties the areas together: every server gets the site (for the switcher) and the default area's token.
func NewSite(def string, areas []*Area) *Site {
	st := &Site{Areas: areas, Default: def, byName: map[string]*Area{}, stub: map[string]*Server{}}
	for _, a := range areas {
		st.byName[a.Name] = a
	}
	if st.byName[def] == nil || st.byName[def].Server == nil {
		for _, a := range areas { // the default must have a database: it holds the token
			if a.Server != nil {
				st.Default = a.Name
				break
			}
		}
	}
	var tokenOf func(context.Context) string
	if d := st.byName[st.Default]; d != nil && d.Server != nil {
		tokenOf = d.Server.Token
	} else {
		tokenOf = func(context.Context) string { return "" }
	}
	for _, a := range areas {
		if a.Server != nil {
			a.Server.Site = st
			if a.Name != st.Default {
				a.Server.TokenSource = tokenOf
			}
		} else {
			st.stub[a.Name] = &Server{Title: a.Title, Site: st, TokenSource: tokenOf, handlers: map[string]http.Handler{},
				Profile: ProfileInfo{Name: a.Name, Features: a.Features}}
		}
	}
	return st
}

// Area returns the named area, or nil.
func (st *Site) Area(name string) *Area { return st.byName[name] }

// Pick is the area a request is for (see the package comment), never nil.
func (st *Site) Pick(r *http.Request) *Area {
	for _, n := range []string{r.Header.Get(profileHeader), r.URL.Query().Get("_profile")} {
		if a := st.byName[n]; a != nil {
			return a
		}
	}
	if c, err := r.Cookie(profileCookie); err == nil {
		if a := st.byName[c.Value]; a != nil {
			return a
		}
	}
	return st.byName[st.Default]
}

func (st *Site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if ServeBrand(w, r) { // the favicons: public, and there even when no area can be opened
		return
	}
	q := r.URL.Query()
	if name, ok := q["profile"]; ok && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		// a switch link: remember the area, then show the page without the parameter
		a := st.byName[name[0]]
		def := st.byName[st.Default]
		if def == nil || def.Server == nil || !def.Server.Authorized(r) {
			http.Error(w, "forbidden: this page needs the link's token (?t=...)", http.StatusForbidden)
			return
		}
		if a == nil {
			http.Error(w, fmt.Sprintf("no research area %q", name[0]), http.StatusNotFound)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: profileCookie, Value: a.Name, Path: "/", MaxAge: 400 * 24 * 3600,
			SameSite: http.SameSiteLaxMode})
		q.Del("profile")
		q.Del("_profile")
		u := r.URL.Path
		if e := q.Encode(); e != "" {
			u += "?" + e
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, u, http.StatusSeeOther)
		return
	}
	a := st.Pick(r)
	if a == nil {
		http.Error(w, "no research area is set up", http.StatusServiceUnavailable)
		return
	}
	if _, ok := q["_profile"]; ok { // the handlers never see the shell's parameter
		q.Del("_profile")
		r2 := r.Clone(r.Context())
		r2.URL.RawQuery = q.Encode()
		r2.RequestURI = r2.URL.RequestURI()
		r = r2
	}
	if a.Server == nil {
		st.unavailable(w, r, a)
		return
	}
	a.Server.ServeHTTP(w, r)
}

// unavailable is every page of an area whose database can't be opened.
func (st *Site) unavailable(w http.ResponseWriter, r *http.Request, a *Area) {
	s := st.stub[a.Name]
	if !s.Authorized(r) {
		http.Error(w, "forbidden: this page needs the link's token (?t=...)", http.StatusForbidden)
		return
	}
	for k, v := range pageHeaders {
		w.Header().Set(k, v)
	}
	msg := fmt.Sprintf("The research area %s can't be opened: %s", a.Title, a.Err)
	if !wantsHTML(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": msg})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	s.Page(w, r, "Not available", a.Title, "", areaCSS, `<main class="dx-off"><h1>This research area isn't set up</h1><p>`+
		H(msg)+`</p><p class="note">The Invisible College server creates and migrates each area's database when it starts `+
		`(not with <code>--read-only</code>).</p>`+st.otherAreas(r, a.Name, "")+`</main>`)
}

// otherAreas lists switch links to the other usable areas (that have module mod, when given).
func (st *Site) otherAreas(r *http.Request, except, mod string) string {
	if st == nil {
		return ""
	}
	t := r.URL.Query().Get("t")
	var b strings.Builder
	for _, a := range st.Areas {
		if a.Name == except || a.Server == nil || (mod != "" && !a.Features.Has(mod)) {
			continue
		}
		q := r.URL.Query()
		q.Set("t", t)
		q.Set("profile", a.Name)
		href := r.URL.Path + "?" + q.Encode()
		if r.Method != http.MethodGet {
			href = "/?" + url.Values{"t": {t}, "profile": {a.Name}}.Encode()
		}
		fmt.Fprintf(&b, `<li><a href="%s">%s</a>%s</li>`, H(href), H(a.Title), subtitle(a.Subtitle))
	}
	if b.Len() == 0 {
		return ""
	}
	return `<h2>Switch to</h2><ul class="dx-areas">` + b.String() + `</ul>`
}

func subtitle(s string) string {
	if s == "" {
		return ""
	}
	return ` <span class="note">` + H(s) + `</span>`
}

func wantsHTML(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// moduleOff answers a route whose module this area doesn't have: 404, a page saying so for a browser, JSON
// {"error"} for anything else.
func (s *Server) moduleOff(w http.ResponseWriter, r *http.Request, mod string) {
	label := profile.ModuleLabel(mod)
	msg := fmt.Sprintf("%s is part of the %s module, which is not enabled for this research area (%s)", r.URL.Path, label, s.Title)
	if !wantsHTML(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": msg, "module": mod})
		return
	}
	about := ""
	for _, m := range profile.Modules {
		if m.Name == mod {
			about = m.About
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	s.Page(w, r, "Not enabled", "Not enabled", "", areaCSS, `<main class="dx-off"><h1>Not enabled for this research area</h1>`+
		`<p>This page belongs to the <b>`+H(label)+`</b> module (`+H(about)+`), which <b>`+H(s.Title)+`</b> doesn't have.</p>`+
		s.Site.otherAreas(r, s.Profile.Name, mod)+
		`<p class="note">This area's modules: <code>`+H(strings.Join(s.Profile.Features.List(), ", "))+`</code>. `+
		`Switch them in <a href="`+H(Q(r.URL.Query().Get("t"), "/system/areas"))+`">System → Research areas</a>.</p></main>`)
}

const areaCSS = `main.dx-off { max-width: 720px; margin: 0 auto; padding: 40px 24px 56px; font: 15px/1.55 "Helvetica Neue", Arial, sans-serif }
main.dx-off h1 { font-size: 22px; margin: 0 0 12px } main.dx-off h2 { font-size: 15px; margin: 22px 0 6px }
main.dx-off .note { color: var(--ink-2); font-size: 13px } main.dx-off ul.dx-areas { padding-left: 18px; margin: 0 }`

// switcher is the menu header when the install has several research areas: the current one, and a list to
// switch to (a ?profile= link to the dashboard: page ids differ between areas). "" = the plain brand link.
func (s *Server) switcher(token string) string {
	if s.Site == nil || len(s.Site.Areas) < 2 {
		return ""
	}
	cur := s.Site.Area(s.Profile.Name)
	if cur == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<details class="dx-brand dx-switch"><summary title="Switch to another research area (now %s)"><span class="dx-logo" aria-hidden="true"%s>`+brandMark+`<i class="dx-pa"></i></span>`+
		`<span class="dx-lbl dx-cur"><span class="dx-cur-t">%s</span><small>Research area</small></span><svg class="dx-lbl dx-chev" viewBox="0 0 24 24" aria-hidden="true"><polyline points="6 9 12 15 18 9"/></svg></summary>`+
		`<div class="dx-menu" role="menu"><div class="dx-menu-h">Invisible College research areas</div>`,
		H(cur.Title), accentStyle(cur.Accent), H(cur.Title))
	for _, a := range s.Site.Areas {
		attrs := ""
		if a.Name == cur.Name {
			attrs = ` class="on" aria-current="true"`
		}
		sub := a.Subtitle
		if a.Server == nil {
			sub = "not set up"
		}
		fmt.Fprintf(&b, `<a role="menuitem" href="/?t=%s&amp;profile=%s"%s><span class="dx-dot" aria-hidden="true"%s></span><span><b>%s</b>`,
			H(url.QueryEscape(token)), H(url.QueryEscape(a.Name)), attrs, accentStyle(a.Accent), H(a.Title))
		if sub != "" {
			b.WriteString(`<small>` + H(sub) + `</small>`)
		}
		b.WriteString(`</span></a>`)
	}
	b.WriteString(`</div></details>`)
	return b.String()
}

func accentStyle(c string) string {
	if c == "" {
		return ""
	}
	return ` style="--pa: ` + H(c) + `; --pa-ink: #fff"`
}

// navFilter drops the menu entries of modules the area doesn't have, and group headings left empty.
func navFilter(html string, f profile.Features) string {
	if f == nil {
		return html
	}
	lines := strings.Split(html, "\n")
	kept := lines[:0]
	for _, l := range lines {
		if i := strings.Index(l, `data-slug="`); i >= 0 && strings.Contains(l, "<a ") {
			slug := l[i+len(`data-slug="`):]
			slug = slug[:strings.IndexByte(slug, '"')]
			if !f.Has(profile.NavSlugs[slug]) {
				continue
			}
		}
		kept = append(kept, l)
	}
	out := kept[:0]
	for i, l := range kept {
		if strings.Contains(l, `class="dx-grp"`) && (i+1 >= len(kept) || !strings.Contains(kept[i+1], "data-slug=")) {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}
