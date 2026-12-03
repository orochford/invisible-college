package web

import (
	"strings"
	"testing"
)

func TestIncident(t *testing.T) {
	_, pool, get := homeFixture(t)
	for _, q := range []string{
		"UPDATE sightings SET shape='egg', quote='It was egg-shaped.', quote_located=true, page_idx=1 WHERE id=1",
		"UPDATE sightings SET shape='Egg', quote='A white oval.' WHERE id=2",
	} {
		if _, err := pool.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	if code, _ := get("/incident/1"); code != 403 {
		t.Errorf("without token: %d", code)
	}
	code, body := get("/incident/1?t=tok")
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	wantAll(t, "by id", body, "<title>1964-04-24 · Socorro, US · Test College</title>", "2 accounts in 2 documents from 2 collections",
		"egg-shaped craft", "What the accounts say", `egg <span class="n" title="Accounts that say this">×2</span>`,
		`href="/doc/1?t=tok&amp;s=1&amp;p=1"`, "page 2", "It was egg-shaped.", "A white oval.",
		"This quote wasn't found on the page", `href="/atlas?t=tok&amp;s=1"`, `href="/dossier?t=tok&amp;q=e%3A1"`,
		`data-add-one="2"`)
	if strings.Index(body, "Old file") > strings.Index(body, "New file") {
		t.Error("accounts should run earliest document first")
	}
	if n := strings.Count(body, "wasn't found"); n != 1 {
		t.Errorf("unfound-quote warning shown %d times, want 1 (sighting 2 only)", n)
	}
	_, byS := get("/incident?t=tok&s=2")
	if !strings.Contains(byS, "<title>1964-04-24 · Socorro, US") {
		t.Error("?s= should find the sighting's incident")
	}
	if code, body := get("/incident/99?t=tok"); code != 404 || !strings.Contains(body, "Incident not found") {
		t.Errorf("missing incident: %d", code)
	}
	if _, err := pool.Exec(t.Context(), "INSERT INTO sightings(id, document_id, date) VALUES(50, 1, '1999')"); err != nil {
		t.Fatal(err)
	}
	if _, body := get("/incident?t=tok&s=50"); !strings.Contains(body, "isn't part of any incident yet") {
		t.Error("a sighting in no incident should say so")
	}
	if code, _ := get("/incident/abc?t=tok"); code != 404 {
		t.Errorf("bad id: %d", code)
	}
}
