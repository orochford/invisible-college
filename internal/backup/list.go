package backup

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var nameRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}_\d{6}-[a-z]+(-\d+)?$`)

// ValidName says whether name can be a backup's folder name (and so is safe to join to the folder).
func ValidName(name string) bool { return nameRe.MatchString(name) }

// List is the complete backups in dir, newest first. Folders still being written (.part) are not listed.
func List(dir string) ([]Manifest, error) {
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Manifest
	for _, e := range ents {
		if !e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		m, err := Read(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// Read reads one backup's manifest.
func Read(dir string) (Manifest, error) {
	var m Manifest
	b, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%s: %w", dir, err)
	}
	m.Dir = dir
	return m, nil
}

// Find is the backup called name in dir.
func Find(dir, name string) (Manifest, error) {
	if !ValidName(name) {
		return Manifest{}, fmt.Errorf("%q is not a backup name", name)
	}
	return Read(filepath.Join(dir, name))
}

// Latest is the newest backup that isn't a pre-migration one (those cover one database only).
func Latest(dir string) (Manifest, bool) {
	l, _ := List(dir)
	for _, m := range l {
		if m.Kind != "premigrate" {
			return m, true
		}
	}
	return Manifest{}, false
}

// Delete removes one backup.
func Delete(dir, name string) error {
	if !ValidName(name) {
		return fmt.Errorf("%q is not a backup name", name)
	}
	p := filepath.Join(dir, name)
	if _, err := Read(p); err != nil {
		return err
	}
	return os.RemoveAll(p)
}

// Keep decides the retention policy over backups (newest first): the newest backup always; per day, the newest
// of the last `daily` days that have one; per ISO week, the newest of the `weekly` weeks before those; and
// pre-migration and manual backups younger than preDays.
func Keep(list []Manifest, daily, weekly, preDays int, now time.Time) map[string]bool {
	keep := map[string]bool{}
	days, weeks, covered := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, m := range list {
		if i == 0 {
			keep[m.Name] = true
		}
		if m.Kind == "premigrate" {
			if now.Sub(m.Created) < time.Duration(preDays)*24*time.Hour {
				keep[m.Name] = true
			}
			continue
		}
		if m.Kind == "manual" && now.Sub(m.Created) < time.Duration(preDays)*24*time.Hour {
			keep[m.Name] = true
		}
		local := m.Created.Local()
		day := local.Format("2006-01-02")
		y, w := local.ISOWeek()
		week := fmt.Sprintf("%d-W%02d", y, w)
		switch {
		case days[day]: // a newer one stands for this day
		case len(days) < daily:
			days[day], covered[week] = true, true
			keep[m.Name] = true
		case covered[week] || weeks[week]: // the week has one already
		case len(weeks) < weekly:
			weeks[week] = true
			keep[m.Name] = true
		}
	}
	return keep
}

// Prune deletes the backups the policy doesn't keep and returns their names.
func Prune(dir string, s Settings, now time.Time) ([]string, error) {
	list, err := List(dir)
	if err != nil {
		return nil, err
	}
	d, w, p := s.Retention()
	keep := Keep(list, d, w, p, now)
	var removed []string
	for _, m := range list {
		if keep[m.Name] {
			continue
		}
		if err := os.RemoveAll(m.Dir); err != nil {
			return removed, err
		}
		removed = append(removed, m.Name)
	}
	// a .part left by a crash, a day old
	if ents, err := os.ReadDir(dir); err == nil {
		for _, e := range ents {
			if e.IsDir() && strings.HasSuffix(e.Name(), ".part") && ValidName(strings.TrimSuffix(e.Name(), ".part")) {
				if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > 24*time.Hour {
					os.RemoveAll(filepath.Join(dir, e.Name()))
				}
			}
		}
	}
	return removed, nil
}

// WithDatabase is dsn pointing at database db instead.
func WithDatabase(dsn, db string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		return "", fmt.Errorf("not a postgres URL: %v", err)
	}
	u.Path = "/" + db
	u.RawPath = ""
	return u.String(), nil
}
