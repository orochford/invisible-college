package backup

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/paths"
)

// Area is one research area to back up.
type Area struct {
	Name      string `json:"name"`
	Title     string `json:"title,omitempty"`
	Database  string `json:"database"`
	DSN       string `json:"-"`
	Workspace string `json:"workspace,omitempty"`
}

// Options are Create's.
type Options struct {
	Areas                     []Area
	Kind                      string // "daily", "manual", "premigrate" (one database, before its migrations)
	WithFiles                 bool   // the library's original files too
	Dir                       string // "" = LoadSettings().Folder()
	Version                   string // the app's version, for the manifest
	Note                      string
	Tools                     *Tools // nil = FindTools()
	Logf                      func(string, ...any)
	SkipConfig, SkipWorkspace bool
}

func (o Options) logf(f string, a ...any) {
	if o.Logf != nil {
		o.Logf(f, a...)
	}
}

// Manifest is manifest.json in a backup's folder.
type Manifest struct {
	Format      int         `json:"format"`
	Name        string      `json:"name"`
	Kind        string      `json:"kind"`
	Created     time.Time   `json:"created"`
	Version     string      `json:"version,omitempty"`
	Host        string      `json:"host,omitempty"`
	OS          string      `json:"os"`
	AppLayout   bool        `json:"app_layout"`
	LibraryRoot string      `json:"library_root"` // paths.Library() when made: restore's paths backfill --from
	Note        string      `json:"note,omitempty"`
	Areas       []AreaDump  `json:"areas"`
	Config      *Archive    `json:"config,omitempty"`
	Workspaces  []Workspace `json:"workspaces,omitempty"`
	Bytes       int64       `json:"bytes"`
	Seconds     float64     `json:"seconds"`
	// set by List
	Dir string `json:"-"`
}

// AreaDump is one database's dump.
type AreaDump struct {
	Area
	File      string `json:"file"`
	Bytes     int64  `json:"bytes"`
	Schema    int    `json:"schema"`    // the newest migration applied
	Documents int64  `json:"documents"` // rows in documents (-1: no such table)
	Entries   int    `json:"entries"`   // pg_restore --list's table of contents: the read-back check
}

// Archive is a tar.gz in the backup.
type Archive struct {
	File         string `json:"file"`
	Bytes        int64  `json:"bytes"`
	Files        int    `json:"files"`
	Skipped      int    `json:"skipped,omitempty"`
	SkippedBytes int64  `json:"skipped_bytes,omitempty"`
}

// Workspace is one workspace folder's archive and the areas it belongs to.
type Workspace struct {
	Archive
	Path      string   `json:"path"`
	Areas     []string `json:"areas"`
	WithFiles bool     `json:"with_files"`
}

const manifestName = "manifest.json"

var createMu sync.Mutex // one backup at a time in this process

// Create makes a backup: each area's database (distinct databases once), config/, the workspaces. It writes into
// <dir>/<name>.part/ and renames it when everything is written and read back.
func Create(ctx context.Context, o Options) (Manifest, error) {
	createMu.Lock()
	defer createMu.Unlock()
	start := time.Now()
	if o.Kind == "" {
		o.Kind = "manual"
	}
	if o.Dir == "" {
		o.Dir = LoadSettings().Folder()
	}
	t := o.Tools
	if t == nil {
		ft, err := FindTools()
		if err != nil {
			return Manifest{}, err
		}
		t = &ft
	}
	host, _ := os.Hostname()
	m := Manifest{Format: 1, Kind: o.Kind, Created: start.UTC(), Version: o.Version, Host: host, OS: runtime.GOOS + "/" + runtime.GOARCH,
		AppLayout: paths.AppLayout(), LibraryRoot: paths.Library(), Note: o.Note}
	m.Name = start.Format("2006-01-02_150405") + "-" + o.Kind
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return m, err
	}
	final := filepath.Join(o.Dir, m.Name)
	for n := 2; exists(final); n++ {
		final = filepath.Join(o.Dir, fmt.Sprintf("%s-%d", m.Name, n))
	}
	m.Name = filepath.Base(final)
	part := final + ".part"
	os.RemoveAll(part)
	if err := os.Mkdir(part, 0o700); err != nil {
		return m, err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(part)
		}
	}()

	// room: the databases' size is an upper bound on their dumps
	var need int64
	seen := map[string]bool{}
	var areas []Area
	for _, a := range o.Areas {
		if a.Database == "" || seen[a.Database] {
			continue
		}
		seen[a.Database] = true
		areas = append(areas, a)
		if c, err := pgx.Connect(ctx, a.DSN); err == nil {
			var sz int64
			c.QueryRow(ctx, "SELECT pg_database_size(current_database())").Scan(&sz)
			c.Close(ctx)
			need += sz / 2
		}
	}
	if free, err := freeBytes(o.Dir); err == nil && free < need+200<<20 {
		return m, fmt.Errorf("%s has %d MB free; the databases need about %d MB (plus 200 MB to spare)", o.Dir, free>>20, need>>20)
	}
	if len(areas) == 0 {
		return m, errors.New("nothing to back up: no research area has a database")
	}
	if major, err := t.ToolMajor(ctx); err == nil {
		if c, cerr := pgx.Connect(ctx, areas[0].DSN); cerr == nil {
			var num int
			c.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&num)
			c.Close(ctx)
			if num/10000 > major {
				return m, fmt.Errorf("pg_dump %d is older than the server (%d): use the server's own tools (DIXIE_PG_DUMP, or DIXIE_PG_DOCKER)", major, num/10000)
			}
		}
	}

	for _, a := range areas {
		d := AreaDump{Area: a, File: a.Database + ".dump", Documents: -1}
		o.logf("backup: dumping %s (%s)", a.Database, a.Name)
		if err := info(ctx, a.DSN, &d); err != nil {
			return m, fmt.Errorf("%s: %w", a.Database, err)
		}
		f, err := os.OpenFile(filepath.Join(part, d.File), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return m, err
		}
		w := bufio.NewWriterSize(f, 1<<20)
		err = t.DumpTo(ctx, a.DSN, w)
		if err == nil {
			err = w.Flush()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return m, fmt.Errorf("%s: %w", a.Database, err)
		}
		if d.Entries, err = t.List(ctx, filepath.Join(part, d.File)); err != nil {
			return m, fmt.Errorf("%s: reading the dump back: %w", a.Database, err)
		}
		d.Bytes = size(filepath.Join(part, d.File))
		m.Areas = append(m.Areas, d)
	}

	if !o.SkipConfig {
		o.logf("backup: config")
		ar, err := writeTar(filepath.Join(part, "config.tar.gz"), []tarRoot{{dir: paths.Config(), prefix: "config"}}, configSkip, nil)
		if err != nil {
			return m, fmt.Errorf("config: %w", err)
		}
		m.Config = &ar
	}
	if !o.SkipWorkspace {
		refs := originalFiles(ctx, areas)
		for i, w := range workspaceRoots(o.Areas) {
			if _, err := os.Stat(w.Path); err != nil {
				continue
			}
			o.logf("backup: workspace %s", w.Path)
			w.File, w.WithFiles = fmt.Sprintf("workspace-%d.tar.gz", i+1), o.WithFiles
			skip := metadataSkip(refs, o.Dir)
			if o.WithFiles {
				skip = filesSkip(o.Dir)
			}
			ar, err := writeTar(filepath.Join(part, w.File), []tarRoot{{dir: w.Path, prefix: "workspace"}}, skip, nil)
			if err != nil {
				return m, fmt.Errorf("workspace %s: %w", w.Path, err)
			}
			w.Archive = ar
			w.Archive.File = filepath.Base(w.File)
			m.Workspaces = append(m.Workspaces, w)
		}
	}
	for _, d := range m.Areas {
		m.Bytes += d.Bytes
	}
	if m.Config != nil {
		m.Bytes += m.Config.Bytes
	}
	for _, w := range m.Workspaces {
		m.Bytes += w.Bytes
	}
	m.Seconds = time.Since(start).Seconds()
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(part, manifestName), append(b, '\n'), 0o600); err != nil {
		return m, err
	}
	if err := os.Rename(part, final); err != nil {
		return m, err
	}
	ok = true
	m.Dir = final
	o.logf("backup: %s, %.1f MB in %.0f s", final, float64(m.Bytes)/1e6, m.Seconds)
	return m, nil
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func size(p string) int64 {
	if st, err := os.Stat(p); err == nil {
		return st.Size()
	}
	return 0
}

// info fills the schema version and the document count.
func info(ctx context.Context, dsn string, d *AreaDump) error {
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	var has bool
	c.QueryRow(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&has)
	if has {
		c.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM schema_migrations").Scan(&d.Schema)
	}
	c.QueryRow(ctx, "SELECT to_regclass('documents') IS NOT NULL").Scan(&has)
	if has {
		c.QueryRow(ctx, "SELECT count(*) FROM documents").Scan(&d.Documents)
	}
	return nil
}

// workspaceRoots: each area's workspace once, leaving out those inside another (one archive covers them).
func workspaceRoots(areas []Area) []Workspace {
	var out []Workspace
	byPath := map[string]int{}
	var all []string
	owners := map[string][]string{}
	for _, a := range areas {
		if a.Workspace == "" {
			continue
		}
		p := filepath.Clean(a.Workspace)
		if _, ok := owners[p]; !ok {
			all = append(all, p)
		}
		owners[p] = append(owners[p], a.Name)
	}
	sort.Slice(all, func(i, j int) bool { return len(all[i]) < len(all[j]) })
	for _, p := range all {
		parent := -1
		for q, i := range byPath {
			if within(q, p) {
				parent = i
			}
		}
		if parent >= 0 {
			out[parent].Areas = append(out[parent].Areas, owners[p]...)
			continue
		}
		byPath[p] = len(out)
		out = append(out, Workspace{Path: p, Areas: owners[p]})
	}
	return out
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// originalFiles are the library's original files the areas' documents name (absolute, cleaned).
func originalFiles(ctx context.Context, areas []Area) map[string]bool {
	out := map[string]bool{}
	lib := paths.Library()
	for _, a := range areas {
		c, err := pgx.Connect(ctx, a.DSN)
		if err != nil {
			continue
		}
		rows, err := c.Query(ctx, `SELECT coalesce(meta->>'original_path', ''), coalesce(meta->>'library_path', ''),
			coalesce(meta->'frames', '[]'::jsonb), coalesce(meta->'library_frames', '[]'::jsonb)
			FROM documents WHERE meta ?| array['original_path','library_path','frames','library_frames']`)
		if err == nil {
			for rows.Next() {
				var orig, rel string
				var frames, relFrames []any
				if rows.Scan(&orig, &rel, &frames, &relFrames) != nil {
					continue
				}
				add := func(p string, relative bool) {
					if p == "" {
						return
					}
					if relative {
						p = filepath.Join(lib, filepath.FromSlash(p))
					}
					out[filepath.Clean(p)] = true
				}
				add(orig, false)
				add(rel, true)
				for _, f := range frames {
					if s, ok := f.(string); ok {
						add(s, false)
					}
				}
				for _, f := range relFrames {
					if s, ok := f.(string); ok {
						add(s, true)
					}
				}
			}
			rows.Close()
		}
		c.Close(ctx)
	}
	return out
}

// skipFunc says whether to leave out a path (rel to its root, slash-separated); dir says it is a folder.
type skipFunc func(abs, rel string, dir bool, size int64) bool

// bulkyDirs hold the library's originals and other large, re-downloadable things; a metadata backup leaves them
// out (folder names at any depth).
var bulkyDirs = map[string]bool{"collections": true, "catalogs": true, "downloads": true, "media": true, "inbox": true,
	"shots": true, "exports": true, "tools": true, "backups": true, "starter": true, "cache": true, ".cache": true,
	"imports": true, "uploads": true, "Backups": true}

// maxMetaFile: a metadata backup leaves out single files bigger than this.
const maxMetaFile = 25 << 20

func metadataSkip(originals map[string]bool, backupDir string) skipFunc {
	return func(abs, rel string, dir bool, size int64) bool {
		if dir {
			return bulkyDirs[filepath.Base(abs)] || abs == backupDir || strings.HasSuffix(rel, "graph/backups")
		}
		return originals[abs] || size > maxMetaFile || strings.HasSuffix(abs, ".part") || graphBackup(abs)
	}
}

// graphBackup: the graph's own JSON backups (graph/backup-*.json.gz, graph/backups/), which the database dump
// already covers.
func graphBackup(abs string) bool {
	b := filepath.Base(abs)
	return filepath.Base(filepath.Dir(abs)) == "graph" && strings.HasPrefix(b, "backup") && strings.HasSuffix(b, ".json.gz")
}

func filesSkip(backupDir string) skipFunc {
	return func(abs, rel string, dir bool, size int64) bool {
		if dir {
			b := filepath.Base(abs)
			return abs == backupDir || b == "Backups" || b == "cache" || b == ".cache" || strings.HasSuffix(rel, "graph/backups")
		}
		return strings.HasSuffix(abs, ".part") || graphBackup(abs)
	}
}

// configSkip leaves out the caches and the starter packs; everything else in config/ (keys included) goes in,
// which is why a backup's files are mode 600.
func configSkip(abs, rel string, dir bool, size int64) bool {
	if dir {
		b := filepath.Base(abs)
		return b == "starter" || b == "cache" || b == "release-keys"
	}
	return strings.HasSuffix(abs, ".part") || strings.HasSuffix(abs, ".tmp") || size > maxMetaFile
}

type tarRoot struct{ dir, prefix string }

// writeTar archives the roots (each under its prefix) into file, gzip-compressed, mode 600.
func writeTar(file string, roots []tarRoot, skip skipFunc, _ any) (Archive, error) {
	ar := Archive{File: filepath.Base(file)}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ar, err
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	gz, _ := gzip.NewWriterLevel(bw, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	for _, r := range roots {
		if _, err := os.Stat(r.dir); err != nil {
			continue
		}
		err := filepath.Walk(r.dir, func(p string, fi os.FileInfo, err error) error {
			if err != nil {
				return nil // unreadable: skip it, as a copy would
			}
			rel, _ := filepath.Rel(r.dir, p)
			rel = filepath.ToSlash(rel)
			if rel == "." {
				return nil
			}
			if skip != nil && skip(p, rel, fi.IsDir(), fi.Size()) {
				if fi.IsDir() {
					ar.Skipped++
					return filepath.SkipDir
				}
				ar.Skipped++
				ar.SkippedBytes += fi.Size()
				return nil
			}
			if !fi.IsDir() && !fi.Mode().IsRegular() {
				return nil // sockets, symlinks: not part of a backup
			}
			h, err := tar.FileInfoHeader(fi, "")
			if err != nil {
				return err
			}
			h.Name = r.prefix + "/" + rel
			if fi.IsDir() {
				h.Name += "/"
			}
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			if fi.IsDir() {
				return nil
			}
			in, err := os.Open(p)
			if err != nil {
				return err
			}
			_, err = io.CopyN(tw, in, fi.Size())
			in.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			ar.Files++
			return nil
		})
		if err != nil {
			f.Close()
			return ar, err
		}
	}
	err = tw.Close()
	if err == nil {
		err = gz.Close()
	}
	if err == nil {
		err = bw.Flush()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	ar.Bytes = size(file)
	return ar, err
}
