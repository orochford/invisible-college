package jobs

import (
	"context"
	"encoding/json"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// A handler stuck in a CPU-bound step for several leases (no I/O, no function calls the scheduler could stop
// at, on a single OS thread) keeps its lease: the heartbeat goroutine still runs, the reaper never takes the job
// back, and the result is stored. This is the failure of Python's runner (graph-audit --assign on a big entity
// blocks the event loop, the heartbeat stops, the reaper marks the job failed while it keeps running).
func TestLongCPUStepKeepsTheLease(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := Queue{Pool: pool(t)}
	oldL, oldH := Lease, HeartbeatEvery
	Lease, HeartbeatEvery = 2*time.Second, 300*time.Millisecond
	t.Cleanup(func() { Lease, HeartbeatEvery = oldL, oldH })
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	id, err := q.Enqueue(ctx, "test.cpu", map[string]any{}, "test", false)
	if err != nil {
		t.Fatal(err)
	}
	var reaped atomic.Int64
	go func() { // the scheduler's reaper, much more eager than the real one
		for ctx.Err() == nil {
			n, _ := q.Reap(ctx)
			reaped.Add(n)
			time.Sleep(200 * time.Millisecond)
		}
	}()
	spin := func(ctx context.Context, _ json.RawMessage) (any, error) {
		deadline := time.Now().Add(3 * Lease) // three leases of pure CPU
		x := uint64(1)
		for i := 0; ; i++ {
			x = x*6364136223846793005 + 1442695040888963407
			if i&0xffffff == 0 && time.Now().After(deadline) {
				break
			}
		}
		return map[string]any{"summary": "done", "x": x % 7}, nil
	}
	go q.Execute(ctx, map[string]Handler{"test.cpu": spin})
	var status string
	var attempts int
	for start := time.Now(); time.Since(start) < 30*time.Second; time.Sleep(200 * time.Millisecond) {
		q.Pool.QueryRow(ctx, "SELECT status, attempts FROM jobs WHERE id=$1", id).Scan(&status, &attempts)
		if status == "done" || status == "failed" {
			break
		}
	}
	if status != "done" || attempts != 1 || reaped.Load() != 0 {
		t.Fatalf("job %d: status %s after %d attempt(s), %d reaped", id, status, attempts, reaped.Load())
	}
}
