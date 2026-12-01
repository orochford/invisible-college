package jobs

import (
	"context"
	"errors"
	"hash/fnv"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
)

// A Schedule enqueues one job kind every Every, unless the settings key Switch is "off" (the TUI's
// feeds_schedule / news_schedule / backup_schedule). The executor decides what is actually due (each news feed
// has its own interval; the backup runs only when the newest one is a day old), exactly as the TUI timers did.
type Schedule struct {
	Kind   string
	Every  time.Duration
	First  time.Duration // delay before the first run after start
	Switch string        // settings key; "off" disables
}

// Default mirrors dixie/app.py on_mount: feeds every 10 min (first after 90 s), news every 5 min (first after
// 20 s), graph backup checked hourly (first after 2 min). News is fetched in Go (news.fetch), which then queues
// news.process (Go: scoring, entity links, watchlist, sighting classification), which queues news.sightings
// (saves and sighting extraction; internal/clijobs/newsjobs.go).
var Default = []Schedule{
	{Kind: "feeds.check", Every: 10 * time.Minute, First: 90 * time.Second, Switch: "feeds_schedule"},
	{Kind: "news.fetch", Every: 5 * time.Minute, First: 20 * time.Second, Switch: "news_schedule"},
	{Kind: "backup.graph", Every: time.Hour, First: 2 * time.Minute, Switch: "backup_schedule"},
	// the analyses switched on for a nightly run (System → Analyses): checked hourly, run once a night when stale
	{Kind: "analyses.nightly", Every: time.Hour, First: 10 * time.Minute, Switch: "analyses_nightly_schedule"},
	// the Chronicle (internal/chronicle): yesterday's entries after 01:00, the due rollups, stale state paragraphs;
	// each unit runs once, so the hourly check is cheap
	{Kind: "chronicle.cycle", Every: time.Hour, First: 15 * time.Minute, Switch: "chronicle_schedule"},
}

func lockKey(kind string) int64 {
	h := fnv.New32a()
	h.Write([]byte("dixie-schedule:" + kind))
	return int64(h.Sum32())
}

// Run starts one goroutine per schedule until ctx ends. Only one server per database schedules a kind:
// each tick takes pg_try_advisory_xact_lock on the kind, so two running servers don't double the work.
func (q Queue) Run(ctx context.Context, scheds []Schedule) {
	for _, s := range scheds {
		go func(s Schedule) {
			t := time.NewTimer(s.First)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
				if id, err := q.tick(ctx, s); err != nil {
					log.Printf(q.tag()+"schedule %s: %v", s.Kind, err)
				} else if id > 0 {
					log.Printf(q.tag()+"schedule %s: queued job %d", s.Kind, id)
				}
				t.Reset(s.Every)
			}
		}(s)
	}
	go func() { // requeue jobs whose executor died
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if n, err := q.Reap(ctx); err != nil {
					log.Printf(q.tag()+"reap: %v", err)
				} else if n > 0 {
					log.Printf(q.tag()+"reap: requeued %d stalled job(s)", n)
				}
			}
		}
	}()
}

func (q Queue) tick(ctx context.Context, s Schedule) (int64, error) {
	tx, err := q.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var got bool
	if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", lockKey(s.Kind)).Scan(&got); err != nil || !got {
		return 0, err
	}
	var sw string
	_ = tx.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", s.Switch).Scan(&sw)
	if sw == "off" {
		return 0, nil
	}
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO jobs(kind, created_by) SELECT $1, 'schedule'
		WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE kind=$1 AND status IN ('queued','running')) RETURNING id`,
		s.Kind).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil // nothing inserted: one is already waiting
	}
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify('dixie_jobs', $1)", s.Kind); err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}
