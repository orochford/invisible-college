package web

// Add documents (/add), ported from dixie/web_add.py: only the page. The upload (POST /add/upload) and
// GET /add/status stay in Python: the import queue runs inside the Python web process and /add/status reports
// that process's in-memory jobs, so neither path is registered here. Template: webassets/add.html.

import (
	"net/http"
	"os"
	"strconv"
	"strings"

	"dixie/webassets"
)

func (s *Server) registerAdd() {
	s.Handle("/add", http.HandlerFunc(s.addPage))
}

// addMaxMB is web_add.MAX_MB: DIXIE_WEB_UPLOAD_MB (default 200). The Python process enforces the limit; the Go
// server needs the same environment for the page to state it.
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
		s.pyToPython(w, r)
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
			chips.WriteString(`<button type="button" class="pill cc">` + H(c) + `</button>`)
		}
		opts.WriteString("<option>" + H(c) + "</option>")
	}
	t := pyLastQ(r, "t", "")
	mb := addMaxMB()
	cfg := strings.ReplaceAll(grDumps(grObj{{"token", t}, {"max", mb * 1024 * 1024}}), "<", `\u003c`)
	html := webassets.Get("add.html")
	for _, kv := range [][2]string{{"__STYLE__", webassets.Get("style.css")}, {"__TITLE__", H(s.Title)}, {"__T__", H(t)},
		{"__TOPBAR__", webassets.Get("topbar.html") + Nav(t, "Add documents", "add", "", s.Title)},
		{"__CHIPS__", chips.String()}, {"__MAX__", strconv.FormatInt(mb, 10)}, {"__COLLS__", opts.String()},
		{"__CFG__", cfg}} {
		html = strings.ReplaceAll(html, kv[0], kv[1])
	}
	nwHTML(w, pyCSP, html)
}
