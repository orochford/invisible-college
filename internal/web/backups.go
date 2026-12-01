package web

// System > Backups: the install's backups (internal/backup), where they are kept, "Back up now", the schedule
// settings, and restore with a confirmation step. The work runs in the server's backup runner (cmd/dixie), set
// as Backups; the page itself never touches the database, so it keeps answering while a restore swaps them.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"dixie/internal/backup"
	"dixie/internal/localmodels"
)

// BackupStatus is the runner's state.
type BackupStatus struct {
	Running  string    `json:"running,omitempty"` // "backup", "daily backup", "restore"; "" when idle
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Result   string    `json:"result,omitempty"`
	Err      string    `json:"error,omitempty"`
	Log      []string  `json:"log,omitempty"`
}

// BackupRunner makes and restores backups for the whole install (set by the server; nil = the page only lists).
type BackupRunner interface {
	Create(withFiles bool) error
	Restore(name string, withConfig, withWorkspace bool) error
	Status() BackupStatus
}

// Backups is the server's runner.
var Backups BackupRunner

// installPage is a page of the whole install rather than of a research area's module: backups cover every
// area, so they are not in profile.Routes and are served (with the token) by whichever area the request picks.
func (s *Server) installPage(path string) http.HandlerFunc {
	switch path {
	case "/system/backups":
		return s.backupsPage
	case "/system/backups/restore":
		return s.backupRestorePage
	case "/system/backups/status":
		return s.backupStatus
	case "/system/areas": // the install's research areas and their modules (areas_admin.go)
		return s.areasPage
	}
	return nil
}

const backupCSS = `
.sys .log { max-height: 220px }
.sys .warn { padding: 9px 12px; border-radius: 8px; border: 1px solid var(--bad); background: color-mix(in srgb, var(--bad) 6%, transparent) }
.sys ul.plain { margin: 6px 0 0; padding-left: 18px; font-size: 14px }
`

func mb(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.2f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%.0f KB", float64(n)/1e3)
}

func (s *Server) backupStatus(w http.ResponseWriter, r *http.Request) {
	var st BackupStatus
	if Backups != nil {
		st = Backups.Status()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(st)
}

func boolPtr(b bool) *bool { return &b }

func (s *Server) backupsPage(w http.ResponseWriter, r *http.Request) {
	t := r.URL.Query().Get("t")
	set := backup.LoadSettings()
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		f := r.PostForm
		switch f.Get("do") {
		case "create":
			if Backups == nil {
				redirect(w, r, "/system/backups", "!backups run in the app's server only")
				return
			}
			if err := Backups.Create(f.Get("with_files") == "1"); err != nil {
				redirect(w, r, "/system/backups", "!"+err.Error())
				return
			}
			redirect(w, r, "/system/backups", "backup started")
		case "settings":
			set.Daily = boolPtr(f.Get("daily") == "1")
			set.BeforeMigrate = boolPtr(f.Get("before_migrate") == "1")
			set.WithFiles = f.Get("with_files") == "1"
			dir := strings.TrimSpace(f.Get("dir"))
			if dir == backup.DefaultDir() {
				dir = ""
			}
			set.Dir = dir
			if err := backup.SaveSettings(set); err != nil {
				redirect(w, r, "/system/backups", "!"+err.Error())
				return
			}
			redirect(w, r, "/system/backups", "backup settings saved")
		case "delete":
			if err := backup.Delete(set.Folder(), f.Get("name")); err != nil {
				redirect(w, r, "/system/backups", "!"+err.Error())
				return
			}
			redirect(w, r, "/system/backups", "deleted "+f.Get("name"))
		default:
			redirect(w, r, "/system/backups", "!unknown action")
		}
		return
	}
	var st BackupStatus
	if Backups != nil {
		st = Backups.Status()
	}
	list, lerr := backup.List(set.Folder())
	form := func(inner string) string {
		return `<form class="inline" method="post" action="` + H(Q(t, "/system/backups")) + `"><input type="hidden" name="t" value="` + H(t) + `">` + inner + `</form>`
	}
	var b strings.Builder
	where := `Kept in <span class="mono">` + H(set.Folder()) + `</span>`
	if free, err := localmodels.FreeBytes(set.Folder()); err == nil {
		where += ` (` + mb(free) + ` free)`
	}
	b.WriteString(`<main class="sys">` + head("Backups", where+". Each backup holds every research area's database, your settings and keys, and the workspace's notes and models; the library's original files only when you ask.", "") + flashHTML(r))

	// what's running, or the last outcome
	if st.Running != "" {
		fmt.Fprintf(&b, `<section class="card"><h2>%s running…</h2><p class="note">Started %s. This page refreshes itself.</p><pre class="log">%s</pre></section>`,
			H(strings.ToUpper(st.Running[:1])+st.Running[1:]), st.Started.Format("15:04:05"), H(strings.Join(st.Log, "\n")))
		b.WriteString(`<script>setTimeout(function () { location.reload() }, 3000)</script>`)
	} else if !st.Finished.IsZero() {
		cls, msg := "flash", st.Result
		if st.Err != "" {
			cls, msg = "flash err", st.Err
		}
		fmt.Fprintf(&b, `<div class="%s" role="status">%s <span class="note">(%s)</span></div>`, cls, H(msg), st.Finished.Format("2 Jan 15:04"))
		if len(st.Log) > 0 {
			b.WriteString(`<details><summary class="note" title="Show or hide what the last backup or restore did">log</summary><pre class="log">` + H(strings.Join(st.Log, "\n")) + `</pre></details>`)
		}
	}

	// back up now
	last := "none yet"
	if m, ok := backup.Latest(set.Folder()); ok {
		last = m.Created.Local().Format("Mon 2 Jan 2006, 15:04") + " (" + H(m.Kind) + ")"
		if time.Since(m.Created) > 7*24*time.Hour {
			last += ` <span class="pill dot bad">over a week ago</span>`
		}
	}
	b.WriteString(`<section class="card"><h2>Back up now</h2><p class="note">Last backup: ` + last + `</p>`)
	if Backups == nil {
		b.WriteString(`<p class="note">Backups are made by the app's server; use <span class="mono">dixie backups create</span> here.</p>`)
	} else {
		b.WriteString(`<form method="post" action="` + H(Q(t, "/system/backups")) + `" class="grid" style="margin-top:10px"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="create">` +
			`<label class="check full"><input type="checkbox" name="with_files" value="1"> Include the library's original files (PDFs, images, video: this can be many GB)</label>` +
			`<div class="actions"><button class="btn" title="Make a backup of every research area now"` + map[bool]string{true: " disabled", false: ""}[st.Running != ""] + `>Back up now</button></div></form>`)
	}
	b.WriteString(`</section>`)

	// settings
	d, wk, pre := set.Retention()
	fmt.Fprintf(&b, `<section class="card"><h2>Schedule and folder</h2><form method="post" action="%s" class="grid"><input type="hidden" name="t" value="%s"><input type="hidden" name="do" value="settings">`+
		`<label class="full">Backup folder (an external disk or a cloud-synced folder works too)<input type="text" name="dir" value="%s"></label>`+
		`<label class="check"><input type="checkbox" name="daily" value="1"%s> Back up every day while the app runs</label>`+
		`<label class="check"><input type="checkbox" name="before_migrate" value="1"%s> Back up before an update changes the database</label>`+
		`<label class="check"><input type="checkbox" name="with_files" value="1"%s> Daily backups include the original files</label>`+
		`<p class="note full">Kept: the last %d daily backups, one a week for %d weeks before that, and the ones made before updates and by hand for %d days. The newest is always kept.</p>`+
		`<div class="actions"><button class="btn ghost" title="Save the folder and schedule">Save</button></div></form></section>`,
		H(Q(t, "/system/backups")), H(t), H(set.Folder()), checked(set.DailyOn()), checked(set.BeforeMigrateOn()), checked(set.WithFiles), d, wk, pre)

	// the list
	b.WriteString(`<section class="card"><h2>Backups</h2><div class="tblwrap"><table class="tbl"><thead><tr><th>Made</th><th>Kind</th><th>Research areas</th><th class="num">Size</th><th></th></tr></thead><tbody>`)
	for _, m := range list {
		var areas []string
		for _, a := range m.Areas {
			label := a.Title
			if label == "" {
				label = a.Name
			}
			if a.Documents >= 0 {
				label += fmt.Sprintf(" (%s docs)", N(a.Documents))
			}
			areas = append(areas, H(label))
		}
		files := ""
		for _, ws := range m.Workspaces {
			if ws.WithFiles {
				files = ` <span class="pill">with files</span>`
			}
		}
		restore := `<a class="btn ghost" title="See what this backup holds before you restore it" href="` + H(Q(t, "/system/backups/restore", "name", m.Name)) + `">Restore…</a>`
		del := form(`<input type="hidden" name="do" value="delete"><input type="hidden" name="name" value="` + H(m.Name) + `"><button class="link bad" title="Delete this backup from the folder" onclick="return confirm('Delete this backup?')">delete</button>`)
		fmt.Fprintf(&b, `<tr><td><b>%s</b><div class="note mono">%s</div></td><td>%s%s</td><td class="note">%s</td><td class="num">%s</td><td>%s %s</td></tr>`,
			m.Created.Local().Format("Mon 2 Jan 2006, 15:04"), H(m.Name), H(m.Kind), files, strings.Join(areas, ", "), mb(m.Bytes), restore, del)
	}
	if len(list) == 0 {
		msg := "No backups yet."
		if lerr != nil {
			msg = lerr.Error()
		}
		b.WriteString(`<tr><td colspan="5" class="note">` + H(msg) + `</td></tr>`)
	}
	b.WriteString(`</tbody></table></div></section></main>`)
	s.Page(w, r, "Backups", "Backups", "backups", sysCSS+backupCSS, b.String())
}

// backupRestorePage is the confirmation step: what will be replaced, the options, and a checkbox to tick.
func (s *Server) backupRestorePage(w http.ResponseWriter, r *http.Request) {
	t := r.URL.Query().Get("t")
	set := backup.LoadSettings()
	name := r.URL.Query().Get("name")
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		name = r.PostForm.Get("name")
		if r.PostForm.Get("confirm") != "1" {
			http.Redirect(w, r, Q(t, "/system/backups/restore", "name", name, "flash", "!tick the box to confirm"), http.StatusSeeOther)
			return
		}
		if Backups == nil {
			redirect(w, r, "/system/backups", "!restores run in the app's server only")
			return
		}
		if err := Backups.Restore(name, r.PostForm.Get("config") == "1", r.PostForm.Get("workspace") == "1"); err != nil {
			redirect(w, r, "/system/backups", "!"+err.Error())
			return
		}
		redirect(w, r, "/system/backups", "restore started")
		return
	}
	m, err := backup.Find(set.Folder(), name)
	if err != nil {
		http.Error(w, "no such backup: "+err.Error(), http.StatusNotFound)
		return
	}
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head("Restore a backup", `<span class="mono">`+H(m.Name)+`</span>, made `+m.Created.Local().Format("Mon 2 Jan 2006, 15:04")+` on `+H(m.Host)+`.`, "") + flashHTML(r))
	b.WriteString(`<section class="card warn"><h2>This replaces your current data</h2><ul class="plain">`)
	for _, a := range m.Areas {
		label := a.Title
		if label == "" {
			label = a.Name
		}
		fmt.Fprintf(&b, `<li><b>%s</b>: its database is replaced by the backup's (%s documents, schema %04d). The current one is kept under another name, unless it is empty.</li>`, H(label), N(a.Documents), a.Schema)
	}
	b.WriteString(`<li>Jobs running now are stopped. The restored databases are brought up to this version, and the library's file paths are made to point at this computer's library folder.</li></ul></section>`)
	fmt.Fprintf(&b, `<section class="card"><form method="post" action="%s" class="grid"><input type="hidden" name="t" value="%s"><input type="hidden" name="name" value="%s">`+
		`<label class="check full"><input type="checkbox" name="config" value="1" checked> Also restore settings, API keys and research-area profiles</label>`+
		`<label class="check full"><input type="checkbox" name="workspace" value="1" checked> Also restore the workspace (notes, models%s)</label>`+
		`<label class="check full"><input type="checkbox" name="confirm" value="1" required> I understand: replace my current research areas with this backup</label>`+
		`<div class="actions"><button class="btn" title="Replace your research areas with this backup">Restore</button><a class="btn ghost" href="%s">Cancel</a></div></form></section></main>`,
		H(Q(t, "/system/backups/restore")), H(t), H(m.Name), map[bool]string{true: ", and the original files", false: ""}[hasFiles(m)], H(Q(t, "/system/backups")))
	s.Page(w, r, "Restore", "Restore a backup", "backups", sysCSS+backupCSS, b.String())
}

func hasFiles(m backup.Manifest) bool {
	for _, w := range m.Workspaces {
		if w.WithFiles {
			return true
		}
	}
	return false
}
