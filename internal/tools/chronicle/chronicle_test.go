package chronicle

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	chron "dixie/internal/chronicle"
	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestChronicleTool(t *testing.T) {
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
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	area, _ := chron.AreaScope(ctx, pool)
	kid, err := chron.AddScope(ctx, pool, "", "keywords", "", "AARO", []string{"AARO", "All-domain Anomaly Resolution Office"}, "")
	if err != nil {
		t.Fatal(err)
	}
	page := 2
	for _, x := range []struct {
		scope int64
		e     chron.Event
		day   time.Time
	}{
		{area.ID, chron.Event{Type: "development", Title: "AARO publishes case files", Description: "AARO published 12 case files.",
			Source: "model", Evidence: []chron.Evidence{{Kind: "doc", ID: 7, Page: &page}, {Kind: "news", ID: 3}}}, now.AddDate(0, 0, -3)},
		{area.ID, chron.Event{Type: "release", Title: "New release from PURSUE releases: 4 file(s)", Source: "detector"}, now.AddDate(0, 0, -10)},
		{area.ID, chron.Event{Type: "flap", Title: "Flap: Phoenix 1997", Source: "detector"}, now.AddDate(0, -3, 0)},
		{kid, chron.Event{Type: "development", Title: "AARO director testifies", Source: "model"}, now.AddDate(0, 0, -2)},
	} {
		e := x.e
		if _, err := chron.Upsert(ctx, pool, x.scope, &e, x.day); err != nil {
			t.Fatal(err)
		}
	}
	// the whole area, last 30 days: the context block with sources
	out, err := Read(ctx, pool, "", Query{}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[CHRONICLE: Whole research area]", "Recorded since 2026-10-31:", "AARO publishes case files: AARO published 12 case files. {doc 7 p. 3, news 3}",
		"New release from PURSUE releases"} {
		if !strings.Contains(out, want) {
			t.Errorf("area answer lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Phoenix 1997") {
		t.Errorf("an entry older than 30 days in the window:\n%s", out)
	}
	// a kept scope by name
	out, _ = Read(ctx, pool, "", Query{Scope: "aaro"}, now)
	if !strings.Contains(out, "[CHRONICLE: AARO]") || !strings.Contains(out, "AARO director testifies") || strings.Contains(out, "PURSUE") {
		t.Errorf("scope answer:\n%s", out)
	}
	// words with no scope: the whole area's entries that mention them, with a note
	out, _ = Read(ctx, pool, "", Query{Scope: "Phoenix", Since: "2026"}, now)
	if !strings.Contains(out, `No chronicle is kept for "Phoenix"`) || !strings.Contains(out, "Flap: Phoenix 1997") || !strings.Contains(out, ": 1\n") {
		t.Errorf("words answer:\n%s", out)
	}
	if _, err := Read(ctx, pool, "", Query{Since: "last week"}, now); err == nil {
		t.Error("a bad date was taken")
	}
	// through the registered tool, as the chat calls it
	var tool *agent.NativeTool
	for _, n := range agent.Natives() {
		if n.Spec.Name == "chronicle" {
			n := n
			tool = &n
		}
	}
	if tool == nil || tool.Spec.ApprovalDefault {
		t.Fatalf("chronicle tool not registered, or it asks for approval: %+v", tool)
	}
	ex := tool.New(&agent.NativeEnv{DB: pool, Workspace: t.TempDir()})
	args, _ := json.Marshal(map[string]any{"query": "case files", "days": 3650})
	res, err := ex.Exec(ctx, agent.Call{Name: "chronicle", Args: args})
	if err != nil || !res.OK || !strings.Contains(res.Output, "AARO publishes case files") {
		t.Fatalf("tool call: %v %+v", err, res)
	}
}
