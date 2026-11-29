package sourcecheck

// Where runs, captures, checks, model calls and events are kept (dixie/sourcecheck/store.py). MemoryStore is for
// tests; SQLStore writes the six append-only tables with pgx, the same columns and the same JSON text as
// SQLAlchemy writes them. Runs are inserted once, at the end: StartRun only reserves the id.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Row is a table row as an ordered dict (column -> value).
type Row = *Obj

// Store is the persistence interface.
type Store interface {
	StartRun(ctx context.Context, row Row) (int64, error)
	FinishRun(ctx context.Context, runID int64, row Row) error
	AddCapture(ctx context.Context, cap *Capture) (int64, error)
	LatestCapture(ctx context.Context, canonicalURL string, maxAge time.Duration, usableOnly bool) (*Capture, error)
	RecentFailures(ctx context.Context, canonicalURL string, days int) (map[string]string, error)
	AddCheck(ctx context.Context, row Row) (int64, error)
	FindCheck(ctx context.Context, claimHash string, captureID *int64, versionsHash string) (Row, error)
	AddCall(ctx context.Context, row Row) (int64, error)
	AddEvent(ctx context.Context, row Row) (int64, error)
	Policy(ctx context.Context, name string) (*Obj, error)
	RunBundle(ctx context.Context, runID int64) (*Obj, error)
}

func parseTS(s string) time.Time {
	t, err := time.Parse("2006-01-02T15:04:05Z", s)
	if err != nil {
		return Now()
	}
	return t
}

var lastingStatuses = map[int]bool{403: true, 404: true, 410: true, 451: true}

// ---------------------------------------------------------------- in memory

// MemoryStore keeps rows in memory.
type MemoryStore struct {
	mu       sync.Mutex
	Runs     []Row
	Captures []*Capture
	Checks   []Row
	Calls    []Row
	Events   []Row
	Policies map[string]*Obj
	finished map[int64]bool
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{Policies: map[string]*Obj{}, finished: map[int64]bool{}}
}

func copyRow(r Row) Row {
	return &Obj{Keys: append([]string{}, r.Keys...), Vals: append([]any{}, r.Vals...)}
}

func (m *MemoryStore) StartRun(ctx context.Context, row Row) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := copyRow(row)
	id := int64(len(m.Runs) + 1)
	r.Set("id", id)
	m.Runs = append(m.Runs, r)
	return id, nil
}

func (m *MemoryStore) FinishRun(ctx context.Context, id int64, row Row) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finished[id] {
		return errors.New("run already finished; runs are written once")
	}
	m.finished[id] = true
	for i, k := range row.Keys {
		m.Runs[id-1].Set(k, row.Vals[i])
	}
	return nil
}

func (m *MemoryStore) AddCapture(ctx context.Context, c *Capture) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := int64(len(m.Captures) + 1)
	c.ID = &id
	m.Captures = append(m.Captures, c)
	return id, nil
}

func (m *MemoryStore) LatestCapture(ctx context.Context, canon string, maxAge time.Duration, usableOnly bool) (*Capture, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := Now().Add(-maxAge)
	for i := len(m.Captures) - 1; i >= 0; i-- {
		c := m.Captures[i]
		if c.CanonicalURL != canon || parseTS(c.FetchedAt).Before(cutoff) {
			continue
		}
		if usableOnly && !UsableQualities[c.Quality] {
			continue
		}
		return c, nil
	}
	return nil, nil
}

func (m *MemoryStore) RecentFailures(ctx context.Context, canon string, days int) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := Now().Add(-time.Duration(days) * 24 * time.Hour)
	out := map[string]string{}
	for _, c := range m.Captures {
		if c.CanonicalURL == canon && !parseTS(c.FetchedAt).Before(cutoff) && c.errStr() != "" && !c.Retryable &&
			c.Method != "stored" && c.Status != nil && lastingStatuses[*c.Status] {
			out[c.Method] = c.errStr()
		}
	}
	return out, nil
}

func (m *MemoryStore) AddCheck(ctx context.Context, row Row) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := copyRow(row)
	id := int64(len(m.Checks) + 1)
	r.Set("id", id)
	m.Checks = append(m.Checks, r)
	return id, nil
}

func eqID(a any, b *int64) bool {
	if b == nil {
		return a == nil
	}
	switch x := a.(type) {
	case *int64:
		return x != nil && *x == *b
	case int64:
		return x == *b
	}
	return false
}

func (m *MemoryStore) FindCheck(ctx context.Context, claimHash string, captureID *int64, vh string) (Row, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.Checks) - 1; i >= 0; i-- {
		r := m.Checks[i]
		if pyStrOf(r.Get("claim_hash")) == claimHash && eqID(r.Get("capture_id"), captureID) && r.Get("versions_hash") == vh {
			return r, nil
		}
	}
	return nil, nil
}

func (m *MemoryStore) AddCall(ctx context.Context, row Row) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := copyRow(row)
	id := int64(len(m.Calls) + 1)
	r.Set("id", id)
	m.Calls = append(m.Calls, r)
	return id, nil
}

func (m *MemoryStore) AddEvent(ctx context.Context, row Row) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := copyRow(row)
	id := int64(len(m.Events) + 1)
	r.Set("id", id)
	m.Events = append(m.Events, r)
	return id, nil
}

func (m *MemoryStore) Policy(ctx context.Context, name string) (*Obj, error) {
	return m.Policies[name], nil
}

func (m *MemoryStore) RunBundle(ctx context.Context, runID int64) (*Obj, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var run any
	for _, r := range m.Runs {
		if asInt64(r.Get("id")) == runID {
			run = r
		}
	}
	pick := func(rows []Row) []any {
		out := []any{}
		for _, r := range rows {
			if eqID(r.Get("run_id"), &runID) {
				out = append(out, r)
			}
		}
		return out
	}
	caps := []any{}
	for _, c := range m.Captures {
		if c.RunID != nil && *c.RunID == runID {
			caps = append(caps, c.Py())
		}
	}
	return O("run", run, "checks", pick(m.Checks), "captures", caps, "calls", pick(m.Calls), "events", pick(m.Events)), nil
}

// ---------------------------------------------------------------- SQL

// SQLStore writes the tables through a pgx pool.
type SQLStore struct {
	Pool    *pgxpool.Pool
	mu      sync.Mutex
	started map[int64]Row
}

func NewSQLStore(pool *pgxpool.Pool) *SQLStore {
	return &SQLStore{Pool: pool, started: map[int64]Row{}}
}

// jsonText is _json(v) written as SQLAlchemy's JSON type writes it: json.dumps of the value (None as NULL).
func jsonText(v any) any {
	if v == nil {
		return nil
	}
	if o, ok := v.(*Obj); ok && o == nil {
		return nil
	}
	return PyJSON(v)
}

func (s *SQLStore) StartRun(ctx context.Context, row Row) (int64, error) {
	var id int64
	if err := s.Pool.QueryRow(ctx, "SELECT nextval('source_check_runs_id_seq')").Scan(&id); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.started[id] = copyRow(row)
	s.mu.Unlock()
	return id, nil
}

var runJSONCols = setOf("policy", "budget", "counts", "versions", "skipped")

func (s *SQLStore) FinishRun(ctx context.Context, id int64, row Row) error {
	s.mu.Lock()
	start, ok := s.started[id]
	delete(s.started, id)
	s.mu.Unlock()
	if !ok {
		return errors.New("finish_run without start_run, or run already written")
	}
	full := copyRow(start)
	for i, k := range row.Keys {
		full.Set(k, row.Vals[i])
	}
	full.Set("id", id)
	return s.insert(ctx, "source_check_runs", full, runJSONCols, "")
}

// insert writes one row; json columns as Python's json text.
func (s *SQLStore) insert(ctx context.Context, table string, row Row, jsonCols map[string]bool, returning string) error {
	var cols, ph []string
	var args []any
	for i, k := range row.Keys {
		v := row.Vals[i]
		cols = append(cols, k)
		if jsonCols[k] {
			args = append(args, jsonText(v))
			ph = append(ph, fmt.Sprintf("$%d::json", len(args)))
			continue
		}
		args = append(args, sqlValue(v))
		ph = append(ph, fmt.Sprintf("$%d", len(args)))
	}
	q := "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(ph, ", ") + ")"
	if returning == "" {
		_, err := s.Pool.Exec(ctx, q, args...)
		return err
	}
	return errors.New("use insertID")
}

func (s *SQLStore) insertID(ctx context.Context, table string, row Row, jsonCols map[string]bool) (int64, error) {
	var cols, ph []string
	var args []any
	for i, k := range row.Keys {
		v := row.Vals[i]
		cols = append(cols, k)
		if jsonCols[k] {
			args = append(args, jsonText(v))
			ph = append(ph, fmt.Sprintf("$%d::json", len(args)))
			continue
		}
		args = append(args, sqlValue(v))
		ph = append(ph, fmt.Sprintf("$%d", len(args)))
	}
	q := "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(ph, ", ") + ") RETURNING id"
	var id int64
	err := s.Pool.QueryRow(ctx, q, args...).Scan(&id)
	return id, err
}

// sqlValue unwraps the package's value types for pgx.
func sqlValue(v any) any {
	switch x := v.(type) {
	case Num:
		return x.F
	case *Obj:
		if x == nil {
			return nil
		}
		return PyJSON(x)
	}
	return v
}

func (s *SQLStore) AddCapture(ctx context.Context, c *Capture) (int64, error) {
	row := O("url", c.URL, "canonical_url", c.CanonicalURL, "method", c.Method, "fetched_at", parseTS(c.FetchedAt),
		"status", c.Status, "final_url", c.FinalURL, "page_title", c.PageTitle, "body_text", c.BodyText,
		"full_text", c.FullText, "body_hash", c.BodyHash, "html_hash", c.HTMLHash, "chars", c.Chars,
		"quality", c.Quality, "extractor", c.Extractor, "extractor_version", c.ExtractorVersion, "error", c.Error,
		"retryable", c.Retryable, "cost_ms", c.CostMS, "regions", c.Regions, "run_id", c.RunID,
		"host", HostOf(c.CanonicalURL))
	id, err := s.insertID(ctx, "page_captures", row, setOf("regions"))
	if err != nil {
		return 0, err
	}
	c.ID = &id
	return id, nil
}

const captureCols = "id, url, canonical_url, method, fetched_at, status, final_url, page_title, body_text, full_text, " +
	"body_hash, html_hash, chars, quality, extractor, extractor_version, error, retryable, cost_ms, regions::text, run_id"

func scanCapture(r pgx.Row) (*Capture, error) {
	c := &Capture{}
	var id int64
	var fetched time.Time
	var status *int32
	var chars, cost *int32
	var regions *string
	var runID *int64
	var retry *bool
	if err := r.Scan(&id, &c.URL, &c.CanonicalURL, &c.Method, &fetched, &status, &c.FinalURL, &c.PageTitle, &c.BodyText,
		&c.FullText, &c.BodyHash, &c.HTMLHash, &chars, &c.Quality, &c.Extractor, &c.ExtractorVersion, &c.Error, &retry,
		&cost, &regions, &runID); err != nil {
		return nil, err
	}
	c.ID, c.RunID = &id, runID
	c.FetchedAt = fetched.UTC().Format("2006-01-02T15:04:05Z")
	if status != nil {
		c.Status = ip(int(*status))
	}
	if chars != nil {
		c.Chars = int(*chars)
	}
	if cost != nil {
		c.CostMS = int(*cost)
	}
	if retry != nil {
		c.Retryable = *retry
	}
	c.Regions = &Regions{empty: true}
	if regions != nil {
		if v, err := DecodeOrdered([]byte(*regions)); err == nil {
			c.Regions = regionsFrom(v)
		}
	}
	c.FromCache = true
	return c, nil
}

func (s *SQLStore) LatestCapture(ctx context.Context, canon string, maxAge time.Duration, usableOnly bool) (*Capture, error) {
	rows, err := s.Pool.Query(ctx, "SELECT "+captureCols+" FROM page_captures WHERE canonical_url = $1 AND fetched_at >= $2 "+
		"ORDER BY id DESC LIMIT 20", canon, Now().Add(-maxAge))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanCapture(rows)
		if err != nil {
			return nil, err
		}
		if usableOnly && !UsableQualities[c.Quality] {
			continue
		}
		return c, nil
	}
	return nil, rows.Err()
}

func (s *SQLStore) RecentFailures(ctx context.Context, canon string, days int) (map[string]string, error) {
	rows, err := s.Pool.Query(ctx, "SELECT method, error, status, retryable FROM page_captures WHERE canonical_url = $1 "+
		"AND fetched_at >= $2 AND error IS NOT NULL", canon, Now().Add(-time.Duration(days)*24*time.Hour))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var method, e string
		var status *int32
		var retry bool
		if err := rows.Scan(&method, &e, &status, &retry); err != nil {
			return nil, err
		}
		if !retry && method != "stored" && status != nil && lastingStatuses[int(*status)] {
			out[method] = e
		}
	}
	return out, rows.Err()
}

func (s *SQLStore) AddCheck(ctx context.Context, row Row) (int64, error) {
	r := copyRow(row)
	if a := r.Get("article_id"); a != nil {
		r.Set("article_id", pyStrAny(a))
	}
	return s.insertID(ctx, "source_checks", r, setOf("findings"))
}

func (s *SQLStore) FindCheck(ctx context.Context, claimHash string, captureID *int64, vh string) (Row, error) {
	q := "SELECT id, run_id, ref, url, canonical_url, article_id, claim_hash, claim_text, printed_title, quote, capture_id, " +
		"verdict, findings::text, versions_hash FROM source_checks WHERE claim_hash = $1 AND versions_hash = $2 AND "
	args := []any{claimHash, vh}
	if captureID == nil {
		q += "capture_id IS NULL"
	} else {
		q += "capture_id = $3"
		args = append(args, *captureID)
	}
	q += " ORDER BY id DESC LIMIT 5"
	var id, runID int64
	var ref, url, verdict string
	var canon, art, ch, ct, pt, quote, findings, vhs *string
	var capID *int64
	err := s.Pool.QueryRow(ctx, q, args...).Scan(&id, &runID, &ref, &url, &canon, &art, &ch, &ct, &pt, &quote, &capID, &verdict,
		&findings, &vhs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var fs any = []any{}
	if findings != nil {
		if v, err := DecodeOrdered([]byte(*findings)); err == nil {
			fs = v
		}
	}
	return O("id", id, "run_id", runID, "ref", ref, "url", url, "canonical_url", canon, "article_id", art, "claim_hash", ch,
		"claim_text", ct, "printed_title", pt, "quote", quote, "capture_id", capID, "verdict", verdict, "findings", fs,
		"versions_hash", vhs), nil
}

func (s *SQLStore) AddCall(ctx context.Context, row Row) (int64, error) {
	return s.insertID(ctx, "source_check_calls", row, setOf("response"))
}

func (s *SQLStore) AddEvent(ctx context.Context, row Row) (int64, error) {
	return s.insertID(ctx, "source_check_events", row, setOf("payload"))
}

func (s *SQLStore) Policy(ctx context.Context, name string) (*Obj, error) {
	var def *string
	err := s.Pool.QueryRow(ctx, "SELECT definition::text FROM source_check_policies WHERE name = $1 ORDER BY id DESC LIMIT 1", name).Scan(&def)
	if errors.Is(err, pgx.ErrNoRows) || def == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v, err := DecodeOrdered([]byte(*def))
	if err != nil {
		return nil, err
	}
	o, _ := v.(*Obj)
	return o, nil
}

// RunBundle is SqlStore.run_bundle: the run, its checks, captures (and the ones its checks point at), calls and
// events, each row as to_jsonb gives it.
func (s *SQLStore) RunBundle(ctx context.Context, runID int64) (*Obj, error) {
	q := func(sql string, args ...any) ([]any, error) {
		rows, err := s.Pool.Query(ctx, "SELECT to_jsonb(x)::text FROM ("+sql+") x", args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []any{}
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err != nil {
				return nil, err
			}
			v, _ := DecodeOrdered([]byte(t))
			out = append(out, v)
		}
		return out, rows.Err()
	}
	runs, err := q("SELECT * FROM source_check_runs WHERE id = $1", runID)
	if err != nil {
		return nil, err
	}
	checks, err := q("SELECT * FROM source_checks WHERE run_id = $1 ORDER BY id", runID)
	if err != nil {
		return nil, err
	}
	caps, err := q("SELECT * FROM page_captures WHERE run_id = $1 OR id IN (SELECT capture_id FROM source_checks WHERE run_id = $1) ORDER BY id", runID)
	if err != nil {
		return nil, err
	}
	calls, err := q("SELECT * FROM source_check_calls WHERE run_id = $1 ORDER BY id", runID)
	if err != nil {
		return nil, err
	}
	events, err := q("SELECT * FROM source_check_events WHERE run_id = $1 ORDER BY id", runID)
	if err != nil {
		return nil, err
	}
	var run any
	if len(runs) > 0 {
		run = runs[0]
	}
	return O("run", run, "checks", checks, "captures", caps, "calls", calls, "events", events), nil
}
