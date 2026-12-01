package web

// System → Data sets: the third-party data sets the app can download and import (internal/datasets), per
// research area, each with who publishes it, its licence or terms, size and time, whether it needs a key, what is
// already imported, its last run, and buttons: Download & import / Update, GEIPAN's upload, and "Keep up to
// date" where the importer can run unattended. Runs are ordinary cli jobs (System → Jobs).
//
// POST /system/datasets do=run id=<data set>: queue it (one at a time per data set); do=upload id=geipan
// (multipart, file=the CSV): save the file and queue its import; do=auto id=<data set> on=0|1: its automatic
// update.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"dixie/internal/analyses"
	"dixie/internal/datasets"
)

func (s *Server) registerDatasets() {
	s.Handle("/system/datasets", http.HandlerFunc(s.datasetsPage))
}

// dsRunStatus is the last run in one line, in plain words.
func dsRunStatus(t string, r *datasets.Run) string {
	if r == nil {
		return `<span class="note">Never run here.</span>`
	}
	link := anJobLink(t, r.ID)
	switch r.Status {
	case "queued":
		return `<span class="pill dot muted">waiting</span> ` + link + ` <span class="note">starts when the jobs before it are done</span>`
	case "running":
		p := ""
		if r.Progress != "" {
			p = ` <span class="note">` + H(clipText(r.Progress, 200)) + `</span>`
		}
		return `<span class="pill dot info">running</span> ` + link + p
	case "failed", "cancelled":
		why := r.Error
		if why == "" {
			why = "no reason recorded"
		}
		verb := "failed"
		if r.Status == "cancelled" {
			verb = "stopped"
		}
		return `<span class="pill dot bad">` + verb + `</span> ` + link + ` ` + anAgo(r.Created) +
			` <span class="note">` + H(clipText(why, 240)) + ` Nothing already imported was lost; try Update again, or see the job's log.</span>`
	}
	when := r.Created
	if r.Finished != nil {
		when = *r.Finished
	}
	out := `<span class="pill dot ok">done</span> ` + anAgo(when) + ` by ` + H(r.By) + ` (` + link + `)`
	if r.Summary != "" {
		out += ` <span class="note">` + H(clipText(r.Summary, 240)) + `</span>`
	}
	return out
}

func dsField(label, value string) string {
	if value == "" {
		return ""
	}
	return `<div><dt>` + H(label) + `</dt><dd>` + value + `</dd></div>`
}

func dsLink(href, text string) string {
	if href == "" {
		return H(text)
	}
	return `<a href="` + H(href) + `" rel="noopener noreferrer" target="_blank">` + H(text) + `</a>`
}

// dsHave is what is already imported (or downloaded), in words.
func (s *Server) dsHave(ctx context.Context, d *datasets.Dataset) string {
	if len(d.Files) > 0 {
		var parts []string
		for _, f := range d.FileStates() {
			if f.Saved.IsZero() {
				parts = append(parts, H(f.Name)+": not downloaded yet")
			} else {
				parts = append(parts, fmt.Sprintf("%s: %.1f MB, saved %s", H(f.Name), float64(f.Size)/1e6, H(anAgo(f.Saved))))
			}
		}
		return strings.Join(parts, "; ")
	}
	n, x := d.Count(ctx, s.Pool)
	if n < 0 {
		return ""
	}
	out := N(n) + " " + H(d.RowsUnit)
	if n == 0 {
		out = "nothing yet"
	}
	if x > 0 {
		out += " · " + N(x) + " " + H(d.ExtraUnit)
	}
	return out
}

func (s *Server) dsButtons(ctx context.Context, t string, d *datasets.Dataset, last *datasets.Run, auto bool) string {
	if d.Link != "" {
		return `<a class="btn ghost" href="` + H(Q(t, strings.SplitN(d.Link, "?", 2)[0], dsLinkQuery(d.Link)...)) + `">` + H(d.LinkLabel) + `</a>`
	}
	if !d.Runnable() {
		return ""
	}
	form := func(extra, inner string) string {
		return `<form class="inline" method="post" action="` + H(Q(t, "/system/datasets")) + `"` + extra + `><input type="hidden" name="t" value="` +
			H(t) + `"><input type="hidden" name="id" value="` + H(d.ID) + `">` + inner + `</form>`
	}
	var b strings.Builder
	switch {
	case last.Active():
		b.WriteString(`<button class="btn" disabled title="This data set is being imported; see System → Jobs">Running…</button>`)
	case d.Upload != "":
		b.WriteString(form(` enctype="multipart/form-data"`, `<input type="hidden" name="do" value="upload">`+
			`<label class="note">The CSV you downloaded <input type="file" name="file" accept=".csv,text/csv" required></label> `+
			`<button class="btn" type="submit" title="Import the CSV file you chose">Import</button>`))
	default:
		label := "Download & import"
		if len(d.Files) > 0 {
			label = "Download"
		}
		if n, _ := d.Count(ctx, s.Pool); n > 0 || (len(d.Files) > 0 && last != nil) {
			label = "Update"
		}
		b.WriteString(form("", `<input type="hidden" name="do" value="run"><button class="btn" type="submit" title="`+map[bool]string{true: "Download the latest files in the background", false: "Download this data set and import it in the background"}[len(d.Files) > 0]+`">`+H(label)+`</button>`))
	}
	if d.Every > 0 {
		b.WriteString(` ` + form("", `<input type="hidden" name="do" value="auto"><input type="hidden" name="on" value="`+
			map[bool]string{true: "0", false: "1"}[auto]+`"><span class="note">Keep up to date (`+H(datasets.EveryText(d.Every))+`):</span> `+
			`<button class="pill dot `+map[bool]string{true: "ok", false: "muted"}[auto]+`" style="cursor:pointer" title="Switch automatic updates on or off">`+
			map[bool]string{true: "on", false: "off"}[auto]+`</button>`))
	}
	return b.String()
}

// dsLinkQuery is a link's query as Q's key/value pairs ("/setup?step=starter" -> step, starter).
func dsLinkQuery(link string) []string {
	_, q, ok := strings.Cut(link, "?")
	if !ok {
		return nil
	}
	var kv []string
	for _, p := range strings.Split(q, "&") {
		k, v, _ := strings.Cut(p, "=")
		kv = append(kv, k, v)
	}
	return kv
}

func (s *Server) datasetsPage(w http.ResponseWriter, r *http.Request) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	if r.Method == http.MethodPost {
		s.datasetsPost(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	list := datasets.For(s.Profile.Features, s.Profile.Name)
	auto := datasets.AutoOn(ctx, s.Pool)
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head("Data sets", "Third-party data the app can download and import for this "+
		"research area: who publishes it, its licence, what you already have, and a button to fetch it. Imports run in the "+
		"background (System → Jobs). “Keep up to date” checks again on its own, at night from "+
		strconv.Itoa(analyses.NightlyHour)+":00, never while other imports run.", "") + flashHTML(r))
	if s.getSetting(ctx, "analyses_nightly_schedule", "on") == "off" && len(auto) > 0 {
		b.WriteString(`<div class="flash err" role="status">The “Nightly analyses” schedule is off in <a href="` + H(Q(t, "/system/jobs")) +
			`">System → Jobs</a>, so the data sets set to keep up to date are not checked. Switch it on there.</div>`)
	}
	if len(list) == 0 {
		b.WriteString(`<section class="card"><p>No third-party data sets are offered for this research area yet. Add texts with ` +
			`<a href="` + H(Q(t, "/add")) + `">Add documents</a> (files, web pages, “Books from the web”), or follow sources in ` +
			`<a href="` + H(Q(t, "/news")) + `">News</a>.</p></section></main>`)
		s.Page(w, r, "Data sets", "Data sets", "datasets", sysCSS+dsCSS, b.String())
		return
	}
	for _, g := range datasets.Groups {
		var sec strings.Builder
		for _, d := range list {
			if d.Group != g {
				continue
			}
			last := d.Last(ctx, s.Pool)
			key := "none"
			if d.Key != "" {
				key = H(d.Key)
			}
			lic := H(d.Licence)
			if d.LicenceURL != "" {
				lic += ` ` + dsLink(d.LicenceURL, "terms")
			}
			fmt.Fprintf(&sec, `<div class="ds" data-dataset="%s"><h3>%s</h3><p class="k">%s</p><dl class="dsmeta">`, H(d.ID), H(d.Title), H(d.What))
			sec.WriteString(dsField("Published by", dsLink(d.PublisherURL, d.Publisher)) + dsField("Licence / terms", lic) +
				dsField("Fetched from", dsLink(d.SourceURL, strings.TrimPrefix(strings.TrimPrefix(d.SourceURL, "https://"), "www."))) +
				dsField("Size", H(d.Size)) + dsField("Takes", H(d.Takes)) + dsField("Key needed", key) +
				dsField("Source changes", H(d.Upstream)))
			if have := s.dsHave(ctx, d); have != "" {
				sec.WriteString(dsField("You have", have))
			}
			if d.Runnable() {
				sec.WriteString(dsField("Last run", dsRunStatus(t, last)))
				if done := d.LastDone(ctx, s.Pool); done != nil && done.SourceUpdated != "" {
					sec.WriteString(dsField("Source last changed", H(done.SourceUpdated)+` <span class="note">(as of the last good run)</span>`))
				}
			}
			if d.Next != "" {
				sec.WriteString(dsField("Afterwards", H(d.Next)))
			}
			sec.WriteString(`</dl><div class="dsact">` + s.dsButtons(ctx, t, d, last, auto[d.ID]) + `</div></div>`)
		}
		if sec.Len() > 0 {
			b.WriteString(`<section class="card"><h2>` + H(g) + `</h2>` + sec.String() + `</section>`)
		}
	}
	b.WriteString(`<p class="note">Considered and left out, with the reasons: see the guide's page on data sets. ` +
		`To follow a source not listed here, use the Source builder in <a href="` + H(Q(t, "/news")) + `">News → Sources</a>.</p></main>`)
	s.Page(w, r, "Data sets", "Data sets", "datasets", sysCSS+dsCSS, b.String())
}

func (s *Server) datasetsPost(w http.ResponseWriter, r *http.Request) {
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
	ctx, f := r.Context(), r.PostForm
	back := "/system/datasets"
	d := datasets.Get(f.Get("id"))
	if d == nil || !d.On(s.Profile.Features, s.Profile.Name) {
		redirect(w, r, back, "!no such data set in this research area")
		return
	}
	queued := func(argv []string) {
		id, fresh, err := d.Queue(ctx, s.Pool, argv, "web")
		switch {
		case err != nil:
			redirect(w, r, back, "!"+d.Title+" could not be queued: "+err.Error())
		case !fresh:
			redirect(w, r, back, fmt.Sprintf("%s is already waiting or running (job %d)", d.Title, id))
		default:
			redirect(w, r, back, fmt.Sprintf("%s queued (job %d); it runs in the background, and its progress shows here and in System → Jobs", d.Title, id))
		}
	}
	switch f.Get("do") {
	case "run":
		if len(d.Argv) == 0 {
			redirect(w, r, back, "!"+d.Title+" is not downloaded from here")
			return
		}
		queued(nil)
	case "upload":
		if d.Upload != "geipan" {
			redirect(w, r, back, "!"+d.Title+" takes no upload")
			return
		}
		argv, bad := s.addSourceArgv(r, "geipan")
		if bad != "" {
			redirect(w, r, back, "!"+bad)
			return
		}
		queued(argv)
	case "auto":
		on := f.Get("on") == "1"
		if err := datasets.SetAuto(ctx, s.Pool, d.ID, on); err != nil {
			redirect(w, r, back, "!"+err.Error())
			return
		}
		if on {
			redirect(w, r, back, d.Title+" will be checked "+datasets.EveryText(d.Every)+", at night, and updated when the source has changed")
		} else {
			redirect(w, r, back, d.Title+" is no longer updated on its own")
		}
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
	}
}

const dsCSS = `
.ds{border-top:1px solid var(--line,#ddd);padding:12px 0}
.ds:first-of-type{border-top:0}
.ds h3{margin:0 0 4px}
.dsmeta{display:grid;grid-template-columns:repeat(auto-fill,minmax(260px,1fr));gap:6px 18px;margin:8px 0}
.dsmeta div{min-width:0}
.dsmeta dt{font-size:12px;opacity:.7}
.dsmeta dd{margin:0;overflow-wrap:anywhere}
.dsact{display:flex;flex-wrap:wrap;gap:8px;align-items:center}
`
