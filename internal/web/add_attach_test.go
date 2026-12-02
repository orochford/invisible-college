package web

// Add documents and documents that lack their file (add_attach.go): a matching upload is attached, not answered
// as "already in the library"; a document with its file keeps the duplicate answer; other content is imported;
// zips are checked and queued for the importer; sizes, disk space and the token are checked.

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func atSHA(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func atZip(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	zw.Close()
	return buf.String()
}

var atVideo = "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom" + strings.Repeat("v", 900)

func atFixture(t *testing.T) (func(method, path, ctype, body string, hdr ...string) nwResp, *Server, string) {
	t.Helper()
	lib := t.TempDir()
	t.Setenv("DIXIE_LIBRARY", lib)
	missingPDF := wrPDF + "missing"
	presentPDF := wrPDF + "present"
	os.MkdirAll(filepath.Join(lib, "collections", "pursue-releases"), 0o755)
	os.WriteFile(filepath.Join(lib, "collections", "pursue-releases", "here.pdf"), []byte(presentPDF), 0o644)
	meta := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return strings.ReplaceAll(string(b), "'", "''")
	}
	_, s, do := wrFixture(t,
		"INSERT INTO collections(id, name, slug, source_url) VALUES(2, 'PURSUE releases', 'pursue-releases', 'https://www.war.gov/ufo/')",
		`INSERT INTO documents(id, title, source, kind, collection_id, meta) VALUES
		(30, 'FBI file 62-HQ-83894', 'file:a', 'pdf', 2, '`+meta(map[string]any{"sha256": atSHA(missingPDF),
			"library_path": "collections/pursue-releases/fbi/62-HQ-83894.pdf", "size": len(missingPDF)})+`'),
		(31, 'Here already', 'file:b', 'pdf', 2, '`+meta(map[string]any{"sha256": atSHA(presentPDF),
			"library_path": "collections/pursue-releases/here.pdf"})+`'),
		(32, 'DOD 112158018', 'file:c', 'video', 2, '`+meta(map[string]any{"sha256": atSHA(atVideo),
			"library_path": "collections/pursue-releases/videos/DOD_112158018.mp4", "size": len(atVideo)})+`')`,
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES (30, 0, '1', 'the text already here')")
	return do, s, lib
}

func TestAddUploadAttachesToDocumentWithoutItsFile(t *testing.T) {
	do, s, lib := atFixture(t)
	O := "application/octet-stream"
	missingPDF, presentPDF := wrPDF+"missing", wrPDF+"present"
	// from another site: refused before anything is saved
	if r := do("POST", "/add/upload?t=tok&name=x.pdf", O, missingPDF, "Origin", "http://evil"); r.Code != 403 {
		t.Errorf("origin: %d", r.Code)
	}
	// the missing file, under another name: attached
	r := do("POST", "/add/upload?t=tok&name=download%20(3).pdf&collection=Other", O, missingPDF)
	m := nwJSON(t, r.Body)
	if r.Code != 200 || m["status"] != "attached" || m["doc_id"] != 30.0 ||
		m["message"] != "Attached to an existing document: FBI file 62-HQ-83894" || m["title"] != "FBI file 62-HQ-83894" {
		t.Fatalf("attach: %d %s", r.Code, r.Body)
	}
	target := filepath.Join(lib, "collections", "pursue-releases", "fbi", "62-HQ-83894.pdf")
	if b, err := os.ReadFile(target); err != nil || string(b) != missingPDF {
		t.Errorf("not at its library place: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(s.Profile.Workspace, "uploads", "web", "*")); len(left) > 0 {
		t.Errorf("upload copies left: %v", left)
	}
	var coll int64
	var pages int
	s.Pool.QueryRow(t.Context(), "SELECT collection_id FROM documents WHERE id=30").Scan(&coll)
	s.Pool.QueryRow(t.Context(), "SELECT count(*) FROM doc_pages WHERE document_id=30").Scan(&pages)
	if coll != 2 || pages != 1 {
		t.Errorf("the document changed: collection %d, %d page(s)", coll, pages)
	}
	var queued int
	s.Pool.QueryRow(t.Context(), "SELECT count(*) FROM jobs WHERE kind='cli'").Scan(&queued)
	if queued != 0 {
		t.Errorf("an attached PDF queued %d job(s); its pages come from the file on demand", queued)
	}
	// the reader now shows the file
	if body := do("GET", "/doc/30?t=tok", "", "").Body; !strings.Contains(body, `"view": "pdf"`) || !strings.Contains(body, `"missing_file": false`) {
		t.Errorf("reader after attach: %s", anCut(body, 400))
	}
	// /add/status lists it as attached
	var st struct{ Jobs []map[string]any }
	json.Unmarshal([]byte(do("GET", "/add/status?t=tok", "", "").Body), &st)
	if len(st.Jobs) != 1 || st.Jobs[0]["status"] != "attached" || st.Jobs[0]["doc_id"] != 30.0 {
		t.Errorf("status: %v", st.Jobs)
	}
	// the same file again: its document has it now, so an ordinary duplicate
	if m := nwJSON(t, do("POST", "/add/upload?t=tok&name=again.pdf", O, missingPDF).Body); m["status"] != "duplicate" || m["doc_id"] != 30.0 {
		t.Errorf("again: %v", m)
	}
	// a document that has its file: the duplicate answer, as before
	if m := nwJSON(t, do("POST", "/add/upload?t=tok&name=here.pdf", O, presentPDF).Body); m["status"] != "duplicate" ||
		m["doc_id"] != 31.0 || m["message"] != "already in the library" {
		t.Errorf("present: %v", m)
	}
	// other content: imported as before
	if m := nwJSON(t, do("POST", "/add/upload?t=tok&name=other.pdf", O, wrPDF+"other").Body); m["status"] != "queued" {
		t.Errorf("other: %v", m)
	}
	// a video, which this page doesn't import, is taken as the missing file of a document; its keyframes are queued
	r = do("POST", "/add/upload?t=tok&name=DOD_112158018.mp4", O, atVideo)
	if m := nwJSON(t, r.Body); m["status"] != "attached" || m["doc_id"] != 32.0 {
		t.Fatalf("video: %d %s", r.Code, r.Body)
	}
	var argv string
	s.Pool.QueryRow(t.Context(), "SELECT args->>'argv' FROM jobs WHERE kind='cli' AND args->'argv'->>0='frames'").Scan(&argv)
	if argv != `["frames", "--doc", "32"]` {
		t.Errorf("keyframes job: %q", argv)
	}
	// a video that no document lacks: refused, nothing kept
	if r := do("POST", "/add/upload?t=tok&name=clip.mp4", O, atVideo+"x"); r.Code != 415 || !strings.Contains(r.Body, "not a supported file (.mp4)") {
		t.Errorf("other video: %d %s", r.Code, r.Body)
	}
	if left, _ := filepath.Glob(filepath.Join(s.Profile.Workspace, "uploads", "web", "*.mp4")); len(left) > 0 {
		t.Errorf("refused video kept: %v", left)
	}
}

func TestAddUploadLargerThanTheLimit(t *testing.T) {
	do, _, lib := atFixture(t)
	O := "application/octet-stream"
	missingPDF := wrPDF + "missing"
	t.Setenv("DIXIE_WEB_UPLOAD_MB", "0")
	// the page asks first
	if m := nwJSON(t, do("GET", fmt.Sprintf("/add/check?t=tok&name=a.pdf&size=%d", len(missingPDF)), "", "").Body); m["ok"] != true {
		t.Errorf("check, a document lacks a file of that size: %v", m)
	}
	m := nwJSON(t, do("GET", "/add/check?t=tok&name=a.pdf&size=12345", "", "").Body)
	if m["ok"] != false || !strings.Contains(m["error"].(string), "the limit is 0 MB per file. A larger file is taken only when") {
		t.Errorf("check, no such document: %v", m)
	}
	if r := do("GET", "/add/check?name=a.pdf&size=1", "", ""); r.Code == 200 && strings.Contains(r.Body, `"ok"`) {
		t.Errorf("check without the token: %d %s", r.Code, r.Body)
	}
	// a file of a size no document lacks: refused before it is read
	if r := do("POST", "/add/upload?t=tok&name=big.pdf", O, wrPDF+"big"); r.Code != 413 || !strings.Contains(r.Body, "missing file of a document") {
		t.Errorf("big: %d %s", r.Code, r.Body)
	}
	// the size matches but the content doesn't: refused after reading, nothing kept
	other := wrPDF + "MISSING"
	if r := do("POST", "/add/upload?t=tok&name=big.pdf", O, other); r.Code != 413 {
		t.Errorf("same size, other content: %d %s", r.Code, r.Body)
	}
	// the missing file itself: attached
	if m := nwJSON(t, do("POST", "/add/upload?t=tok&name=big.pdf", O, missingPDF).Body); m["status"] != "attached" {
		t.Errorf("big missing file: %v", m)
	}
	if _, err := os.Stat(filepath.Join(lib, "collections", "pursue-releases", "fbi", "62-HQ-83894.pdf")); err != nil {
		t.Error(err)
	}
}

func TestAddUploadZip(t *testing.T) {
	do, s, _ := atFixture(t)
	O := "application/octet-stream"
	z := atZip(t, map[string]string{"rel/62-HQ-83894.pdf": wrPDF + "missing", "rel/new.pdf": wrPDF + "new", "rel/setup.exe": "MZ"})
	r := do("POST", "/add/upload?t=tok&name=release-1.zip&collection=PURSUE%20releases&tags=pursue", O, z)
	m := nwJSON(t, r.Body)
	if r.Code != 200 || m["status"] != "queued" {
		t.Fatalf("zip: %d %s", r.Code, r.Body)
	}
	id := int64(m["id"].(float64))
	var args []byte
	s.Pool.QueryRow(t.Context(), "SELECT args FROM jobs WHERE id=$1", id).Scan(&args)
	var a struct {
		Argv   []string       `json:"argv"`
		Upload map[string]any `json:"upload"`
	}
	json.Unmarshal(args, &a)
	saved := filepath.Join(s.Profile.Workspace, "uploads", "web", "release-1.zip")
	want := []string{"import", saved, "--collection", "PURSUE releases", "--tag", "pursue", "--no-folder-tags", "--from-upload", "--created-by", "web upload"}
	if fmt.Sprint(a.Argv) != fmt.Sprint(want) || a.Upload["zip"] != true {
		t.Errorf("job: %v %v", a.Argv, a.Upload)
	}
	if b, err := os.ReadFile(saved); err != nil || string(b) != z {
		t.Errorf("zip not saved whole: %v", err)
	}
	// its progress, then its summary
	s.Pool.Exec(t.Context(), `UPDATE jobs SET status='running', progress='{"lines": ["[2/3] 62-HQ-83894.pdf: attached to doc 30"]}' WHERE id=$1`, id)
	var st struct{ Jobs []map[string]any }
	json.Unmarshal([]byte(do("GET", fmt.Sprintf("/add/status?t=tok&ids=%d", id), "", "").Body), &st)
	if len(st.Jobs) != 1 || st.Jobs[0]["status"] != "importing" || st.Jobs[0]["message"] != "[2/3] 62-HQ-83894.pdf: attached to doc 30" {
		t.Errorf("running: %v", st.Jobs)
	}
	s.Pool.Exec(t.Context(), `UPDATE jobs SET status='done', result='{"result": [
		{"path": "release-1.zip/rel/setup.exe", "status": "unsupported", "message": ".exe not supported"},
		{"path": "/w/rel/62-HQ-83894.pdf", "status": "attached", "doc_id": 30, "message": "attached to an existing document: FBI"},
		{"path": "/w/rel/new.pdf", "status": "imported", "doc_id": 40, "message": "1 page"}]}' WHERE id=$1`, id)
	json.Unmarshal([]byte(do("GET", fmt.Sprintf("/add/status?t=tok&ids=%d", id), "", "").Body), &st)
	if st.Jobs[0]["status"] != "done" || st.Jobs[0]["message"] != "1 attached, 1 imported as a new document, 1 skipped (skipped: setup.exe: .exe not supported)" {
		t.Errorf("done: %v", st.Jobs)
	}
	if status, msg := addZipResult([]any{}); status != "failed" || msg != "the zip held nothing to import" {
		t.Errorf("empty: %s %s", status, msg)
	}
}

func TestAddUploadZipRefusals(t *testing.T) {
	do, s, _ := atFixture(t)
	O := "application/octet-stream"
	web := filepath.Join(s.Profile.Workspace, "uploads", "web")
	nothingKept := func(what string) {
		t.Helper()
		if left, _ := filepath.Glob(filepath.Join(web, "*")); len(left) > 0 {
			t.Errorf("%s: files kept %v", what, left)
		}
	}
	// zip slip
	r := do("POST", "/add/upload?t=tok&name=evil.zip", O, atZip(t, map[string]string{"ok.pdf": wrPDF, "../../etc/evil.pdf": wrPDF}))
	if r.Code != 422 || !strings.Contains(r.Body, "would land outside the folder") {
		t.Errorf("zip slip: %d %s", r.Code, r.Body)
	}
	nothingKept("zip slip")
	r = do("POST", "/add/upload?t=tok&name=abs.zip", O, atZip(t, map[string]string{"/etc/evil.pdf": wrPDF}))
	if r.Code != 422 || !strings.Contains(r.Body, "absolute path") {
		t.Errorf("absolute: %d %s", r.Code, r.Body)
	}
	// the zip size limit
	t.Setenv("DIXIE_WEB_ZIP_MB", "0")
	if r := do("POST", "/add/upload?t=tok&name=r.zip", O, atZip(t, map[string]string{"a.pdf": wrPDF})); r.Code != 413 ||
		!strings.Contains(r.Body, "a zip may be up to 0 MB. Unpack it on your computer") {
		t.Errorf("zip limit: %d %s", r.Code, r.Body)
	}
	os.Unsetenv("DIXIE_WEB_ZIP_MB")
	// disk space: for the upload itself, then for what it unpacks to
	old := addFreeBytes
	t.Cleanup(func() { addFreeBytes = old })
	addFreeBytes = func(string) (int64, error) { return 1 << 20, nil }
	if r := do("POST", "/add/upload?t=tok&name=r.zip", O, atZip(t, map[string]string{"a.pdf": wrPDF})); r.Code != 507 ||
		!strings.Contains(r.Body, "not enough disk space") {
		t.Errorf("disk: %d %s", r.Code, r.Body)
	}
	bomb := atZip(t, map[string]string{"a.txt": strings.Repeat("0", 20<<20)}) // 20 MB of zeros, a few KB zipped
	addFreeBytes = func(string) (int64, error) { return addFreeMargin + 1<<20, nil }
	if r := do("POST", "/add/upload?t=tok&name=r.zip", O, bomb); r.Code != 422 || !strings.Contains(r.Body, "not enough disk space: this needs 21 MB and the disk has 538 MB free") {
		t.Errorf("unpacked size: %d %s", r.Code, r.Body)
	}
	nothingKept("refusals")
	// not a zip after all
	addFreeBytes = old
	if r := do("POST", "/add/upload?t=tok&name=broken.zip", O, "PK\x03\x04"+strings.Repeat("x", 100)); r.Code != 422 ||
		!strings.Contains(r.Body, "not a zip archive that can be read") {
		t.Errorf("broken: %d %s", r.Code, r.Body)
	}
}
