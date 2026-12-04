package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func pool(t *testing.T) *pgxpool.Pool {
	ctx := context.Background()
	p, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	c, _ := p.Acquire(ctx)
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestQueueClaimFinishRetryReap(t *testing.T) {
	ctx := context.Background()
	q := Queue{Pool: pool(t)}
	id, err := q.Enqueue(ctx, "news.refresh", nil, "test", true)
	if err != nil || id == 0 {
		t.Fatalf("enqueue: %d %v", id, err)
	}
	if dup, _ := q.Enqueue(ctx, "news.refresh", nil, "test", true); dup != 0 {
		t.Fatal("unique enqueue should skip while one is queued")
	}
	if _, ok, _ := q.Claim(ctx, "a", []string{"feeds.check"}, time.Minute); ok {
		t.Fatal("claimed a kind it doesn't run")
	}
	j, ok, err := q.Claim(ctx, "a", []string{"news.refresh"}, time.Minute)
	if !ok || err != nil || j.ID != id || j.Attempts != 1 {
		t.Fatalf("claim: %+v %v %v", j, ok, err)
	}
	if _, ok, _ := q.Claim(ctx, "b", []string{"news.refresh"}, time.Minute); ok {
		t.Fatal("second executor claimed a running job")
	}
	if err := q.Finish(ctx, id, "a", nil, errors.New("boom")); err != nil {
		t.Fatal(err)
	}
	var st string
	q.Pool.QueryRow(ctx, "SELECT status FROM jobs WHERE id=$1", id).Scan(&st)
	if st != "queued" {
		t.Fatalf("failed job with attempts left should be requeued, got %s", st)
	}
	q.Pool.Exec(ctx, "UPDATE jobs SET run_after=now()")
	j, _, _ = q.Claim(ctx, "a", []string{"news.refresh"}, time.Minute)
	q.Pool.Exec(ctx, "UPDATE jobs SET locked_until=now()-interval '1 second' WHERE id=$1", j.ID)
	if n, _ := q.Reap(ctx); n != 1 {
		t.Fatalf("reap: %d", n)
	}
	q.Pool.Exec(ctx, "UPDATE jobs SET run_after=now()")
	j, _, _ = q.Claim(ctx, "a", []string{"news.refresh"}, time.Minute)
	if err := q.Finish(ctx, j.ID, "a", map[string]string{"summary": "ok"}, nil); err != nil {
		t.Fatal(err)
	}
	recent, _ := q.Recent(ctx, "news.refresh", 5)
	if len(recent) != 1 || recent[0].Status != "done" || string(recent[0].Result) != `{"summary": "ok"}` {
		t.Fatalf("recent: %+v %s", recent, recent[0].Result)
	}
}

func TestScheduleHonoursSwitchAndDoesNotPileUp(t *testing.T) {
	ctx := context.Background()
	q := Queue{Pool: pool(t)}
	s := Schedule{Kind: "feeds.check", Switch: "feeds_schedule"}
	q.Pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('feeds_schedule', 'off')")
	if id, err := q.tick(ctx, s); id != 0 || err != nil {
		t.Fatalf("switched off but queued %d %v", id, err)
	}
	q.Pool.Exec(ctx, "UPDATE settings SET value='on' WHERE key='feeds_schedule'")
	if id, err := q.tick(ctx, s); id == 0 || err != nil {
		t.Fatalf("should queue: %d %v", id, err)
	}
	if id, err := q.tick(ctx, s); id != 0 || err != nil {
		t.Fatalf("should not pile up: %d %v", id, err)
	}
}

// The Go executor takes only the cli jobs queued for Go (args.runner = "go"); the others are the Python runner's.
func TestClaimTakesOnlyGoCLIJobs(t *testing.T) {
	ctx := context.Background()
	q := Queue{Pool: pool(t)}
	py, _ := q.Enqueue(ctx, "cli", map[string]any{"argv": []string{"import", "x"}}, "test", false)
	gojob, _ := q.Enqueue(ctx, "cli", map[string]any{"argv": []string{"events"}, "runner": "go"}, "test", false)
	j, ok, err := q.Claim(ctx, "go", []string{"cli"}, time.Minute)
	if err != nil || !ok || j.ID != gojob {
		t.Fatalf("claimed %+v %v %v, want job %d", j, ok, err, gojob)
	}
	if j, ok, _ := q.Claim(ctx, "go", []string{"cli"}, time.Minute); ok {
		t.Fatalf("claimed the Python runner's cli job %d (py job %d)", j.ID, py)
	}
}

func TestCurrentJobInHandler(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := Queue{Pool: pool(t)}
	id, _ := q.Enqueue(ctx, "t.cur", nil, "test", false)
	got := make(chan Current, 1)
	go q.Execute(ctx, map[string]Handler{"t.cur": func(hctx context.Context, _ json.RawMessage) (any, error) {
		c, _ := CurrentJob(hctx)
		got <- c
		return nil, nil
	}})
	select {
	case c := <-got:
		if c.ID != id || c.Me == "" {
			t.Fatalf("current job %+v, want %d", c, id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("handler not run")
	}
}

// Idle executors hold no pool connection: eight of them once took 8 of an area's 10 connections with LISTEN, and the
// pages hung when the last two were taken. One listener, outside the pool, wakes them all.
func TestIdleExecutorsLeaveThePoolFree(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := Queue{Pool: pool(t)}
	ran := make(chan string, 8)
	for i := 0; i < 8; i++ {
		kind := fmt.Sprintf("t.idle%d", i)
		go q.Execute(ctx, map[string]Handler{kind: func(context.Context, json.RawMessage) (any, error) {
			ran <- kind
			return nil, nil
		}})
	}
	time.Sleep(1500 * time.Millisecond) // the executors have polled once and are waiting
	if n := q.Pool.Stat().AcquiredConns(); n != 0 {
		t.Fatalf("idle executors hold %d pool connections", n)
	}
	// a job queued now is picked up on its NOTIFY, long before the 30-second poll
	if _, err := q.Enqueue(ctx, "t.idle5", nil, "test", false); err != nil {
		t.Fatal(err)
	}
	select {
	case k := <-ran:
		if k != "t.idle5" {
			t.Fatalf("ran %s", k)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the job wasn't picked up: the shared listener didn't wake its executor")
	}
}
