package web

// Case dossiers (dixie/web_dossier.py): GET /dossier (the index of dossiers made) and /dossier/view/<slug> (one
// dossier, its Markdown rendered as dixie.dossier.markdown_to_html does, with the token added to its links).
// Dossiers are files in <workspace>/dossiers (Server.Profile.Workspace). The writes (resolve, build) and
// /dossier/status are in pages_dossier_write.go.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"dixie/internal/dossierchat"
	"dixie/webassets"
)

// pySplitlines is str.splitlines() on text read in universal-newline mode.
func pySplitlines(s string) []string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	var out []string
	start := 0
	for i, r := range s {
		switch r {
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', ' ', ' ':
			out = append(out, s[start:i])
			start = i + len(string(r))
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// pyWS is Python's \s inside a character class.
const pyWS = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

var (
	reMdAnchor = regexp.MustCompile(`&lt;a id=&quot;(r\d+)&quot;&gt;&lt;/a&gt;|&lt;a id="(r\d+)"&gt;&lt;/a&gt;`)
	reMdURL    = regexp.MustCompile(`&lt;(https?://[^&` + pyWS + `]+)&gt;`)
	reMdCite   = regexp.MustCompile(`\[\[(\d+)\]\]\((#r\d+)\)`)
	reMdLink   = regexp.MustCompile(`\[([^\]]+)\]\(((?:/|#|https?://)[^)` + pyWS + `]*)\)`)
	reMdDel    = regexp.MustCompile(`~~(.+?)~~`)
	reMdBold   = regexp.MustCompile(`\*\*(.+?)\*\*`)
	reMdRule   = regexp.MustCompile(`^:?-+:?$`)
	reMdHead   = regexp.MustCompile(`^(#{1,3}) (.*)`)
	reMdHref   = regexp.MustCompile(`href="(/(?:doc|atlas|graph|dossier)[^"#]*)"`)
	reSlug     = regexp.MustCompile(`^[a-z0-9-]{1,80}$`)
)

func pyIsWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// mdItalic is re.sub(r"(?<![\w*])_(.+?)_(?![\w*])", r"<i>\1</i>", s).
func mdItalic(s string) string {
	rs := []rune(s)
	var b strings.Builder
	i := 0
	for i < len(rs) {
		if rs[i] == '_' && (i == 0 || !(pyIsWord(rs[i-1]) || rs[i-1] == '*')) {
			end := -1
			for j := i + 2; j < len(rs); j++ {
				if rs[j-1] == '\n' {
					break
				}
				if rs[j] == '_' && (j+1 == len(rs) || !(pyIsWord(rs[j+1]) || rs[j+1] == '*')) {
					end = j
					break
				}
			}
			if end > 0 && rs[i+1] != '\n' {
				b.WriteString("<i>" + string(rs[i+1:end]) + "</i>")
				i = end + 1
				continue
			}
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String()
}

// mdInline is dixie.dossier._inline.
func mdInline(s string) string {
	s = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
	s = reMdAnchor.ReplaceAllStringFunc(s, func(m string) string {
		g := reMdAnchor.FindStringSubmatch(m)
		id := g[1]
		if id == "" {
			id = g[2]
		}
		return `<a id="` + id + `"></a>`
	})
	s = reMdURL.ReplaceAllString(s, `<a href="$1" rel="noreferrer">$1</a>`)
	s = reMdCite.ReplaceAllString(s, `<a class="cite" href="$2">[$1]</a>`)
	s = reMdLink.ReplaceAllStringFunc(s, func(m string) string {
		g := reMdLink.FindStringSubmatch(m)
		return `<a href="` + strings.ReplaceAll(g[2], `"`, "%22") + `">` + g[1] + `</a>`
	})
	s = reMdDel.ReplaceAllString(s, "<del>$1</del>")
	s = reMdBold.ReplaceAllString(s, "<b>$1</b>")
	return mdItalic(s)
}

// mdCells is [c.strip().replace("\\|", "|") for c in re.split(r"(?<!\\)\|", line.strip())[1:-1]].
func mdCells(line string) []string {
	line = strings.TrimSpace(line)
	var parts []string
	start := 0
	for i := 0; i < len(line); i++ {
		if line[i] == '|' && (i == 0 || line[i-1] != '\\') {
			parts = append(parts, line[start:i])
			start = i + 1
		}
	}
	parts = append(parts, line[start:])
	if len(parts) < 2 {
		return nil
	}
	parts = parts[1 : len(parts)-1]
	for i, c := range parts {
		parts[i] = strings.ReplaceAll(strings.TrimSpace(c), `\|`, "|")
	}
	return parts
}

// markdownToHTML is dixie.dossier.markdown_to_html.
func markdownToHTML(md string) string {
	var out []string
	var table [][]string
	inList := false
	for _, line := range append(pySplitlines(md), "") {
		if strings.HasPrefix(line, "|") {
			cells := mdCells(line)
			if table == nil {
				table = [][]string{cells}
			} else {
				rule := true
				for _, c := range cells {
					rule = rule && reMdRule.MatchString(c)
				}
				if !rule {
					table = append(table, cells)
				}
			}
			continue
		}
		if table != nil {
			var b strings.Builder
			b.WriteString("<table><thead><tr>")
			for _, c := range table[0] {
				b.WriteString("<th>" + mdInline(c) + "</th>")
			}
			b.WriteString("</tr></thead><tbody>")
			for _, row := range table[1:] {
				b.WriteString("<tr>")
				for _, c := range row {
					b.WriteString("<td>" + mdInline(c) + "</td>")
				}
				b.WriteString("</tr>")
			}
			out = append(out, b.String()+"</tbody></table>")
			table = nil
		}
		if strings.HasPrefix(line, "- ") {
			if !inList {
				out = append(out, "<ul>")
				inList = true
			}
			out = append(out, "<li>"+mdInline(line[2:])+"</li>")
			continue
		}
		if inList {
			out = append(out, "</ul>")
			inList = false
		}
		if m := reMdHead.FindStringSubmatch(line); m != nil {
			n := len(m[1])
			out = append(out, fmt.Sprintf("<h%d>%s</h%d>", n, mdInline(m[2]), n))
		} else if strings.TrimSpace(line) != "" {
			out = append(out, "<p>"+mdInline(line)+"</p>")
		}
	}
	return strings.Join(out, "\n")
}

// withToken is web_dossier.with_token: ?t= added to the dossier's own links.
func withToken(html, token string) string {
	return reMdHref.ReplaceAllStringFunc(html, func(m string) string {
		u := reMdHref.FindStringSubmatch(m)[1]
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&amp;"
		}
		return `href="` + u + sep + "t=" + url.PathEscape(token) + `"`
	})
}

type dossierMeta struct {
	slug  string
	m     *anObj
	mtime int64
}

// listDossiers is dixie.dossier.list_dossiers: the .json files, newest first.
func listDossiers(ws string) []dossierMeta {
	files, _ := filepath.Glob(filepath.Join(ws, "dossiers", "*.json"))
	var out []dossierMeta
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		m := anJobj(anJparse(b))
		if m == nil {
			continue
		}
		out = append(out, dossierMeta{strings.TrimSuffix(filepath.Base(f), ".json"), m, st.ModTime().UnixNano()})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].mtime > out[j].mtime })
	return out
}

func dsGet(d dossierMeta, k string, def any) any {
	if k == "slug" && !d.m.Has("slug") {
		return d.slug
	}
	if !d.m.Has(k) {
		return def
	}
	return d.m.Get(k)
}

// dsNum is `v if isinstance(v, int) else 0`.
func dsNum(v any) int64 {
	switch x := v.(type) {
	case bool:
		if x {
			return 1
		}
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
	}
	return 0
}

func (s *Server) dossierIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		stNoMethod(w)
		return
	}
	t := r.URL.Query().Get("t")
	made := listDossiers(s.Profile.Workspace)
	check := func(d dossierMeta) string {
		c := anJobj(dsGet(d, "check", nil))
		ver, part := "muted", "muted"
		if anJtruthy(c.Get("verified")) {
			ver = "ok"
		}
		if anJtruthy(c.Get("partial")) {
			part = "warn"
		}
		drop := "muted"
		if anJtruthy(dsGet(d, "dropped", nil)) {
			drop = "bad"
		}
		or0 := func(o *anObj, k string) string {
			if !o.Has(k) {
				return "0"
			}
			return anPyStr(o.Get(k))
		}
		dropped := "0"
		if d.m.Has("dropped") {
			dropped = anPyStr(d.m.Get("dropped"))
		}
		return `<span class="pill dot ` + ver + `" title="summary sentences supported by ` +
			`the cited reports">` + or0(c, "verified") + ` verified</span> ` +
			`<span class="pill ` + part + `" title="supported in part">` + or0(c, "partial") + ` partly</span> <span class="pill ` + drop + `" ` +
			`title="sentences left out because the reports did not support them">` + dropped + ` left ` +
			`out</span>`
	}
	counts, err := dossierchat.Counts(r.Context(), s.Pool)
	if err != nil {
		anServerErr(w, err)
		return
	}
	icounts, err := dossierchat.ItemCounts(r.Context(), s.Pool)
	if err != nil {
		anServerErr(w, err)
		return
	}
	var rows strings.Builder
	var nReports, nVerified, nDropped int64
	for _, d := range made {
		slug := anPyStr(dsGet(d, "slug", d.slug))
		reports := ""
		if d.m.Has("reports") {
			reports = anPyStr(d.m.Get("reports"))
		}
		cks := check(d)
		if anJtruthy(d.m.Get("chat_only")) {
			reports, cks = `<span class="k">—</span>`, `<span class="pill muted" title="started from the chat or by hand; no generated case part">no case part</span>`
		}
		if n := icounts[d.slug]; n > 0 {
			cks += fmt.Sprintf(` <a class="pill ok" href="/dossier/view/%s?t=%s#items" title="notes, sightings, news, passages and links added">%d added</a>`,
				clH(d.slug), clH(t), n)
		}
		if n := counts[d.slug]; n > 0 {
			cks += fmt.Sprintf(` <a class="pill info" href="/dossier/view/%s?t=%s#chats" title="answers filed from the chat">%d from chats</a>`,
				clH(d.slug), clH(t), n)
		}
		fmt.Fprintf(&rows, `<tr><td><a class="inc" href="/dossier/view/%s?t=%s">%s</a></td><td class="n">%s</td><td class="k">%s</td><td class="cks">%s</td></tr>`,
			clH(slug), clH(t), clH(dsGet(d, "label", slug)), reports, clH(dsGet(d, "made", "")), cks)
		nReports += dsNum(d.m.Get("reports"))
		nVerified += dsNum(anJobj(d.m.Get("check")).Get("verified"))
		nDropped += dsNum(d.m.Get("dropped"))
	}
	rowsHTML := rows.String()
	if rowsHTML == "" {
		rowsHTML = `<tr><td colspan="4" class="k">None yet: find an incident above and build its dossier.</td></tr>`
	}
	var stats strings.Builder
	for _, st := range []struct {
		lab string
		v   int64
		sub string
		g   string
	}{{"Dossiers", int64(len(made)), "one per incident", ""}, {"Reports cited", nReports, "across all dossiers", "g3"},
		{"Sentences verified", nVerified, "supported by their reports", "g2"}, {"Left out", nDropped, "unsupported, not shown", "g1"}} {
		fmt.Fprintf(&stats, `<div class="stat %s"><span class="lab">%s</span><span class="val">%s</span><span class="sub">%s</span></div>`,
			st.g, st.lab, N(st.v), st.sub)
	}
	cfg, _ := json.Marshal(t)
	page := webassets.Get("dossier.html")
	for _, kv := range [][2]string{{"__STYLE__", webassets.Get("style.css")}, {"__TITLE__", clH(s.Title)}, {"__T__", clH(t)},
		{"__TOPBAR__", webassets.Get("topbar.html") + s.Nav(t, "Dossiers", "dossier", "")}, {"__ROWS__", rowsHTML},
		{"__STATS__", stats.String()}, {"__CFG__", strings.ReplaceAll(`{"token": `+string(cfg)+`}`, "<", `<`)},
		{"__Q__", clH(r.URL.Query().Get("q"))}} {
		page = strings.ReplaceAll(page, kv[0], kv[1])
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)))
}

func dossierMissing(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	w.Write([]byte(`{"error":"no such dossier"}`))
}

func (s *Server) dossierView(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimPrefix(r.URL.Path, "/dossier/view/")
	if slug == "" || strings.Contains(slug, "/") {
		stNotFound(w)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		stNoMethod(w)
		return
	}
	if !reSlug.MatchString(slug) {
		dossierMissing(w)
		return
	}
	path := filepath.Join(s.Profile.Workspace, "dossiers", slug+".md")
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		dossierMissing(w)
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		dossierMissing(w)
		return
	}
	if r.URL.Query().Get("md") != "" {
		anPlain(w, http.StatusOK, strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\r", "\n"))
		return
	}
	t := r.URL.Query().Get("t")
	inner := withToken(markdownToHTML(dossierchat.Base(string(b))), t)
	chats, _, err := s.dossierChatsHTML(r.Context(), slug, t)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if chats != "" {
		chats += dcViewScript
	}
	items, err := s.dossierItemsHTML(r.Context(), slug, t)
	if err != nil {
		anServerErr(w, err)
		return
	}
	acts := `<div class="acts"><a class="btn ghost" href="/dossier?t=` + clH(t) + `" title="Back to the list of dossiers">All dossiers</a>` +
		`<a class="btn ghost" href="/dossier/view/` + clH(slug) + `?t=` + clH(t) + `&amp;md=1" title="Get this dossier as plain Markdown text">Markdown</a>` +
		`<a class="btn ghost" href="/notes?dossier=` + clH(slug) + `&amp;t=` + clH(t) + `" title="See this dossier's notes and highlights on the Notes page">Notes</a>` +
		`<span class="grow"></span><div class="addmenu"><button type="button" class="btn" id="dxi-add" aria-haspopup="menu" ` +
		`aria-expanded="false" aria-controls="dxi-menu" title="Add a note, a sighting, a link or a file to this dossier">Add ▾</button><div class="menu" id="dxi-menu" role="menu" hidden>` +
		`<button type="button" role="menuitem" data-add="note" title="Write a note in this dossier"><b>Note</b><small>free text, with #tags</small></button>` +
		`<button type="button" role="menuitem" data-add="sighting" title="Record a sighting yourself; it also appears in the Atlas"><b>Sighting by hand</b><small>date, place, what was seen, source</small></button>` +
		`<button type="button" role="menuitem" data-add="link" title="Add a web address, or upload a file to the library and attach it"><b>Link or file</b><small>an address, or a file into the library</small></button>` +
		`</div></div></div>`
	page := "<title>Dossier · " + clH(s.Title) + "</title><style>" + webassets.Get("style.css") + webassets.Get("dossier_view.css") + "</style>" +
		webassets.Get("topbar.html") + s.Nav(t, "Dossiers", "dossier", "") + "<main>" + acts + `<article class="card">` + inner + "</article>" +
		items + chats + "</main>"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", page, 1)))
}

func (s *Server) registerDossier() {
	s.Handle("/dossier", http.HandlerFunc(s.dossierIndex))
	s.Handle("/dossier/view/", http.HandlerFunc(s.dossierView))
	s.registerDossierWrite()
	s.registerDossierChats()
	s.registerDossierItems()
}
