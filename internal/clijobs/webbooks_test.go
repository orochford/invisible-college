package clijobs

// Parity of `books` (webbooks.import_html_books) against the Python command: a local folder of HTML chapters and
// an httptest site (robots.txt rules, a 404 chapter, a 404 book, a refused page, a refused robots.txt, the page
// limit, a re-run that skips what is there). Embeddings come from the fake worker. Plus urllib.robotparser's
// answers for a set of robots.txt files and URLs.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func bkChapter(title, body string) string {
	return fmt.Sprintf("<html><head><title>%s | Sacred Texts</title></head><body><nav>Home</nav><h1>%s</h1>"+
		"<p>%s</p><p>Second paragraph of %s, with enough words to be kept as a chapter of the book.</p></body></html>",
		title, title, body, title)
}

func bkLocalFolder(t *testing.T) string {
	root := filepath.Join(t.TempDir(), "lib")
	book := filepath.Join(root, "The Kybalion")
	os.MkdirAll(filepath.Join(book, "sub"), 0o755)
	w := func(p, s string) { os.WriteFile(filepath.Join(book, p), []byte(s), 0o644) }
	w("index.htm", `<html><head><title>The Kybalion Index</title></head><body><h1>The Kybalion</h1>
		<p>by Three Initiates [1908]</p>
		<a href="ch1.htm">Chapter I. The Hermetic Philosophy</a>
		<a href="ch2.htm#top">Chapter II</a>
		<a href="ch2.htm">Chapter II again</a>
		<a href="ch3.htm">Next</a>
		<a href="short.htm">A short page</a>
		<a href="missing.htm">Lost chapter</a>
		<a href="sub/index.htm">A sub-book</a>
		<a href="../other/x.htm">Elsewhere</a>
		<a href="img.jpg">picture</a>
		<a href="dup.htm">Dup</a>
		</body></html>`)
	w("ch1.htm", bkChapter("Chapter I", "The lips of wisdom are closed, except to the ears of Understanding."))
	w("ch2.htm", bkChapter("Chapter II", "The Seven Hermetic Principles, upon which the entire Hermetic Philosophy is based."))
	w("ch3.htm", bkChapter("Chapter III", "Mental transmutation."))
	w("short.htm", "<html><body><p>tiny</p></body></html>")
	w("dup.htm", bkChapter("Chapter I", "A page whose heading repeats an earlier one, so its label gets its number."))
	w("sub/index.htm", bkChapter("Sub", "Not a chapter."))
	section := filepath.Join(root, "index.htm")
	os.WriteFile(section, []byte(`<html><body><a href="The%20Kybalion/index.htm">The Kybalion</a></body></html>`), 0o644)
	return root
}

func bkSite(t *testing.T) *httptest.Server {
	long := strings.Repeat("An introduction that is long enough to stand as the book's only page. ", 8)
	pages := map[string]string{
		"/robots.txt": "# robots\nUser-agent: *\nDisallow: /private/\nCrawl-delay: 0\n\nUser-agent: dixie-flatline\n" +
			"Disallow: /books/secret/\nAllow: /\n",
		"/books/index.html": `<a href="b1/index.htm">One</a> <a href="b2/">Two</a> <a href="b3/index.htm">Three</a>
			<a href="b4/index.htm">Four</a> <a href="secret/index.htm">Secret</a> <a href="b5/index.htm">Five</a>`,
		"/books/b1/index.htm":     `<title>Book One</title><p>by John de Vries</p><a href="c1.htm">I</a><a href="c2.htm">II</a>`,
		"/books/b1/c1.htm":        bkChapter("One I", "Café crème and the ünïcode chapter of book one."),
		"/books/b1/c2.htm":        bkChapter("One II", "The second chapter of book one."),
		"/books/b2/":              `<title>Book Two - Index</title><a href="c1.htm">I</a><a href="gone.htm">II</a><a href="/books/b2/">Up</a>`,
		"/books/b2/c1.htm":        bkChapter("Two I", "Chapter one of book two, 1888 edition."),
		"/books/b3/index.htm":     "<title>Book Three</title><p>" + long + "</p>",
		"/books/secret/index.htm": "<title>Secret</title>",
		"/refused/index.htm":      `<title>Refused</title><a href="c1.htm">I</a><a href="c2.htm">II</a>`,
		"/refused/c1.htm":         bkChapter("R I", "Fine."),
		"/limit/index.htm":        `<title>Limit</title><a href="c1.htm">I</a><a href="c2.htm">II</a><a href="c3.htm">III</a>`,
		"/limit/c1.htm":           bkChapter("L I", "One."),
		"/limit/c2.htm":           bkChapter("L II", "Two."),
		"/limit/c3.htm":           bkChapter("L III", "Three."),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/refused/c2.htm" {
			w.WriteHeader(403)
			return
		}
		p, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, p)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBooksParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	fw := newFakeWorker(t)
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	t.Setenv("DIXIE_CHUNK_SIZE", "1200")
	t.Setenv("DIXIE_CHUNK_OVERLAP", "150")
	pyEnv := []string{"DIXIE_WORKER_URL=" + fw.srv.URL, "DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3",
		"DIXIE_CHUNK_SIZE=1200", "DIXIE_CHUNK_OVERLAP=150"}
	root := bkLocalFolder(t)
	site := bkSite(t)
	// a site that refuses robots.txt
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	t.Cleanup(closed.Close)
	steps := [][]string{
		{"books", filepath.Join(root, "The Kybalion"), "-c", "Local Books", "-t", "hermetic"},
		{"books", root, "--section", "-c", "Local Books"},
		{"books", site.URL + "/books/index.html", "--section", "-c", "Web Books", "--delay", "0", "--max-books", "5"},
		{"books", site.URL + "/books/index.html", "--section", "-c", "Web Books", "--delay", "0"},
		{"books", site.URL + "/refused/index.htm", "--delay", "0"},
		{"books", site.URL + "/limit/index.htm", "--delay", "0", "--max-pages", "2", "-c", "Limited"},
		{"books", closed.URL + "/x/index.htm", "--section", "--delay", "0"},
		{"books", "file://" + filepath.Join(root, "The%20Kybalion", "index.htm"), "-t", "again"},
	}
	js, _ := json.Marshal(steps)
	pyOut := runPyCapped(t, py, fmt.Sprintf(`
import asyncio, json as _j
from dixie import cli
async def _main():
    db, repo, rag, ws = await cli._env(None)
    try:
        for argv in _j.loads(%q):
            a = cli._finish(cli.build_parser().parse_args(argv))
            lines = []
            async def prog(m):
                lines.append(str(m))
            try:
                res = await cli.JOBS[a.cmd](repo, rag, ws, a, progress=prog)
            except Exception as exc:
                res = {"error": f"{type(exc).__name__}: {exc}"}
            print(_j.dumps({"lines": lines, "result": _j.loads(_j.dumps(res, default=str))}))
    finally:
        await db.close()
asyncio.run(_main())
`, js), pyEnv...)
	var pySteps []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(pyOut), "\n") {
		if strings.HasPrefix(l, "{") {
			var m map[string]any
			json.Unmarshal([]byte(l), &m)
			pySteps = append(pySteps, m)
		}
	}
	if len(pySteps) != len(steps) {
		t.Fatalf("python: %d steps of %d:\n%s", len(pySteps), len(steps), pyOut)
	}
	var lines []string
	env := &Env{Pool: gd.Pool, Workspace: gd.WS, Repo: repoDir(), DSN: gd.DSN, WorkerURL: fw.srv.URL,
		say: func(m string) { lines = append(lines, m) }}
	for i, argv := range steps {
		lines = nil
		res, err := Run(t.Context(), env, argv)
		var result any
		if err != nil {
			result = map[string]any{"error": pyExc(err)}
		} else {
			result = goJobResult(t, gd, res)["result"]
		}
		var pyLines []string
		for _, l := range pySteps[i]["lines"].([]any) {
			pyLines = append(pyLines, l.(string))
		}
		t.Logf("%v:\n%s", argv[1:], strings.Join(lines, "\n"))
		sameLines(t, fmt.Sprint(argv[1:]), plainWording(strings.Join(pyLines, "\n")), strings.Join(lines, "\n"))
		pr, _ := json.Marshal(pySteps[i]["result"])
		gr, _ := json.Marshal(result)
		if plainWording(string(pr)) != string(gr) {
			t.Errorf("%v: result\n py: %s\n go: %s", argv[1:], pr, gr)
		}
	}
	compareLibrary(t, py, gd)
	q := "SELECT name, slug, kind, source_url FROM collections"
	sameRows(t, "collections", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["name"]) })
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)
	for _, d := range []*tdb{py, gd} {
		n, _ := filepath.Glob(filepath.Join(d.WS, "collections", "*", ".html-cache", "*.html"))
		t.Logf("cache files: %d", len(n))
	}
}

func TestRobotsParity(t *testing.T) {
	d := newDB(t)
	venvPython(t)
	files := []string{
		"User-agent: *\nDisallow: /private/\nCrawl-delay: 3\n",
		"User-agent: dixie-flatline\nDisallow: /\n\nUser-agent: *\nAllow: /\n",
		"User-agent: Dixie-Flatline/0.1\nDisallow: /a%20b/\nAllow: /a\nDisallow: /\nCrawl-delay: 7\n",
		"User-agent: googlebot\nDisallow: /\n",
		"Disallow: /x\nUser-agent: *\n\nDisallow: /y\n",
		"User-agent: *\nDisallow:\n",
		"User-agent: *\nDisallow: /cgi-bin?x=1\nDisallow: /p;q\nDisallow: *\nCrawl-delay: 1.5\n",
		"User-agent: other\nUser-agent: *\r\nDisallow: /tmp # comment\r\n\r\nUser-agent: *\nDisallow: /\n",
		"user-agent: flatline\ndisallow: /books/\nrequest-rate: 1/5\n",
	}
	urls := []string{"http://h/", "http://h/private/x.htm", "http://h/a b/c", "http://h/a%20b/c", "http://h/abc", "http://h/zzz",
		"http://h/x", "http://h/y", "http://h/tmp/1", "http://h/cgi-bin?x=1", "http://h/p;q", "http://h/books/c1.htm", "http://h"}
	agents := []string{booksUA, "*"}
	js, _ := json.Marshal(map[string]any{"files": files, "urls": urls, "agents": agents})
	out := runPyCapped(t, d, fmt.Sprintf(`
import json as _j
from urllib.robotparser import RobotFileParser
cfg = _j.loads(%q)
for f in cfg["files"]:
    rp = RobotFileParser()
    rp.parse(f.splitlines())
    print(_j.dumps([[rp.can_fetch(a, u) for u in cfg["urls"]] + [rp.crawl_delay(a)] for a in cfg["agents"]]))
`, js))
	var got []string
	for _, f := range files {
		rb := parseRobots(pySplitlines(f))
		var res [][]any
		for _, a := range agents {
			var row []any
			for _, u := range urls {
				row = append(row, rb.canFetch(a, u))
			}
			if d := rb.crawlDelay(a); d != nil {
				row = append(row, *d)
			} else {
				row = append(row, nil)
			}
			res = append(res, row)
		}
		b, _ := json.Marshal(res)
		got = append(got, strings.ReplaceAll(string(b), ",", ", "))
	}
	sameLines(t, "robots", strings.TrimSpace(out), strings.Join(got, "\n"))
}
