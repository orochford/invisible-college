package clijobs

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"dixie/internal/linkimport"
)

// urlSite is a small public site: a release page linking to documents (and its chrome), single files, a zip, and
// a robots.txt that keeps programs out of /private/.
func urlSite(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	body := func(n int) string {
		return fmt.Sprintf("# Memo %d\n\n", n) + strings.Repeat(fmt.Sprintf("Memo %d: the radar operator logged a slow return over the bay at night. ", n), 10)
	}
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	for i, name := range []string{"pack/m5.txt", "pack/m6.md", "__MACOSX/._m5.txt"} {
		w, _ := zw.Create(name)
		w.Write([]byte(body(5 + i)))
	}
	zw.Close()
	var mu sync.Mutex
	var agents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		agents = append(agents, r.Method+" "+r.URL.Path+" "+r.UserAgent())
		mu.Unlock()
		switch r.URL.Path {
		case "/robots.txt":
			fmt.Fprint(w, "User-agent: *\nDisallow: /private/\n")
		case "/release/", "/private/list.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><head><title>Release 3 &amp; annexes</title></head><body>
				<img src="/assets/img/logo.png"><a href="m1.txt">memo 1</a> <a href="files/report.pdf">report</a>
				<a href="/files/pack.zip">all</a> <a href="photo.jpg">photo</a> <a href="clip.mp4">clip</a>
				<a href="sheet.xlsx">sheet</a> <a href="m1.txt">again</a> <a href="/other/">a page</a></body></html>`)
		case "/release/m1.txt", "/files/m2.txt", "/private/m3.txt":
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte(body(int(r.URL.Path[len(r.URL.Path)-5] - '0'))))
		case "/files/pack.zip":
			w.Header().Set("Content-Type", "application/zip")
			w.Write(zb.Bytes())
		case "/files/big.txt":
			w.Header().Set("Content-Type", "text/plain")
			w.Write(bytes.Repeat([]byte("x"), 3<<20))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &agents
}

// ListURL: a page's document links with their kinds (the chrome and the duplicates left out), a file as a
// file, robots.txt respected for reading a page (not for a single file), and the honest User-Agent.
func TestListURL(t *testing.T) {
	defer SetPublicOnly(false)()
	site, agents := urlSite(t)
	ctx := context.Background()
	l, err := ListURL(ctx, site.URL+"/release/")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, k := range l.Links {
		got = append(got, k.Name+":"+k.Type)
	}
	if l.Kind != "page" || l.Title != "Release 3 & annexes" ||
		strings.Join(got, " ") != "m1.txt:text report.pdf:pdf pack.zip:zip photo.jpg:image clip.mp4:video sheet.xlsx:office" {
		t.Errorf("page: %s %q %v", l.Kind, l.Title, got)
	}
	f, err := ListURL(ctx, site.URL+"/files/m2.txt")
	if err != nil || f.Kind != "file" || f.Name != "m2.txt" || f.CType != "text/plain" || len(f.Links) != 0 {
		t.Errorf("file: %+v %v", f, err)
	}
	if _, err := ListURL(ctx, site.URL+"/private/list.html"); err == nil || !strings.Contains(err.Error(), "robots.txt") {
		t.Errorf("a page robots.txt disallows was read: %v", err)
	}
	if f, err := ListURL(ctx, site.URL+"/private/m3.txt"); err != nil || f.Kind != "file" {
		t.Errorf("a single file under a disallowed path: %+v %v", f, err)
	}
	if _, err := ListURL(ctx, site.URL+"/nothing"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("404: %v", err)
	}
	for _, a := range *agents {
		if strings.HasPrefix(a, "GET /private/list.html") {
			t.Errorf("fetched a disallowed page: %s", a)
		}
		if !strings.HasSuffix(a, fetchUA) {
			t.Errorf("User-Agent: %s", a)
		}
	}
	// public addresses only (the check is on)
	SetPublicOnly(true)
	if _, err := ListURL(ctx, site.URL+"/release/"); err == nil || !strings.Contains(err.Error(), "non-public address") {
		t.Errorf("a local address was fetched: %v", err)
	}
	SetPublicOnly(false)
	if m := linkimport.TypesMatch(linkimport.DefaultTypes); !pyre("(?i)"+m).MatchString("https://x.org/a/B.PDF") ||
		pyre("(?i)"+m).MatchString("https://x.org/a/b.txt") || !pyre("(?i)"+m).MatchString("https://x.org/v.mp4?dl=1") {
		t.Errorf("types match %s", m)
	}
	if linkimport.TypesMatch(linkimport.Types) != "" {
		t.Error("every type should match every file")
	}
}

// urlimport: a single file, a zip (unpacked, junk left out) and a page's picked links are downloaded and
// imported into the collection; the size limit is kept; a page given as a file is refused.
func TestURLImport(t *testing.T) {
	defer SetPublicOnly(false)()
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	old := fetchDelay
	fetchDelay = 0
	t.Cleanup(func() { fetchDelay = old })
	gd := newDB(t)
	fm := newFakeModel(t, gd, importReplies(), "small", "vision")
	var lines []string
	env := importEnv(t, gd, fm, newFakeWorker(t), &lines)
	site, _ := urlSite(t)
	ctx := context.Background()
	run := func(argv ...string) map[string]any {
		t.Helper()
		lines = nil
		res, err := Run(ctx, env, argv)
		if err != nil {
			t.Fatalf("%v: %v\n%s", argv, err, strings.Join(lines, "\n"))
		}
		return res["result"].(map[string]any)
	}
	statuses := func(r map[string]any) string {
		var out []string
		for _, f := range r["imported"].([]any) {
			d := f.(jdict)
			st, _ := d.get("status")
			p, _ := d.get("path")
			out = append(out, fmt.Sprint(st)+":"+p.(string)[strings.LastIndex(p.(string), "/")+1:])
		}
		return strings.Join(out, " ")
	}
	r := run("urlimport", site.URL+"/files/m2.txt", "-c", "Memos", "-t", "radar")
	if statuses(r) != "imported:m2.txt" {
		t.Errorf("file: %s\n%s", statuses(r), strings.Join(lines, "\n"))
	}
	r = run("urlimport", site.URL+"/files/pack.zip", "-c", "Memos")
	if statuses(r) != "imported:m5.txt imported:m6.md" || r["downloaded"] != 2 {
		t.Errorf("zip: %s %v", statuses(r), r)
	}
	r = run("urlimport", site.URL+"/release/", "-c", "Memos", "--pick", site.URL+"/release/m1.txt", "--pick", site.URL+"/files/m2.txt",
		"--pick", site.URL+"/release/gone.pdf")
	if statuses(r) != "imported:m1.txt duplicate:m2.txt" || len(r["failed"].([][2]string)) != 1 {
		t.Errorf("page: %s %v", statuses(r), r["failed"])
	}
	if last := lines[len(lines)-1]; last != "2 downloaded: 1 imported, 1 already in the library, 0 failed; 1 download(s) failed" {
		t.Errorf("last line %q", last)
	}
	var n int
	var coll, src string
	gd.Pool.QueryRow(ctx, `SELECT count(*), min(c.name), min(d.meta->>'source_url') FROM documents d JOIN collections c ON c.id = d.collection_id`).Scan(&n, &coll, &src)
	if n != 4 || coll != "Memos" {
		t.Errorf("%d documents in %q (%s)", n, coll, src)
	}
	var tagged int
	gd.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE 'radar' = ANY(tags)`).Scan(&tagged)
	if tagged != 1 {
		t.Errorf("%d tagged", tagged)
	}
	// a page given as a file, and a file over the limit
	if _, err := Run(ctx, env, []string{"urlimport", site.URL + "/release/"}); err == nil || !strings.Contains(err.Error(), "a web page, not a file") {
		t.Errorf("page as a file: %v", err)
	}
	if _, err := Run(ctx, env, []string{"urlimport", site.URL + "/files/big.txt", "--max-mb", "1"}); err == nil ||
		!strings.Contains(err.Error(), "over the 1 MB limit") {
		t.Errorf("size limit: %v", err)
	}
}

// Every check of a watched page is kept (feed_checks): the baseline, a check that found nothing, one that
// imported files (with their documents: a "drop"), and one that could not read the page.
func TestWatchCheckHistory(t *testing.T) {
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	old := fetchDelay
	fetchDelay = 0
	t.Cleanup(func() { fetchDelay = old })
	gd := newDB(t)
	fm := newFakeModel(t, gd, importReplies(), "small", "vision")
	var lines []string
	env := importEnv(t, gd, fm, newFakeWorker(t), &lines)
	site, more := feedSite(t)
	ctx := context.Background()
	gd.exec(t, "INSERT INTO feeds(name, url, collection, every_hours) VALUES('rel', $1, 'Releases', 24), ('dead', $2, 'Dead', 24)",
		site.URL+"/rel/index.html", site.URL+"/gone.html")
	for _, argv := range [][]string{{"watch", "check", "rel", "--baseline"}, {"watch", "check", "rel"}} {
		if _, err := Run(ctx, env, argv); err != nil {
			t.Fatal(err)
		}
	}
	more()
	more()
	if _, err := Run(ctx, env, []string{"watch", "check"}); err != nil {
		t.Fatal(err)
	}
	rows, err := gd.Pool.Query(ctx, `SELECT feed_name, links, new_links, downloaded, imported, cardinality(document_ids), baseline,
		coalesce(error, '') <> '' FROM feed_checks ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var name string
		var links, nw, down, imp, docs int
		var base, failed bool
		rows.Scan(&name, &links, &nw, &down, &imp, &docs, &base, &failed)
		got = append(got, fmt.Sprintf("%s %d/%d/%d/%d/%d %v %v", name, links, nw, down, imp, docs, base, failed))
	}
	rows.Close()
	want := []string{"rel 2/2/0/0/0 true false", "rel 2/0/0/0/0 false false", "dead 0/0/0/0/0 false true", "rel 4/2/2/2/2 false false"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("checks:\n%s\nwant:\n%s\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), strings.Join(lines, "\n"))
	}
	var ok bool
	gd.Pool.QueryRow(ctx, `SELECT document_ids <@ (SELECT array_agg(id) FROM documents) FROM feed_checks WHERE imported > 0`).Scan(&ok)
	if !ok {
		t.Error("the drop's document ids are not the imported documents")
	}
}
