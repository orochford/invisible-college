package clijobs

import "testing"

func TestFetchURLHelpers(t *testing.T) {
	for _, c := range [][3]string{{"http://h/a/b", "..", "http://h/"}, {"http://h/a/b/", "./", "http://h/a/b/"},
		{"http://h/a", "?x", "http://h/a?x"}, {"http://h/a/b", "c/../../../d", "http://h/d"},
		{"http://h/a/b.html", "../c d.pdf", "http://h/c d.pdf"}, {"http://h/a/", "//o/x.pdf", "http://o/x.pdf"},
		{"http://h/a/", "mailto:x@y", "mailto:x@y"}, {"https://h:8/a/b?q", "c.pdf#f", "https://h:8/a/c.pdf#f"}} {
		if g := urljoin(c[0], c[1]); g != c[2] {
			t.Errorf("urljoin(%q, %q) = %q, want %q", c[0], c[1], g, c[2])
		}
	}
	if g := pyUnquote("%zz%41%e9"); g != "%zzA�" {
		t.Errorf("unquote %q", g)
	}
	if g := urlPath("http://h:8/a/b.pdf;jsess=1?q#f"); g != "/a/b.pdf" {
		t.Errorf("urlPath %q", g)
	}
	for p, w := range map[string]string{"/a/b.PDF": ".pdf", "/a/.bashrc": "", "/a/b.": "", "/x.tar.gz": ".gz", "/a.b/c": ""} {
		if pySuffix(p) != w {
			t.Errorf("suffix %q = %q", p, pySuffix(p))
		}
	}
	if slugify("UAP Release 2026 — Part ①", 60) != "uap-release-2026-part" || slugify("!!", 60) != "topic" {
		t.Error(slugify("UAP Release 2026 — Part ①", 60))
	}
}
