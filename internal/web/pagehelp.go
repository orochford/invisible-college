package web

// Inline help for the analysis pages (report families, resemblance, claims, disputes, retellings): a "What this
// page shows" panel at the top (open on the first visit, then as the reader last left it, per browser), "How to
// read this" notes beside the harder blocks, and a "?" beside numbers and badges. The texts are plain HTML
// written in short sentences and everyday words; webassets/pagehelp.css and pagehelp.js.html style and drive them.

import "dixie/webassets"

// helpAbout is a page's "What this page shows" panel. id keys the remembered open/closed state; body is HTML.
func helpAbout(id, title, body string) string {
	if title == "" {
		title = "What this page shows"
	}
	return `<details class="about" data-help="` + H(id) + `"><summary title="Show or hide the explanation of this page">` + title + `</summary>` + body + `</details>`
}

// helpHowto is a small "How to read this" note beside a block; body is HTML.
func helpHowto(body string) string {
	return `<details class="howto"><summary title="Show or hide notes on reading this section">How to read this</summary><div>` + body + `</div></details>`
}

// helpQ is a "?" that shows text (plain, escaped here) on hover, focus or tap.
func helpQ(text string) string {
	return `<span class="q" tabindex="0" role="button" aria-label="` + H(text) + `" data-tip="` + H(text) + `">?</span>`
}

// helpCSS and helpJS are what a page with any of the above needs.
func helpCSS() string { return webassets.Get("pagehelp.css") }
func helpJS() string  { return webassets.Get("pagehelp.js.html") }
