// Package webassets holds page pieces shared by the Python web UI and the Go server while pages move to Go:
// the colour tokens and base CSS (style.css), the topbar (topbar.html), the document skeleton
// (skeleton.html) and per-page templates. Python reads them with dixie.assets.asset(name).
package webassets

import (
	"embed"
	"strings"
)

//go:embed *.css *.html
var FS embed.FS

// Fonts holds the themes' heading fonts (woff2, SIL Open Font License; the licence texts sit beside them), served
// at /assets/fonts/<name> so the pages need nothing from the network.
//
//go:embed fonts/*.woff2 fonts/*.txt
var Fonts embed.FS

// Get returns an asset's text; it panics on a missing name (a build error in practice).
func Get(name string) string {
	b, err := FS.ReadFile(name)
	if err != nil {
		panic("webassets: " + err.Error())
	}
	return string(b)
}

// themeEnd closes the theme part of style.css: the fonts, both themes' tokens, the heading font and the motifs.
const themeEnd = "/* ── end of theme ── */"

// Theme is the theme part of style.css alone, for pages that keep their own component CSS (the atlas).
func Theme() string {
	css := Get("style.css")
	if i := strings.Index(css, themeEnd); i >= 0 {
		return css[:i+len(themeEnd)]
	}
	panic("webassets: style.css has no theme end marker")
}

// Brand holds the favicons (the vesica eye: an SVG that follows the browser's light or dark scheme, a 32 px PNG
// and the 180 px apple-touch-icon), served at the site's root without the token. The PNGs are drawn by
// tray/icon: regenerate them with `cd tray && go run ./cmd/icon -web ../webassets/brand`.
//
//go:embed brand/favicon.svg brand/favicon-32.png brand/apple-touch-icon.png
var Brand embed.FS
