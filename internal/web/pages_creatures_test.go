package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"dixie/internal/creatures"
	"dixie/internal/profile"
)

func TestCreaturePages(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	if code, body := get("/creatures"); code != 200 || !strings.Contains(body, "The register is empty.") {
		t.Fatalf("empty register: %d", code)
	}
	if _, err := creatures.Seed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var bigfoot int64
	pool.QueryRow(ctx, "SELECT id FROM creatures WHERE slug='bigfoot'").Scan(&bigfoot)
	for _, q := range []string{
		"UPDATE sightings SET lat=38.9, lon=-77.0 WHERE id=1",
		"INSERT INTO creature_sightings(creature_id, sighting_id, basis, note) VALUES (" + itoa64(bigfoot) + ", 1, 'agent', 'named by the witness'), (" + itoa64(bigfoot) + ", 2, 'extracted', '')",
		"INSERT INTO creature_reports(sighting_id, creature, size, evidence) VALUES (1, 'Sasquatch', 'over 2 m', 'tracks, casts')",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/creatures")
	if code != 200 {
		t.Fatalf("/creatures: %d", code)
	}
	mustContain(t, "index", body, "<title>Creatures · Test</title>", "Creature register", "Loch Ness Monster", "also Nessie, Niseag",
		"Mokele-mbembe", "Giant squid", "15 of 15 creatures", `data-slug="creatures"`, ">Extinct, survival claimed<",
		"Linked reports", "uncertain")
	_, body = get("/creatures?category=hominid")
	mustContain(t, "category", body, "5 of 15 creatures", `<input type="hidden" name="category" value="hominid">`, "Orang pendek")
	if strings.Contains(body, "Loch Ness Monster</b>") {
		t.Error("category filter")
	}
	_, body = get("/creatures?q=sasquatch&status=unconfirmed")
	mustContain(t, "search", body, "1 of 15 creatures", "Bigfoot</b>")
	_, body = get("/creatures?region=Tasmania")
	mustContain(t, "region", body, "1 of 15 creatures", "Thylacine</b>")

	code, body = get("/creatures/" + itoa64(bigfoot))
	if code != 200 {
		t.Fatalf("one creature: %d", code)
	}
	mustContain(t, "creature", body, "<title>Bigfoot · Test</title>", "Sásq&#x27;ets", "Halq&#x27;eméylem", "Maclean",
		"Patterson-Gimlin", "In the graph", "Orange lights in formation", "size: over 2 m · evidence: tracks, casts",
		"linked agent: named by the witness", "linked extracted", "case card", `<circle cx=`, "Reports per year, 1920–1954",
		"first record: 1929", "A book", "2 report(s)", ">Sources<", `id="crmap-cfg"`, `"lat":38.9,"lon":-77,"cat":"_none","y":1952`,
		`GeoMap.mount("crmap")`, `id="dxdp"`)
	for _, p := range []string{"/creatures/99999", "/creatures/x"} {
		if code, body := get(p); code != 404 || body != "no such creature" {
			t.Errorf("%s: %d %q", p, code, body)
		}
	}
	// the graph node links back to the register
	var ent int64
	pool.QueryRow(ctx, "SELECT entity_id FROM creatures WHERE id=$1", bigfoot).Scan(&ent)
	if _, body := get("/graph/entity/" + itoa64(ent)); !strings.Contains(body, `href="/creatures/`+itoa64(bigfoot)+`?t=tok" title="Open this creature's entry in the creature register">Register entry`) {
		t.Error("graph entity page: no link to the register entry")
	}
}

// The creatures module is off in the UAP area and Scriptorium (no menu entry, the pages 404) and on in the
// Bestiary, which has no sky module.
func TestCreaturesModuleGating(t *testing.T) {
	pool := areaPool(t, "tok")
	for _, c := range []struct {
		name     string
		features []string
		on, sky  bool
	}{{"invisible-college", []string{"sightings", "sky"}, false, true}, {"esoteric", []string{"texts"}, false, false},
		{"cryptozoology", []string{"sightings", "creatures"}, true, false}} {
		f, err := profile.ParseFeatures(c.features)
		if err != nil {
			t.Fatal(err)
		}
		s := New(pool, c.name, "test", "")
		s.Profile = ProfileInfo{Name: c.name, Features: f}
		ts := httptest.NewServer(s)
		fetch := func(path string) (int, string) {
			req, _ := http.NewRequest("GET", ts.URL+path+"?t=tok", nil)
			req.Header.Set("Accept", "text/html")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b)
		}
		code, body := fetch("/creatures")
		if c.on && code != 200 || !c.on && (code != 404 || !strings.Contains(body, "Creatures</b> module")) {
			t.Errorf("%s: /creatures %d", c.name, code)
		}
		if code, _ := fetch("/creatures/1"); !c.on && code != 404 {
			t.Errorf("%s: /creatures/1 %d", c.name, code)
		}
		_, home := fetch("/system/jobs")
		if strings.Contains(home, `data-slug="creatures"`) != c.on {
			t.Errorf("%s: creatures menu entry shown=%v", c.name, !c.on)
		}
		if _, body := fetch("/atlas/sky/1"); strings.Contains(body, "Sky</b> module") == c.sky {
			t.Errorf("%s: sky module on=%v but the sky chart route says otherwise", c.name, c.sky)
		}
		ts.Close()
	}
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
