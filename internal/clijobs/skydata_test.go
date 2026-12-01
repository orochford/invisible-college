package clijobs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// skydata downloads the fireball and launch files again into the sky cache, checks each before it replaces the
// old copy, and drops the copies held in memory. Local server only.
func TestSkydata(t *testing.T) {
	dir := t.TempDir()
	broken := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fireball":
			if broken {
				w.Write([]byte(`<html>maintenance</html>`))
				return
			}
			w.Write([]byte(`{"signature":{"version":"1.2"},"count":"2","fields":["date","energy","impact-e","lat","lat-dir","lon","lon-dir","alt","vel"],
				"data":[["2026-11-20 10:00:01","3.1","0.1","10.0","N","20.0","E","30.0",null],["2024-01-02 03:04:05","1","0.05",null,null,null,null,null,null]]}`))
		case "/launchlog.tsv":
			w.Write([]byte("#Launch_Tag\tLaunch_Date\n#\n2026-201\t2026 Nov 29 0415:00\tx\n1957-001\t1957 Oct  4 1928:34\tx\n"))
		case "/sites.tsv":
			w.Write([]byte("#Site\tCode\nAFETR\tx\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oc, og, os2, od := cneosURL, gcatURL, gcatSitesURL, skyDataDir
	cneosURL, gcatURL, gcatSitesURL = srv.URL+"/fireball", srv.URL+"/launchlog.tsv", srv.URL+"/sites.tsv"
	skyDataDir = func() string { return dir }
	defer func() { cneosURL, gcatURL, gcatSitesURL, skyDataDir = oc, og, os2, od }()
	fbMu.Lock()
	fbOK, fbList = true, []fireball{{}}
	fbMu.Unlock()

	var lines []string
	env := &Env{say: func(m string) { lines = append(lines, m) }}
	res, err := Run(context.Background(), env, []string{"skydata"})
	if err != nil {
		t.Fatal(err)
	}
	r := res["result"].(jdict)
	if r.g("source_updated") != "2026-11-29" || !strings.Contains(r.g("summary").(string), "CNEOS fireballs: 2 rows, newest 2026-11-20") ||
		!strings.Contains(r.g("summary").(string), "GCAT launch log: 2 rows, newest 2026-11-29") {
		t.Errorf("result %v", r)
	}
	for _, f := range []string{"cneos-fireballs.json", "launchlog.tsv", "sites.tsv"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s not saved", f)
		}
	}
	fbMu.Lock()
	if fbOK {
		t.Error("the fireballs in memory were not dropped")
	}
	fbMu.Unlock()
	// a broken answer: an error in words, the good copy kept
	broken = true
	if _, err := Run(context.Background(), env, []string{"skydata"}); err == nil || !strings.Contains(err.Error(), "the copy already there is kept") {
		t.Errorf("broken answer: %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "cneos-fireballs.json"))
	if !strings.Contains(string(b), "2026-11-20") {
		t.Error("the good copy was replaced")
	}
}
