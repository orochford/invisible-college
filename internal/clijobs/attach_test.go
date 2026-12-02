package clijobs

// The importer and documents that lack their file: a file whose content matches one is attached to it (put at its
// library place and recorded, nothing read or embedded again); a document that has its file keeps today's
// duplicate answer; other files are imported. A zip from an upload is unpacked, its unreadable entries named,
// the zip removed and the attached files moved, not copied.

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func attachText(n int) string {
	return strings.Repeat("A witness saw a bright disc hover over the river for ten minutes. ", 8) + strings.Repeat("x", n)
}

func shaOf(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func attachFixture(t *testing.T) (*tdb, *Env, *[]string) {
	t.Helper()
	d := newDB(t)
	t.Setenv("DIXIE_LIBRARY", d.WS)
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3") // the fake worker embeds; never an online service in tests
	fm := newFakeModel(t, d, nil)
	fw := newFakeWorker(t)
	var lines []string
	env := importEnv(t, d, fm, fw, &lines)
	present := filepath.Join(d.WS, "collections", "pursue-releases", "here.txt")
	os.MkdirAll(filepath.Dir(present), 0o755)
	os.WriteFile(present, []byte(attachText(2)), 0o644)
	d.exec(t, "INSERT INTO collections(id, name, slug, source_url) VALUES(7, 'PURSUE releases', 'pursue-releases', 'https://www.war.gov/ufo/')")
	d.exec(t, `INSERT INTO documents(id, title, source, kind, collection_id, meta) VALUES
		(70, 'Missing one', 'file:a', 'text', 7, jsonb_build_object('sha256', $1::text, 'library_path', 'collections/pursue-releases/rel1/missing.txt')),
		(71, 'Present one', 'file:b', 'text', 7, jsonb_build_object('sha256', $2::text, 'library_path', 'collections/pursue-releases/here.txt'))`,
		shaOf(attachText(1)), shaOf(attachText(2)))
	d.exec(t, "INSERT INTO doc_pages(document_id, idx, label, text) VALUES (70, 0, '1', 'the text already here')")
	return d, env, &lines
}

func TestImportAttachesToDocumentsWithoutTheirFile(t *testing.T) {
	d, env, lines := attachFixture(t)
	drop := filepath.Join(t.TempDir(), "downloads")
	os.MkdirAll(drop, 0o755)
	os.WriteFile(filepath.Join(drop, "renamed.txt"), []byte(attachText(1)), 0o644) // the missing one's content
	os.WriteFile(filepath.Join(drop, "copy-of-here.txt"), []byte(attachText(2)), 0o644)
	os.WriteFile(filepath.Join(drop, "new.txt"), []byte(attachText(3)), 0o644)
	res, err := Run(t.Context(), env, []string{"import", drop, "--no-folder-tags"})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]map[string]any{}
	for _, x := range res["result"].([]any) {
		m := map[string]any{}
		for _, kv := range x.(jdict) {
			m[kv.K] = kv.V
		}
		by[filepath.Base(m["path"].(string))] = m
	}
	if r := by["renamed.txt"]; r["status"] != "attached" || r["doc_id"] != int64(70) ||
		r["message"] != "attached to an existing document: Missing one" {
		t.Errorf("attached: %v", r)
	}
	if r := by["copy-of-here.txt"]; r["status"] != "duplicate" || r["doc_id"] != int64(71) {
		t.Errorf("present: %v", r)
	}
	if r := by["new.txt"]; r["status"] != "imported" {
		t.Errorf("new: %v", r)
	}
	target := filepath.Join(d.WS, "collections", "pursue-releases", "rel1", "missing.txt")
	if b, err := os.ReadFile(target); err != nil || string(b) != attachText(1) {
		t.Errorf("not at its library place: %v", err)
	}
	if _, err := os.Stat(filepath.Join(drop, "renamed.txt")); err != nil {
		t.Error("a folder import must copy, not move, the person's own file")
	}
	var pages, docs int
	d.Pool.QueryRow(t.Context(), "SELECT count(*) FROM doc_pages WHERE document_id=70").Scan(&pages)
	d.Pool.QueryRow(t.Context(), "SELECT count(*) FROM documents").Scan(&docs)
	if pages != 1 || docs != 3 {
		t.Errorf("re-read or duplicated: %d page(s), %d document(s)", pages, docs)
	}
	joined := strings.Join(*lines, "\n")
	if !strings.Contains(joined, "renamed.txt: attached to doc 70") || !strings.Contains(joined, "1 attached to documents that lacked their file") {
		t.Errorf("output:\n%s", joined)
	}
	// once attached, the same file again is an ordinary duplicate
	res, err = Run(t.Context(), env, []string{"import", filepath.Join(drop, "renamed.txt")})
	if err != nil {
		t.Fatal(err)
	}
	if r := res["result"].([]any)[0].(jdict); r[1].V != "duplicate" {
		t.Errorf("second time: %v", r)
	}
}

func writeZip(t *testing.T, p string, files map[string]string) {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	f.Close()
}

func TestImportZipFromUpload(t *testing.T) {
	d, env, _ := attachFixture(t)
	up := filepath.Join(d.WS, "uploads", "web")
	os.MkdirAll(up, 0o755)
	z := filepath.Join(up, "release-1.zip")
	writeZip(t, z, map[string]string{"rel/DOD_1.txt": attachText(1), "rel/new.txt": attachText(4), "rel/setup.exe": "MZ",
		"__MACOSX/._DOD_1.txt": "junk"})
	res, err := Run(t.Context(), env, []string{"import", z, "--no-folder-tags", "--from-upload", "--created-by", "web upload"})
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]string{}
	for _, x := range res["result"].([]any) {
		r := x.(jdict)
		st[filepath.Base(r[0].V.(string))] = r[1].V.(string) + " " + r[8].V.(string)
	}
	if !strings.HasPrefix(st["DOD_1.txt"], "attached") || !strings.HasPrefix(st["new.txt"], "imported") ||
		st["setup.exe"] != "unsupported .exe not supported" || len(st) != 3 {
		t.Errorf("results: %v", st)
	}
	if _, err := os.Stat(z); err == nil {
		t.Error("the uploaded zip is kept after unpacking")
	}
	unpacked := filepath.Join(d.WS, "collections", "imports", "release-1", "rel")
	if _, err := os.Stat(filepath.Join(unpacked, "DOD_1.txt")); err == nil {
		t.Error("an attached file from an upload is copied, not moved")
	}
	if _, err := os.Stat(filepath.Join(unpacked, "new.txt")); err != nil {
		t.Error("the new document's file is gone")
	}
	if b, _ := os.ReadFile(filepath.Join(d.WS, "collections", "pursue-releases", "rel1", "missing.txt")); string(b) != attachText(1) {
		t.Error("not attached")
	}
}

func TestUnzipLimits(t *testing.T) {
	dir := t.TempDir()
	slip := filepath.Join(dir, "slip.zip")
	writeZip(t, slip, map[string]string{"ok.txt": "a", "../../evil.txt": "b"})
	if _, _, err := safeUnzipReport(slip, filepath.Join(dir, "out"), unzipLimits{}); err == nil || !strings.Contains(err.Error(), "would escape the folder") {
		t.Errorf("zip slip: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "evil.txt")); err == nil {
		t.Error("zip slip wrote outside")
	}
	many := filepath.Join(dir, "many.zip")
	writeZip(t, many, map[string]string{"a.txt": "a", "b.txt": "b", "c.txt": "c"})
	if _, _, err := safeUnzipReport(many, filepath.Join(dir, "out2"), unzipLimits{MaxFiles: 2}); err == nil || !strings.Contains(err.Error(), "holds 3 files") {
		t.Errorf("file cap: %v", err)
	}
	files, skipped, err := safeUnzipReport(many, filepath.Join(dir, "out3"), unzipLimits{MaxFiles: 3, FreeFor: dir})
	if err != nil || len(files) != 3 || len(skipped) != 0 {
		t.Errorf("within limits: %v %v %v", files, skipped, err)
	}
}
