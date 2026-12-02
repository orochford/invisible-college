package webtools

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestJobToolsParity(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><a href="/files/a.pdf">A</a> <a href="files/notes.txt">notes</a> <a href="/about">about</a>`+
				`<a href="/files/missing.pdf">gone</a></body></html>`)
		case "/empty":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><a href="/about">about</a></body></html>`)
		case "/files/a.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			fmt.Fprint(w, "%PDF-1.4 fake")
		case "/files/notes.txt":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "some notes")
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()
	calls := []tcall{
		{Name: "fetch_files", Args: `{"url":"` + site.URL + `/release","dry_run":true}`, Approved: true},
		{Name: "fetch_files", Args: `{"url":"` + site.URL + `/release","collection":"Test Release","import_after":false}`, Approved: true},
		{Name: "fetch_files", Args: `{"url":"` + site.URL + `/empty","import_after":false}`, Approved: true},
		{Name: "fetch_files", Args: `{"url":"` + site.URL + `/release"}`, Approved: false},
		{Name: "fetch_files", Args: `{"url":"file:///etc/passwd"}`, Approved: true},
		{Name: "import_folder", Args: `{"path":"../.."}`, Approved: true},
		{Name: "import_folder", Args: `{"path":"secrets.env"}`, Approved: true},
		{Name: "import_folder", Args: `{"path":"x"}`, Approved: false},
	}
	pyDB, goDB := newDB(t), newDB(t)
	py := pyRun(t, pyDB, calls, nil)
	gol := goRun(t, goDB.env(), goDB.AgentID, calls)
	// The workspace paths differ between the two databases' workspaces.
	for i := range gol {
		gol[i].Output = replaceAll(gol[i].Output, goDB.WS, pyDB.WS)
	}
	for i := range py { // Go words fetch errors plainly; Python printed httpx's exception text
		py[i].Output = pyHTTP404.ReplaceAllString(py[i].Output, "Nothing found at this address.")
	}
	same(t, calls, py, gol)
	for _, d := range []*tdb{pyDB, goDB} {
		if b, err := os.ReadFile(filepath.Join(d.WS, "collections", "test-release", "notes.txt")); err != nil || string(b) != "some notes" {
			t.Errorf("%s: %q %v", d.WS, b, err)
		}
	}
	t.Log(gol[1].Output)
}

// pyHTTP404 is httpx's text for a 404, which the Go app replaces with a plain sentence (internal/fetcherr).
var pyHTTP404 = regexp.MustCompile(`HTTPStatusError: Client error '404 Not Found' for url '[^'\n]*'(?:(?:\n|\\n)For more information check: [^\s"]*)?`)
