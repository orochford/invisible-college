// Package chronicle keeps the Chronicle: a dated record of what happened in a research area, per scope (the whole
// area, a dossier, a graph entity, a keyword group). It is an independent rewrite of the timeline "mementos" idea
// of AuNoo AI, adapted to this library:
//
//   - Daily: SQL detectors with no model (report and news spikes against the background rate, a new flap, a new
//     government release, new claim threads and disputes, what was added to the library) and one model pass per
//     scope per day over the day's top items (news, new documents, fresh reports), extracting at most four concrete
//     developments. The model is shown the scope's recent titles, so a continuing story keeps its title and bumps
//     occurrences instead of adding a row.
//   - Weekly and monthly rollups absorb the dailies (superseded_by, is_stale); a living "state" paragraph per
//     scope; a compact context block for the chat agent's chronicle tool.
//   - A backfill writes yearly or monthly rows for the decades the library already covers.
//
// Every row lists its evidence (news items, documents with pages, reports, flaps, incidents); a model row may only
// cite items it was given, and a development citing none is dropped. With no model ready the detectors still run
// and the runs say that summaries need a model.
package chronicle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Role is the model role the chronicle asks (System → Models): the extraction model, for fidelity.
const Role = "role:extraction"

// NoModelNote is what a run records when it skipped the model.
const NoModelNote = "summaries need a model: choose one in System → Models"

// Model answers one prompt. Label names the model; it is stored on every row the model wrote.
type Model interface {
	Ask(ctx context.Context, prompt string) (string, error)
	Label() string
}

// Options are the research area's modules that some detectors need.
type Options struct {
	Sightings bool // reports, incidents, claim threads and disputes
	Flaps     bool // the flaps analysis (uap-stats)
	Workspace string
}

// Evidence is one item a row came from.
type Evidence struct {
	Kind  string `json:"k"`           // news | doc | report | incident | flap | claim | dispute
	ID    int64  `json:"id"`          // its row id
	Title string `json:"t,omitempty"` // a title or a short summary
	Doc   int64  `json:"doc,omitempty"`
	Page  *int   `json:"p,omitempty"` // the page index in the reader (0-based)
	URL   string `json:"u,omitempty"` // a news item's article
	Date  string `json:"d,omitempty"`
}

// Event is one memento.
type Event struct {
	ID           int64          `json:"id"`
	ScopeID      int64          `json:"scope_id"`
	Type         string         `json:"event_type"`
	Title        string         `json:"title"`
	Description  string         `json:"description"`
	Significance string         `json:"significance"`
	Data         map[string]any `json:"data,omitempty"`
	Entities     []string       `json:"entities"`
	Evidence     []Evidence     `json:"evidence"`
	NItems       int            `json:"n_items"`
	Date         string         `json:"event_date"`
	EndDate      string         `json:"end_date,omitempty"`
	LastSeen     string         `json:"last_seen,omitempty"`
	Occurrences  int            `json:"occurrences"`
	Granularity  string         `json:"granularity"`
	Source       string         `json:"source"`
	Model        string         `json:"model,omitempty"`
	Pinned       bool           `json:"pinned"`
	Hidden       bool           `json:"hidden,omitempty"`
	Stale        bool           `json:"is_stale"`
	SupersededBy *int64         `json:"superseded_by,omitempty"`

	hash   string // set by a detector that keys on identity; "" = computed from type and title
	dated  bool   // the hash includes the date
	noBump bool   // a repeat is ignored instead of bumping occurrences
}

var sigOrder = map[string]int{"critical": 0, "high": 1, "medium": 2, "low": 3}

// Significances, most first.
var Significances = []string{"critical", "high", "medium", "low"}

func normTitle(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }

// Hash is the dedup key: type, title and scope, with the date when given ("" = none).
func Hash(eventType, title string, scope int64, date string) string {
	raw := eventType + "|" + normTitle(title) + "|" + itoa(scope)
	if date != "" {
		raw += "|" + date
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Available reports whether the chronicle's tables exist (a database migrated to 0020).
func Available(ctx context.Context, pool *pgxpool.Pool) bool {
	var ok bool
	if pool == nil || pool.QueryRow(ctx, "SELECT to_regclass('chronicle_events') IS NOT NULL").Scan(&ok) != nil {
		return false
	}
	return ok
}

// Upsert stores a daily event for day: "created", "bumped" (a continuing story seen again on a later day) or
// "dup" (already there, or deleted by the person).
func Upsert(ctx context.Context, q Querier, scope int64, e *Event, day time.Time) (string, error) {
	date := day.Format(time.DateOnly)
	h := e.hash
	if h == "" {
		d := ""
		if e.dated {
			d = date
		}
		h = Hash(e.Type, e.Title, scope, d)
	}
	if e.Granularity == "" {
		e.Granularity = "daily"
	}
	if _, ok := sigOrder[e.Significance]; !ok {
		e.Significance = "medium"
	}
	ev, _ := json.Marshal(nonNil(e.Evidence))
	data, _ := json.Marshal(nonNilMap(e.Data))
	n := e.NItems
	if n == 0 {
		n = len(e.Evidence)
	}
	end := nilIfEmpty(e.EndDate)
	conflict := `DO UPDATE SET last_seen = EXCLUDED.event_date, occurrences = chronicle_events.occurrences + 1,
		description = CASE WHEN EXCLUDED.description <> '' THEN EXCLUDED.description ELSE chronicle_events.description END,
		evidence = (SELECT coalesce(jsonb_agg(DISTINCT x), '[]'::jsonb) FROM (SELECT jsonb_array_elements(chronicle_events.evidence) x
			UNION SELECT jsonb_array_elements(EXCLUDED.evidence)) u),
		n_items = chronicle_events.n_items + EXCLUDED.n_items, is_stale = false
		WHERE NOT chronicle_events.hidden AND chronicle_events.last_seen < EXCLUDED.event_date`
	if e.noBump {
		conflict = "DO NOTHING"
	}
	var occ int
	err := q.QueryRow(ctx, `INSERT INTO chronicle_events (scope_id, event_type, title, description, significance, data, entities,
		evidence, n_items, content_hash, event_date, end_date, last_seen, granularity, source, model)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $11, $13, $14, $15)
		ON CONFLICT (scope_id, content_hash) `+conflict+` RETURNING occurrences`,
		scope, e.Type, cut(e.Title, 300), cut(e.Description, 1200), e.Significance, data, nonNilS(e.Entities), ev, n, h, date,
		end, e.Granularity, e.Source, nilIfEmpty(e.Model)).Scan(&occ)
	if err == pgx.ErrNoRows {
		return "dup", nil
	}
	if err != nil {
		return "", err
	}
	if occ == 1 {
		return "created", nil
	}
	return "bumped", nil
}

// Querier is a pool or a transaction.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func nonNil(e []Evidence) []Evidence {
	if e == nil {
		return []Evidence{}
	}
	return e
}

func nonNilS(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func cut(s string, n int) string {
	s = strings.TrimSpace(s)
	if n <= 1 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// ── run records ─────────────────────────────────────────────────────────────────────────────────────────────

// Run is one unit of work's record.
type Run struct {
	Scope          int64
	Type           string
	Date           time.Time
	Status         string
	Items, Created int
	Deduped        int
	Model, Note    string
	Seconds        float64
}

// Done reports whether the unit already ran (completed or skipped; a failure or a run without a model that
// needed one may run again).
func Done(ctx context.Context, q Querier, scope int64, runType string, date time.Time) bool {
	var st string
	err := q.QueryRow(ctx, "SELECT status FROM chronicle_runs WHERE scope_id=$1 AND run_type=$2 AND run_date=$3",
		scope, runType, date.Format(time.DateOnly)).Scan(&st)
	return err == nil && (st == "completed" || st == "skipped")
}

// Record stores a run (replacing an earlier record of the same unit).
func Record(ctx context.Context, q Querier, r Run) error {
	_, err := q.Exec(ctx, `INSERT INTO chronicle_runs (scope_id, run_type, run_date, status, items, created, deduped, model, note, seconds)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (scope_id, run_type, run_date) DO UPDATE SET status=EXCLUDED.status, items=EXCLUDED.items,
			created=EXCLUDED.created, deduped=EXCLUDED.deduped, model=EXCLUDED.model, note=EXCLUDED.note,
			seconds=EXCLUDED.seconds, created_at=now()`,
		r.Scope, r.Type, r.Date.Format(time.DateOnly), r.Status, r.Items, r.Created, r.Deduped, nilIfEmpty(r.Model),
		nilIfEmpty(r.Note), r.Seconds)
	return err
}

// ── lenient JSON from a model reply ────────────────────────────────────────────────────────────────────────

var fenceRe = regexp.MustCompile("(?s)^```[a-zA-Z]*\\s*(.*?)\\s*```$")

// parseJSON reads the first JSON value in a reply (code fences and text around it allowed) into v.
func parseJSON(reply string, v any) bool {
	s := strings.TrimSpace(reply)
	if m := fenceRe.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	i := strings.IndexAny(s, "[{")
	if i < 0 {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(s[i:]))
	return dec.Decode(v) == nil
}

func dayStart(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}
