package clijobs

import "dixie/internal/paths"

// setLibraryPaths adds meta.library_path (and meta.library_frames, one per frame) beside original_path and
// frames when the files lie under the library root (internal/paths/library.go), so the document's files are
// found again after the install moves. Absolute paths are kept as they were.
func setLibraryPaths(meta map[string]any) {
	if p, _ := meta["original_path"].(string); p != "" {
		if rel := paths.LibraryRel(p); rel != "" {
			meta["library_path"] = rel
		}
	}
	if fs, ok := meta["frames"].([]any); ok && len(fs) > 0 {
		rel := make([]any, len(fs))
		any := false
		for i, f := range fs {
			s, _ := f.(string)
			r := paths.LibraryRel(s)
			rel[i] = r
			any = any || r != ""
		}
		if any {
			meta["library_frames"] = rel
		}
	}
}
