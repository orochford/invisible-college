package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The expected HTML is dixie.web_dossier.with_token(dixie.dossier.markdown_to_html(md), "tok") from Python.
func TestMarkdownToHTML(t *testing.T) {
	md := "# Title _with_ **bold**\nText with <https://example.com/x> and [a link](/doc/5?p=2) and [[3]](#r3) and ~~gone~~ and snake_case_word and _it_.\n" +
		"<a id=\"r3\"></a> anchor & more\n- item one\n- item [two](https://x.org/a\"b)\n| A | B \\| c |\n|---|:-:|\n| 1 | _x_ |\n## Sub\nplain\n"
	want := "<h1>Title <i>with</i> <b>bold</b></h1>\n<p>Text with <a href=\"https://example.com/x\" rel=\"noreferrer\">https://example.com/x</a> and <a href=\"/doc/5?p=2&amp;t=tok\">a link</a> and <a class=\"cite\" href=\"#r3\">[3]</a> and <del>gone</del> and snake_case_word and <i>it</i>.</p>\n<p><a id=\"r3\"></a> anchor &amp; more</p>\n<ul>\n<li>item one</li>\n<li>item <a href=\"https://x.org/a%22b\">two</a></li>\n<table><thead><tr><th>A</th><th>B | c</th></tr></thead><tbody><tr><td>1</td><td><i>x</i></td></tr></tbody></table>\n</ul>\n<h2>Sub</h2>\n<p>plain</p>"
	if got := withToken(markdownToHTML(md), "tok"); got != want {
		t.Errorf("markdown:\n got %q\nwant %q", got, want)
	}
}

func TestDossierPages(t *testing.T) {
	_, s, get := anTestServer(t)
	ws := t.TempDir()
	s.Profile.Workspace = ws
	if code, body := get("/dossier"); code != 200 || !strings.Contains(body, "None yet: find an incident") {
		t.Fatalf("empty dossier index: %d", code)
	}
	d := filepath.Join(ws, "dossiers")
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "old-case.json"), []byte(`{"label": "Old case", "reports": 3, "made": "2026-01-01 10:00", "check": {"verified": 2}, "dropped": 1}`), 0o644)
	os.WriteFile(filepath.Join(d, "socorro-1964.json"), []byte(`{"label": "Socorro <1964>", "reports": 10, "made": "2026-11-07 22:02", "check": {"verified": 8, "partial": 1}, "dropped": 0}`), 0o644)
	os.Chtimes(filepath.Join(d, "old-case.json"), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	os.WriteFile(filepath.Join(d, "socorro-1964.md"), []byte("# Socorro\r\nSee [the page](/doc/4?p=1).\r\n"), 0o644)
	code, body := get("/dossier?q=e:1")
	if code != 200 {
		t.Fatalf("/dossier: %d", code)
	}
	mustContain(t, "index", body, "<title>Dossiers · Test</title>", `<a class="inc" href="/dossier/view/socorro-1964?t=tok">Socorro &lt;1964&gt;</a>`,
		`<span class="val">13</span>`, `<span class="val">10</span>`, `1 partly</span>`, `1 left out</span>`, `value="e:1"`, `const CFG = {"token": "tok"}`)
	if strings.Index(body, "Socorro &lt;1964&gt;") > strings.Index(body, "Old case") {
		t.Error("newest first")
	}
	code, body = get("/dossier/view/socorro-1964")
	mustContain(t, "view", body, "<h1>Socorro</h1>", `<a href="/doc/4?p=1&amp;t=tok">the page</a>`, `?t=tok&amp;md=1" title="Get this dossier as plain Markdown text">Markdown</a>`)
	if code, body := get("/dossier/view/socorro-1964?md=1"); code != 200 || body != "# Socorro\nSee [the page](/doc/4?p=1).\n" {
		t.Errorf("markdown: %d %q", code, body)
	}
	for _, p := range []string{"/dossier/view/old-case", "/dossier/view/Nope"} {
		if code, body := get(p); code != 404 || body != `{"error":"no such dossier"}` {
			t.Errorf("%s: %d %q", p, code, body)
		}
	}
	if _, body := get("/dossier/status"); body != `{"jobs":[]}` {
		t.Errorf("status from the jobs table: %q", body)
	}
}
