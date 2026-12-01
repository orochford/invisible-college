package clijobs

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"dixie/internal/fetcherr"
)

// releaseSite is a release page with files, pagination, chrome, a ZIP, a missing file and files over the cap.
func releaseSite(t *testing.T) *httptest.Server {
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	for name, body := range map[string]string{"docs/a.pdf": "%PDF-1 a", "__MACOSX/._a.pdf": "junk", "notes.doc": "old word",
		"b.txt": "bee", "deep/x/y.md": "# y"} {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	files := map[string][]byte{
		"/release/files/report.pdf": []byte("%PDF-1.4 report"),
		"/release/small.png":        bytes.Repeat([]byte("p"), 2000),
		"/release/big.jpg":          bytes.Repeat([]byte("j"), 40000),
		"/release/data.zip":         zb.Bytes(),
		"/release/files/a&b.txt":    []byte("ampersand"),
		"/release/files/c.pdf":      []byte("%PDF c"),
		"/release/files/two.csv":    []byte("a,b\n1,2\n"),
		"/release/huge.mp4":         bytes.Repeat([]byte("m"), 2<<20),
	}
	pages := map[string]string{
		"/release/index.html": `<html><a href="files/report.pdf">r</a> <a href='files/report.pdf'>again</a>
			<img src="/themes/x/logo.png"> <a href="small.png">s</a> <a href="big.jpg">b</a> <a href="data.zip">z</a>
			<a href="missing.pdf">m</a> <a href="huge.mp4">h</a> <a href="stream.mp4">st</a> <a href="page2.html">next</a>
			<a href="files/a&amp;b.txt">amp</a> <a href=" files/c.pdf;jsessionid=1 ">c</a> <a href="mailto:x@y.z">mail</a>
			<a href="index.html#top">top</a></html>`,
		"/release/page2.html": `<a href="files/two.csv">two</a> <a href="index.html">back</a> <a href="other.html">o</a>
			<a href="page3.html">3</a>`,
		"/release/page3.html": `<a href="files/two.csv">two</a>`,
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != fetchUA && !strings.HasPrefix(r.Header.Get("User-Agent"), "dixie-flatline/") {
			t.Errorf("user agent %q", r.Header.Get("User-Agent"))
		}
		p := r.URL.Path
		if p == "/doc.txt.utf-8" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Write([]byte("a plain text book"))
			return
		}
		if body, ok := pages[p]; ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte(body))
			return
		}
		if p == "/release/stream.mp4" { // no length: the cap is found while downloading
			if r.Method == "HEAD" {
				return
			}
			for i := 0; i < 3; i++ {
				w.Write(bytes.Repeat([]byte("s"), 600<<10))
				w.(http.Flusher).Flush()
			}
			return
		}
		if body, ok := files[p]; ok {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			if r.Method != "HEAD" {
				w.Write(body)
			}
			return
		}
		http.NotFound(w, r)
	}))
}

// tree lists the files under dir with their sizes.
func tree(t *testing.T, dir string) string {
	var out []string
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, fmt.Sprintf("%s %d", rel, info.Size()))
		}
		return nil
	})
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// The Python app's httpx-style failure text and the Go app's plain sentences: only the wording differs, so the
// Python side is reworded before comparing.
var (
	// the url may be cut short (a summary clips each error at 80 characters)
	pyHTTP404 = regexp.MustCompile(`HTTPStatusError: Client error '404 Not Found' for url '[^'\n]*(?:'(?:(?:\n|\\n)For more information check: [^\s"]*)?)?`)
	pyOverCap = regexp.MustCompile(`ValueError: over the (\d+) MB cap`)
)

func plainWording(s string) string {
	s = pyHTTP404.ReplaceAllString(s, "Nothing found at this address.")
	return pyOverCap.ReplaceAllString(s, "The file is over the ${1} MB limit.")
}

func TestFetchParity(t *testing.T) {
	d := newDB(t)
	venvPython(t)
	old := fetchDelay
	fetchDelay = 0
	t.Cleanup(func() { fetchDelay = old })
	srv := releaseSite(t)
	defer srv.Close()
	start := srv.URL + "/release/index.html"
	norm := func(s, dir string) string { return strings.ReplaceAll(s, dir, "DIR") }
	pd, gd := filepath.Join(d.WS, "py"), filepath.Join(d.WS, "go")
	for round := 0; round < 2; round++ { // the second time, everything is already there
		args := []string{"fetch", start, "--follow", `page\d`, "--max-mb", "1"}
		pout := runPython(t, d, append(args, "--into", pd)...)
		gout, _ := runGo(t, d, append(args, "--into", gd)...)
		sameLines(t, fmt.Sprintf("fetch round %d", round), plainWording(norm(pout, pd)), norm(gout, gd))
		if round == 0 {
			t.Log(gout)
		}
	}
	if pt, gt := tree(t, pd), tree(t, gd); pt != gt {
		t.Errorf("files:\n py:\n%s\n go:\n%s", pt, gt)
	}
	// the stored result, and the other modes: dry run, a --match, an address that is a file, a page that fails
	for _, extra := range [][]string{{start, "--follow", `page\d`, "--max-mb", "1"}, {start, "--dry-run"},
		{start, "--match", `\.PDF$`}, {srv.URL + "/doc.txt.utf-8"}, {srv.URL + "/release/gone.html"}} {
		pi, gi := filepath.Join(d.WS, "pyj"), filepath.Join(d.WS, "goj")
		os.RemoveAll(pi)
		os.RemoveAll(gi)
		argv := append([]string{"fetch"}, extra...)
		if extra[0] == srv.URL+"/release/gone.html" {
			_, err := Run(t.Context(), &Env{Pool: d.Pool, Workspace: d.WS}, append(argv, "--into", gi))
			if err == nil || err.Error() != "Nothing found at this address." || fetcherr.Detail(err) != "HTTP 404 Not Found from "+srv.URL+"/release/gone.html" {
				t.Errorf("failing page: %v", err)
			}
			continue
		}
		pr := pyJobResult(t, d, append(argv, "--into", pi)...)
		_, g := runGo(t, d, append(argv, "--into", gi)...)
		gr := goJobResult(t, d, g)
		pj, gj := plainWording(norm(mustJSON(t, pr["result"]), pi)), norm(mustJSON(t, gr["result"]), gi)
		if pj != gj {
			t.Errorf("%v result:\n py %s\n go %s", extra, pj, gj)
		}
		if plainWording(norm(pr["summary"].(string), pi)) != norm(gr["summary"].(string), gi) {
			t.Errorf("%v summary: %q / %q", extra, pr["summary"], gr["summary"])
		}
		if pt, gt := tree(t, pi), tree(t, gi); pt != gt {
			t.Errorf("%v files:\n py:\n%s\n go:\n%s", extra, pt, gt)
		}
	}
	for argv, goes := range map[string]bool{"fetch http://x": true, "fetch http://x --import -c Y": true, "fetch http://x -t a -c Y --ocr off": true} {
		if Route(PyFields(argv)) != goes {
			t.Errorf("Route(%s) != %v", argv, goes)
		}
	}
}
