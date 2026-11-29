package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	_ "dixie/internal/clijobs" // sets creatures.StoryBuilder (the claim-lineage engine)
	"dixie/internal/creatures"
	"dixie/internal/profile"
)

func TestEvidencePages(t *testing.T) {
	ctx := context.Background()
	pool, s, get := anTestServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(path string, form url.Values, origin bool) (int, string) {
		form.Set("t", "tok")
		req, _ := http.NewRequest("POST", ts.URL+path+"?t=tok", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin {
			req.Header.Set("Origin", ts.URL)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Location") + string(b)
	}
	if code, body := get("/evidence"); code != 200 || !strings.Contains(body, "The register is empty.") || !strings.Contains(body, `data-slug="evidence"`) {
		t.Fatalf("empty register: %d", code)
	}
	if _, err := creatures.Seed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := creatures.SeedReference(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var bigfoot string
	pool.QueryRow(ctx, "SELECT id::text FROM creatures WHERE slug='bigfoot'").Scan(&bigfoot)
	pool.Exec(ctx, "INSERT INTO creature_sightings(creature_id, sighting_id, basis) VALUES ("+bigfoot+", 1, 'agent')")

	// the form, and adding: only from this site's own page with the token
	if code, body := get("/evidence/new?creature=" + bigfoot); code != 200 || !strings.Contains(body, `<option value="`+bigfoot+`" selected>Bigfoot</option>`) ||
		!strings.Contains(body, `name="dermal_ridges"`) {
		t.Fatalf("new form: %d", code)
	}
	item := url.Values{"title": {"Bluff Creek cast <x>"}, "kind": {"cast"}, "creature_id": {bigfoot}, "collected_on": {"1958-08"},
		"place": {"Bluff Creek"}, "length_cm": {"40,6"}, "status": {"unexamined"}}
	if code, _ := post("/evidence", item, false); code != 403 {
		t.Errorf("a post without this site's origin: %d", code)
	}
	if n := count(t, pool, "evidence_items"); n != 0 {
		t.Fatal("added without the guard")
	}
	code, loc := post("/evidence", item, true)
	if code != 303 || !strings.HasPrefix(loc, "/evidence/1?t=tok&flash=item+added") {
		t.Fatalf("add: %d %s", code, loc)
	}
	bad := url.Values{"title": {"x"}, "kind": {"cast"}, "status": {"hoax"}}
	if code, loc := post("/evidence", bad, true); code != 303 || !strings.Contains(loc, "/evidence/new") || !strings.Contains(loc, "flash=%21a+hoax+needs") {
		t.Errorf("hoax without source: %d %s", code, loc)
	}
	for path, form := range map[string]url.Values{
		"/evidence/1/custody": {"action": {"transferred"}, "on_date": {"1959"}, "from": {"road crew"}, "to": {"a museum"},
			"now_held": {"1"}, "document_id": {"1"}, "page": {"4"}, "note": {"per the book"}},
		"/evidence/1/test":   {"lab": {"a museum"}, "method": {"morphology"}, "result": {"carved"}, "published_ref": {"A. Writer (1961)"}},
		"/evidence/1/source": {"document_id": {"1"}, "note": {"the find"}},
		"/evidence/1/report": {"sighting_id": {"1"}},
	} {
		if code, loc := post(path, form, true); code != 303 || strings.Contains(loc, "%21") {
			t.Errorf("%s: %d %s", path, code, loc)
		}
	}
	if _, loc := post("/evidence/1/source", url.Values{"document_id": {"77"}}, true); !strings.Contains(loc, "no+document+77") {
		t.Errorf("missing document: %s", loc)
	}
	code, body := get("/evidence/1")
	if code != 200 {
		t.Fatalf("item: %d", code)
	}
	mustContain(t, "item", body, "<title>Bluff Creek cast &lt;x&gt; · Test</title>", "Chain of custody", "<b>transferred</b> from road crew to a museum",
		"A book</a>", ", page 4", "per the book", "morphology", "A. Writer (1961)", "Held by now</th><td>a museum", "length 40.6 cm",
		"Tier 1", "Orange lights in formation", `action="/evidence/1/remove?t=tok"`, `name="t" value="tok"`, "Delete this item")
	if code, body := get("/evidence/1/edit"); code != 200 || !strings.Contains(body, `value="Bluff Creek cast &lt;x&gt;"`) {
		t.Errorf("edit form: %d", code)
	}
	edit := url.Values{"title": {"Bluff Creek cast"}, "kind": {"cast"}, "creature_id": {bigfoot}, "status": {"misidentified"},
		"identified_as": {"carved wooden foot"}, "held_by": {"a museum"}}
	if code, loc := post("/evidence/1", edit, true); code != 303 || !strings.Contains(loc, "flash=saved") {
		t.Errorf("save: %d %s", code, loc)
	}
	_, body = get("/evidence?status=misidentified")
	mustContain(t, "index", body, "<title>Evidence · Test</title>", "Bluff Creek cast</b>", "as carved wooden foot", "1 of 1 items",
		">Misidentified<", "1 · 1 · 1")
	if _, body := get("/evidence?kind=hair"); !strings.Contains(body, "No item matches.") {
		t.Error("kind filter")
	}
	// remove a part, then delete (needs the tick)
	var tid string
	pool.QueryRow(ctx, "SELECT id::text FROM evidence_tests").Scan(&tid)
	if _, loc := post("/evidence/1/remove", url.Values{"part": {"test"}, "id": {tid}}, true); !strings.Contains(loc, "flash=removed") {
		t.Errorf("remove: %s", loc)
	}
	for _, p := range []string{"/evidence/9", "/evidence/x", "/evidence/1/nope"} {
		if code, _ := get(p); code != 404 {
			t.Errorf("%s: %d", p, code)
		}
	}

	// the creature page: evidence, traditions, story, comparable cases, report tiers
	code, body = get("/creatures/" + bigfoot)
	if code != 200 {
		t.Fatalf("creature: %d", code)
	}
	mustContain(t, "creature", body, `id="evidence"`, "Bluff Creek cast</b>", "Stó:lō (Coast Salish)", "Sásq&#x27;ets",
		"Identification contested.", "How the story travelled", "Earliest attestation", "Comparable cases", "Mountain gorilla",
		"same category: hominid", "not graded", `action="/creatures/`+bigfoot+`/tier?t=tok"`)
	if code, loc := post("/creatures/"+bigfoot+"/tier", url.Values{"sighting_id": {"1"}, "tier": {"modern sighting"}}, true); code != 303 || !strings.Contains(loc, "tier+saved") {
		t.Errorf("tier: %d %s", code, loc)
	}
	if _, loc := post("/creatures/"+bigfoot+"/tier", url.Values{"sighting_id": {"2"}, "tier": {"tradition"}}, true); !strings.Contains(loc, "not+linked") {
		t.Errorf("tier on an unlinked report: %s", loc)
	}
	if code, _ := post("/creatures/"+bigfoot+"/tier", url.Values{"sighting_id": {"1"}, "tier": {"tradition"}}, false); code != 403 {
		t.Errorf("tier without the guard: %d", code)
	}
	if _, body := get("/creatures/" + bigfoot); !strings.Contains(body, `title="a witness&#x27;s report of an encounter">modern sighting</span>`) {
		t.Error("tier not shown")
	}
	// the rediscoveries reference
	code, body = get("/creatures/rediscoveries")
	mustContain(t, "rediscoveries", body, "<title>Extinct and rediscovered · Test</title>", "Coelacanth", "Latimeria chalumnae",
		"22 December 1938", "Nature 143", "Takahē", "20 November 1948", "dates uncertain", "not rediscovered", "Okapi")
	if code != 200 {
		t.Fatalf("rediscoveries: %d", code)
	}
	if _, body := get("/creatures/rediscoveries?kind=not+rediscovered"); !strings.Contains(body, "1 of ") || strings.Contains(body, "Coelacanth") {
		t.Error("kind filter")
	}
	if _, loc := post("/evidence/1/delete", url.Values{}, true); !strings.Contains(loc, "tick") {
		t.Errorf("delete without the tick: %s", loc)
	}
	if _, loc := post("/evidence/1/delete", url.Values{"confirm": {"yes"}}, true); !strings.Contains(loc, "item+deleted") || count(t, pool, "evidence_items") != 0 {
		t.Errorf("delete: %s", loc)
	}
}

func count(t *testing.T, pool *pgxpool.Pool, table string) int {
	t.Helper()
	var n int
	pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n)
	return n
}

// The evidence register and the rediscoveries page belong to the creatures module: the UAP area and Scriptorium
// have no Evidence menu entry and the pages 404 there.
func TestEvidenceModuleGating(t *testing.T) {
	pool := areaPool(t, "tok")
	for _, c := range []struct {
		name     string
		features []string
		on       bool
	}{{"invisible-college", []string{"sightings", "sky"}, false}, {"esoteric", []string{"texts"}, false},
		{"cryptozoology", []string{"sightings", "creatures"}, true}} {
		f, _ := profile.ParseFeatures(c.features)
		s := New(pool, c.name, "test", "")
		s.Profile = ProfileInfo{Name: c.name, Features: f}
		ts := httptest.NewServer(s)
		for _, p := range []string{"/evidence", "/evidence/new", "/creatures/rediscoveries"} {
			resp, err := http.Get(ts.URL + p + "?t=tok")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if (resp.StatusCode == 200) != c.on {
				t.Errorf("%s: %s %d", c.name, p, resp.StatusCode)
			}
		}
		resp, _ := http.Get(ts.URL + "/system/jobs?t=tok")
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(b), `data-slug="evidence"`) != c.on {
			t.Errorf("%s: Evidence menu entry shown=%v", c.name, !c.on)
		}
		ts.Close()
	}
}
