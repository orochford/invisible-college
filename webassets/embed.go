// Package webassets holds page pieces shared by the Python web UI and the Go server while pages move to Go:
// the colour tokens and base CSS (style.css), the topbar (topbar.html), the document skeleton
// (skeleton.html) and per-page templates. Python reads them with dixie.assets.asset(name).
package webassets

import "embed"

//go:embed *.css *.html
var FS embed.FS

// Get returns an asset's text; it panics on a missing name (a build error in practice).
func Get(name string) string {
	b, err := FS.ReadFile(name)
	if err != nil {
		panic("webassets: " + err.Error())
	}
	return string(b)
}
