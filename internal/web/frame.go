package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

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

// Nav fills the shared app shell (webassets/nav.html), as dixie/web_nav.topbar does.
func Nav(token, here, active, extra, site string) string {
	if site == "" {
		site = "Dixie"
	}
	initial := strings.ToUpper(site[:1])
	return strings.NewReplacer("__T__", H(token), "__ACTIVE__", H(active), "__SITE__", H(site),
		"__INITIAL__", H(initial), "__HERE__", H(here), "__EXTRA__", extra).Replace(webassets.Get("nav.html"))
}

// Page wraps body in the document skeleton with the shared style, the shell and page CSS.
func (s *Server) Page(w http.ResponseWriter, r *http.Request, title, here, active, css, body string) {
	tok := r.URL.Query().Get("t")
	page := "<title>" + H(title) + " · " + H(s.Title) + "</title><style>" + webassets.Get("style.css") + css + "</style>" +
		webassets.Get("topbar.html") + Nav(tok, here, active, "", s.Title) + body
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io := strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)
	w.Write([]byte(io))
}

// SameOrigin guards form posts: the token must match and the request must come from this site's pages.
func (s *Server) SameOrigin(r *http.Request) bool {
	if !s.Authorized(r) && !s.authorizedForm(r) {
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		o = r.Header.Get("Referer")
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

func (s *Server) authorizedForm(r *http.Request) bool {
	if err := r.ParseForm(); err != nil {
		return false
	}
	want := s.Token(r.Context())
	return want != "" && r.PostForm.Get("t") == want
}
