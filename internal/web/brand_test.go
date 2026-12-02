package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dixie/webassets"
)

// The favicons are served without the token, from a server and from the site in front of the areas.
func TestFaviconsServedWithoutToken(t *testing.T) {
	for _, h := range []http.Handler{&Server{}, &Site{}} {
		for path, want := range map[string]string{"/favicon.svg": "image/svg+xml", "/favicon-32.png": "image/png",
			"/apple-touch-icon.png": "image/png", "/favicon.ico": "image/png"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != want || rec.Body.Len() == 0 {
				t.Errorf("%T %s: %d %q %d bytes", h, path, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
			}
			if want == "image/png" && !strings.HasPrefix(rec.Body.String(), "\x89PNG") {
				t.Errorf("%s is not a PNG", path)
			}
		}
	}
	rec := httptest.NewRecorder()
	(&Server{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/favicon.svg", nil))
	if b := rec.Body.String(); !strings.Contains(b, "prefers-color-scheme: dark") || !strings.Contains(b, "<svg") {
		t.Errorf("favicon.svg: %.200s", b)
	}
	rec = httptest.NewRecorder() // only GET and HEAD
	if ServeBrand(rec, httptest.NewRequest(http.MethodPost, "/favicon.svg", nil)) {
		t.Error("a POST to /favicon.svg was served")
	}
}

// Every page's skeleton links the favicons, and the menu's brand is the vesica eye in the theme's tokens.
func TestBrandInHeadAndMenu(t *testing.T) {
	sk := webassets.Get("skeleton.html")
	for _, want := range []string{`href="/favicon.svg" type="image/svg+xml"`, `href="/favicon-32.png"`, `rel="apple-touch-icon" href="/apple-touch-icon.png"`} {
		if !strings.Contains(sk, want) {
			t.Errorf("skeleton lacks %q", want)
		}
	}
	nav := (&Server{Title: "Invisible College"}).Nav("tok", "Home", "home", "")
	if !strings.Contains(nav, `<span class="dx-logo" aria-hidden="true"><svg class="dx-mark"`) || strings.Contains(nav, "◉") {
		t.Errorf("brand: %.400s", nav)
	}
	css := webassets.Get("topbar.html")
	for _, want := range []string{".dx-mark .l { stroke: var(--accent) }", ".dx-mark .r { stroke: var(--accent-2) }", ".dx-mark .p { fill: var(--ink)"} {
		if !strings.Contains(css, want) {
			t.Errorf("topbar.html lacks %q", want)
		}
	}
}
