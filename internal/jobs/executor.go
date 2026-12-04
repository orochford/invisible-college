package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Handler runs one job kind in Go; the returned value is stored as the job's result.
type Handler func(ctx context.Context, args json.RawMessage) (any, error)

// Execute claims and runs the kinds Go owns until ctx ends: woken by NOTIFY dixie_jobs, polling every 30 s.
// Kinds without a Go handler stay in the queue for the Python runner.
func (q Queue) Execute(ctx context.Context, handlers map[string]Handler) {
	host, _ := os.Hostname()
	me := fmt.Sprintf("go:%s:%d", host, os.Getpid())
	kinds := make([]string, 0, len(handlers))
	for k := range handlers {
		kinds = append(kinds, k)
	}
	wake := make(chan struct{}, 1)
	go q.listen(ctx, wake)
	for {
		for q.runOne(ctx, me, kinds, handlers) {
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(30 * time.Second):
		}
	}
}

// Lease is how long a claimed job stays ours without a heartbeat; HeartbeatEvery is how often it is renewed.
// The heartbeat runs on its own goroutine, so a handler busy in a long CPU-bound step (graph-audit --assign
// preparing a big entity) can't starve it the way a blocked asyncio loop starves Python's heartbeat: the Go
// scheduler preempts the busy goroutine. Tests shorten both.
var (
	Lease          = 2 * time.Minute
	HeartbeatEvery = 30 * time.Second
)

func (q Queue) runOne(ctx context.Context, me string, kinds []string, handlers map[string]Handler) bool {
	lease := Lease
	j, ok, err := q.Claim(ctx, me, kinds, lease)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf(q.tag()+"jobs: claim: %v", err)
		}
		return false
	}
	if !ok {
		return false
	}
	hctx, stop := context.WithCancel(ctx)
	go func() { // keep the lease; stop on cancel requests
		t := time.NewTicker(HeartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-hctx.Done():
				return
			case <-t.C:
				if cancel, err := q.Heartbeat(hctx, j.ID, me, lease, nil); err == nil && cancel {
					stop()
				}
			}
		}
	}()
	started := time.Now()
	result, runErr := safeRun(context.WithValue(hctx, currentKey{}, Current{ID: j.ID, Me: me, Queue: q}), handlers[j.Kind], j.Args)
	stop()
	if err := q.Finish(context.WithoutCancel(ctx), j.ID, me, result, runErr); err != nil {
		log.Printf(q.tag()+"jobs: finish %d: %v", j.ID, err)
	}
	status := "done"
	if runErr != nil {
		status = "failed: " + runErr.Error()
	}
	log.Printf(q.tag()+"job %d %s %s in %.1fs", j.ID, j.Kind, status, time.Since(started).Seconds())
	return true
}

type currentKey struct{}

// Current is the job a handler is running: its id and the executor holding its lease, for handlers that report
// progress (Queue.Heartbeat with the job's lines).
type Current struct {
	ID    int64
	Me    string
	Queue Queue
}

// CurrentJob returns the job the handler's context belongs to.
func CurrentJob(ctx context.Context) (Current, bool) {
	c, ok := ctx.Value(currentKey{}).(Current)
	return c, ok
}

func safeRun(ctx context.Context, h Handler, args json.RawMessage) (res any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return h(ctx, args)
}

// One listener per pool, shared by all of its executors: LISTEN holds a connection for good, and a connection per
// executor took 8 of an area's 10 pool connections, leaving 2 for every page, schedule and job. When a news fetch
// and the job bookkeeping took those, everything waited on everything else and the pages hung for a day. The
// listener now uses its own connection, outside the pool, and wakes every executor of the pool.
var (
	listenMu   sync.Mutex
	listenSubs = map[*pgxpool.Pool]map[chan<- struct{}]bool{}
)

func (q Queue) listen(ctx context.Context, wake chan<- struct{}) {
	listenMu.Lock()
	subs, running := listenSubs[q.Pool]
	if !running {
		subs = map[chan<- struct{}]bool{}
		listenSubs[q.Pool] = subs
	}
	subs[wake] = true
	listenMu.Unlock()
	if !running {
		go q.listenLoop(ctx)
	}
	<-ctx.Done()
	listenMu.Lock()
	delete(subs, wake)
	listenMu.Unlock()
}

func (q Queue) listenLoop(ctx context.Context) {
	defer func() {
		listenMu.Lock()
		delete(listenSubs, q.Pool)
		listenMu.Unlock()
	}()
	for ctx.Err() == nil {
		conn, err := pgx.ConnectConfig(ctx, q.Pool.Config().ConnConfig.Copy())
		if err != nil {
			time.Sleep(5 * time.Second)
			continue
		}
		if _, err = conn.Exec(ctx, "LISTEN dixie_jobs"); err == nil {
			for {
				if _, err = conn.WaitForNotification(ctx); err != nil {
					break
				}
				listenMu.Lock()
				for ch := range listenSubs[q.Pool] {
					select {
					case ch <- struct{}{}:
					default:
					}
				}
				listenMu.Unlock()
			}
		}
		conn.Close(context.Background())
		if ctx.Err() == nil {
			time.Sleep(2 * time.Second)
		}
	}
}
