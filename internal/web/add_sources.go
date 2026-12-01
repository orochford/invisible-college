package web

// "Other sources" on the Add page: the imports that are a command rather than a file drop. Each form queues the
// existing command as a cli job (System → Jobs) with its main options:
//   - GEIPAN's case file (a CSV downloaded in a browser, uploaded here): `catalog geipan <file>` (sky module)
//   - the NUFORC catalogue (downloaded from GitHub): `catalog nuforc` (sky module)
//   - the Project Blue Book index (the Internet Archive's listings): `catalog bluebook` (sky module)
//   - Blue Book verdicts read from the record cards by the vision model: `catalog bluebook --verdicts --limit N`
//   - web books (a site's book index or one book's URL): `books <url> --collection C`
//   - deep research (a question; the model searches the library and the web): `research --depth D <question>`
// POST /add/source do=<one of those> (multipart for GEIPAN's file), with the usual guard.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"dixie/internal/analyses"
	"dixie/internal/modelcheck"
	"dixie/internal/profile"
)

type addSource struct {
	Do, Title, What, Module, Model string
}

var addSources = []addSource{
	{"geipan", "GEIPAN case file (France)", "Download “All cases” as CSV from cnes-geipan.fr/fr/recherche/cas in your browser (the site does not allow automated downloads), then upload it here: one document and one report per case, GEIPAN's A/B/C/D class kept.", profile.Sky, ""},
	{"nuforc", "NUFORC catalogue", "The National UFO Reporting Center's public reports (the TidyTuesday 2023 files from GitHub, about 140 MB): one report per case.", profile.Sky, ""},
	{"bluebook", "Project Blue Book index", "The index of the Air Force's Blue Book case files at the Internet Archive: one document per year, one report per case.", profile.Sky, ""},
	{"verdicts", "Blue Book verdicts", "Reads the Air Force's verdict of each Blue Book case from its record card (import the index first).", profile.Sky, "vision"},
	{"books", "Books from the web", "A site's book index or one book's page (Project Gutenberg, the Internet Archive, sacred-texts…): each book as a document with its chapters.", profile.Core, ""},
	{"research", "Deep research", "Ask a question: the model searches the library and the web, imports what it finds and writes a cited report.", profile.Core, "small"},
}

func (s *Server) addSourceOn(src addSource) bool { return s.Profile.Features.Has(src.Module) }

// addSourcesHTML is the Add page's "Other sources" card.
func (s *Server) addSourcesHTML(ctx context.Context, t, flash string) string {
	var b strings.Builder
	b.WriteString(`<section class="card addsrc" id="sources"><h2 style="margin-top:0">Other sources</h2><p class="k">Catalogues, web books and research run as background jobs (System → Jobs); what they bring in shows in the library.</p>`)
	if flash != "" {
		cls := "flash"
		if strings.HasPrefix(flash, "!") {
			cls, flash = "flash err", flash[1:]
		}
		b.WriteString(`<div class="` + cls + `" role="status">` + H(flash) + `</div>`)
	}
	for _, src := range addSources {
		if !s.addSourceOn(src) {
			continue
		}
		enc := ""
		if src.Do == "geipan" {
			enc = ` enctype="multipart/form-data"`
		}
		fmt.Fprintf(&b, `<details data-source="%s"><summary title="Show or hide the form for this source"><b>%s</b></summary><p class="k">%s</p>`, H(src.Do), H(src.Title), H(src.What))
		if src.Model != "" {
			label, problem := modelcheck.State(ctx, s.Pool, src.Model, "")
			if problem != "" {
				b.WriteString(`<p class="k">Needs a model that can run (` + H(label) + `: ` + H(problem) + `). <a href="` + H(Q(t, "/system/models")) + `">System → Models</a></p></details>`)
				continue
			}
			b.WriteString(`<p class="k">Uses the configured model (` + H(label) + `).</p>`)
		}
		fmt.Fprintf(&b, `<form method="post" action="%s"%s class="filters"><input type="hidden" name="t" value="%s"><input type="hidden" name="do" value="%s">`,
			H(Q(t, "/add/source")), enc, H(t), H(src.Do))
		switch src.Do {
		case "geipan":
			b.WriteString(`<label>CSV file <input type="file" name="file" accept=".csv,text/csv" required></label>`)
		case "verdicts":
			b.WriteString(`<label>Cases per run <input name="limit" inputmode="numeric" value="200" size="6"></label>`)
		case "books":
			b.WriteString(`<label>URL <input name="url" type="url" required placeholder="https://www.gutenberg.org/ebooks/…" size="40"></label>` +
				`<label>Collection <input name="collection" placeholder="e.g. Web books"></label>`)
		case "research":
			b.WriteString(`<label style="flex:1 1 100%">Question <textarea name="question" required rows="2" placeholder="What did the 1952 Washington flap involve?"></textarea></label>` +
				`<label>Depth <select name="depth" title="How far the research goes: deeper runs read more sources and take longer"><option value="quick">quick</option><option value="standard" selected>standard</option><option value="deep">deep</option></select></label>` +
				`<label class="check" title="Research only the documents in your library, without searching the web"><input type="checkbox" name="library_only" value="1"> library only (no web search)</label>`)
		}
		b.WriteString(`<button class="btn" type="submit" title="Start this as a background job; follow it in System → Jobs">Start</button></form></details>`)
	}
	b.WriteString(`</section>`)
	return b.String()
}

// addSourceArgv is the command line of a source form ("" message = ok; else what is wrong).
func (s *Server) addSourceArgv(r *http.Request, do string) ([]string, string) {
	f := r.PostForm
	switch do {
	case "geipan":
		file, hdr, err := r.FormFile("file")
		if err != nil {
			return nil, "choose GEIPAN's CSV file"
		}
		defer file.Close()
		if s.Profile.Workspace == "" {
			return nil, "this research area has no workspace folder"
		}
		dir := filepath.Join(s.Profile.Workspace, "catalogs", "geipan")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err.Error()
		}
		name := "geipan-" + time.Now().Format("20060102-150405") + ".csv"
		if ext := strings.ToLower(filepath.Ext(hdr.Filename)); ext != ".csv" && ext != "" {
			return nil, "GEIPAN's file is a .csv"
		}
		out, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			return nil, err.Error()
		}
		_, err = io.Copy(out, io.LimitReader(file, addMaxMB()*1024*1024))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err.Error()
		}
		return []string{"catalog", "geipan", filepath.Join(dir, name)}, ""
	case "nuforc":
		return []string{"catalog", "nuforc"}, ""
	case "bluebook":
		return []string{"catalog", "bluebook"}, ""
	case "verdicts":
		n, err := strconv.Atoi(strings.TrimSpace(f.Get("limit")))
		if err != nil || n < 1 || n > 100000 {
			return nil, "cases per run: a number from 1"
		}
		return []string{"catalog", "bluebook", "--verdicts", "--limit", strconv.Itoa(n)}, ""
	case "books":
		u := strings.TrimSpace(f.Get("url"))
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return nil, "give the book's or the index's web address (http… or https…)"
		}
		argv := []string{"books", u}
		if c := strings.TrimSpace(f.Get("collection")); c != "" {
			argv = append(argv, "--collection", c)
		}
		return argv, ""
	case "research":
		words := strings.Fields(f.Get("question"))
		if len(words) == 0 {
			return nil, "ask a question"
		}
		depth := f.Get("depth")
		if depth != "quick" && depth != "deep" {
			depth = "standard"
		}
		argv := []string{"research", "--depth", depth}
		if f.Get("library_only") == "1" {
			argv = append(argv, "--library-only")
		}
		for _, w := range words {
			if strings.HasPrefix(w, "-") { // a question word is never an option
				w = "‐" + strings.TrimLeft(w, "-")
			}
			argv = append(argv, w)
		}
		return argv, ""
	}
	return nil, "unknown source"
}

func (s *Server) addSource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.notServed(w, r)
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, addMaxMB()*1024*1024+1<<20)
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, "bad form: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if !postGuard(s, w, r) {
		return
	}
	do := r.PostForm.Get("do")
	var src *addSource
	for i := range addSources {
		if addSources[i].Do == do && s.addSourceOn(addSources[i]) {
			src = &addSources[i]
		}
	}
	if src == nil {
		redirect(w, r, "/add", "!no such source in this research area")
		return
	}
	ctx := r.Context()
	if src.Model != "" {
		if _, p := modelcheck.State(ctx, s.Pool, src.Model, ""); p != "" {
			redirect(w, r, "/add", "!"+src.Title+" needs a model that can run: "+p)
			return
		}
	}
	argv, bad := s.addSourceArgv(r, do)
	if bad != "" {
		redirect(w, r, "/add", "!"+bad)
		return
	}
	id, err := analyses.QueueArgv(ctx, s.Pool, argv, "web")
	if err != nil {
		redirect(w, r, "/add", "!"+err.Error())
		return
	}
	redirect(w, r, "/add", fmt.Sprintf("%s queued (job %d); it runs in the background, see System → Jobs", src.Title, id))
}
