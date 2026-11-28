package web

import (
	"fmt"
	"strings"
	"testing"
)

func TestLibrary(t *testing.T) {
	_, pool, get := homeFixture(t)
	if code, _ := get("/library"); code != 403 {
		t.Errorf("without token: %d", code)
	}
	code, body := get("/library?t=tok")
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	wantAll(t, "all", body, "<title>Library · Test College</title>", "3 documents in 2 collections",
		`<a class="doc" href="/doc/1?t=tok">Old file</a><div class=k>Hynek · 1972</div>`,
		`<span class="pill fmt h3">Page images (PDF)</span>`, `<span class="pill fmt h4">Video / audio</span>`,
		`<td class="n">2</td>`, `<b class="sg">2</b>`, "<b>3</b> documents", `placeholder="1972"`, `placeholder="1980"`,
		`<option value="title" selected>`, ` checked>Titles and authors`)
	if strings.Contains(body, "Clear all") || strings.Contains(body, `class="pager"`) {
		t.Error("chips or pager without filters / with one page")
	}
	// title order: "Clip …" < "New file" < "Old file"
	if i, j := strings.Index(body, "Clip &amp;"), strings.Index(body, ">Old file<"); i < 0 || j < i {
		t.Error("title sort")
	}
	_, body = get("/library?t=tok&sort=added")
	if i, j := strings.Index(body, ">New file<"), strings.Index(body, ">Old file<"); j < i {
		t.Error("added sort")
	}

	// filters combine; each facet counts with the other filters applied
	_, body = get("/library?t=tok&c=GEIPAN&s=yes")
	wantAll(t, "filtered", body, "<b>1</b> of 3 documents", ">New file<", `aria-label="Remove filter GEIPAN"`,
		`aria-label="Remove filter with sightings"`, `<a class="clear" href="/library?t=tok">Clear all</a>`,
		`<input type="hidden" name="c" value="GEIPAN"><input type="hidden" name="s" value="yes">`)
	if strings.Contains(body, ">Old file<") {
		t.Error("collection filter")
	}
	_, body = get("/library?t=tok&f=pdf&y0=1970&y1=1975")
	wantAll(t, "format+years", body, ">Old file<", "years 1970–1975", "format: Page images (PDF)")

	// full-text mode and the empty state
	_, body = get("/library?t=tok&q=saucer&in=text")
	wantAll(t, "fts", body, ">Old file<", "“saucer” in full text", ` checked>Full text`)
	_, body = get("/library?t=tok&q=saucer")
	wantAll(t, "title search, nothing", body, "<b>Nothing matches.</b>",
		`<a href="/library?t=tok&amp;q=saucer&amp;in=text">search the full text for “saucer”</a>`)
	_, body = get("/library?t=tok&q=saucer&c=GEIPAN")
	wantAll(t, "drop filters", body, "keep the search, drop the filters")

	// paging: 60 more documents make two pages; page 2 shows the rest, a too-high page clamps to the last
	for i := 0; i < 60; i++ {
		pool.Exec(t.Context(), "INSERT INTO documents(title, source) VALUES($1, 'mem://p')", fmt.Sprintf("Zz page doc %02d", i))
	}
	_, body = get("/library?t=tok&page=2")
	wantAll(t, "page 2", body, "showing 51–63", `<span class="cur" aria-current="page">2</span>`, `rel="prev">← Previous</a>`,
		"Zz page doc 59")
	_, body = get("/library?t=tok&page=999")
	wantAll(t, "clamped", body, "showing 51–63")
}
