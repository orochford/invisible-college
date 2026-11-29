package clijobs

// The rest of the import flow: uploads queued for the Go executor (the Add page), the chain in a research area
// without the sightings module, and feeds and fetch --import (download, import, chain) against Python.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dixie/internal/jobs"
)

func TestQueuedImportsRunInGo(t *testing.T) {
	d := newDB(t)
	q := jobs.Queue{Pool: d.Pool}
	for argv, goes := range map[string]bool{
		"import /x/up.pdf --collection C --tag uap --no-folder-tags --created-by upload": true,
		"process --collection C": true, "books http://x": true, "sightings --export f.csv": true, "research x": true} {
		id, err := q.EnqueueOpts(t.Context(), "cli", map[string]any{"argv": strings.Fields(argv), "upload": map[string]any{"name": "x"}},
			"web upload", jobs.Opts{MaxAttempts: 1})
		if err != nil {
			t.Fatal(err)
		}
		var runner *string
		d.Pool.QueryRow(t.Context(), "SELECT args->>'runner' FROM jobs WHERE id=$1", id).Scan(&runner)
		if (runner != nil && *runner == "go") != goes {
			t.Errorf("%s: runner %v", argv, runner)
		}
	}
}

func TestChainWithoutSightingsModule(t *testing.T) {
	d := newDB(t)
	fm := newFakeModel(t, d, nil)
	d.exec(t, "INSERT INTO collections(name, slug, kind) VALUES('Texts', 'texts', 'books')")
	d.exec(t, `INSERT INTO documents(title, source, kind, meta, collection_id) VALUES('A', 'a', 'text', '{"graph": {"at": "x"}}',
		(SELECT id FROM collections))`)
	d.exec(t, "INSERT INTO doc_pages(document_id, idx, label, text) VALUES((SELECT id FROM documents), 0, '1', $1)",
		strings.Repeat("A sighting of a bright disc over the river. ", 10))
	var lines []string
	env := fm.env(d, &lines)
	env.NoSightings = true
	out, err := env.runChain(t.Context(), "Texts", env.Say)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || !strings.HasPrefix(out[0], "graph from marks of 0 document(s)") {
		t.Errorf("chain: %v", out)
	}
	var n int
	d.Pool.QueryRow(t.Context(), "SELECT count(*) FROM sightings").Scan(&n)
	if n != 0 || len(fm.requests()) != 0 {
		t.Errorf("sightings %d, model calls %d", n, len(fm.requests()))
	}
}

// feedSite is a release page linking two text documents (and, after more(), a third).
func feedSite(t *testing.T) (*httptest.Server, func()) {
	body := func(n int) string {
		return fmt.Sprintf("# Report %d\n\n", n) + strings.Repeat(fmt.Sprintf("Report %d: two witnesses saw a bright disc hover over the river for ten minutes before it climbed away. ", n), 12)
	}
	links := []string{"files/r1.txt", "files/r2.md"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rel/index.html":
			w.Header().Set("Content-Type", "text/html")
			for _, l := range links {
				fmt.Fprintf(w, `<a href="%s">x</a> `, l)
			}
		case "/rel/files/r1.txt", "/rel/files/r2.md", "/rel/files/r3.txt", "/rel/files/r4.txt":
			b := body(int(strings.TrimSuffix(strings.TrimSuffix(filepath.Base(r.URL.Path), ".txt"), ".md")[1] - '0'))
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprint(len(b)))
			if r.Method != "HEAD" {
				w.Write([]byte(b))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() { links = append(links, fmt.Sprintf("files/r%d.txt", len(links)+1)) }
}

func TestFeedsAndFetchImportParity(t *testing.T) {
	venvPython(t)
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	old := fetchDelay
	fetchDelay = 0
	t.Cleanup(func() { fetchDelay = old })
	py, gd := newDB(t), newDB(t)
	replies := importReplies()
	newFakeModel(t, py, replies, "small", "vision")
	fm := newFakeModel(t, gd, replies, "small", "vision")
	pyWorker, goWorker := newFakeWorker(t), newFakeWorker(t)
	site, more := feedSite(t) // one site for both (the release URL is stored in the documents' meta)
	pySite, goSite := site, site
	var lines []string
	env := importEnv(t, gd, fm, goWorker, &lines)
	both := func(what string, argv func(site string) []string, more ...func()) {
		t.Helper()
		lines = nil
		pout := runPyImport(t, py, replies, pyWorker.srv.URL, argv(pySite.URL)...)
		if _, err := Run(t.Context(), env, argv(goSite.URL)); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		norm := func(s, site string, d *tdb) string {
			return sortedOutput(normImport(strings.ReplaceAll(s, site, "<site>"), d))
		}
		sameLines(t, what, norm(pout, pySite.URL, py), norm(strings.Join(lines, "\n")+"\n", goSite.URL, gd))
		t.Logf("%s:\n%s", what, strings.Join(lines, "\n"))
	}
	// a feed whose current links are recorded as seen; a check then finds nothing new
	both("watch add --baseline", func(s string) []string {
		return []string{"watch", "add", "rel", s + "/rel/index.html", "-c", "Feed coll", "--baseline"}
	})
	both("watch check (nothing new)", func(string) []string { return []string{"watch", "check", "rel"} })
	// a new link: downloaded, imported into the feed's collection, then the chain
	more()
	both("watch check (new file)", func(string) []string { return []string{"watch", "check"} })
	both("watch check --due", func(string) []string { return []string{"watch", "check", "--due"} })
	// the scheduled job feeds.check: the due feeds (all, once last_checked is cleared), a new file found
	more()
	for _, d := range []*tdb{py, gd} {
		d.exec(t, "UPDATE feeds SET last_checked = NULL")
	}
	pyJob := runPyFeedsJob(t, py, replies, pyWorker.srv.URL)
	goJob, err := FeedsCheck(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := normImport(jsonCanon(pyJob), py), normImport(jsonCanon(goJob), gd); a != b {
		t.Errorf("feeds.check result:\n py: %s\n go: %s", a, b)
	}
	if goJob["summary"] == "nothing new" || len(goJob["log"].([]string)) == 0 {
		t.Errorf("feeds.check: %v", goJob)
	}
	t.Logf("feeds.check: %s", jsonCanon(goJob))
	// fetch --import: download the release and import it
	both("fetch --import", func(s string) []string {
		return []string{"fetch", s + "/rel/index.html", "-c", "Fetched", "--import", "-t", "rel"}
	})
	compareLibrary(t, py, gd)
	q := "SELECT f.name, l.url, l.status FROM feed_links l JOIN feeds f ON f.id=l.feed_id"
	norm := func(rs []map[string]any, site string) []map[string]any {
		for _, r := range rs {
			r["url"] = strings.ReplaceAll(r["url"].(string), site, "<site>")
		}
		return rs
	}
	sameRows(t, "feed_links", norm(rows(t, py, q), pySite.URL), norm(rows(t, gd, q), goSite.URL),
		func(r map[string]any) string { return fmt.Sprint(r["url"]) })
	q = "SELECT name, collection, last_new, last_error, last_report FROM feeds"
	sameRows(t, "feeds", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["name"]) })
	for _, d := range []*tdb{py, gd} {
		if _, err := os.Stat(filepath.Join(d.WS, "collections", "feed-coll", "r4.txt")); err != nil {
			t.Errorf("feed download: %v", err)
		}
	}
}

// TestImportRealWhisper (DIXIE_REAL_ASR=1): a real video through whisper.cpp (not canned), models still canned.
func TestImportRealWhisper(t *testing.T) {
	if os.Getenv("DIXIE_REAL_ASR") == "" {
		t.Skip("set DIXIE_REAL_ASR=1")
	}
	t.Setenv("DIXIE_FFMPEG", importFFmpeg(t))
	t.Setenv("DIXIE_ASR_MODEL", "faster-whisper/small")
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	drop := importDrop(t, []string{filepath.Join(os.Getenv("HOME"), "dixie-workspace/collections/aaro-imagery/DOD_108981629.mp4")})
	d := newDB(t)
	fm := newFakeModel(t, d, importReplies(), "small", "vision")
	var lines []string
	env := importEnv(t, d, fm, newFakeWorker(t), &lines)
	env.ASR = nil
	if _, err := Run(t.Context(), env, []string{"import", drop}); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", strings.Join(lines, "\n"))
	var text string
	d.Pool.QueryRow(t.Context(), "SELECT text FROM doc_pages LIMIT 1").Scan(&text)
	t.Logf("page:\n%s", text)
	if !strings.Contains(text, "[video DOD_108981629.mp4: 00:00:09") || strings.Contains(text, "transcription failed") {
		t.Errorf("page: %s", text)
	}
}

// runPyFeedsJob runs jobs_runner.run_feeds_check (the job feeds.check) with the import fakes; returns its result.
func runPyFeedsJob(t *testing.T, d *tdb, replies []canned, worker string) map[string]any {
	t.Helper()
	code := pyFakeModel(replies) + pyImportFakes(cannedSegments) + `
import asyncio, json
from dixie import jobs_runner
from dixie.cli import _env
async def main():
    db, repo, rag, ws = await _env(None)
    try:
        print("RESULT " + json.dumps(await jobs_runner.run_feeds_check(repo, rag, ws, {}), default=str))
    finally:
        await db.close()
asyncio.run(main())
`
	cmd := pyCmd(t.Context(), t, d, code)
	cmd.Env = append(cmd.Env, "DIXIE_WORKER_URL="+worker, "DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3",
		"DIXIE_ASR_MODEL=faster-whisper/small", "DIXIE_CHUNK_SIZE=1200", "DIXIE_CHUNK_OVERLAP=150")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python feeds.check: %v\n%s", err, out)
	}
	s := string(out)
	var m map[string]any
	if err := json.Unmarshal([]byte(s[strings.LastIndex(s, "RESULT ")+7:]), &m); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return m
}
