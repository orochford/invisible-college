package web

// The favicons (webassets/brand): public files at the site's root, served without the web token like the fonts
// (fonts.go), so the browser can fetch them for any page, the setup wizard's included.

import (
	"net/http"

	"dixie/webassets"
)

// brandFiles maps each favicon path to its file and content type.
var brandFiles = map[string][2]string{
	"/favicon.svg":          {"brand/favicon.svg", "image/svg+xml"},
	"/favicon-32.png":       {"brand/favicon-32.png", "image/png"},
	"/favicon.ico":          {"brand/favicon-32.png", "image/png"}, // what browsers ask for unprompted
	"/apple-touch-icon.png": {"brand/apple-touch-icon.png", "image/png"},
}

// ServeBrand answers GET or HEAD for a favicon and reports whether the path was one.
func ServeBrand(w http.ResponseWriter, r *http.Request) bool {
	f, ok := brandFiles[r.URL.Path]
	if !ok || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	b, err := webassets.Brand.ReadFile(f[0])
	if err != nil {
		http.NotFound(w, r)
		return true
	}
	w.Header().Set("Content-Type", f[1])
	w.Header().Set("Cache-Control", "public, max-age=604800")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if f[1] == "image/svg+xml" { // the SVG's own style only, nothing it could load or run
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	}
	if r.Method == http.MethodHead {
		return true
	}
	w.Write(b)
	return true
}
