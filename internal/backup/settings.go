// Package backup makes and restores whole-install backups (docs/update-and-backup.md): one `pg_dump -Fc` per
// research-area database, config/ without its caches, and the workspace's metadata (the library's original files
// only when asked). A backup is a folder <Backups>/<name>/ with manifest.json, written as <name>.part and renamed
// when complete, so a half-written one is never listed. Restore loads each dump into a new database, swaps the
// names, migrates, and adds library-relative file paths (paths backfill) so the files resolve on a new machine.
package backup

import (
	"encoding/json"
	"os"
	"path/filepath"

	"dixie/internal/paths"
)

// Settings is config/backup.json.
type Settings struct {
	Dir           string `json:"dir,omitempty"`            // "" = DefaultDir()
	Daily         *bool  `json:"daily,omitempty"`          // nil = on in the app, off on a dev box (XDG layout)
	BeforeMigrate *bool  `json:"before_migrate,omitempty"` // likewise
	WithFiles     bool   `json:"with_files,omitempty"`     // scheduled backups include the library's original files
	KeepDaily     int    `json:"keep_daily,omitempty"`     // 0 = 7
	KeepWeekly    int    `json:"keep_weekly,omitempty"`    // 0 = 4
	KeepPreDays   int    `json:"keep_premigrate_days,omitempty"`
}

func settingsFile() string { return filepath.Join(paths.Config(), "backup.json") }

// LoadSettings reads config/backup.json (missing = the defaults).
func LoadSettings() Settings {
	var s Settings
	if b, err := os.ReadFile(settingsFile()); err == nil {
		json.Unmarshal(b, &s)
	}
	return s
}

// SaveSettings writes config/backup.json atomically.
func SaveSettings(s Settings) error {
	if _, err := paths.Ensure(paths.Config()); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := settingsFile() + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, settingsFile())
}

// DefaultDir is Backups/ in the app's data folder, or ~/.local/share/dixie/backups on a dev box.
func DefaultDir() string {
	if paths.AppLayout() {
		return filepath.Join(paths.Root(), "Backups")
	}
	return filepath.Join(paths.Data(), "backups")
}

// Folder is where backups go.
func (s Settings) Folder() string {
	if s.Dir != "" {
		return filepath.Clean(paths.ExpandHome(s.Dir))
	}
	return DefaultDir()
}

// DailyOn: scheduled daily backups (default on in the app only).
func (s Settings) DailyOn() bool {
	if s.Daily != nil {
		return *s.Daily
	}
	return paths.AppLayout()
}

// BeforeMigrateOn: a backup of a database before migrations change it (default on in the app only).
func (s Settings) BeforeMigrateOn() bool {
	if s.BeforeMigrate != nil {
		return *s.BeforeMigrate
	}
	return paths.AppLayout()
}

func orDefault(n, d int) int {
	if n > 0 {
		return n
	}
	return d
}

// Retention is the policy in force.
func (s Settings) Retention() (daily, weekly, preDays int) {
	return orDefault(s.KeepDaily, 7), orDefault(s.KeepWeekly, 4), orDefault(s.KeepPreDays, 30)
}
