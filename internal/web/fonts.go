package web

// The themes' heading fonts (webassets/fonts, SIL OFL 1.1) and their licence texts, at /assets/fonts/<name>. They
// are public files, so they are served without the web token: a stylesheet's url() cannot carry it.

import (
	"net/http"
	"path"
	"strings"

	"dixie/webassets"
)

const fontsPrefix = "/assets/fonts/"

// serveFont answers GET or HEAD for one shipped font or licence; anything else under the prefix is a 404.
func serveFont(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, fontsPrefix)
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	b, err := webassets.Fonts.ReadFile("fonts/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch path.Ext(name) {
	case ".woff2":
		w.Header().Set("Content-Type", "font/woff2")
	case ".txt":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=604800")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		return
	}
	w.Write(b)
}
