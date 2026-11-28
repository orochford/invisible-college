package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func triggerDB(t *testing.T) *pgxpool.Pool {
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
	pool.Exec(ctx, "INSERT INTO agents(name, system_prompt) VALUES('curator', 'x')")
	if _, err := pool.Exec(ctx, "INSERT INTO collections(name, slug) VALUES('PURSUE releases', 'pursue'), ('UFO books', 'ufo-books')"); err != nil {
		t.Fatal(err)
	}
	return pool
}

func runs(t *testing.T, pool *pgxpool.Pool) []map[string]any {
	rows, _ := pool.Query(context.Background(), "SELECT args FROM jobs WHERE kind='agent.run' ORDER BY id")
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var b []byte
		rows.Scan(&b)
		m := map[string]any{}
		json.Unmarshal(b, &m)
		out = append(out, m)
	}
	return out
}

func TestTriggerEvaluation(t *testing.T) {
	ctx := context.Background()
	pool := triggerDB(t)
	now := time.Now().UTC()
	if _, err := pool.Exec(ctx, "INSERT INTO documents(title, source, collection_id) VALUES('old file', 's', 1)"); err != nil {
		t.Fatal(err)
	}
	// schedule: every 10 min, last run 11 min ago -> fires once, then not again
	pool.Exec(ctx, `INSERT INTO agent_triggers(agent_id, name, kind, every_minutes, last_run_at) VALUES(1, 'hourly look', 'schedule', 10, now() - interval '11 minutes')`)
	// event: documents in PURSUE releases, no merge window
	pool.Exec(ctx, `INSERT INTO agent_triggers(agent_id, name, kind, event, filter, merge_seconds) VALUES(1, 'new pursue', 'event', 'document', '{"collection": "PURSUE releases"}', 0)`)
	if err := evaluateTriggers(ctx, pool, now); err != nil {
		t.Fatal(err)
	}
	if r := runs(t, pool); len(r) != 1 || r[0]["reason"] != "schedule: Every 10 minutes" {
		t.Fatalf("schedule run: %v", r)
	}
	var wm *int64
	pool.QueryRow(ctx, "SELECT watermark FROM agent_triggers WHERE name='new pursue'").Scan(&wm)
	if wm == nil || *wm != 1 {
		var le *string
		pool.QueryRow(ctx, "SELECT last_error FROM agent_triggers WHERE name='new pursue'").Scan(&le)
		t.Fatalf("event trigger should start at the current rows, watermark %v err %v", deref(wm), le)
	}
	pool.Exec(ctx, "UPDATE jobs SET status='done'")
	pool.Exec(ctx, "INSERT INTO documents(title, source, collection_id) VALUES('DOW-UAP-D300', 's', 1), ('a book', 's', 2)")
	evaluateTriggers(ctx, pool, now.Add(time.Minute))
	r := runs(t, pool)
	if len(r) != 2 {
		t.Fatalf("event run expected, got %v", r)
	}
	ev := r[1]["events"].([]any)
	if len(ev) != 1 || !strings.Contains(ev[0].(string), "DOW-UAP-D300") || !strings.Contains(ev[0].(string), "PURSUE releases") {
		t.Fatalf("events: %v", ev)
	}
	// serial: while that run is queued, new documents wait
	pool.Exec(ctx, "INSERT INTO documents(title, source, collection_id) VALUES('DOW-UAP-D301', 's', 1)")
	evaluateTriggers(ctx, pool, now.Add(2*time.Minute))
	if len(runs(t, pool)) != 2 {
		t.Fatal("serial trigger queued a second run while one was waiting")
	}
	pool.Exec(ctx, "UPDATE jobs SET status='done'")
	evaluateTriggers(ctx, pool, now.Add(3*time.Minute))
	if r := runs(t, pool); len(r) != 3 || !strings.Contains(r[2]["events"].([]any)[0].(string), "D301") {
		t.Fatalf("held event should run once free: %v", r)
	}
	// daily cap
	pool.Exec(ctx, "UPDATE jobs SET status='done'; UPDATE agent_triggers SET max_runs_per_day=2 WHERE name='new pursue'")
	pool.Exec(ctx, "INSERT INTO documents(title, source, collection_id) VALUES('DOW-UAP-D302', 's', 1)")
	evaluateTriggers(ctx, pool, now.Add(4*time.Minute))
	var lastErr *string
	pool.QueryRow(ctx, "SELECT last_error FROM agent_triggers WHERE name='new pursue'").Scan(&lastErr)
	if len(runs(t, pool)) != 3 || lastErr == nil || !strings.Contains(*lastErr, "daily limit") {
		t.Fatalf("cap: runs %d err %v", len(runs(t, pool)), lastErr)
	}
	// merge window: events wait until the window has passed
	pool.Exec(ctx, "UPDATE agent_triggers SET max_runs_per_day=50, merge_seconds=300 WHERE name='new pursue'; UPDATE agent_triggers SET enabled=false WHERE name='hourly look'")
	evaluateTriggers(ctx, pool, now.Add(5*time.Minute))
	if len(runs(t, pool)) != 3 {
		t.Fatal("merge window ignored")
	}
	evaluateTriggers(ctx, pool, now.Add(11*time.Minute))
	if len(runs(t, pool)) != 4 {
		var le *string
		var ps *time.Time
		pool.QueryRow(ctx, "SELECT last_error, pending_since FROM agent_triggers WHERE name='new pursue'").Scan(&le, &ps)
		t.Fatalf("merged run not queued after the window: err %v pending %v runs %d", le, ps, len(runs(t, pool)))
	}
}

func TestScheduleDue(t *testing.T) {
	now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	at := "07:30"
	before := time.Date(2026, 11, 27, 7, 30, 0, 0, time.UTC)
	after := time.Date(2026, 11, 28, 7, 31, 0, 0, time.UTC)
	if !scheduleDue(trigger{Kind: "schedule", At: &at, LastRun: &before}, now) {
		t.Error("daily slot passed and not run today: due")
	}
	if scheduleDue(trigger{Kind: "schedule", At: &at, LastRun: &after}, now) {
		t.Error("already ran after today's slot")
	}
}

func TestTriggersPage(t *testing.T) {
	ctx := context.Background()
	pool := triggerDB(t)
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tok')")
	s := New(pool, "Test", nil, "test", "")
	ts := httptest.NewServer(s)
	defer ts.Close()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(form url.Values) string {
		form.Set("t", "tok")
		req, _ := http.NewRequest("POST", ts.URL+"/system/agents/1/triggers?t=tok", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", ts.URL)
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.Header.Get("Location")
	}
	if loc := post(url.Values{"do": {"save"}, "name": {"sightings in news"}, "kind": {"event"}, "event": {"news_sighting"},
		"message": {"Check {count} items: {events}"}, "enabled": {"1"}, "merge_seconds": {"60"}}); !strings.Contains(loc, "saved") {
		t.Fatalf("save: %s", loc)
	}
	post(url.Values{"do": {"save"}, "name": {"morning brief"}, "kind": {"schedule"}, "at_time": {"07:30"}, "enabled": {"1"}})
	if loc := post(url.Values{"do": {"save"}, "name": {"bad"}, "kind": {"schedule"}, "at_time": {"7.30"}}); !strings.Contains(loc, "%21") {
		t.Fatalf("bad time accepted: %s", loc)
	}
	resp, _ := http.Get(ts.URL + "/system/agents/1/triggers?t=tok")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{"sightings in news", "News reports a sighting", "Daily at 07:30 UTC", "Recent runs", "Save trigger"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("page lacks %q", want)
		}
	}
	post(url.Values{"do": {"run"}, "id": {"2"}})
	if r := runs(t, pool); len(r) != 1 || r[0]["reason"] != "run now" {
		t.Fatalf("run now: %v", r)
	}
	post(url.Values{"do": {"toggle"}, "id": {"1"}})
	var en bool
	pool.QueryRow(ctx, "SELECT enabled FROM agent_triggers WHERE id=1").Scan(&en)
	if en {
		t.Error("toggle")
	}
	post(url.Values{"do": {"delete"}, "id": {"1"}})
	var n int
	pool.QueryRow(ctx, "SELECT count(*) FROM agent_triggers").Scan(&n)
	if n != 1 {
		t.Errorf("delete: %d left", n)
	}
	if resp, _ := http.Get(ts.URL + "/system/agents/1/triggers"); resp.StatusCode != 403 {
		t.Error("page without token")
	}
}

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}
