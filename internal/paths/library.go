package paths

import (
	"os"
	"path/filepath"
	"strings"
)

// The library-root scheme. A document's file was recorded only as an absolute host path (meta.original_path,
// meta.frames), which breaks when the install moves to another machine, user or OS. Now the importer also
// records meta.library_path (and meta.library_frames): the same file relative to Library(), with forward
// slashes. Readers try library_path first and fall back to original_path; nothing removes original_path.
// `dixie paths backfill` adds library_path to existing documents whose original_path lies under the library
// root (an additive JSON key, idempotent, --dry-run first).

// LibraryRel is p relative to the library root (forward slashes), or "" when p is not under it.
func LibraryRel(p string) string { return relUnder(Library(), p) }

func relUnder(root, p string) string {
	if root == "" || p == "" || !filepath.IsAbs(p) {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(rel)
}

// LibraryRelFrom is p relative to an explicit root (the backfill names the old root).
func LibraryRelFrom(root, p string) string { return relUnder(root, p) }

// LibraryAbs is a library_path made absolute under the library root ("" for an unsafe path: absolute, or
// climbing out with "..").
func LibraryAbs(rel string) string {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, `\`) || filepath.IsAbs(rel) {
		return ""
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." {
			return ""
		}
	}
	return filepath.Join(Library(), filepath.FromSlash(rel))
}

// ResolveDocFile is the file a document's meta names: library_path under the library root when that file
// exists, else original_path when it exists, else "".
func ResolveDocFile(libraryPath, originalPath string) string {
	if p := LibraryAbs(libraryPath); p != "" {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	if originalPath != "" {
		if st, err := os.Stat(originalPath); err == nil && st.Mode().IsRegular() {
			return originalPath
		}
	}
	return ""
}
