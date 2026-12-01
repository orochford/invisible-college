package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dixie/webassets"
)

// The themes' fonts are served without the token (a stylesheet's url() cannot carry it); nothing else is.
func TestServeFontsWithoutToken(t *testing.T) {
	s := &Server{handlers: map[string]http.Handler{"/library": http.NotFoundHandler()},
		TokenSource: func(context.Context) string { return "tok" }}
	for _, c := range []struct {
		path, method string
		code         int
		ctype        string
	}{
		{"/assets/fonts/eb-garamond.woff2", "GET", 200, "font/woff2"},
		{"/assets/fonts/space-grotesk.woff2", "HEAD", 200, "font/woff2"},
		{"/assets/fonts/OFL-EB-Garamond.txt", "GET", 200, "text/plain; charset=utf-8"},
		{"/assets/fonts/missing.woff2", "GET", 404, ""},
		{"/assets/fonts/", "GET", 404, ""},
		{"/assets/fonts/x/eb-garamond.woff2", "GET", 404, ""},
		{"/assets/fonts/eb-garamond.woff2", "POST", 404, ""},
		{"/library", "GET", 403, ""}, // a page still needs the token
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.code {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, rec.Code, c.code)
		}
		if c.ctype != "" && rec.Header().Get("Content-Type") != c.ctype {
			t.Errorf("%s: content type %q", c.path, rec.Header().Get("Content-Type"))
		}
	}
}

// Both themes come from style.css's theme part: the atlas, which keeps its own components, gets it too, and the
// pages' CSP lets the fonts load from the app.
func TestThemeTokensShared(t *testing.T) {
	th := webassets.Theme()
	for _, want := range []string{"/assets/fonts/eb-garamond.woff2", "/assets/fonts/space-grotesk.woff2", "--font-head",
		`:root[data-theme="dark"]`, `prefers-color-scheme: dark`, "--motif-head", "--motif-page"} {
		if !strings.Contains(th, want) {
			t.Errorf("theme lacks %q", want)
		}
	}
	if !strings.HasPrefix(webassets.Get("style.css"), th) {
		t.Error("the theme is not the start of style.css")
	}
	if a := webassets.Get("atlas.html"); !strings.Contains(a, "__THEME__") || strings.Contains(a, "--paper: #") {
		t.Error("the atlas should take the shared theme (__THEME__), not restate the tokens")
	}
	if !strings.Contains(pyCSP, "font-src 'self'") {
		t.Error("pyCSP blocks the app's own fonts")
	}
}
