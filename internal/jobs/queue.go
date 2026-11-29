// Package jobs is the durable work queue (table jobs, migrations/0002_jobs.sql) shared by the Go server and the
// Python job runner, and the scheduler that replaces the TUI's timers.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Job struct {
	ID         int64
	Kind       string
	Args       json.RawMessage
	Status     string
	Attempts   int
	Result     json.RawMessage
	Error      *string
	CreatedBy  *string
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
}

const cols = "id, kind, args, status, attempts, result, error, created_by, created_at, started_at, finished_at"

func scan(row pgx.Row) (Job, error) {
	var j Job
	err := row.Scan(&j.ID, &j.Kind, &j.Args, &j.Status, &j.Attempts, &j.Result, &j.Error, &j.CreatedBy,
		&j.CreatedAt, &j.StartedAt, &j.FinishedAt)
	return j, err
}

type Queue struct {
	Pool  *pgxpool.Pool
	Label string // the research area, prefixed to log lines when one process runs several ("" = none)
}

func (q Queue) tag() string {
	if q.Label == "" {
		return ""
	}
	return "[" + q.Label + "] "
}

// Enqueue adds a job and wakes executors. With unique=true it does nothing (returns 0) when a job of the same
// kind is already queued or running, so a schedule never piles up work behind a slow run.
func (q Queue) Enqueue(ctx context.Context, kind string, args any, createdBy string, unique bool) (int64, error) {
	args = markRunner(kind, args)
	b, err := json.Marshal(args)
	if err != nil {
		return 0, err
	}
	if args == nil {
		b = []byte("{}")
	}
	var id int64
	sql := `INSERT INTO jobs(kind, args, created_by) VALUES($1, $2, $3) RETURNING id`
	if unique {
		sql = `INSERT INTO jobs(kind, args, created_by)
		       SELECT $1, $2, $3 WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE kind=$1 AND status IN ('queued','running'))
		       RETURNING id`
	}
	err = q.Pool.QueryRow(ctx, sql, kind, b, createdBy).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	_, err = q.Pool.Exec(ctx, "SELECT pg_notify('dixie_jobs', $1)", kind)
	return id, err
}

// Opts are a job's optional settings: MaxAttempts (0 = the table's default, 3) and Priority (0 = the default,
// 100; lower numbers are claimed first).
type Opts struct {
	MaxAttempts int
	Priority    int
}

// RouteCLI says whether the Go executor runs a cli command line (internal/clijobs sets it to clijobs.Route, the
// one copy of the rules); nil: every cli job is the Python runner's.
var RouteCLI func(argv []string) bool

// markRunner adds "runner": "go" to a cli job's args when RouteCLI says Go runs its argv.
func markRunner(kind string, args any) any {
	m, ok := args.(map[string]any)
	if kind != "cli" || RouteCLI == nil || !ok {
		return args
	}
	argv, ok := m["argv"].([]string)
	if !ok || !RouteCLI(argv) {
		return args
	}
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	out["runner"] = "go"
	return out
}

// EnqueueOpts is Enqueue (not unique) with Opts. A cli job whose command Go runs is marked for the Go executor.
func (q Queue) EnqueueOpts(ctx context.Context, kind string, args any, createdBy string, o Opts) (int64, error) {
	args = markRunner(kind, args)
	b, err := json.Marshal(args)
	if err != nil {
		return 0, err
	}
	if args == nil {
		b = []byte("{}")
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.Priority == 0 {
		o.Priority = 100
	}
	var id int64
	if err := q.Pool.QueryRow(ctx, `INSERT INTO jobs(kind, args, created_by, max_attempts, priority)
		VALUES($1, $2, $3, $4, $5) RETURNING id`, kind, b, createdBy, o.MaxAttempts, o.Priority).Scan(&id); err != nil {
		return 0, err
	}
	_, err = q.Pool.Exec(ctx, "SELECT pg_notify('dixie_jobs', $1)", kind)
	return id, err
}

// Claim takes the next ready job of the given kinds for executor `me`, or returns ok=false. A Go executor takes
// only the cli jobs queued for Go (args.runner = "go", see internal/clijobs); the others are the Python runner's.
func (q Queue) Claim(ctx context.Context, me string, kinds []string, lease time.Duration) (Job, bool, error) {
	j, err := scan(q.Pool.QueryRow(ctx, `UPDATE jobs SET status='running', locked_by=$1,
		locked_until=now()+$3::interval, started_at=now(), attempts=attempts+1
		WHERE id = (SELECT id FROM jobs WHERE status='queued' AND kind = ANY($2) AND run_after <= now()
		            AND (kind <> 'cli' OR args->>'runner' = 'go')
		            ORDER BY priority, id FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING `+cols, me, kinds, lease.String()))
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, false, nil
	}
	return j, err == nil, err
}

// Heartbeat extends the lease; it reports whether cancellation was requested.
func (q Queue) Heartbeat(ctx context.Context, id int64, me string, lease time.Duration, progress any) (bool, error) {
	var p []byte
	if progress != nil {
		p, _ = json.Marshal(progress)
	}
	var cancel bool
	err := q.Pool.QueryRow(ctx, `UPDATE jobs SET locked_until=now()+$3::interval,
		progress=COALESCE($4::jsonb, progress) WHERE id=$1 AND locked_by=$2 AND status='running'
		RETURNING cancel_requested`, id, me, lease.String(), p).Scan(&cancel)
	return cancel, err
}

// Finish records the outcome: err == nil -> done with result; otherwise failed, or queued again (after a
// back-off) while attempts remain.
func (q Queue) Finish(ctx context.Context, id int64, me string, result any, jobErr error) error {
	if jobErr == nil {
		b, _ := json.Marshal(result)
		_, err := q.Pool.Exec(ctx, `UPDATE jobs SET status='done', result=$3, error=NULL, finished_at=now(),
			locked_by=NULL, locked_until=NULL WHERE id=$1 AND locked_by=$2`, id, me, b)
		return err
	}
	_, err := q.Pool.Exec(ctx, `UPDATE jobs SET
		status = CASE WHEN attempts < max_attempts AND NOT cancel_requested THEN 'queued' ELSE 'failed' END,
		run_after = now() + make_interval(secs => 30 * attempts * attempts),
		error=$3, finished_at = CASE WHEN attempts < max_attempts AND NOT cancel_requested THEN NULL ELSE now() END,
		locked_by=NULL, locked_until=NULL WHERE id=$1 AND locked_by=$2`, id, me, jobErr.Error())
	return err
}

// Reap requeues running jobs whose executor stopped renewing the lease (crash, restart).
func (q Queue) Reap(ctx context.Context) (int64, error) {
	t, err := q.Pool.Exec(ctx, `UPDATE jobs SET status = CASE WHEN attempts < max_attempts THEN 'queued' ELSE 'failed' END,
		error = COALESCE(error, 'executor stopped responding'), locked_by=NULL, locked_until=NULL,
		finished_at = CASE WHEN attempts < max_attempts THEN NULL ELSE now() END
		WHERE status='running' AND locked_until < now()`)
	return t.RowsAffected(), err
}

// Recent lists the latest jobs, newest first (optionally of one kind).
func (q Queue) Recent(ctx context.Context, kind string, limit int) ([]Job, error) {
	rows, err := q.Pool.Query(ctx, "SELECT "+cols+" FROM jobs WHERE ($1 = '' OR kind=$1) ORDER BY id DESC LIMIT $2",
		kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
