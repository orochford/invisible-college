package web

// System → Analyses: the batch jobs the analysis pages are built from (internal/analyses), each with what it
// does, its last run, what is new since, a Run / Rebuild button, its model note and a nightly switch. The pages
// those jobs fill (/families, /flaps, /resemblance, /graph/communities, /retellings, /claims, /disputes, Trends)
// show the same button in their empty state and a Rebuild bar otherwise (anPanel, anRebuildBar). The reader's
// "Build graph" and "Re-extract sightings" and the Add page's catalogue imports queue their commands here too.
//
// POST /system/analyses do=run id=<analysis> [back=<local path>]: queue it (one at a time per analysis);
// do=nightly id=<analysis> on=0|1: its nightly switch. GET /system/analyses/download?job=N: the file a finished
// export wrote (inside <workspace>/exports only).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"dixie/internal/analyses"
	"dixie/internal/modelcheck"
)

func (s *Server) registerAnalyses() {
	s.Handle("/system/analyses", http.HandlerFunc(s.analysesPage))
	s.Handle("/system/analyses/download", http.HandlerFunc(s.analysesDownload))
}

// anBack is the local page to return to after a run is queued ("" or anything else: System → Analyses).
func anBack(v string) string {
	if !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.ContainsAny(v, "\\?#\r\n") {
		return "/system/analyses"
	}
	return v
}

func anAgo(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return t.Local().Format("2 Jan 2006")
}

// anJobLink is a link to the job on System → Jobs.
func anJobLink(t string, id int64) string {
	return `<a href="` + H(Q(t, "/system/jobs", "id", strconv.FormatInt(id, 10))) + `">job ` + strconv.FormatInt(id, 10) + `</a>`
}

// anRunStatus is the last run in one line: running (with its progress), done (its summary) or failed.
func (s *Server) anRunStatus(ctx context.Context, t string, a *analyses.Analysis) string {
	r := a.Last(ctx, s.Pool)
	if r == nil {
		return `<span class="note">Never run.</span>`
	}
	link := anJobLink(t, r.ID)
	switch r.Status {
	case "queued":
		return `<span class="pill dot muted">queued</span> ` + link + ` <span class="note">starts when the jobs before it are done</span>`
	case "running":
		p := ""
		if r.Progress != "" {
			p = ` <span class="note">` + H(clipText(r.Progress, 160)) + `</span>`
		}
		return `<span class="pill dot info">running</span> ` + link + p
	case "failed", "cancelled":
		return `<span class="pill dot bad">` + H(r.Status) + `</span> ` + link + ` ` + anAgo(r.Created) +
			` <span class="note">` + H(clipText(r.Error, 200)) + `</span>`
	}
	when := r.Created
	if r.Finished != nil {
		when = *r.Finished
	}
	out := `<span class="pill dot ok">done</span> ` + anAgo(when) + ` by ` + H(r.By) + ` (` + link + `)`
	if r.Summary != "" {
		out += ` <span class="note">` + H(clipText(r.Summary, 200)) + `</span>`
	}
	if a.Download != "" && s.anDownloadPath(r) != "" {
		out += ` <a class="btn ghost" href="` + H(Q(t, "/system/analyses/download", "job", strconv.FormatInt(r.ID, 10))) + `">Download</a>`
	}
	return out
}

// anModelNote is what the run asks a model for and whether that model can run here.
func (s *Server) anModelNote(ctx context.Context, a *analyses.Analysis) string {
	if a.Model == "" {
		return "No model is called."
	}
	label, problem := modelcheck.State(ctx, s.Pool, a.Model, "")
	note := "Uses the configured model (" + label + ") to " + strings.TrimSuffix(a.ModelUse, ".") + "."
	if problem != "" {
		if a.NoModel != "" {
			note += " No chat model is ready (System → Models). " + a.NoModel
		} else {
			note += " No chat model is ready: choose one in System → Models first."
		}
	}
	return note
}

// anButton is the Run / Rebuild button (a confirm when it replaces results that are there), or why it cannot
// run, or the running job.
func (s *Server) anButton(ctx context.Context, t string, a *analyses.Analysis, back, label string) string {
	return s.anButtonTip(ctx, t, a, back, label, "Run this analysis now in the background")
}

// anButtonTip is anButton with its own tooltip.
func (s *Server) anButtonTip(ctx context.Context, t string, a *analyses.Analysis, back, label, tip string) string {
	if r := a.Last(ctx, s.Pool); r.Active() {
		return `<button class="btn" disabled title="This analysis is running in the background; see System → Jobs">Running…</button>`
	}
	if why := a.Blocked(ctx, s.Pool); why != "" {
		return `<a class="btn ghost" href="` + H(Q(t, "/system/models")) + `">Choose a chat model</a>`
	}
	confirm := ""
	if a.Replaces != "" && a.ResultCount(ctx, s.Pool) > 0 {
		confirm = ` onsubmit="return confirm(` + H(strconv.Quote(a.Replaces+" Go on?")) + `)"`
		if label == "" {
			label = "Rebuild"
		}
	}
	if label == "" {
		label = "Run"
	}
	return `<form class="inline" method="post" action="` + H(Q(t, "/system/analyses")) + `"` + confirm + `>` +
		`<input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="run">` +
		`<input type="hidden" name="id" value="` + H(a.ID) + `"><input type="hidden" name="back" value="` + H(back) + `">` +
		`<button class="btn" type="submit" title="` + H(tip) + `">` + H(label) + `</button></form>`
}

// anCovers is what a first run would work on ("12,345 reports").
func (s *Server) anCovers(ctx context.Context, a *analyses.Analysis) string {
	q, unit := "SELECT count(*) FROM entities", "graph entities"
	if a.ID == "embed-map" {
		q, unit = "SELECT count(*) FROM chunks WHERE embedding IS NOT NULL", "passages"
	}
	for _, m := range a.Modules {
		if m == "sightings" {
			q, unit = "SELECT count(*) FROM sightings WHERE coalesce(review,'') <> 'dropped'", "reports"
		}
	}
	var n int64
	if s.Pool.QueryRow(ctx, q).Scan(&n) != nil {
		return ""
	}
	return N(n) + " " + unit
}

// anPages is what each page says when its analysis has not run: the lead and what the page will show.
var anPages = map[string][2]string{
	"families": {"Not built yet.", "Report families group the reports by what they describe (shape, lights, motion, setting); " +
		"this page then lists the families and their broad kinds, the reports that fit none, and the look-alikes of each report."},
	"flaps":             {"Not built yet.", "The flaps will then be mapped and listed here."},
	"resemblance":       {"Not built yet.", "After the build, this page ranks the unexplained reports that look like explained ones. It also lists the explained reports that do not look like their explanation."},
	"retellings":        {"Not worked out yet.", "After the run, this page lists the incidents with the most repeated accounts."},
	"graph-communities": {"Not built yet.", "Who clusters with whom in the graph, and who brokers between clusters."},
	"claims":            {"Not built yet.", "A claim thread groups the claims that say the same thing in different words. For each thread, this page shows who asserts the claim and who disputes it."},
	"disputes":          {"Not built yet.", "Run it to find two kinds of dispute: claims that the sources disagree about, and incidents that different collections classify differently."},
	"embed-map":         {"The map has not been built yet.", "When it is built, it shows every passage in the library as a point, placed by meaning. Points close together are similar text."},
	"events":            {"Not built yet.", "An incident groups the reports of one event from different documents. Trends counts the incidents and the Atlas maps them."},
}

// anEmpty and anBar are markers the page handlers fill with anMarkers (the HTML builders have no context).
func anEmpty(id string) string { return "<!--an-empty:" + id + "-->" }
func anBar(id string) string   { return "<!--an-bar:" + id + "-->" }

var anMarkerRe = regexp.MustCompile(`<!--an-(empty|bar):([a-z-]+)-->`)

// anMarkers fills the markers: the empty-state panel while the analysis has produced nothing, the Rebuild bar
// once it has; nothing in an area without the analysis's modules.
func (s *Server) anMarkers(ctx context.Context, t, back, body string) string {
	return anMarkerRe.ReplaceAllStringFunc(body, func(m string) string {
		g := anMarkerRe.FindStringSubmatch(m)
		a := analyses.Get(g[2])
		if a == nil || !a.On(s.Profile.Features) {
			return ""
		}
		n := a.ResultCount(ctx, s.Pool)
		if g[1] == "empty" {
			if n > 0 {
				return ""
			}
			return s.anPanel(ctx, t, a.ID, back)
		}
		if n == 0 {
			return ""
		}
		return s.anRebuildBar(ctx, t, a.ID, back)
	})
}

// anPanel is a page's empty state: what the page would show, what building it covers, how long it takes, its
// model, the last run and the button. "" when the analysis is not this area's.
func (s *Server) anPanel(ctx context.Context, t, id, back string) string {
	a := analyses.Get(id)
	if a == nil || !a.On(s.Profile.Features) {
		return ""
	}
	lead, explain := "Not built yet.", ""
	if p, ok := anPages[id]; ok {
		lead, explain = p[0], p[1]
	}
	cov := ""
	if c := s.anCovers(ctx, a); c != "" {
		cov = " Building it now would cover " + c + "."
	}
	return `<div class="card anpanel" data-analysis="` + H(a.ID) + `"><p style="margin-top:0"><b>` + H(lead) + `</b> ` + H(explain) + cov + `</p>` +
		`<p class="k">` + H(a.What) + ` Takes ` + H(a.Takes) + `. ` + H(s.anModelNote(ctx, a)) + `</p>` +
		`<p>` + s.anButton(ctx, t, a, back, "Build now") + ` ` + s.anRunStatus(ctx, t, a) + `</p></div>`
}

// anRebuildBar is a built page's line: the last run, what is new since, and Rebuild (with its confirm).
func (s *Server) anRebuildBar(ctx context.Context, t, id, back string) string {
	a := analyses.Get(id)
	if a == nil || !a.On(s.Profile.Features) {
		return ""
	}
	stale := ""
	if st, _ := a.Stale(ctx, s.Pool); st != "" && st != "never run" {
		stale = ` <span class="pill dot muted">` + H(st) + `</span>`
	}
	status := s.anRunStatus(ctx, t, a)
	if a.Last(ctx, s.Pool) == nil { // built, but not from the app (the command line, or before runs were recorded)
		status = `<span class="note">built outside the app; no run recorded here.</span>`
	}
	return `<div class="anbar k" data-analysis="` + H(a.ID) + `" style="margin:6px 0 12px">Last run: ` + status + stale +
		` ` + s.anButton(ctx, t, a, back, "") + `</div>`
}

func (s *Server) analysesPage(w http.ResponseWriter, r *http.Request) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		f := r.PostForm
		a := analyses.Get(f.Get("id"))
		back := anBack(f.Get("back"))
		if a == nil || !a.On(s.Profile.Features) {
			redirect(w, r, back, "!no such analysis in this research area")
			return
		}
		switch f.Get("do") {
		case "run":
			id, fresh, err := a.Queue(ctx, s.Pool, s.Profile.Workspace, "web")
			switch {
			case errors.Is(err, analyses.ErrBlocked):
				redirect(w, r, back, "!"+a.Title+" needs a chat model: choose one in System → Models")
			case err != nil:
				redirect(w, r, back, "!"+err.Error())
			case !fresh:
				redirect(w, r, back, fmt.Sprintf("%s is already queued or running (job %d)", a.Title, id))
			default:
				redirect(w, r, back, fmt.Sprintf("%s queued (job %d); it runs in the background, see System → Jobs", a.Title, id))
			}
		case "nightly":
			on := f.Get("on") == "1"
			if on && !a.Nightly {
				redirect(w, r, back, "!"+a.Title+" does not run nightly")
				return
			}
			if err := analyses.SetNightly(ctx, s.Pool, a.ID, on); err != nil {
				redirect(w, r, back, "!"+err.Error())
				return
			}
			redirect(w, r, back, a.Title+map[bool]string{true: " runs nightly when stale", false: " no longer runs nightly"}[on])
		default:
			http.Error(w, "unknown action", http.StatusBadRequest)
		}
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	nightly := analyses.NightlyOn(ctx, s.Pool)
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head("Analyses", "The batch jobs behind the analysis pages: what each does, when it last ran, "+
		"what is new since, and a button to run it. They run in the background (System → Jobs); a nightly switch runs a "+
		"stale one after the day's imports, from "+strconv.Itoa(analyses.NightlyHour)+":00.", "") + flashHTML(r))
	b.WriteString(`<div class="tblwrap"><table class="tbl antbl"><thead><tr><th>Analysis</th><th>Last run</th><th>Since</th><th>Nightly</th><th></th></tr></thead><tbody>`)
	for _, a := range analyses.For(s.Profile.Features) {
		stale, _ := a.Stale(ctx, s.Pool)
		page := ""
		if a.Page != "" {
			page = ` · <a href="` + H(Q(t, a.Page)) + `">open the page</a>`
		}
		night := `<span class="note">—</span>`
		if a.Nightly {
			on := nightly[a.ID]
			night = `<form class="inline" method="post" action="` + H(Q(t, "/system/analyses")) + `"><input type="hidden" name="t" value="` + H(t) +
				`"><input type="hidden" name="do" value="nightly"><input type="hidden" name="id" value="` + H(a.ID) +
				`"><input type="hidden" name="on" value="` + map[bool]string{true: "0", false: "1"}[on] + `"><button class="pill dot ` +
				map[bool]string{true: "ok", false: "muted"}[on] + `" style="cursor:pointer" title="Switch the nightly run on or off: it runs only when there is something new">` +
				map[bool]string{true: "on", false: "off"}[on] + `</button></form>`
		}
		fmt.Fprintf(&b, `<tr data-analysis="%s"><td><b>%s</b><div class="note">%s</div><div class="note">Takes %s. %s%s</div><div class="note mono">%s</div></td><td>%s</td><td class="note">%s</td><td>%s</td><td>%s</td></tr>`,
			H(a.ID), H(a.Title), H(a.What), H(a.Takes), H(s.anModelNote(ctx, a)), page, H(strings.Join(a.Argv, " ")),
			s.anRunStatus(ctx, t, a), H(stale), night, s.anButton(ctx, t, a, "/system/analyses", ""))
	}
	b.WriteString(`</tbody></table></div></main>`)
	s.Page(w, r, "Analyses", "Analyses", "analyses", sysCSS, b.String())
}

// anDownloadPath is the file a finished export job wrote, when it is still there inside <workspace>/exports.
func (s *Server) anDownloadPath(r *analyses.Run) string {
	if r == nil || r.Status != "done" || s.Profile.Workspace == "" {
		return ""
	}
	var res struct {
		Result map[string]any `json:"result"`
	}
	json.Unmarshal(r.Result, &res)
	p := ""
	switch {
	case len(r.Argv) > 0 && r.Argv[0] == "export":
		if dir, ok := res.Result["path"].(string); ok {
			p = filepath.Join(dir, "library.sqlite")
		}
	case len(r.Argv) > 2 && r.Argv[0] == "sightings" && r.Argv[1] == "--export":
		p = r.Argv[2]
	}
	if p == "" {
		return ""
	}
	root, err1 := filepath.EvalSymlinks(filepath.Join(s.Profile.Workspace, "exports"))
	real, err2 := filepath.EvalSymlinks(p)
	if err1 != nil || err2 != nil {
		return ""
	}
	if rel, err := filepath.Rel(root, real); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	if st, err := os.Stat(real); err != nil || !st.Mode().IsRegular() {
		return ""
	}
	return real
}

func (s *Server) analysesDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	id, _ := strconv.ParseInt(r.URL.Query().Get("job"), 10, 64)
	var aid string
	s.Pool.QueryRow(r.Context(), "SELECT coalesce(args->>'analysis','') FROM jobs WHERE id=$1 AND kind='cli'", id).Scan(&aid)
	a := analyses.Get(aid)
	if a == nil || a.Download == "" || !a.On(s.Profile.Features) {
		http.NotFound(w, r)
		return
	}
	var run *analyses.Run
	for _, x := range []*analyses.Run{a.Last(r.Context(), s.Pool), a.LastDone(r.Context(), s.Pool)} {
		if x != nil && x.ID == id {
			run = x
		}
	}
	if run == nil {
		run = a.JobRun(r.Context(), s.Pool, id)
	}
	p := s.anDownloadPath(run)
	if p == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+filepath.Base(p)+`"`)
	http.ServeFile(w, r, p)
}
