package clijobs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/jobs"
)

// Setup is what the job handlers need besides the job: the profile's database, workspace and checkout.
type Setup struct {
	Pool      *pgxpool.Pool
	Workspace string
	Repo      string
	DSN       string
	Graph     GraphOps // internal/web.GraphFix, for graph-audit --fix / --apply-plan
	// Refuse says why a command can't run in this research area (its feature module is off), or nil.
	Refuse func(cmd string) error
	// NoSightings: the research area has no sightings module, so news.process doesn't classify sighting reports.
	NoSightings bool
	NoSky       bool   // no sky module: the import chain skips the sky checks
	Creatures   bool   // the creatures module: the sighting extraction asks for creature reports
	Worker      string // the Python worker's URL (embeddings, local OCR); "" = $DIXIE_WORKER_URL or the default
}

func (s Setup) env() *Env {
	return &Env{Pool: s.Pool, Workspace: s.Workspace, Repo: s.Repo, DSN: s.DSN, Graph: s.Graph,
		HTTP: &http.Client{Timeout: 30 * time.Second}, NoSightings: s.NoSightings,
		NoSky: s.NoSky, Creatures: s.Creatures, WorkerURL: s.Worker,
		NoUAPStats: s.Refuse != nil && s.Refuse("families") != nil} // the module's command is refused here
}

func (s Setup) refuse(argv []string) error {
	if s.Refuse == nil || len(argv) == 0 {
		return nil
	}
	return s.Refuse(argv[0])
}

// output keeps a job's lines in jobs.progress ({"lines": the last 200}), flushed at most every 2 s, as
// jobs_runner.run_cli does; a flush reports a cancel request.
type output struct {
	mu      sync.Mutex
	q       jobs.Queue
	id      int64
	me      string
	lines   []string
	flushed time.Time
	cancel  bool
	echo    bool
}

func (o *output) say(m string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.echo {
		fmt.Println(m)
	}
	o.lines = append(o.lines, m)
	if len(o.lines) > 400 {
		o.lines = o.lines[len(o.lines)-400:]
	}
	if time.Since(o.flushed) > 2*time.Second {
		o.flushLocked()
	}
}

func (o *output) flushLocked() {
	o.flushed = time.Now()
	if o.id == 0 {
		return
	}
	last := o.lines
	if len(last) > 200 {
		last = last[len(last)-200:]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if c, err := o.q.Heartbeat(ctx, o.id, o.me, jobs.Lease, map[string]any{"lines": last}); err == nil && c {
		o.cancel = true
	}
}

func (o *output) flush() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.flushLocked()
}

func (o *output) cancelled() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.cancel
}

// Handler is the Go executor's handler for kind cli (jobs queued with runner "go").
func Handler(s Setup) jobs.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			Argv []string `json:"argv"`
		}
		json.Unmarshal(raw, &args)
		if err := s.refuse(args.Argv); err != nil {
			return nil, err
		}
		cur, _ := jobs.CurrentJob(ctx)
		out := &output{q: cur.Queue, id: cur.ID, me: cur.Me}
		env := s.env()
		env.say = out.say
		// a cancel request ends the handler's context; the command stops at its next checkpoint and keeps what it
		// has (Python's stop()), so its database work runs on a context that isn't cancelled mid-statement
		env.stop = func() bool { return out.cancelled() || ctx.Err() != nil }
		res, err := Run(context.WithoutCancel(ctx), env, args.Argv)
		out.flush()
		if err != nil {
			return nil, err
		}
		return res, nil
	}
}

// RunInline runs a command line in this process (`dixie job events`): its lines are printed as they come and kept
// on a job row as for a queued job, so it shows on the Jobs page; Ctrl-C (ctx) stops it at its next checkpoint.
func RunInline(ctx context.Context, s Setup, argv []string) error {
	if err := s.refuse(argv); err != nil {
		return err
	}
	q := jobs.Queue{Pool: s.Pool}
	host, _ := os.Hostname()
	me := fmt.Sprintf("go-cli:%s:%d", host, os.Getpid())
	js, _ := json.Marshal(map[string]any{"argv": argv, "runner": "go"})
	bg := context.WithoutCancel(ctx)
	var id int64
	if err := s.Pool.QueryRow(bg, `INSERT INTO jobs(kind, args, created_by, max_attempts, status, locked_by,
		locked_until, started_at, attempts) VALUES('cli', $1, 'cli', 1, 'running', $2, now() + interval '2 minutes',
		now(), 1) RETURNING id`, js, me).Scan(&id); err != nil {
		return err
	}
	out := &output{q: q, id: id, me: me, echo: true}
	hctx, stop := context.WithCancel(bg)
	defer stop()
	go func() { // keep the lease while a long step runs without output
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-hctx.Done():
				return
			case <-t.C:
				if c, err := q.Heartbeat(hctx, id, me, 2*time.Minute, nil); err == nil && c {
					out.mu.Lock()
					out.cancel = true
					out.mu.Unlock()
				}
			}
		}
	}()
	env := s.env()
	env.say = out.say
	env.stop = func() bool { return out.cancelled() || ctx.Err() != nil }
	res, err := Run(bg, env, argv)
	stop()
	out.flush()
	var result any
	if err == nil {
		result = res
	}
	if ferr := q.Finish(bg, id, me, result, err); ferr != nil && err == nil {
		err = ferr
	}
	return err
}
