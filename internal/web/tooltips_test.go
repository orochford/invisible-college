package web

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"dixie/webassets"
)

// Every button and drop-down in the app carries a tooltip (a title attribute) or at least an accessible name
// (aria-label / aria-labelledby), so that a new control without one fails here. A control that is purely
// decorative can opt out with a bare data-notip attribute.

var (
	tipControlRe = regexp.MustCompile(`(?is)<(button|select)\b[^>]*>`)
	tipAttrRe    = regexp.MustCompile(`(?i)\s(title|aria-label|aria-labelledby)\s*=|\sdata-notip\b`)
)

// untipped lists the opening <button>/<select> tags in html that have no title, aria-label or opt-out.
func untipped(html string) []string {
	var bad []string
	for _, tag := range tipControlRe.FindAllString(html, -1) {
		if !tipAttrRe.MatchString(tag) {
			bad = append(bad, tag)
		}
	}
	return bad
}

func TestUntippedHelper(t *testing.T) {
	got := untipped(`<button>a</button><button title="x">b</button><button type="button" aria-label="Close">×</button>` +
		`<button data-notip>c</button><select name="s"><select title="Sort by">` + "<button\n class=\"x\">d</button>")
	if len(got) != 3 || !strings.Contains(got[0], "<button>") || !strings.Contains(got[1], `name="s"`) || !strings.Contains(got[2], `class="x"`) {
		t.Fatalf("untipped = %q", got)
	}
}

// TestServedPagesHaveTooltips renders the main pages against the home fixture's throwaway database and checks
// every button and drop-down in the served HTML, including those in the pages' inline scripts.
func TestServedPagesHaveTooltips(t *testing.T) {
	_, _, get := homeFixture(t)
	paths := []string{
		"/", "/whatsnew", "/search?q=Socorro", "/library", "/notes", "/news", "/news/sources", "/review", "/add",
		"/chat", "/doc/1", "/atlas", "/trends", "/graph", "/graph/explore", "/graph/communities", "/graph/entity/1",
		"/map", "/timelines", "/chronicle", "/families", "/flaps", "/creatures", "/evidence", "/dossier",
		"/claims", "/disputes", "/retellings", "/resemblance",
		"/system/agents", "/system/models", "/system/tools", "/system/rag", "/system/jobs", "/system/analyses",
		"/system/datasets", "/system/usage", "/system/backups", "/system/areas", "/system/mcp",
	}
	scanned := 0
	for _, p := range paths {
		u := p
		if strings.Contains(u, "?") {
			u += "&t=tok"
		} else {
			u += "?t=tok"
		}
		code, body := get(u)
		if code != 200 {
			t.Logf("%s: status %d, not scanned", p, code)
			continue
		}
		scanned++
		for _, tag := range untipped(body) {
			t.Errorf("%s: control without a tooltip (add title=\"...\", or data-notip if decorative): %s", p, tag)
		}
	}
	if scanned < 30 {
		t.Fatalf("only %d of %d pages rendered", scanned, len(paths))
	}
}

// TestWebassetsHaveTooltips checks the page templates themselves, which also hold controls that only appear
// with data the fixture lacks (and controls built in script template strings).
func TestWebassetsHaveTooltips(t *testing.T) {
	err := fs.WalkDir(webassets.FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".html") {
			return err
		}
		b, err := fs.ReadFile(webassets.FS, path)
		if err != nil {
			return err
		}
		for _, tag := range untipped(string(b)) {
			t.Errorf("webassets/%s: control without a tooltip: %s", path, tag)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestGoSourcesHaveTooltips checks the controls the Go page code writes (this package and the setup wizard), many
// of which only appear in some states, so the served pages above would miss them.
func TestGoSourcesHaveTooltips(t *testing.T) {
	for _, dir := range []string{".", "../setup"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, tag := range untipped(string(b)) {
				if strings.Contains(tag, "`") { // a tag spliced from Go values: the served pages above check it
					continue
				}
				t.Errorf("%s: control without a tooltip: %s", f, tag)
			}
		}
	}
}
