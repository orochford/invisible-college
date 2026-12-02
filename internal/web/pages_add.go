package web

// Add documents (/add), ported from dixie/web_add.py: the page, the upload (POST /add/upload, in
// pages_add_write.go) and GET /add/status. An upload is checked, hashed and saved here; the import itself (OCR,
// vision, embeddings) is a queued job of kind cli (`dixie import <file> …`) that the jobs-heavy Python runner
// executes, and /add/status reads those jobs from the jobs table. Template: webassets/add.html.

import (
	"net/http"
	"os"
	"strconv"
	"strings"

	"dixie/webassets"
)

func (s *Server) registerAdd() {
	s.Handle("/add", http.HandlerFunc(s.addPage))
	s.Handle("/add/upload", http.HandlerFunc(s.addUpload))
	s.Handle("/add/status", http.HandlerFunc(s.addStatus))
	s.Handle("/add/check", http.HandlerFunc(s.addCheck))
	s.Handle("/add/source", http.HandlerFunc(s.addSource))
	s.registerAddURL()
}

// addMaxMB is web_add.MAX_MB: DIXIE_WEB_UPLOAD_MB (default 200), the largest file an upload takes.
func addMaxMB() int64 {
	v, ok := os.LookupEnv("DIXIE_WEB_UPLOAD_MB")
	if !ok {
		return 200
	}
	if n, ok := pyInt(v); ok {
		return n
	}
	return 200
}

func (s *Server) addPage(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	rows, err := s.Pool.Query(r.Context(), "SELECT name FROM collections co ORDER BY lower(co.name)")
	if err != nil {
		anServerErr(w, err)
		return
	}
	var colls []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			anServerErr(w, err)
			return
		}
		colls = append(colls, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		anServerErr(w, err)
		return
	}
	var chips, opts strings.Builder
	for i, c := range colls {
		if i < 16 {
			chips.WriteString(`<button type="button" class="pill cc" title="Put the files into this collection">` + H(c) + `</button>`)
		}
		opts.WriteString("<option>" + H(c) + "</option>")
	}
	t := pyLastQ(r, "t", "")
	mb := addMaxMB()
	cfg := strings.ReplaceAll(grDumps(grObj{{"token", t}, {"max", mb * 1024 * 1024}, {"zipmax", addZipMaxMB() * 1024 * 1024}}), "<", `\u003c`)
	html := webassets.Get("add.html")
	for _, kv := range [][2]string{{"__STYLE__", webassets.Get("style.css")}, {"__TITLE__", H(s.Title)}, {"__T__", H(t)},
		{"__TOPBAR__", webassets.Get("topbar.html") + s.Nav(t, "Add documents", "add", "")},
		{"__CHIPS__", chips.String()}, {"__MAX__", strconv.FormatInt(mb, 10)}, {"__ZIPMAX__", addSizeText(addZipMaxMB())}, {"__COLLS__", opts.String()},
		{"__CFG__", cfg}, {"__SOURCES__", s.addSourcesHTML(r.Context(), t, pyLastQ(r, "flash", ""))},
		{"__SOURCEBUILDER__", s.sourceBuilderHTML(r.Context(), t, "sb-add-url")}} {
		html = strings.ReplaceAll(html, kv[0], kv[1])
	}
	nwHTML(w, pyCSP, html)
}

// addSizeText is a limit in MB as the page says it: "8 GB", "500 MB".
func addSizeText(mb int64) string {
	if mb >= 1024 && mb%1024 == 0 {
		return strconv.FormatInt(mb/1024, 10) + " GB"
	}
	return strconv.FormatInt(mb, 10) + " MB"
}
