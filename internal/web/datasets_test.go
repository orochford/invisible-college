package web

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"dixie/internal/datasets"
)

func TestDatasetsPagePerArea(t *testing.T) {
	_, _, ts := anFixture(t, "sightings", "uap-stats", "sky")
	page := startGet(t, ts, "/system/datasets?t=tok")
	for id, want := range map[string]bool{"bluebook": true, "geipan": true, "nuforc": true, "nara-uap": true, "skydata": true,
		"refcounts": true, "starter": true, "gbif": false} {
		if strings.Contains(page, `data-dataset="`+id+`"`) != want {
			t.Errorf("UAP: %s shown %v", id, !want)
		}
	}
	for _, s := range []string{"Download &amp; import", "Keep up to date (weekly)", "CC BY 4.0", "US Government work", "Key needed",
		`name="file"`, "step=starter"} {
		if !strings.Contains(page, s) {
			t.Errorf("UAP page lacks %q", s)
		}
	}
	if !strings.Contains(page, `data-slug="datasets"`) {
		t.Error("no menu entry")
	}
	cs, _, ts2 := anFixture(t, "sightings", "creatures")
	cs.Profile.Name = "cryptozoology"
	page = startGet(t, ts2, "/system/datasets?t=tok")
	if !strings.Contains(page, `data-dataset="gbif"`) || strings.Contains(page, `data-dataset="bluebook"`) ||
		strings.Contains(page, `data-dataset="starter"`) || !strings.Contains(page, "Known-animal check in System → Analyses") {
		t.Errorf("Bestiary page wrong")
	}
	if code, loc := anPost(t, ts2, "/system/datasets", url.Values{"do": {"run"}, "id": {"nuforc"}}, true); code != 303 ||
		!strings.Contains(loc, "no such data set") {
		t.Errorf("nuforc in the Bestiary: %d %s", code, loc)
	}
	es, _, ts3 := anFixture(t, "texts")
	es.Profile.Name = "esoteric"
	if page = startGet(t, ts3, "/system/datasets?t=tok"); !strings.Contains(page, "No third-party data sets are offered") {
		t.Error("esoteric: no empty state")
	}
}

func TestDatasetsRunUploadAndAuto(t *testing.T) {
	s, pool, ts := anFixture(t, "sightings", "uap-stats", "sky")
	ctx := context.Background()
	if code, _ := anPost(t, ts, "/system/datasets", url.Values{"do": {"run"}, "id": {"nara-uap"}}, false); code != 403 {
		t.Errorf("without Origin: %d", code)
	}
	code, loc := anPost(t, ts, "/system/datasets", url.Values{"do": {"run"}, "id": {"nara-uap"}}, true)
	if code != 303 || !strings.Contains(loc, "queued (job ") {
		t.Fatalf("run: %d %s", code, loc)
	}
	js := anJobs(t, pool)
	if len(js) != 1 || strings.Join(js[0].Argv, " ") != "catalog nara-uap" || js[0].By != "web" {
		t.Fatalf("queued %+v", js)
	}
	var tag string
	pool.QueryRow(ctx, "SELECT args->>'dataset' FROM jobs WHERE id=$1", js[0].ID).Scan(&tag)
	if tag != "nara-uap" {
		t.Errorf("args.dataset %q", tag)
	}
	if _, loc := anPost(t, ts, "/system/datasets", url.Values{"do": {"run"}, "id": {"nara-uap"}}, true); !strings.Contains(loc, "already waiting or running") {
		t.Errorf("second click: %s", loc)
	}
	if page := startGet(t, ts, "/system/datasets?t=tok"); !strings.Contains(page, `<span class="pill dot muted">waiting</span>`) ||
		!strings.Contains(page, "Running…") {
		t.Error("the queued run is not shown")
	}
	// a failed run says so in words; a done one shows its summary and the source's date
	pool.Exec(ctx, "UPDATE jobs SET status='failed', error='HTTP 503 from https://example', finished_at=now() WHERE id=$1", js[0].ID)
	if page := startGet(t, ts, "/system/datasets?t=tok"); !strings.Contains(page, "HTTP 503 from https://example") ||
		!strings.Contains(page, "Nothing already imported was lost") {
		t.Error("the failure is not explained")
	}
	pool.Exec(ctx, `INSERT INTO jobs(kind, args, status, created_by, finished_at, result) VALUES('cli', '{"argv": ["catalog", "nara-uap"]}',
		'done', 'cli', now(), '{"summary": "3 new and 0 updated item(s)", "result": {"source_updated": "2026-09-28"}}')`)
	if page := startGet(t, ts, "/system/datasets?t=tok"); !strings.Contains(page, "3 new and 0 updated item(s)") ||
		!strings.Contains(page, "2026-09-28") {
		t.Error("the done run or the source date is not shown")
	}
	// keep up to date: only where offered
	if _, loc := anPost(t, ts, "/system/datasets", url.Values{"do": {"auto"}, "id": {"bluebook"}, "on": {"1"}}, true); !strings.HasPrefix(loc, "/system/datasets?") ||
		!strings.Contains(loc, "cannot be kept up to date") {
		t.Errorf("bluebook auto: %s", loc)
	}
	if _, loc := anPost(t, ts, "/system/datasets", url.Values{"do": {"auto"}, "id": {"skydata"}, "on": {"1"}}, true); !strings.Contains(loc, "checked weekly") {
		t.Errorf("skydata auto: %s", loc)
	}
	if on := datasets.AutoOn(ctx, pool); !on["skydata"] || len(on) != 1 {
		t.Errorf("auto on: %v", on)
	}
	// GEIPAN: the CSV uploaded is saved in the workspace and its import queued
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("t", "tok")
	mw.WriteField("do", "upload")
	mw.WriteField("id", "geipan")
	fw, _ := mw.CreateFormFile("file", "cas.csv")
	fw.Write([]byte("id;nom\n1;X\n"))
	mw.Close()
	req, _ := http.NewRequest("POST", ts.URL+"/system/datasets?t=tok", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", ts.URL)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	js = anJobs(t, pool)
	last := js[len(js)-1]
	if len(last.Argv) != 3 || last.Argv[1] != "geipan" || !strings.HasPrefix(last.Argv[2], s.Profile.Workspace) {
		t.Fatalf("geipan upload queued %v", last.Argv)
	}
	if b, err := os.ReadFile(last.Argv[2]); err != nil || !strings.Contains(string(b), "1;X") {
		t.Errorf("uploaded file: %v", err)
	}
}

func TestDatasetsAuto(t *testing.T) {
	s, pool, _ := anFixture(t, "sightings", "uap-stats", "sky")
	ctx := context.Background()
	f, area := s.Profile.Features, s.Profile.Name
	day := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, time.Local) }
	if st, err := datasets.Auto(ctx, pool, f, area, day(1, 4)); err != nil || st != "" {
		t.Fatalf("nothing switched on: %q %v", st, err)
	}
	if err := datasets.SetAuto(ctx, pool, "nara-uap", true); err != nil {
		t.Fatal(err)
	}
	if err := datasets.SetAuto(ctx, pool, "nuforc", true); err == nil {
		t.Error("nuforc (a fixed snapshot) switched on")
	}
	if st, _ := datasets.Auto(ctx, pool, f, area, day(1, 1)); st != "not due" {
		t.Errorf("before the night window: %q", st)
	}
	// an import running: wait
	pool.Exec(ctx, `INSERT INTO jobs(kind, args, status) VALUES('cli', '{"argv": ["import", "/x"]}', 'running')`)
	if st, _ := datasets.Auto(ctx, pool, f, area, day(1, 4)); !strings.Contains(st, "imports still running") {
		t.Errorf("busy: %q", st)
	}
	pool.Exec(ctx, `UPDATE jobs SET status='done', finished_at=now()`)
	st, _ := datasets.Auto(ctx, pool, f, area, day(1, 4))
	if !strings.Contains(st, "queued nara-uap") {
		t.Fatalf("never run: %q", st)
	}
	js := anJobs(t, pool)
	if j := js[len(js)-1]; strings.Join(j.Argv, " ") != "catalog nara-uap" || j.By != "auto" {
		t.Errorf("queued %+v", j)
	}
	if st, _ := datasets.Auto(ctx, pool, f, area, day(1, 5)); st != "not due" {
		t.Errorf("second time the same night: %q", st)
	}
	// done yesterday: not due for a week
	pool.Exec(ctx, `UPDATE jobs SET status='done', finished_at=$1 WHERE args->>'dataset'='nara-uap'`, day(1, 4))
	if st, _ := datasets.Auto(ctx, pool, f, area, day(2, 4)); st != "no data set due" {
		t.Errorf("a day later: %q", st)
	}
	if st, _ := datasets.Auto(ctx, pool, f, area, day(8, 4)); !strings.Contains(st, "queued nara-uap") {
		t.Errorf("a week later: %q", st)
	}
	// a data set this area does not offer is never queued
	cs, cpool, _ := anFixture(t, "sightings", "creatures")
	datasets.SetAuto(ctx, cpool, "nara-uap", true)
	if st, _ := datasets.Auto(ctx, cpool, cs.Profile.Features, "cryptozoology", day(1, 4)); st != "no data set due" {
		t.Errorf("Bestiary: %q", st)
	}
}

// The starter collection's original files: counted by kind with their sizes when every one records it, only in an
// area that has the starter collection, with the sources to download from and a way to add them.
func TestDatasetsStarterFiles(t *testing.T) {
	s, pool, ts := anFixture(t, "sightings", "uap-stats", "sky")
	lib := t.TempDir()
	t.Setenv("DIXIE_LIBRARY", lib)
	ctx := context.Background()
	if page := startGet(t, ts, "/system/datasets?t=tok"); strings.Contains(page, `data-dataset="starter-files"`) {
		t.Error("shown without the starter collection")
	}
	os.MkdirAll(lib+"/collections/aaro-imagery", 0o755)
	os.WriteFile(lib+"/collections/aaro-imagery/here.pdf", []byte("%PDF-"), 0o644)
	for _, q := range []string{
		`INSERT INTO collections(id, name, slug, source_url) VALUES(2, 'PURSUE releases', 'pursue-releases', 'https://www.war.gov/ufo/'),
			(3, 'AARO imagery', 'aaro-imagery', 'https://www.aaro.mil/UAP-Cases/Official-UAP-Imagery/'),
			(4, 'Project Blue Book index', 'project-blue-book-index', 'https://archive.org/details/bluebook'),
			(5, 'My books', 'my-books', NULL)`,
		`INSERT INTO documents(title, source, kind, collection_id, meta) VALUES
			('a', 'a', 'pdf', 2, '{"sha256": "a", "library_path": "collections/pursue-releases/a.pdf", "size": 1000000}'),
			('b', 'b', 'pdf', 2, '{"sha256": "b", "library_path": "collections/pursue-releases/b.pdf", "size": 2500000}'),
			('c', 'c', 'video', 2, '{"sha256": "c", "library_path": "collections/pursue-releases/c.mp4", "size": 2000000000}'),
			('d', 'd', 'image', 3, '{"sha256": "d", "library_path": "collections/aaro-imagery/d.jpg"}'),
			('e', 'e', 'pdf', 3, '{"sha256": "e", "library_path": "collections/aaro-imagery/here.pdf", "size": 5}'),
			('f', 'f', 'text', 4, '{}'),
			('g', 'g', 'pdf', 5, '{"sha256": "g", "library_path": "collections/my-books/g.pdf", "size": 9}')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	page := startGet(t, ts, "/system/datasets?t=tok")
	for _, want := range []string{`data-dataset="starter-files"`, "Original files for the starter collection",
		"4 of 5 documents lack their file: 2 PDFs (4 MB), 1 video (2.0 GB), 1 image.", "Download the release files or zips in your browser, then add them under Add documents.",
		`href="https://www.war.gov/ufo/"`, `href="https://www.aaro.mil/UAP-Cases/Official-UAP-Imagery/"`,
		`title="Open Add documents to add the files or zips you downloaded">Add documents</a>`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, "archive.org/details/bluebook</a><br>") || strings.Contains(page, "My books:") {
		t.Error("a collection without files, or not the starter's, is listed as a source")
	}
	// all here: said so, no instruction
	pool.Exec(ctx, "DELETE FROM documents WHERE title IN ('a','b','c','d')")
	page = startGet(t, ts, "/system/datasets?t=tok")
	if !strings.Contains(page, "None: every starter document has its file on this computer.") ||
		strings.Contains(page, "Download the release files or zips") {
		t.Error("nothing missing: wrong text")
	}
	// another area: never
	s.Profile.Name = "another-uap-area"
	if page := startGet(t, ts, "/system/datasets?t=tok"); strings.Contains(page, `data-dataset="starter-files"`) {
		t.Error("shown outside its area")
	}
}
