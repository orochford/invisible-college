package web

// A document whose file is not on this computer. The starter pack ships documents without their files (only
// meta.library_path, the place the file would have in the library), and a moved or deleted file leaves only the
// recorded path. The reader then says so plainly, still shows the text (a video's transcript), points to the
// source when one is known, and lets the user link the file again: POST /doc/<id>/relink with the file, which is
// checked against the fingerprint recorded at import (meta.sha256) and copied to where the document expects it.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/paths"
)

// rdRelinkMax is the largest file a relink accepts (a long video).
const rdRelinkMax = 16 << 30

// rdBase is the last part of a recorded path, whichever OS recorded it (C:\Users\me\clip.mp4 or /home/me/clip.mp4).
func rdBase(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

// rdExpectedName is the file name the document's meta records, found on disk or not.
func rdExpectedName(m rdMeta) string {
	for _, k := range []string{"library_path", "original_path", "file_name"} {
		if b := rdBase(m.str(k)); b != "" {
			return b
		}
	}
	return ""
}

// rdView is the viewer for a found file: by its extension, else by the document's kind (a video saved without
// an extension is still a video).
func rdView(path, kind string) string {
	v := rdViewKind(path)
	if path != "" && v == "text" && (kind == "video" || kind == "image") {
		return kind
	}
	return v
}

// rdExpectView is the viewer the document would have if its file were here.
func rdExpectView(m rdMeta, kind string) string {
	name := rdExpectedName(m)
	if v := rdViewKind(name); v != "text" {
		return v
	}
	if name != "" && (kind == "video" || kind == "image" || kind == "pdf") {
		return kind
	}
	return "text"
}

// rdMissingFile: the meta names a file (an absolute path from the import, or a place in the library) and it is
// not found.
func rdMissingFile(m rdMeta, path string) bool {
	return path == "" && (rdTruthy(m.o.get("original_path")) || m.str("library_path") != "")
}

// rdRelinkTarget is where a relinked file goes: its place in the library when the meta records one, else a
// folder of its own in the library. "" when no file name is known.
func rdRelinkTarget(id int64, m rdMeta) string {
	if p := paths.LibraryAbs(m.str("library_path")); p != "" {
		return p
	}
	name := rdExpectedName(m)
	if name == "" || name == "." || name == ".." || paths.Library() == "" {
		return ""
	}
	return filepath.Join(paths.Library(), "relinked", strconv.FormatInt(id, 10), name)
}

// rdMissingInfo is what the page needs to explain a missing file: the viewer it would have, the file's name,
// where to get it (the document's URL, else its collection's source page), and where a relinked copy goes.
func rdMissingInfo(id int64, kind string, m rdMeta, path, docURL, collURL string) grObj {
	if !rdMissingFile(m, path) {
		return nil
	}
	src := docURL
	if !strings.HasPrefix(src, "http://") && !strings.HasPrefix(src, "https://") {
		src = collURL
	}
	if !strings.HasPrefix(src, "http://") && !strings.HasPrefix(src, "https://") {
		src = ""
	}
	return grObj{{"expect", rdExpectView(m, kind)}, {"expect_name", rdExpectedName(m)}, {"source_url", src},
		{"save_to", rdRelinkTarget(id, m)}, {"checked", m.str("sha256") != ""}}
}

// rdMediaType is the Content-Type a whole file is served with: by extension, else by its first bytes (a video
// or image saved without an extension); "" for anything else.
func rdMediaType(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if m := rdImageTypes[ext]; m != "" {
		return m
	}
	if m := rdVideoTypes[ext]; m != "" {
		return m
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	m := http.DetectContentType(head[:n])
	if strings.HasPrefix(m, "video/") || strings.HasPrefix(m, "image/") {
		return m
	}
	return ""
}

// readerRelink takes the document's file from the user (multipart field "file"), checks it and copies it to
// where the document expects it. JSON {"ok": true} or {"error": "..."}.
func (s *Server) readerRelink(w http.ResponseWriter, r *http.Request, id int64) {
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		w.Write([]byte(grDumps(grObj{{"error", msg}})))
	}
	if !s.SameOrigin(r) {
		fail(http.StatusForbidden, "forbidden: needs the token and this site's own page")
		return
	}
	ctx := r.Context()
	var raw []byte
	err := s.Pool.QueryRow(ctx, "SELECT meta FROM documents WHERE id=$1", id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(http.StatusNotFound, fmt.Sprintf("no document %d", id))
		return
	}
	if err != nil {
		fail(http.StatusInternalServerError, "database error: "+err.Error())
		return
	}
	m := rdParseMeta(raw)
	if s.rdSourceFile(m, s.readerRoots()) != "" {
		fail(http.StatusConflict, "The file is already on this computer. Reload the page.")
		return
	}
	target := rdRelinkTarget(id, m)
	if target == "" {
		fail(http.StatusBadRequest, "This document records no file name, so there is nothing to link.")
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		fail(http.StatusBadRequest, "Send the file as a form upload.")
		return
	}
	var part interface {
		io.Reader
		FileName() string
	}
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		if p.FormName() == "file" {
			part = p
			break
		}
	}
	if part == nil {
		fail(http.StatusBadRequest, "No file was sent.")
		return
	}
	want := strings.ToLower(filepath.Ext(rdBase(target)))
	if got := strings.ToLower(filepath.Ext(rdBase(part.FileName()))); want != "" && got != want {
		fail(http.StatusBadRequest, "Choose a "+want+" file: this document's file is "+rdBase(target)+".")
		return
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fail(http.StatusInternalServerError, "Could not make the folder "+dir+": "+err.Error())
		return
	}
	tmp, err := os.CreateTemp(dir, ".relink-*")
	if err != nil {
		fail(http.StatusInternalServerError, "Could not write in "+dir+": "+err.Error())
		return
	}
	done := false
	defer func() {
		if !done {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(part, rdRelinkMax+1))
	if err != nil {
		fail(http.StatusBadRequest, "The upload stopped: "+err.Error())
		return
	}
	if n > rdRelinkMax {
		fail(http.StatusRequestEntityTooLarge, "The file is too large.")
		return
	}
	if n == 0 {
		fail(http.StatusBadRequest, "The file is empty.")
		return
	}
	if sum := strings.ToLower(m.str("sha256")); sum != "" && hex.EncodeToString(h.Sum(nil)) != sum {
		fail(http.StatusUnprocessableEntity, "This is not the same file: its fingerprint (SHA-256) differs from the one "+
			"recorded when the document was imported. Use the original file, not a converted copy.")
		return
	}
	if err := tmp.Close(); err != nil {
		fail(http.StatusInternalServerError, err.Error())
		return
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		fail(http.StatusInternalServerError, "Could not save the file: "+err.Error())
		return
	}
	done = true
	if rel := paths.LibraryRel(target); rel != "" && rel != m.str("library_path") {
		js, _ := json.Marshal(rel)
		if _, err := s.Pool.Exec(ctx, `UPDATE documents SET meta = jsonb_set(meta, '{library_path}', $2::jsonb) WHERE id=$1`,
			id, string(js)); err != nil {
			fail(http.StatusInternalServerError, "The file was saved at "+target+", but the document could not be updated: "+err.Error())
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(grDumps(grObj{{"ok", true}, {"saved_to", target}})))
}
