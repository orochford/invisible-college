package web

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"dixie/internal/chronicle"
)

func TestChroniclePages(t *testing.T) {
	ctx := context.Background()
	pool, s, get := anTestServer(t)
	getJSON := func(path string, v any) {
		t.Helper()
		code, body := get(path)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		if err := json.Unmarshal([]byte(body), v); err != nil {
			t.Fatalf("%s: %v %s", path, err, body)
		}
	}
	code, body := get("/chronicle")
	if code != 200 {
		t.Fatalf("/chronicle: %d", code)
	}
	mustContain(t, "page", body, "<title>Chronicle · Test</title>", `data-slug="chronicle"`, "Generate now", "Build the past",
		`id="ch-svg"`, "past period(s) to build", `name="id" value="chronicle-backfill"`)

	var scopes struct {
		Scopes []struct {
			ID    int64  `json:"id"`
			Kind  string `json:"kind"`
			Label string `json:"label"`
		} `json:"scopes"`
	}
	getJSON("/chronicle/scopes.json", &scopes)
	if len(scopes.Scopes) != 1 || scopes.Scopes[0].Kind != "area" {
		t.Fatalf("scopes: %+v", scopes)
	}
	area := scopes.Scopes[0].ID

	// add a keyword scope and an entity scope; a dossier that is not there is refused
	rec := post(t, s, "/chronicle/scopes", url.Values{"do": {"add"}, "kind": {"keywords"}, "terms": {"Skinwalker Ranch\nUinta Basin"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id"`) {
		t.Fatalf("add keywords: %d %s", rec.Code, rec.Body)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO entities(name, type, aliases) VALUES ('AARO', 'program', '{All-domain Anomaly Resolution Office}')"); err != nil {
		t.Fatal(err)
	}
	var cands struct {
		Candidates []struct{ Ref, Label string } `json:"candidates"`
	}
	getJSON("/chronicle/pick.json?kind=entity&q=anomaly", &cands)
	if len(cands.Candidates) != 1 || cands.Candidates[0].Label != "AARO" {
		t.Fatalf("pick: %+v", cands)
	}
	if rec = post(t, s, "/chronicle/scopes", url.Values{"do": {"add"}, "kind": {"entity"}, "ref": {cands.Candidates[0].Ref}}); rec.Code != 200 {
		t.Fatalf("add entity: %d %s", rec.Code, rec.Body)
	}
	if rec = post(t, s, "/chronicle/scopes", url.Values{"do": {"add"}, "kind": {"dossier"}, "ref": {"no-such"}}); rec.Code != 400 ||
		!strings.Contains(rec.Body.String(), `no dossier`) {
		t.Errorf("missing dossier: %d %s", rec.Code, rec.Body)
	}
	getJSON("/chronicle/scopes.json", &scopes)
	if len(scopes.Scopes) != 3 || scopes.Scopes[0].Kind != "area" {
		t.Fatalf("scopes after adding: %+v", scopes)
	}

	// events with their evidence links; pin and delete
	page := 1
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.Local)
	for _, e := range []*chronicle.Event{
		{Type: "development", Title: "AARO publishes case files", Description: "AARO published case files.", Source: "model", Model: "fake",
			Significance: "high", Evidence: []chronicle.Evidence{{Kind: "doc", ID: 1, Page: &page}, {Kind: "news", ID: 4, URL: "https://example.org/a"},
				{Kind: "report", ID: 2, Doc: 1, Page: &page}, {Kind: "flap", ID: 3}}},
		{Type: "news_spike", Title: "News spike: 9 (usual 1.0 a day) news items", Source: "detector"},
	} {
		if _, err := chronicle.Upsert(ctx, pool, area, e, day); err != nil {
			t.Fatal(err)
		}
	}
	var data struct {
		Events []struct {
			ID       int64  `json:"id"`
			Title    string `json:"title"`
			Pinned   bool   `json:"pinned"`
			Evidence []struct {
				Kind string `json:"k"`
				Href string `json:"href"`
			} `json:"evidence"`
		} `json:"events"`
		State any `json:"state"`
	}
	getJSON("/chronicle/data.json", &data)
	if len(data.Events) != 2 {
		t.Fatalf("data: %+v", data)
	}
	var dev = data.Events[0]
	if dev.Title != "AARO publishes case files" {
		dev = data.Events[1]
	}
	var hrefs []string
	for _, v := range dev.Evidence {
		hrefs = append(hrefs, v.Href)
	}
	if strings.Join(hrefs, " ") != "/doc/1?p=1 https://example.org/a /doc/1?p=1&s=2 /flaps/3" {
		t.Errorf("evidence links: %v", hrefs)
	}
	if rec = post(t, s, "/chronicle/event", url.Values{"id": {itoa64(dev.ID)}, "do": {"pin"}}); rec.Code != 200 {
		t.Fatalf("pin: %d %s", rec.Code, rec.Body)
	}
	var other int64
	for _, e := range data.Events {
		if e.ID != dev.ID {
			other = e.ID
		}
	}
	if rec = post(t, s, "/chronicle/event", url.Values{"id": {itoa64(other)}, "do": {"delete"}}); rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	getJSON("/chronicle/data.json?scope="+itoa64(area), &data)
	if len(data.Events) != 1 || !data.Events[0].Pinned {
		t.Fatalf("after pin and delete: %+v", data.Events)
	}
	var cb struct{ Context string }
	getJSON("/chronicle/context.json", &cb)
	if !strings.Contains(cb.Context, "Pinned:\n- [2026-11-20 development] AARO publishes case files") {
		t.Errorf("context: %s", cb.Context)
	}

	// status: no model here, so Generate makes no model calls
	var st struct {
		Model    struct{ Problem string } `json:"model"`
		Schedule bool                     `json:"schedule"`
		Generate struct {
			ModelCalls int `json:"model_calls"`
		} `json:"generate"`
	}
	getJSON("/chronicle/status.json?days=7", &st)
	if st.Model.Problem == "" || !st.Schedule || st.Generate.ModelCalls != 0 {
		t.Errorf("status: %+v", st)
	}
	// Generate now queues the command; a second press finds it queued
	rec = post(t, s, "/chronicle/generate", url.Values{"scope": {itoa64(area)}, "days": {"99"}})
	if rec.Code != 200 {
		t.Fatalf("generate: %d %s", rec.Code, rec.Body)
	}
	var argv string
	pool.QueryRow(ctx, "SELECT args->>'argv' FROM jobs WHERE kind='cli' ORDER BY id DESC LIMIT 1").Scan(&argv)
	if argv != `["chronicle", "generate", "--scope", "`+itoa64(area)+`", "--days", "30"]` {
		t.Errorf("queued: %s", argv)
	}
	if rec = post(t, s, "/chronicle/generate", url.Values{"days": {"1"}}); !strings.Contains(rec.Body.String(), `"already":true`) {
		t.Errorf("second generate: %s", rec.Body)
	}
	// a post from another site is refused
	req := httptest.NewRequest("POST", "/chronicle/event?t=tok", strings.NewReader("id=1&do=delete&t=tok"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Errorf("cross-site post: %d", w.Code)
	}
	// removing a scope; the whole area stays
	if rec = post(t, s, "/chronicle/scopes", url.Values{"do": {"delete"}, "id": {itoa64(area)}}); rec.Code != 400 {
		t.Errorf("deleting the area: %d", rec.Code)
	}
	// a database without the chronicle's tables says so
	if _, err := pool.Exec(ctx, "DROP TABLE chronicle_events CASCADE"); err != nil {
		t.Fatal(err)
	}
	if _, body := get("/chronicle"); !strings.Contains(body, "Not set up yet") {
		t.Error("no note on a database without the tables")
	}
	if code, _ := get("/chronicle/data.json"); code != 503 {
		t.Errorf("data without the tables: %d", code)
	}
}
