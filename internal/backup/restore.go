package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/paths"
)

// RestoreOptions are Restore's. The caller (the server or `dixie backups restore`) knows the research areas of
// this install and how to let go of a database and migrate one.
type RestoreOptions struct {
	// Target is this machine's area for a name in the backup: its database, DSN and workspace.
	Target func(name string) (Area, error)
	// Release closes this process's connections to database (its pools, its jobs) before the names are swapped.
	Release func(ctx context.Context, database string) error
	// Migrate brings the restored database up to this build's schema.
	Migrate   func(ctx context.Context, dsn string) error
	Config    bool     // restore config/ (keys, profiles, MCP) as well
	Workspace bool     // restore the workspace archives
	Only      []string // just these areas (nil = all in the backup)
	Tools     *Tools
	Logf      func(string, ...any)
}

func (o RestoreOptions) logf(f string, a ...any) {
	if o.Logf != nil {
		o.Logf(f, a...)
	}
}

// RestoredArea is one database's outcome.
type RestoredArea struct {
	Name     string         `json:"name"`
	Database string         `json:"database"`
	Kept     string         `json:"kept,omitempty"` // the database it replaced, renamed aside (never dropped here)
	Paths    BackfillResult `json:"paths"`
}

// RestoreResult is Restore's.
type RestoreResult struct {
	Areas     []RestoredArea `json:"areas"`
	Config    int            `json:"config_files"`
	Workspace int            `json:"workspace_files"`
	Seconds   float64        `json:"seconds"`
}

// configKeep are config/ files a restore never overwrites: this machine's own Postgres password, web token, wizard
// state and backup settings.
var configKeep = map[string]bool{"postgres.json": true, "web_token": true, "setup.json": true, "backup.json": true}

// Restore loads the backup: each dump into a new database, then (after Release) the old database is renamed
// aside and the new one takes its name; then Migrate, then the library-relative paths (paths backfill from the
// backup's library root), then config/ and the workspace when asked.
func Restore(ctx context.Context, m Manifest, o RestoreOptions) (RestoreResult, error) {
	start := time.Now()
	var res RestoreResult
	t := o.Tools
	if t == nil {
		ft, err := FindTools()
		if err != nil {
			return res, err
		}
		t = &ft
	}
	only := map[string]bool{}
	for _, n := range o.Only {
		only[n] = true
	}
	stamp := time.Now().Format("20060102_150405")
	targets := map[string]Area{}
	for _, d := range m.Areas {
		if len(only) > 0 && !only[d.Name] {
			continue
		}
		a, err := o.Target(d.Name)
		if err != nil {
			return res, fmt.Errorf("%s: %w", d.Name, err)
		}
		if len(targets) == 0 {
			if err := t.MatchServer(ctx, a.DSN); err != nil {
				return res, err
			}
		}
		if a.Database == "" {
			return res, fmt.Errorf("%s: no database", d.Name)
		}
		targets[d.Name] = a
		if _, err := os.Stat(filepath.Join(m.Dir, d.File)); err != nil {
			return res, fmt.Errorf("%s: %w", d.Name, err)
		}
	}
	for _, d := range m.Areas {
		a, ok := targets[d.Name]
		if !ok {
			continue
		}
		r, err := restoreDatabase(ctx, *t, m, d, a, stamp, o)
		if err != nil {
			return res, fmt.Errorf("%s: %w", d.Name, err)
		}
		res.Areas = append(res.Areas, r)
	}
	if o.Config && m.Config != nil {
		n, err := extract(filepath.Join(m.Dir, m.Config.File), "config/", paths.Config(), func(rel string) bool {
			return configKeep[rel]
		})
		if err != nil {
			return res, fmt.Errorf("config: %w", err)
		}
		res.Config = n
	}
	if o.Workspace {
		for _, w := range m.Workspaces {
			if len(w.Areas) == 0 {
				continue
			}
			a, ok := targets[w.Areas[0]]
			if !ok {
				if a, ok = tryTarget(o, w.Areas[0]); !ok {
					continue
				}
			}
			if a.Workspace == "" {
				continue
			}
			n, err := extract(filepath.Join(m.Dir, w.File), "workspace/", a.Workspace, nil)
			if err != nil {
				return res, fmt.Errorf("workspace %s: %w", w.Path, err)
			}
			res.Workspace += n
		}
	}
	res.Seconds = time.Since(start).Seconds()
	return res, nil
}

func tryTarget(o RestoreOptions, name string) (Area, bool) {
	a, err := o.Target(name)
	return a, err == nil
}

func restoreDatabase(ctx context.Context, t Tools, m Manifest, d AreaDump, a Area, stamp string, o RestoreOptions) (RestoredArea, error) {
	r := RestoredArea{Name: d.Name, Database: a.Database}
	adminDSN, err := WithDatabase(a.DSN, "postgres")
	if err != nil {
		return r, err
	}
	admin, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return r, err
	}
	defer admin.Close(context.Background())
	free := func(base string) string { // a database name not taken yet
		name := clip(base, 63)
		for n := 2; ; n++ {
			var taken bool
			admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname=$1)", name).Scan(&taken)
			if !taken {
				return name
			}
			sfx := fmt.Sprintf("_%d", n)
			name = clip(base, 63-len(sfx)) + sfx
		}
	}
	tmp := free(a.Database + "_restoring_" + stamp)
	o.logf("restore: loading %s into %s", d.File, tmp)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{tmp}.Sanitize()); err != nil {
		return r, err
	}
	dropTmp := true
	defer func() {
		if dropTmp {
			admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{tmp}.Sanitize()+" WITH (FORCE)")
		}
	}()
	tmpDSN, _ := WithDatabase(a.DSN, tmp)
	if err := t.RestoreFrom(ctx, tmpDSN, filepath.Join(m.Dir, d.File)); err != nil {
		return r, err
	}
	// swap the names: this process lets go first, then whoever else is connected is disconnected
	if o.Release != nil {
		if err := o.Release(ctx, a.Database); err != nil {
			return r, err
		}
	}
	var exists bool
	admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname=$1)", a.Database).Scan(&exists)
	if exists {
		r.Kept = free(a.Database + "_before_restore_" + stamp)
		// a pool may reconnect between the two statements: try again a few times
		var err error
		for try := 0; try < 20; try++ {
			if _, err = admin.Exec(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=$1 AND pid <> pg_backend_pid()", a.Database); err != nil {
				return r, err
			}
			if _, err = admin.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{a.Database}.Sanitize()+" RENAME TO "+pgx.Identifier{r.Kept}.Sanitize()); err == nil {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if err != nil {
			return r, err
		}
	}
	if _, err := admin.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{tmp}.Sanitize()+" RENAME TO "+pgx.Identifier{a.Database}.Sanitize()); err != nil {
		if r.Kept != "" { // put the old one back
			admin.Exec(context.Background(), "ALTER DATABASE "+pgx.Identifier{r.Kept}.Sanitize()+" RENAME TO "+pgx.Identifier{a.Database}.Sanitize())
		}
		return r, err
	}
	dropTmp = false
	o.logf("restore: %s restored (the one it replaced is %q)", a.Database, r.Kept)
	if o.Migrate != nil {
		if err := o.Migrate(ctx, a.DSN); err != nil {
			return r, fmt.Errorf("migrating the restored database: %w", err)
		}
	}
	if m.LibraryRoot != "" {
		res, err := BackfillLibraryPaths(ctx, a.DSN, m.LibraryRoot, false)
		if err != nil {
			return r, fmt.Errorf("paths backfill: %w", err)
		}
		r.Paths = res
		o.logf("restore: %s: %d document path(s) made library-relative (from %s)", a.Database, res.Updated, m.LibraryRoot)
	}
	return r, nil
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// extract unpacks the entries under prefix into dir; keep(rel) leaves a file as it is. It refuses entries that
// would land outside dir.
func extract(file, prefix, dir string, keep func(rel string) bool) (int, error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, err
	}
	tr := tar.NewReader(gz)
	n := 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		rel, ok := strings.CutPrefix(h.Name, prefix)
		if !ok || rel == "" {
			continue
		}
		rel = strings.TrimSuffix(rel, "/")
		clean := filepath.Clean(filepath.FromSlash(rel))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || strings.Contains(rel, ":") {
			return n, fmt.Errorf("unsafe path in backup: %q", h.Name)
		}
		dst := filepath.Join(dir, clean)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o700); err != nil {
				return n, err
			}
		case tar.TypeReg:
			if keep != nil && keep(filepath.ToSlash(clean)) {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return n, err
			}
			tmp := dst + ".restore-tmp"
			out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(h.Mode).Perm()|0o600)
			if err != nil {
				return n, err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				os.Remove(tmp)
				return n, err
			}
			if err := out.Close(); err != nil {
				return n, err
			}
			if err := os.Rename(tmp, dst); err != nil {
				return n, err
			}
			os.Chtimes(dst, h.ModTime, h.ModTime)
			n++
		}
	}
}

// Summary is one line about a backup for logs and the tray.
func (m Manifest) Summary() string {
	var names []string
	for _, a := range m.Areas {
		names = append(names, a.Name)
	}
	b, _ := json.Marshal(names)
	return fmt.Sprintf("%s (%s, %.1f MB, areas %s)", m.Name, m.Kind, float64(m.Bytes)/1e6, b)
}
