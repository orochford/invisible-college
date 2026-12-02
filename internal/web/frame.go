package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"dixie/internal/paths"
	"dixie/webassets"
)

var pyEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#x27;")

// H escapes like Python's html.escape(s, quote=True), so Go and Python pages produce the same bytes.
func H(s string) string { return pyEscaper.Replace(s) }

// N formats an integer with thousands separators, like Python's f"{n:,}".
func N(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// Q builds "/path?t=token&k=v..." keeping the key order given (Python's urlencode of a dict).
func Q(token, path string, kv ...string) string {
	var b strings.Builder
	b.WriteString(path)
	b.WriteString("?t=")
	b.WriteString(url.QueryEscape(token))
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == "" {
			continue
		}
		fmt.Fprintf(&b, "&%s=%s", url.QueryEscape(kv[i]), url.QueryEscape(kv[i+1]))
	}
	return b.String()
}

// brandMark is the vesica eye, drawn in the theme's tokens (topbar.html's .dx-mark), so it follows the theme.
const brandMark = `<svg class="dx-mark" viewBox="2 2 60 60" aria-hidden="true">` +
	`<path class="l" d="M4 32 Q32 6 60 32 Q32 58 4 32 Z" stroke-width="3.4" stroke-linejoin="round"/>` +
	`<circle class="r" cx="32" cy="32" r="11" stroke-width="2.4"/><circle class="p" cx="32" cy="32" r="4.5"/>` +
	`<circle class="s" cx="40.5" cy="24.5" r="2.2"/></svg>`

// navHTML fills the shared app shell (webassets/nav.html), as dixie/web_nav.topbar does.
func navHTML(token, here, active, extra, site, brand, prof string) string {
	if site == "" {
		site = "Dixie"
	}
	initial := strings.ToUpper(site[:1])
	if brand == "" {
		brand = `<a class="dx-brand" href="/?t=` + H(token) + `"><span class="dx-logo" aria-hidden="true">` + brandMark + `</span><span class="dx-lbl">` + H(site) + `</span></a>`
	}
	return strings.NewReplacer("__BRAND__", brand, "__PROFILE__", H(prof), "__T__", H(token), "__ACTIVE__", H(active),
		"__SITE__", H(site), "__INITIAL__", H(initial), "__HERE__", H(here), "__EXTRA__", extra).Replace(webassets.Get("nav.html"))
}

// Nav is the app shell for this server's research area: the menu without the entries of modules the area
// doesn't have, and the research-area switcher in its header when the install has more than one (areas.go).
func (s *Server) Nav(token, here, active, extra string) string {
	return appOnly(navFilter(navHTML(token, here, active, extra, s.Title, s.switcher(token), s.Profile.Name), s.Profile.Features))
}

// appOnly drops the menu's link to the setup wizard outside the packaged app (only the app serves /setup).
func appOnly(html string) string {
	if paths.AppLayout() {
		return html
	}
	lines := strings.Split(html, "\n")
	kept := lines[:0]
	for _, l := range lines {
		if !strings.Contains(l, `data-slug="setup"`) {
			kept = append(kept, l)
		}
	}
	return strings.Join(kept, "\n")
}

// Page wraps body in the document skeleton with the shared style, the shell and page CSS.
func (s *Server) Page(w http.ResponseWriter, r *http.Request, title, here, active, css, body string) {
	tok := r.URL.Query().Get("t")
	page := "<title>" + H(title) + " · " + H(s.Title) + "</title><style>" + webassets.Get("style.css") + css + "</style>" +
		webassets.Get("topbar.html") + s.Nav(tok, here, active, "") + body
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io := strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)
	w.Write([]byte(io))
}

// SameOrigin guards form posts: the token must match and the request must come from this site's pages.
func (s *Server) SameOrigin(r *http.Request) bool {
	if !s.Authorized(r) && !s.authorizedForm(r) {
		return false
	}
	if fetchedSameOrigin(r) {
		return true
	}
	o := r.Header.Get("Origin")
	if o == "" || o == "null" {
		o = r.Header.Get("Referer")
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

// fetchedSameOrigin: the browser says the request came from this site's own pages (Sec-Fetch-Site, a header
// pages cannot set). It stands in for Origin when a browser sends "Origin: null" (a page or a proxy with
// Referrer-Policy no-referrer); a cross-site form post says cross-site, and is still refused.
func fetchedSameOrigin(r *http.Request) bool {
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

func (s *Server) authorizedForm(r *http.Request) bool {
	if err := r.ParseForm(); err != nil {
		return false
	}
	want := s.Token(r.Context())
	return want != "" && r.PostForm.Get("t") == want
}
