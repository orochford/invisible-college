// Package docfile is a document's own file on disk: where its meta says the file is (meta.library_path under the
// library root, else meta.original_path), whether that file is here, and attaching the file again when it is
// not. The starter pack ships documents without their files (only meta.library_path and meta.sha256), and a moved
// or deleted file leaves only the recorded path; the reader (internal/web), Add documents and the importer
// (internal/clijobs) share these rules, so "missing" means the same everywhere.
package docfile

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"dixie/internal/paths"
)

// Ref is what a document's meta records about its file.
type Ref struct {
	LibraryPath  string // meta.library_path: the file relative to the library root, forward slashes
	OriginalPath string // meta.original_path: the absolute path at import (any OS)
	FileName     string // meta.file_name
	SHA256       string // meta.sha256: the fingerprint recorded at import
	// NamesFile: the meta names a file at all (a library place, or an original path). A document that names
	// none (a web page, a generated index) is never "missing" its file.
	NamesFile bool
}

// FromMeta reads a Ref from a decoded meta object.
func FromMeta(m map[string]any) Ref {
	str := func(k string) string { s, _ := m[k].(string); return s }
	r := Ref{LibraryPath: str("library_path"), OriginalPath: str("original_path"), FileName: str("file_name"),
		SHA256: strings.ToLower(str("sha256"))}
	r.NamesFile = r.LibraryPath != "" || truthy(m["original_path"])
	return r
}

// FromJSON reads a Ref from a document's meta as stored (jsonb); bad JSON is an empty Ref.
func FromJSON(raw []byte) Ref {
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return FromMeta(m)
}

// truthy is Python's bool() of a decoded JSON value.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// Base is the last part of a recorded path, whichever OS recorded it (C:\Users\me\clip.mp4 or /home/me/clip.mp4).
func Base(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

// ExpectedName is the file name the meta records, found on disk or not.
func (r Ref) ExpectedName() string {
	for _, p := range []string{r.LibraryPath, r.OriginalPath, r.FileName} {
		if b := Base(p); b != "" {
			return b
		}
	}
	return ""
}

// Roots are the folders a document's file may be read from: the research area's workspace and the library root,
// on a developer's machine also the folders the worker container mounts (the workspaces, the old upload
// folder), plus DIXIE_FILE_ROOTS (list-separated). Each is resolved (symlinks followed); missing ones are left out.
func Roots(workspace string) []string {
	home, _ := os.UserHomeDir()
	roots := []string{workspace, paths.Library()}
	if home != "" && !paths.AppLayout() {
		roots = append(roots, filepath.Join(home, "dixie-workspace"), filepath.Join(home, "dixie-osint-workspace"),
			filepath.Join(home, "dixie", "uploads"))
	}
	roots = append(roots, filepath.SplitList(os.Getenv("DIXIE_FILE_ROOTS"))...)
	var out []string
	for _, r := range roots {
		if r == "" {
			continue
		}
		if real, err := filepath.EvalSymlinks(r); err == nil {
			out = append(out, real)
		}
	}
	return out
}

// Allowed is Path(p).is_file() (symlinks followed) for a file whose real path lies under a root.
func Allowed(p string, roots []string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	st, err := os.Stat(real)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	for _, root := range roots {
		// filepath.Rel's separator is the OS's: on Windows an outside file is `..\x`, not `../x`
		if rel, err := filepath.Rel(root, real); err == nil && !filepath.IsAbs(rel) && rel != ".." &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// Find is the document's file when it is here and under a root: library_path first, then original_path; "" when
// neither is.
func (r Ref) Find(roots []string) string {
	if p := paths.ResolveDocFile(r.LibraryPath, r.OriginalPath); p != "" && Allowed(p, roots) {
		return p
	}
	return ""
}

// Missing: the meta names a file and it is not found.
func (r Ref) Missing(roots []string) bool { return r.NamesFile && r.Find(roots) == "" }

// Target is where an attached file goes: its place in the library when the meta records one, else a folder of
// its own in the library (relinked/<id>/<name>). "" when no file name is known.
func (r Ref) Target(id int64) string {
	if p := paths.LibraryAbs(r.LibraryPath); p != "" {
		return p
	}
	name := r.ExpectedName()
	if name == "" || name == "." || name == ".." || paths.Library() == "" {
		return ""
	}
	return filepath.Join(paths.Library(), "relinked", strconv.FormatInt(id, 10), name)
}

// Match is a document holding the same content as a file (by meta.sha256).
type Match struct {
	ID           int64
	Title        string
	Kind         string
	CollectionID *int64
	Ref          Ref
	// Missing: the document's own file is not on this computer, so the file can be attached to it.
	Missing bool
}

// Querier is what Lookup and Record need from a pool, connection or transaction.
type Querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// Lookup finds the documents with this content. nil when there are none. When one of them has its file here, that
// one is returned (an ordinary duplicate); else the first whose file is missing (Missing set); else the first.
func Lookup(ctx context.Context, q Querier, sha string, roots []string) (*Match, error) {
	rows, err := q.Query(ctx, `SELECT id, title, coalesce(kind, ''), collection_id, meta FROM documents
		WHERE meta->>'sha256'=$1 ORDER BY id`, strings.ToLower(sha))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []*Match
	for rows.Next() {
		var m Match
		var raw []byte
		if err := rows.Scan(&m.ID, &m.Title, &m.Kind, &m.CollectionID, &raw); err != nil {
			return nil, err
		}
		m.Ref = FromJSON(raw)
		all = append(all, &m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, nil
	}
	var missing *Match
	for _, m := range all {
		if !m.Ref.NamesFile {
			continue
		}
		if m.Ref.Find(roots) != "" {
			return m, nil
		}
		if missing == nil {
			missing = m
		}
	}
	if missing != nil {
		missing.Missing = true
		return missing, nil
	}
	return all[0], nil
}

// ErrNoTarget: the document records no file name, so there is nowhere to put its file.
var ErrNoTarget = errors.New("this document records no file name, so there is nowhere to put its file")

// Place puts the file src at the document's target (Target): moved when move (the app's own copy of an upload,
// on the same disk: no second copy), else copied through a temporary file in the target's folder, so a reader
// never sees half a file. Returns the target.
func Place(id int64, r Ref, src string, move bool) (string, error) {
	target := r.Target(id)
	if target == "" {
		return "", ErrNoTarget
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if move {
		if err := os.Rename(src, target); err == nil {
			return target, nil
		}
		// another disk: copy, then remove the source
	}
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(dir, ".attach-*")
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if move {
		os.Remove(src)
	}
	return target, nil
}

// Record notes where the file now is: meta.library_path set to the target's place in the library when it
// differs (as the reader's "Link the file" does). The rest of the meta, the text and the vectors are untouched.
func Record(ctx context.Context, q Querier, id int64, r Ref, target string) error {
	rel := paths.LibraryRel(target)
	if rel == "" || rel == r.LibraryPath {
		return nil
	}
	js, _ := json.Marshal(rel)
	_, err := q.Exec(ctx, `UPDATE documents SET meta = jsonb_set(meta, '{library_path}', $2::jsonb) WHERE id=$1`, id, string(js))
	return err
}
