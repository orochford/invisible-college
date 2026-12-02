package web

// Add documents and the documents that lack their file. The starter pack ships its PURSUE and AARO documents as
// text only (meta.sha256 and meta.library_path, no file); war.gov and AARO refuse automated downloads, so the
// person downloads the files or release zips in a browser and adds them here. An uploaded file whose content
// matches such a document is attached to it (internal/docfile: saved at the document's place in the library and
// recorded there, as the reader's "Link the file" does) instead of being answered as "already in the library".
// A zip is saved as uploaded and imported by the importer (`import <zip> --from-upload`), which attaches what
// matches, imports the rest as new documents and names what it leaves out.
//
// Sizes: an ordinary file may be up to addMaxMB (DIXIE_WEB_UPLOAD_MB, 200 MB); a zip up to addZipMaxMB
// (DIXIE_WEB_ZIP_MB, 8 GB). A larger file is taken only when a document lacking its file records that exact
// size (meta.size), and then only if its content matches; GET /add/check?size=N says beforehand.

import (
	"archive/zip"
	"context"
	"fmt"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"dixie/internal/docfile"
	"dixie/internal/extract"
	"dixie/internal/jobs"
	"dixie/internal/localmodels"
)

// addZipMaxMB is DIXIE_WEB_ZIP_MB (default 8192): the largest zip an upload takes, and the largest file taken as
// the missing file of a document.
func addZipMaxMB() int64 {
	if n, ok := pyInt(os.Getenv("DIXIE_WEB_ZIP_MB")); ok && n >= 0 {
		return n
	}
	return 8192
}

// addZipMaxFiles is the most files a zip may hold.
const addZipMaxFiles = 20000

// addFreeMargin is what an upload leaves free on the disk at least.
const addFreeMargin = int64(512) << 20

// addFreeBytes is the free space on a folder's disk; tests replace it.
var addFreeBytes = localmodels.FreeBytes

// addMissingOfSize: some document whose file is not on this computer records this exact size (meta.size), so a
// file of that size may be its file.
func (s *Server) addMissingOfSize(ctx context.Context, size int64) (bool, error) {
	rows, err := s.Pool.Query(ctx, `SELECT meta FROM documents WHERE meta ? 'sha256' AND meta->>'size' = $1`, strconv.FormatInt(size, 10))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	roots := s.readerRoots()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		if docfile.FromJSON(raw).Missing(roots) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// addIsZip: the name says zip (EPUB and Office files are zips too, but say so).
func addIsZip(name string) bool { return strings.EqualFold(addSuffix(name), ".zip") }

// addTooBig is the reason a file of this size is refused before it is sent ("" = it may be sent).
func (s *Server) addTooBig(ctx context.Context, name string, length int64) (string, error) {
	maxMB, zipMB := addMaxMB(), addZipMaxMB()
	mb := strconv.FormatFloat(float64(length)/1048576, 'f', 0, 64)
	if addIsZip(name) {
		if length > zipMB*1024*1024 {
			return fmt.Sprintf("too big: %s MB; a zip may be up to %d MB. Unpack it on your computer and drop the files in "+
				"instead: they are matched to their documents in the same way", mb, zipMB), nil
		}
		return "", nil
	}
	if length <= maxMB*1024*1024 {
		return "", nil
	}
	if length <= zipMB*1024*1024 {
		ok, err := s.addMissingOfSize(ctx, length)
		if err != nil || ok {
			return "", err
		}
	}
	return fmt.Sprintf("too big: %s MB; the limit is %d MB per file. A larger file is taken only when it is the "+
		"missing file of a document in the library, and this one is not", mb, maxMB), nil
}

// GET /add/check?name=N&size=B -> {ok: true} or {ok: false, error}: whether an upload of that size will be taken
// (the page asks before sending a file larger than the ordinary limit).
func (s *Server) addCheck(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	size, ok := pyInt(pyLastQ(r, "size", ""))
	if !ok || size < 0 {
		nwBad(w, r, http.StatusBadRequest, "size must be a number of bytes")
		return
	}
	why, err := s.addTooBig(r.Context(), pyLastQ(r, "name", ""), size)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if why != "" {
		nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", false}, {"error", why}})
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}})
}

// addNoRoom is the reason an upload of this many bytes can't be saved in folder ("" = room enough).
func addNoRoom(folder string, need int64) string {
	free, err := addFreeBytes(folder)
	if err != nil || free >= need+addFreeMargin {
		return ""
	}
	return "not enough disk space: this needs " + dsBytes(need) + " and the disk has " + dsBytes(free) +
		" free. Free some space and try again"
}

// addZipCheck reads a saved zip's table of contents: the files it holds and their unpacked size, or the reason it
// is refused (not a zip, an entry that would land outside the folder it is unpacked into, too many files, too
// large to unpack on this disk).
func addZipCheck(p string) (int, int64, string) {
	zr, err := zip.OpenReader(p)
	if err != nil && zr == nil {
		return 0, 0, "this is not a zip archive that can be read (" + err.Error() + ")"
	}
	defer zr.Close()
	n, total := 0, int64(0)
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		name := strings.ReplaceAll(f.Name, `\`, "/")
		if strings.HasPrefix(name, "/") || (len(name) > 1 && name[1] == ':') {
			return 0, 0, "refused: the entry " + f.Name + " has an absolute path"
		}
		for _, part := range strings.Split(path.Clean(name), "/") {
			if part == ".." {
				return 0, 0, "refused: the entry " + f.Name + " would land outside the folder the zip is unpacked into"
			}
		}
		n++
		total += int64(f.UncompressedSize64)
	}
	if n == 0 {
		return 0, 0, "the zip holds no files"
	}
	if n > addZipMaxFiles {
		return 0, 0, fmt.Sprintf("the zip holds %d files; at most %d are taken at once. Unpack it and add the files in smaller groups",
			n, addZipMaxFiles)
	}
	return n, total, ""
}

// addAttach puts an uploaded file (tmp, the app's own copy) at the document's place, records it, queues a
// video's keyframes, and answers as the upload's job (kind upload.attached, finished).
func (s *Server) addAttach(w http.ResponseWriter, r *http.Request, tmp, name string, m *docfile.Match, coll *string, tags []string, size int64) {
	ctx := r.Context()
	target, err := docfile.Place(m.ID, m.Ref, tmp, true)
	if err != nil {
		anServerErr(w, fmt.Errorf("attach the file to document %d: %w", m.ID, err))
		return
	}
	if err := docfile.Record(ctx, s.Pool, m.ID, m.Ref, target); err != nil {
		anServerErr(w, fmt.Errorf("the file was saved at %s, but document %d could not be updated: %w", target, m.ID, err))
		return
	}
	if extract.Video[extract.Suffix(target)] { // the pack drops keyframes: make them again, in the background
		s.queue().EnqueueOpts(ctx, "cli", map[string]any{"argv": []string{"frames", "--doc", strconv.FormatInt(m.ID, 10)}},
			"web upload", jobs.Opts{MaxAttempts: 1, Priority: 150})
	}
	msg := "Attached to an existing document: " + m.Title
	args := map[string]any{"upload": addUploadMeta(name, coll, tags, false, size)}
	res := map[string]any{"summary": msg, "status": "attached", "doc_id": m.ID, "message": msg, "title": m.Title}
	var id int64
	var at time.Time
	if err := s.Pool.QueryRow(ctx, `INSERT INTO jobs(kind, args, status, result, created_by, started_at, finished_at, max_attempts)
		VALUES('upload.attached', $1, 'done', $2, 'web upload', now(), now(), 1) RETURNING id, created_at`,
		args, res).Scan(&id, &at); err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"id", id}, {"at", epochOf(at)}, {"status", "attached"}, {"doc_id", m.ID},
		{"message", msg}, {"name", name}, {"collection", coll}, {"tags", tags}, {"process", false}, {"path", nil},
		{"title", m.Title}})
}

// addZipResult is a finished zip import in one status and a line of counts: "312 attached, 4 imported as new
// documents, 2 skipped (setup.exe: .exe not supported)".
func addZipResult(files []any) (string, string) {
	c := map[string]int{}
	var skipped, failed []string
	for _, x := range files {
		f := anJobj(x)
		st := nwStrOf(f.Get("status"))
		c[st]++
		what := path.Base(strings.ReplaceAll(nwStrOf(f.Get("path")), `\`, "/")) + ": " + nwStrOf(f.Get("message"))
		switch st {
		case "unsupported":
			skipped = append(skipped, what)
		case "failed":
			failed = append(failed, what)
		}
	}
	var parts []string
	add := func(n int, one, many string) {
		if n == 1 {
			parts = append(parts, "1 "+one)
		} else if n > 1 {
			parts = append(parts, strconv.Itoa(n)+" "+many)
		}
	}
	add(c["attached"], "attached", "attached")
	add(c["imported"], "imported as a new document", "imported as new documents")
	add(c["duplicate"], "already in the library", "already in the library")
	add(c["unsupported"], "skipped", "skipped")
	add(c["failed"], "failed", "failed")
	if len(parts) == 0 {
		return "failed", "the zip held nothing to import"
	}
	msg := strings.Join(parts, ", ")
	if len(skipped) > 0 {
		msg += " (skipped: " + anCut(strings.Join(skipped, "; "), 200) + ")"
	}
	if len(failed) > 0 {
		msg += " (failed: " + anCut(strings.Join(failed, "; "), 200) + ")"
	}
	status := "done"
	if c["attached"]+c["imported"]+c["duplicate"] == 0 {
		status = "failed"
	}
	return status, msg
}
