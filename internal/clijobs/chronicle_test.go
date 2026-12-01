package clijobs

import (
	"context"
	"strings"
	"testing"
	"time"
)

// `chronicle generate` and the scheduled chronicle.cycle job, with the extraction role's model faked: the model
// is asked once per day with items, its development is stored with the model's name and its source, the usage is
// recorded, and a second pass asks nothing.
func TestChronicleCommandAndJob(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	y := time.Now().AddDate(0, 0, -1)
	d.exec(t, "INSERT INTO rss_feeds(id, url, title) VALUES (1, 'https://example.org/feed', 'UFO Wire')")
	d.exec(t, `INSERT INTO rss_items(feed_id, guid, title, summary, link, relevance, created_at) VALUES
		(1, 'a', 'AARO opens a new reporting portal', 'The All-domain Anomaly Resolution Office opened a reporting portal for former officials.', 'https://example.org/a', 3, $1),
		(1, 'b', 'Second item', 'Other news.', 'https://example.org/b', 3, $1)`, time.Date(y.Year(), y.Month(), y.Day(), 9, 0, 0, 0, time.Local))
	f := newFakeModel(t, d, []canned{
		{Needle: "keep a dated chronicle", Reply: `[{"title": "AARO opens a reporting portal for former officials", "description": "The All-domain Anomaly Resolution Office opened a reporting portal for former officials.", "significance": "medium", "items": [1]}]`},
		{Needle: "current state", Reply: `{"summary": "AARO opened a reporting portal for former officials.", "key_entities": ["AARO"], "trend": "new"}`},
	}, "extraction")
	var lines []string
	env := f.env(d, &lines)
	c := commands["chronicle"]
	a, err := parse(c.Name, c.Opts, c.Pos, []string{"generate", "--days", "1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run(ctx, env, a); err != nil {
		t.Fatal(err)
	}
	if last := lines[len(lines)-1]; !strings.Contains(last, "Whole research area: 1 day(s) built, 2 model call(s)") {
		t.Fatalf("output: %q", lines)
	}
	var title, model, ev string
	if err := d.Pool.QueryRow(ctx, "SELECT title, coalesce(model,''), evidence::text FROM chronicle_events WHERE event_type='development'").
		Scan(&title, &model, &ev); err != nil {
		t.Fatal(err)
	}
	if title != "AARO opens a reporting portal for former officials" || model != "extraction→openai/fake-extraction" ||
		!strings.Contains(ev, `"u": "https://example.org/a"`) {
		t.Errorf("row: %q %q %s", title, model, ev)
	}
	var usage int
	d.Pool.QueryRow(ctx, "SELECT count(*) FROM llm_usage WHERE kind='chronicle'").Scan(&usage)
	if usage != 2 {
		t.Errorf("usage rows: %d", usage)
	}
	// the scheduled pass: yesterday is done, so the only model call is none (the state paragraph is fresh)
	calls := len(f.requests())
	res, err := ChronicleCycleJob(Setup{Pool: d.Pool, Workspace: d.WS})(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.requests()) != calls {
		t.Errorf("the cycle asked the model again: %d calls", len(f.requests())-calls)
	}
	if s := res.(map[string]any)["summary"].(string); !strings.HasPrefix(s, "chronicle: ") {
		t.Errorf("cycle summary: %q", s)
	}
	// without the model (--no-model) the backfill estimate still counts what it would need
	lines = nil
	a, _ = parse(c.Name, c.Opts, c.Pos, []string{"backfill", "--estimate", "--no-model"})
	if _, err := c.Run(ctx, env, a); err != nil {
		t.Fatal(err)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "Whole research area: ") {
		t.Errorf("estimate: %q", lines)
	}
}
