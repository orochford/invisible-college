package web

import (
	"strings"
	"testing"
)

func TestWhatsnew(t *testing.T) {
	_, _, get := homeFixture(t)
	if code, _ := get("/whatsnew"); code != 403 {
		t.Errorf("without token: %d", code)
	}
	code, body := get("/whatsnew?t=tok&days=7")
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	wantAll(t, "7 days", body, "<title>What's new · Test College</title>", `class=on>7 days`, "Arrived in the last 7 days",
		`id="new"`, "1980-12-26 · Rendlesham", `<a href="/incident?t=tok&amp;s=3">`, // Rendlesham: every report is new
		`id="joined"`, "<b>new:</b> New file", "<b>already in:</b> Old file", // Socorro: an older incident, a new account
		`<span class="pill dot h`, `title="Clip &amp; &lt;video&gt;"`, "(no collection)",
		`<td class="k">haiku</td>`, `<td class="k">?</td>`,
		"Lights over Lyon", `2 sightings extracted</a>`, `<span class="pill dot ok">new sighting</span>`,
		"1 news item(s) in this period aren't scored")
	if strings.Contains(body, "Older file") || strings.Contains(body, `<a href="/doc/1?`) {
		t.Error("the 60-day-old document shows in a 7-day digest")
	}
	_, body = get("/whatsnew?t=tok&days=1")
	wantAll(t, "1 day", body, "the last 24 hours", "class=on>24 h")
	_, body = get("/whatsnew?t=tok&days=abc")
	wantAll(t, "bad days", body, "class=on>7 days")
	_, body = get("/whatsnew?t=tok&days=99999")
	wantAll(t, "clamped", body, "class=on>year", "1964-04-24 · Socorro") // within a year both reports are new
	if strings.Contains(body, `id="joined"`) {
		t.Error("a year: Socorro is a new incident, not an older one")
	}
}

func TestWhatsnewEmpty(t *testing.T) {
	_, pool, get := homeFixture(t)
	for _, q := range []string{"DELETE FROM rss_items", "DELETE FROM documents"} {
		if _, err := pool.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	_, body := get("/whatsnew?t=tok")
	wantAll(t, "empty", body, `<p class="empty">Nothing arrived in the last 7 days. Try a longer period.</p>`)
}
