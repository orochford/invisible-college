package dossiers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/db"
	"dixie/internal/dossierchat"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestAgentAddsItemsAndManualSightings(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	for _, q := range []string{
		"INSERT INTO agents(id, name, model, system_prompt) VALUES (1, 'Curator', 'fake', 'x')",
		"INSERT INTO documents(id, title, source) VALUES (1, 'The Socorro Landing', 'book:socorro')",
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES (1, 0, '12', 'Police officer Lonnie Zamora saw a shiny object land near Socorro in 1964.')",
		"INSERT INTO rss_feeds(id, url, title) VALUES (1, 'https://n.example/f', 'Desk')",
		"INSERT INTO rss_items(id, feed_id, guid, title, link, summary) VALUES (5, 1, 'g', 'New lights', 'https://n.example/a', 'Lights seen.')",
		"SELECT setval('documents_id_seq', 10)",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	ws := t.TempDir()
	dir := filepath.Join(ws, "dossiers")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "socorro-1964.md"), []byte("# Dossier: Socorro 1964\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "socorro-1964.json"), []byte(`{"label": "Socorro 1964", "reports": 1}`), 0o644)
	env := &agent.NativeEnv{DB: pool, Workspace: ws, Models: models{}}
	reg := agent.NativeRegistry(ctx, env)
	for _, n := range []string{"dossier_add_item", "sighting_add_manual"} {
		if tl, ok := reg.Get(n); !ok || !tl.ApprovalDefault || tl.Source != "built-in" {
			t.Fatalf("%s catalog entry: %+v %v", n, tl, ok)
		}
	}
	ag := agent.Agent{ID: 1, Name: "Curator", Model: "fake", Tools: []string{"dossier_add_item", "sighting_add_manual"}}
	asked := 0
	run := func(tool string, approve bool, args string) (bool, string) {
		ex := agent.Executing{Registry: reg, Overrides: agent.Overrides{}, Turn: agent.TurnContext{Kind: "chat"},
			Approve: func(context.Context, agent.Agent, string, map[string]any) bool { asked++; return approve }}
		ok, out, _ := agent.Execute(ctx, ex, ag, tool, args)
		return ok, out
	}
	// approval is asked; a refusal adds nothing
	if ok, out := run("dossier_add_item", false, `{"dossier": "socorro-1964", "kind": "note", "text": "x"}`); ok || out != agent.DeniedText || asked != 1 {
		t.Fatalf("denied: %v %q", ok, out)
	}
	if ok, out := run("sighting_add_manual", false, `{"description": "x", "source": "y", "date": "1964"}`); ok || out != agent.DeniedText || asked != 2 {
		t.Fatalf("denied: %v %q", ok, out)
	}
	var n int
	pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM dossier_items) + (SELECT count(*) FROM sightings)").Scan(&n)
	if n != 0 {
		t.Fatalf("a refused call added %d row(s)", n)
	}
	// a note, a news item, a passage by page and quote, recorded as added by the agent
	for _, c := range []struct{ args, want string }{
		{`{"dossier": "Socorro 1964", "kind": "note", "text": "Check the police log #todo"}`, `Added note "Check the police log #todo" to the dossier "Socorro 1964" (/dossier/view/socorro-1964#item-1) as item 1, recorded as added by Curator.`},
		{`{"dossier": "socorro-1964", "kind": "news", "news_item_id": 5, "note": "related"}`, `Added news item "New lights"`},
		{`{"dossier": "socorro-1964", "kind": "passage", "document_id": 1, "page": 1, "text": "saw a shiny object land"}`, `Added passage "The Socorro Landing"`},
		{`{"dossier": "socorro-1964", "kind": "link", "url": "https://example.org/x", "title": "A page"}`, `Added link "A page"`},
		{`{"new_title": "Lights", "kind": "news", "news_item_id": 5}`, `to a new dossier "Lights" (/dossier/view/lights#item-5)`},
	} {
		if ok, out := run("dossier_add_item", true, c.args); !ok || !strings.Contains(out, c.want) {
			t.Errorf("%s: %v %q", c.args, ok, out)
		}
	}
	items, _ := dossierchat.Items(ctx, pool, "socorro-1964")
	if len(items) != 4 || items[0].AddedBy != "Curator" || items[0].Tags[0] != "todo" || items[2].PageLabel != "12" {
		t.Fatalf("items: %d %+v", len(items), items[0])
	}
	md, _ := os.ReadFile(filepath.Join(dir, "socorro-1964.md"))
	if !strings.Contains(string(md), "added by Curator (agent)") {
		t.Errorf("md:\n%s", md)
	}
	for _, c := range []struct{ args, want string }{
		{`{"kind": "note", "text": "x"}`, "say which dossier"},
		{`{"dossier": "socorro-1964", "kind": "note"}`, "write the note"},
		{`{"dossier": "socorro-1964", "kind": "passage", "document_id": 1, "page": 0, "text": "x"}`, "page must be a page number from 1"},
		{`{"dossier": "socorro-1964", "kind": "news", "news_item_id": 99}`, "no news item 99"},
		{`{"dossier": "roswell", "kind": "note", "text": "x"}`, `no dossier matches "roswell"`},
		{`{"dossier": "socorro-1964", "kind": "file", "document_id": 1}`, "can't upload files"},
	} {
		if ok, out := run("dossier_add_item", true, c.args); ok || !strings.Contains(out, c.want) {
			t.Errorf("%s: %v %q", c.args, ok, out)
		}
	}
	// a sighting entered by hand, into the dossier
	ok, out := run("sighting_add_manual", true, `{"description": "A glowing disc over the river.", "date": "1964-04", "place": "Socorro",
		"lat": 34.05, "lon": -106.9, "source": "Letter to the editor", "confidence": "low", "dossier": "socorro-1964"}`)
	if !ok || !strings.Contains(out, "flagged manual and recorded as added by Curator") || !strings.Contains(out, "Placed at 34.0500, -106.9000 (coordinates)") ||
		!strings.Contains(out, `Added to the dossier "Socorro 1964"`) {
		t.Fatalf("manual: %v %q", ok, out)
	}
	all, _ := dossierchat.ListManual(ctx, pool)
	if len(all) != 1 || all[0].AddedBy != "Curator" || all[0].Dossier != "socorro-1964" || all[0].DatePrecision != "month" || all[0].Confidence != "low" {
		t.Fatalf("manual rows: %+v", all)
	}
	// without a dossier; and the mistakes
	if ok, out := run("sighting_add_manual", true, `{"description": "Lights.", "place": "Magdalena", "source": "Clipping"}`); !ok ||
		!strings.Contains(out, "Not placed on the map yet") {
		t.Errorf("standalone: %v %q", ok, out)
	}
	for _, c := range []struct{ args, want string }{
		{`{"description": "x", "source": " "}`, "say where this comes from"},
		{`{"description": "x", "source": "y"}`, "give at least a date or a place"},
		{`{"description": "x", "source": "y", "date": "1964", "confidence": "sure"}`, "confidence must be low, medium or high"},
		{`{"description": "x", "source": "y", "date": "1964", "lat": 12}`, "give both latitude and longitude"},
		{`{"source": "y", "date": "1964"}`, "missing 1 required positional argument: 'description'"},
	} {
		if ok, out := run("sighting_add_manual", true, c.args); ok || !strings.Contains(out, c.want) {
			t.Errorf("%s: %v %q", c.args, ok, out)
		}
	}
	// not granted: not run
	ag.Tools = nil
	if ok, out := run("sighting_add_manual", true, `{"description": "x", "source": "y", "date": "1964"}`); ok || !strings.Contains(out, "not available to this agent") {
		t.Errorf("ungranted: %q", out)
	}
}
