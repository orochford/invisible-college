package main

// `dixie backups` and the server's side of backups (internal/backup): the install's research areas, the daily
// schedule, the backup before migrations, and the runner behind the System page's Backups.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/backup"
	"dixie/internal/config"
	"dixie/internal/db"
	"dixie/internal/paths"
	"dixie/internal/profile"
	"dixie/internal/setup"
	"dixie/internal/web"
	"dixie/migrations"
)

// areaOf is a profile as a backup area.
func areaOf(cfg config.Config, p profile.Profile) backup.Area {
	a := backup.Area{Name: p.Name, Title: p.WebTitle(), Database: p.Database, DSN: p.DSN(cfg), Workspace: p.Workspace}
	if a.Database == "" {
		if u, err := url.Parse(a.DSN); err == nil {
			a.Database = strings.TrimPrefix(u.Path, "/")
		}
	}
	return a
}

// installAreas are the research areas a backup covers: the wizard's in the app, else every profile of the
// install (or just names, when given).
func installAreas(cfg config.Config, names []string) []backup.Area {
	app := paths.AppLayout()
	if len(names) == 0 {
		if st := setup.Load(); app && len(st.Areas) > 0 {
			names = st.Areas
		} else {
			for _, n := range profile.Names(cfg) {
				if n == "flatline" && app {
					continue
				}
				names = append(names, n)
			}
		}
	}
	var out []backup.Area
	for _, n := range names {
		p, err := profile.Load(cfg, n)
		if err != nil {
			log.Printf("backup: research area %s: %v", n, err)
			continue
		}
		out = append(out, areaOf(cfg, p))
	}
	return out
}

// targetArea is this machine's area for a name in a backup (its database is made if missing).
func targetArea(cfg config.Config) func(string) (backup.Area, error) {
	return func(name string) (backup.Area, error) {
		p, err := profile.Load(cfg, name)
		if err != nil {
			return backup.Area{}, fmt.Errorf("this install has no research area %q: %w", name, err)
		}
		return areaOf(cfg, p), nil
	}
}

// migrateDSN migrates the database at dsn with this build's migrations.
func migrateDSN(cfg config.Config) func(context.Context, string) error {
	return func(ctx context.Context, dsn string) error {
		c, err := pgx.Connect(ctx, dsn)
		if err != nil {
			return err
		}
		defer c.Close(ctx)
		_, err = db.Apply(ctx, c, migrations.FS, cfg.EmbeddingDim, "30s")
		return err
	}
}

// preMigrationBackup backs up p's database when migrations are about to change it (it has some applied and some
// pending) and the setting is on. A failure is logged, not fatal: the app must still start.
func preMigrationBackup(ctx context.Context, cfg config.Config, p profile.Profile, applied, pending int) {
	s := backup.LoadSettings()
	if !s.BeforeMigrateOn() || applied == 0 || pending == 0 {
		return
	}
	m, err := backup.Create(ctx, backup.Options{Areas: []backup.Area{areaOf(cfg, p)}, Kind: "premigrate", Version: version,
		SkipWorkspace: true, Note: fmt.Sprintf("before %d migration(s)", pending), Logf: logPrintf})
	if err != nil {
		log.Printf("WARNING: research area %s: the backup before migrating failed (migrating anyway): %v", p.Name, err)
		return
	}
	log.Printf("research area %s: backed up before migrating: %s", p.Name, m.Dir)
	backup.Prune(s.Folder(), s, time.Now())
}

func logPrintf(f string, a ...any) { log.Printf(f, a...) }

// backupRunner runs one backup or restore at a time in the server, for the System page and the schedule.
type backupRunner struct {
	ctx    context.Context
	cfg    config.Config
	areas  func() []backup.Area
	reopen func(ctx context.Context, names []string) error // serve the areas again after a restore
	mu     sync.Mutex
	st     web.BackupStatus
}

func (r *backupRunner) Status() web.BackupStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.st
	st.Log = append([]string(nil), r.st.Log...)
	return st
}

func (r *backupRunner) logf(f string, a ...any) {
	msg := fmt.Sprintf(f, a...)
	log.Print(msg)
	r.mu.Lock()
	r.st.Log = append(r.st.Log, time.Now().Format("15:04:05")+"  "+msg)
	if len(r.st.Log) > 200 {
		r.st.Log = r.st.Log[len(r.st.Log)-200:]
	}
	r.mu.Unlock()
}

func (r *backupRunner) begin(op string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st.Running != "" {
		return fmt.Errorf("a %s is running already", r.st.Running)
	}
	r.st = web.BackupStatus{Running: op, Started: time.Now()}
	return nil
}

func (r *backupRunner) end(result string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.st.Running, r.st.Finished = "", time.Now()
	r.st.Result, r.st.Err = result, ""
	if err != nil {
		r.st.Err = err.Error()
	}
}

// Create starts a backup now.
func (r *backupRunner) Create(withFiles bool) error {
	if err := r.begin("backup"); err != nil {
		return err
	}
	go func() {
		m, err := r.create("manual", withFiles)
		r.end("backup "+m.Name+" written", err)
	}()
	return nil
}

func (r *backupRunner) create(kind string, withFiles bool) (backup.Manifest, error) {
	s := backup.LoadSettings()
	m, err := backup.Create(r.ctx, backup.Options{Areas: r.areas(), Kind: kind, WithFiles: withFiles, Version: version, Logf: r.logf})
	if err == nil {
		if rm, perr := backup.Prune(s.Folder(), s, time.Now()); perr == nil && len(rm) > 0 {
			r.logf("backup: removed %d older backup(s) by the retention policy", len(rm))
		}
	}
	return m, err
}

// Restore starts restoring the backup called name.
func (r *backupRunner) Restore(name string, withConfig, withWorkspace bool) error {
	m, err := backup.Find(backup.LoadSettings().Folder(), name)
	if err != nil {
		return err
	}
	if err := r.begin("restore"); err != nil {
		return err
	}
	go func() {
		res, err := backup.Restore(r.ctx, m, backup.RestoreOptions{Target: targetArea(r.cfg), Migrate: migrateDSN(r.cfg),
			Config: withConfig, Workspace: withWorkspace, Logf: r.logf})
		summary := ""
		if err == nil {
			var names []string
			for _, a := range res.Areas {
				names = append(names, a.Name)
				if a.Kept != "" {
					r.logf("restore: the database it replaced is kept as %s (drop it when you're sure)", a.Kept)
				}
			}
			summary = fmt.Sprintf("restored %s from %s", strings.Join(names, ", "), name)
			// the wizard's areas include the restored ones, and they are served afresh (new pools, no caches)
			if paths.AppLayout() {
				st := setup.Load()
				have := map[string]bool{}
				for _, a := range st.Areas {
					have[a] = true
				}
				for _, n := range names {
					if !have[n] {
						st.Areas = append(st.Areas, n)
					}
				}
				st.Done = true
				setup.Save(st)
				names = st.Areas
			}
			if r.reopen != nil {
				if rerr := r.reopen(r.ctx, names); rerr != nil {
					r.logf("restore: serving the areas again: %v (restart the app)", rerr)
				}
			}
		}
		r.end(summary, err)
	}()
	return nil
}

// schedule makes the daily backup when it is due (checked hourly) and the setting is on.
func (r *backupRunner) schedule(ctx context.Context) {
	t := time.NewTimer(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		t.Reset(time.Hour)
		s := backup.LoadSettings()
		if !s.DailyOn() {
			continue
		}
		if m, ok := backup.Latest(s.Folder()); ok && time.Since(m.Created) < 23*time.Hour {
			continue
		}
		if r.begin("daily backup") != nil {
			continue
		}
		m, err := r.create("daily", s.WithFiles)
		if err != nil {
			r.logf("daily backup failed: %v", err)
		}
		r.end("daily backup "+m.Name+" written", err)
	}
}

// runBackups is `dixie backups ...`.
func runBackups(cfg config.Config, name string, args []string) error {
	usage := errors.New("usage: dixie backups [list] | create [--with-files] [--profiles A,B] [--dir DIR] | restore NAME --yes [--profiles A,B] [--no-config] [--no-workspace] | prune | delete NAME | settings [--daily on|off] [--before-migrate on|off] [--dir DIR] [--with-files on|off]")
	if len(args) == 0 {
		args = []string{"list"}
	}
	s := backup.LoadSettings()
	ctx := context.Background()
	say := func(f string, a ...any) { fmt.Printf(f+"\n", a...) }
	switch args[0] {
	case "list":
		list, err := backup.List(s.Folder())
		if err != nil {
			return err
		}
		fmt.Printf("backups in %s (daily %s, before migrations %s)\n", s.Folder(), onOff(s.DailyOn()), onOff(s.BeforeMigrateOn()))
		for _, m := range list {
			fmt.Println("  " + m.Summary())
		}
		fmt.Printf("%d backup(s)\n", len(list))
		return nil
	case "settings":
		fs := flag.NewFlagSet("backups settings", flag.ExitOnError)
		daily := fs.String("daily", "", "on | off: the daily backup while the app runs")
		pre := fs.String("before-migrate", "", "on | off: a backup before migrations change a database")
		dir := fs.String("dir", "", "the backup folder (\"default\" for the default)")
		files := fs.String("with-files", "", "on | off: scheduled backups include the library's original files")
		fs.Parse(args[1:])
		set := func(v string, p **bool) error {
			switch v {
			case "":
			case "on", "off":
				b := v == "on"
				*p = &b
			default:
				return fmt.Errorf("want on or off, not %q", v)
			}
			return nil
		}
		if err := set(*daily, &s.Daily); err != nil {
			return err
		}
		if err := set(*pre, &s.BeforeMigrate); err != nil {
			return err
		}
		if *dir == "default" {
			s.Dir = ""
		} else if *dir != "" {
			s.Dir = *dir
		}
		if *files != "" {
			s.WithFiles = *files == "on"
		}
		if *daily != "" || *pre != "" || *dir != "" || *files != "" {
			if err := backup.SaveSettings(s); err != nil {
				return err
			}
		}
		d, w, p := s.Retention()
		fmt.Printf("folder %s\ndaily %s\nbefore migrations %s\nwith files %s\nkeep %d daily, %d weekly, pre-migration and manual for %d days\n",
			s.Folder(), onOff(s.DailyOn()), onOff(s.BeforeMigrateOn()), onOff(s.WithFiles), d, w, p)
		return nil
	case "create":
		fs := flag.NewFlagSet("backups create", flag.ExitOnError)
		files := fs.Bool("with-files", false, "include the library's original files (large)")
		only := fs.String("profiles", "", "just these research areas (default: all of the install)")
		dir := fs.String("dir", "", "write here instead of the backup folder")
		fs.Parse(args[1:])
		var names []string
		if *only != "" {
			names = splitComma(*only)
		}
		m, err := backup.Create(ctx, backup.Options{Areas: installAreas(cfg, names), Kind: "manual", WithFiles: *files,
			Dir: *dir, Version: version, Logf: say})
		if err != nil {
			return err
		}
		for _, a := range m.Areas {
			fmt.Printf("  %s (%s): %.1f MB, schema %04d, %d documents, %d entries read back\n", a.Name, a.Database, float64(a.Bytes)/1e6, a.Schema, a.Documents, a.Entries)
		}
		if *dir == "" {
			if rm, err := backup.Prune(s.Folder(), s, time.Now()); err == nil && len(rm) > 0 {
				fmt.Printf("removed %d older backup(s): %s\n", len(rm), strings.Join(rm, ", "))
			}
		}
		return nil
	case "prune":
		rm, err := backup.Prune(s.Folder(), s, time.Now())
		fmt.Printf("removed %d backup(s) %s\n", len(rm), strings.Join(rm, ", "))
		return err
	case "delete":
		if len(args) < 2 {
			return usage
		}
		return backup.Delete(s.Folder(), args[1])
	case "restore":
		if len(args) < 2 {
			return usage
		}
		fs := flag.NewFlagSet("backups restore", flag.ExitOnError)
		yes := fs.Bool("yes", false, "really restore: each area's database is replaced (the old one is kept, renamed)")
		only := fs.String("profiles", "", "just these research areas of the backup")
		noCfg := fs.Bool("no-config", false, "leave config/ (keys, profiles) as it is")
		noWs := fs.Bool("no-workspace", false, "leave the workspace as it is")
		fs.Parse(args[2:])
		m, err := backup.Find(s.Folder(), args[1])
		if err != nil {
			if m, err = backup.Read(args[1]); err != nil { // a backup folder given by its path
				return err
			}
		}
		if !*yes {
			fmt.Printf("restoring %s replaces the databases of %d research area(s); the old ones are kept, renamed. Run again with --yes.\n", m.Summary(), len(m.Areas))
			return nil
		}
		if st, err := readServeState(); err == nil && st.Port > 0 {
			c := &http.Client{Timeout: 2 * time.Second}
			if resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/_go/health", st.Port)); err == nil {
				resp.Body.Close()
				return errors.New("the server is running: restore from System > Backups, or run `dixie stop` first")
			}
		}
		var names []string
		if *only != "" {
			names = splitComma(*only)
		}
		res, err := backup.Restore(ctx, m, backup.RestoreOptions{Target: targetArea(cfg), Migrate: migrateDSN(cfg),
			Config: !*noCfg, Workspace: !*noWs, Only: names, Logf: say})
		if err != nil {
			return err
		}
		for _, a := range res.Areas {
			fmt.Printf("  %s (%s) restored; paths: %d made library-relative, %d already, %d outside the old library root",
				a.Name, a.Database, a.Paths.Updated, a.Paths.Already, a.Paths.Outside)
			if a.Kept != "" {
				fmt.Printf("; the database it replaced is kept as %s", a.Kept)
			}
			fmt.Println()
		}
		if paths.AppLayout() {
			st := setup.Load()
			have := map[string]bool{}
			for _, a := range st.Areas {
				have[a] = true
			}
			for _, a := range res.Areas {
				if !have[a.Name] {
					st.Areas = append(st.Areas, a.Name)
				}
			}
			st.Done = true
			setup.Save(st)
		}
		fmt.Printf("config files %d, workspace files %d, %.0f s\n", res.Config, res.Workspace, res.Seconds)
		return nil
	}
	return usage
}

func onOff(b bool) string { return map[bool]string{true: "on", false: "off"}[b] }
