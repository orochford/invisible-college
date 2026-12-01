package web

// Agent triggers (as ARTEX's): run an agent on a schedule or when something happens in the library. The
// evaluator queues jobs of kind agent.run; the Python job runner runs the turn into a conversation.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// An event source returns rows past a cursor: (cursor, one-line description). Cursors are ids for rows that
// are written once, and microseconds for things that finish out of order (jobs) or have no id (watch hits).
type eventSource struct {
	Label string
	SQL   string // $1 = cursor, $2 = filter text, $3 = filter number; returns cursor BIGINT, line TEXT
	Max   string // the current highest cursor, used when a trigger starts so history doesn't fire it
	Help  string
}

var eventSources = map[string]eventSource{
	"document": {Label: "A document is added",
		SQL: `SELECT d.id::bigint, d.title || ' (doc ' || d.id || coalesce(', ' || c.name, '') || ')'
			FROM documents d LEFT JOIN collections c ON c.id = d.collection_id
			WHERE d.id > $1 AND ($2 = '' OR c.name = $2) AND $3::int >= 0 ORDER BY d.id LIMIT 50`,
		Max: `SELECT coalesce(max(id), 0)::bigint FROM documents`, Help: "Optional: only in one collection."},
	"sighting": {Label: "Sightings are extracted",
		SQL: `SELECT s.id::bigint, coalesce(s.date, 'undated') || ' · ' || coalesce(s.location, 'place unknown') ||
				coalesce(' — ' || left(s.summary, 160), '') || ' (doc ' || s.document_id || ')'
			FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
			WHERE s.id > $1 AND ($2 = '' OR c.name = $2) AND $3::int >= 0 ORDER BY s.id LIMIT 50`,
		Max: `SELECT coalesce(max(id), 0)::bigint FROM sightings`, Help: "Optional: only in one collection."},
	"news_relevant": {Label: "Relevant news arrives",
		SQL: `SELECT i.id::bigint, i.title || ' (' || f.title || ', relevance ' || i.relevance || ', news item ' || i.id || ')'
			FROM rss_items i JOIN rss_feeds f ON f.id = i.feed_id
			WHERE i.id > $1 AND i.relevance >= greatest($3::int, 1) AND $2::text IS NOT NULL ORDER BY i.id LIMIT 50`,
		Max: `SELECT coalesce(max(id), 0)::bigint FROM rss_items`, Help: "Minimum relevance 1–3 (default 2)."},
	"news_sighting": {Label: "News reports a sighting",
		SQL: `SELECT i.id::bigint, i.title || ' (' || i.sighting_kind || coalesce(': ' || i.sighting_why, '') || ', news item ' || i.id || ')'
			FROM rss_items i WHERE i.id > $1 AND i.sighting_kind IN ('new', 'retelling') AND $2::text IS NOT NULL AND $3::int >= 0 ORDER BY i.id LIMIT 50`,
		Max: `SELECT coalesce(max(id), 0)::bigint FROM rss_items`},
	"watch_hit": {Label: "A watchlist term is in the news",
		SQL: `SELECT (extract(epoch FROM h.created_at) * 1000000)::bigint, w.term || ': ' || i.title || ' (news item ' || i.id || ')'
			FROM news_watch_hits h JOIN news_watch w ON w.id = h.watch_id JOIN rss_items i ON i.id = h.item_id
			WHERE h.created_at > to_timestamp($1::bigint / 1000000.0) AND $2::text IS NOT NULL AND $3::int >= 0 ORDER BY h.created_at LIMIT 50`,
		Max: `SELECT coalesce((extract(epoch FROM max(created_at)) * 1000000)::bigint, 0) FROM news_watch_hits`},
	"drop": {Label: "New files found by a watched source",
		SQL: `SELECT c.id::bigint, c.feed_name || ': ' || c.imported || ' new file(s) imported into ' || c.collection ||
				' (docs ' || array_to_string(c.document_ids, ', ') || '; ' || c.new_links || ' new link(s), ' || c.downloaded ||
				' downloaded, ' || c.failed || ' failed; check ' || c.id || ')'
			FROM feed_checks c WHERE c.id > $1 AND c.imported > 0 AND ($2 = '' OR c.collection = $2) AND $3::int >= 0
			ORDER BY c.id LIMIT 50`,
		Max: `SELECT coalesce(max(id), 0)::bigint FROM feed_checks`, Help: "Optional: only for one collection."},
	"job_done": {Label: "A job finishes",
		SQL: `SELECT (extract(epoch FROM finished_at) * 1000000)::bigint, kind || ' #' || id || ': ' || coalesce(result->>'summary', 'done')
			FROM jobs WHERE status = 'done' AND kind <> 'agent.run' AND finished_at > to_timestamp($1::bigint / 1000000.0)
			AND ($2 = '' OR kind = $2) AND $3::int >= 0 ORDER BY finished_at LIMIT 50`,
		Max: `SELECT coalesce((extract(epoch FROM max(finished_at)) * 1000000)::bigint, 0) FROM jobs`, Help: "Optional: one job kind, e.g. news.process."},
	"job_failed": {Label: "A job fails",
		SQL: `SELECT (extract(epoch FROM finished_at) * 1000000)::bigint, kind || ' #' || id || ' failed: ' || coalesce(error, '?')
			FROM jobs WHERE status = 'failed' AND kind <> 'agent.run' AND finished_at > to_timestamp($1::bigint / 1000000.0)
			AND ($2 = '' OR kind = $2) AND $3::int >= 0 ORDER BY finished_at LIMIT 50`,
		Max: `SELECT coalesce((extract(epoch FROM max(finished_at)) * 1000000)::bigint, 0) FROM jobs`, Help: "Optional: one job kind."},
}

var eventOrder = []string{"document", "sighting", "drop", "news_relevant", "news_sighting", "watch_hit", "job_done", "job_failed"}

type trigger struct {
	ID, AgentID            int64
	Name, Kind             string
	Enabled, AllowApproval bool
	Every                  *int
	At, Event              *string
	Filter                 map[string]any
	Message, ConvMode      string
	ConvID                 *int64
	RunMode                string
	Merge, MaxPerDay       int
	Watermark              *int64
	PendingSince, LastRun  *time.Time
	LastError              *string
}

const triggerCols = `id, agent_id, name, kind, enabled, allow_approval_tools, every_minutes, at_time, event, filter,
	message, conversation_mode, conversation_id, run_mode, merge_seconds, max_runs_per_day, watermark, pending_since,
	last_run_at, last_error`

func scanTrigger(row pgx.Row) (trigger, error) {
	var t trigger
	var filter []byte
	err := row.Scan(&t.ID, &t.AgentID, &t.Name, &t.Kind, &t.Enabled, &t.AllowApproval, &t.Every, &t.At, &t.Event, &filter,
		&t.Message, &t.ConvMode, &t.ConvID, &t.RunMode, &t.Merge, &t.MaxPerDay, &t.Watermark, &t.PendingSince,
		&t.LastRun, &t.LastError)
	t.Filter = map[string]any{}
	json.Unmarshal(filter, &t.Filter)
	return t, err
}

func (t trigger) filterText(k string) string {
	if v, ok := t.Filter[k].(string); ok {
		return v
	}
	return ""
}

func (t trigger) filterNum(k string) int {
	if v, ok := t.Filter[k].(float64); ok {
		return int(v)
	}
	return 0
}

// describe says in words when the trigger fires.
func (t trigger) describe() string {
	if t.Kind == "schedule" {
		if t.At != nil && *t.At != "" {
			return "Daily at " + *t.At + " UTC"
		}
		if t.Every != nil {
			m := *t.Every
			if m%1440 == 0 {
				return fmt.Sprintf("Every %d day(s)", m/1440)
			}
			if m%60 == 0 {
				return fmt.Sprintf("Every %d hour(s)", m/60)
			}
			return fmt.Sprintf("Every %d minutes", m)
		}
		return "Schedule"
	}
	if t.Event == nil {
		return "Event"
	}
	src := eventSources[*t.Event]
	s := src.Label
	if c := t.filterText("collection"); c != "" {
		s += " in " + c
	}
	if k := t.filterText("job_kind"); k != "" {
		s += " (" + k + ")"
	}
	if n := t.filterNum("min_relevance"); n > 0 && *t.Event == "news_relevant" {
		s += fmt.Sprintf(" (relevance ≥ %d)", n)
	}
	return s
}

// ── evaluator ──────────────────────────────────────────────────────────────────────────────────────

// RunTriggers checks the triggers every 30 s until ctx ends. One server per database does it (advisory lock).
func RunTriggers(ctx context.Context, pool *pgxpool.Pool) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		if err := evaluateTriggers(ctx, pool, time.Now().UTC()); err != nil && ctx.Err() == nil {
			log.Printf("triggers: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

const triggerLock = 0x7419_6E01

func evaluateTriggers(ctx context.Context, pool *pgxpool.Pool, now time.Time) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", int64(triggerLock)).Scan(&got); err != nil || !got {
		return err
	}
	defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", int64(triggerLock))
	rows, err := pool.Query(ctx, "SELECT "+triggerCols+" FROM agent_triggers WHERE enabled ORDER BY id")
	if err != nil {
		return err
	}
	var ts []trigger
	for rows.Next() {
		t, err := scanTrigger(rows)
		if err != nil {
			rows.Close()
			return err
		}
		ts = append(ts, t)
	}
	rows.Close()
	for _, t := range ts {
		if err := evaluateOne(ctx, pool, t, now); err != nil {
			pool.Exec(ctx, "UPDATE agent_triggers SET last_error=$2 WHERE id=$1", t.ID, clipText(err.Error(), 500))
		}
	}
	return nil
}

func evaluateOne(ctx context.Context, pool *pgxpool.Pool, t trigger, now time.Time) error {
	if t.Kind == "schedule" {
		if !scheduleDue(t, now) {
			return nil
		}
		_, err := fire(ctx, pool, t, nil, "schedule: "+t.describe(), now, nil)
		return err
	}
	if t.Event == nil {
		return nil
	}
	src, ok := eventSources[*t.Event]
	if !ok {
		return fmt.Errorf("unknown event %q", *t.Event)
	}
	if t.Watermark == nil { // start from now: past rows don't fire a new trigger
		var max int64
		if err := pool.QueryRow(ctx, src.Max).Scan(&max); err != nil {
			return err
		}
		_, err := pool.Exec(ctx, "UPDATE agent_triggers SET watermark=$2 WHERE id=$1", t.ID, max)
		return err
	}
	minRel := t.filterNum("min_relevance")
	if minRel == 0 {
		minRel = 2
	}
	filterText := t.filterText("collection")
	if strings.HasPrefix(*t.Event, "job_") {
		filterText = t.filterText("job_kind")
	}
	rows, err := pool.Query(ctx, src.SQL, *t.Watermark, filterText, minRel)
	if err != nil {
		return err
	}
	var lines []string
	var top int64
	var cursors []int64
	for rows.Next() {
		var c int64
		var line string
		if err := rows.Scan(&c, &line); err != nil {
			rows.Close()
			return err
		}
		lines, top, cursors = append(lines, line), c, append(cursors, c)
	}
	rows.Close()
	if len(lines) == 0 {
		if t.PendingSince != nil {
			pool.Exec(ctx, "UPDATE agent_triggers SET pending_since=NULL WHERE id=$1", t.ID)
		}
		return nil
	}
	if t.PendingSince == nil {
		_, err := pool.Exec(ctx, "UPDATE agent_triggers SET pending_since=$2 WHERE id=$1", t.ID, now)
		if t.Merge > 0 {
			return err
		}
		t.PendingSince = &now
	}
	if now.Sub(*t.PendingSince) < time.Duration(t.Merge)*time.Second {
		return nil // still collecting: one run for the whole burst
	}
	var extra []map[string]any
	if *t.Event == "drop" { // the checks themselves: the drop desk reads their documents (dropdesk.go)
		extra = append(extra, map[string]any{"check_ids": cursors})
	}
	fired, err := fire(ctx, pool, t, lines, eventSources[*t.Event].Label, now, &top, extra...)
	if err != nil || !fired {
		return err
	}
	return nil
}

func scheduleDue(t trigger, now time.Time) bool {
	if t.At != nil && *t.At != "" {
		hm, err := time.Parse("15:04", *t.At)
		if err != nil {
			return false
		}
		slot := time.Date(now.Year(), now.Month(), now.Day(), hm.Hour(), hm.Minute(), 0, 0, time.UTC)
		return !now.Before(slot) && (t.LastRun == nil || t.LastRun.Before(slot))
	}
	if t.Every == nil || *t.Every <= 0 {
		return false
	}
	return t.LastRun == nil || now.Sub(*t.LastRun) >= time.Duration(*t.Every)*time.Minute
}

var errCapped = errors.New("capped")

// fire queues an agent.run job for t, unless the daily cap is reached or (serial) a run is already waiting.
// For events, newTop advances the watermark only when the job is queued, so nothing is lost while capped.
func fire(ctx context.Context, pool *pgxpool.Pool, t trigger, events []string, reason string, now time.Time, newTop *int64, extra ...map[string]any) (bool, error) {
	var today, waiting int
	pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE created_at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'),
		count(*) FILTER (WHERE status IN ('queued', 'running'))
		FROM jobs WHERE kind = 'agent.run' AND (args->>'trigger_id')::int = $1`, t.ID).Scan(&today, &waiting)
	if t.MaxPerDay > 0 && today >= t.MaxPerDay {
		pool.Exec(ctx, "UPDATE agent_triggers SET last_error=$2 WHERE id=$1", t.ID,
			fmt.Sprintf("daily limit of %d runs reached; events wait until tomorrow", t.MaxPerDay))
		return false, nil
	}
	if t.RunMode == "serial" && waiting > 0 {
		return false, nil // the next check queues it once the current run is done
	}
	jargs := map[string]any{"trigger_id": t.ID, "agent_id": t.AgentID, "events": events, "reason": reason}
	for _, x := range extra {
		for k, v := range x {
			jargs[k] = v
		}
	}
	args, _ := json.Marshal(jargs)
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO jobs(kind, args, created_by, max_attempts) VALUES('agent.run', $1, $2, 1) RETURNING id`,
		args, "trigger:"+strconv.FormatInt(t.ID, 10)).Scan(&id); err != nil {
		return false, err
	}
	if newTop != nil {
		_, err = tx.Exec(ctx, "UPDATE agent_triggers SET watermark=$2, pending_since=NULL, last_run_at=$3, last_error=NULL WHERE id=$1", t.ID, *newTop, now)
	} else {
		_, err = tx.Exec(ctx, "UPDATE agent_triggers SET last_run_at=$2, last_error=NULL WHERE id=$1", t.ID, now)
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify('dixie_jobs', 'agent.run')"); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// ── page: /system/agents/{id}/triggers ─────────────────────────────────────────────────────────────

const triggerCSS = `
.trg { display: grid; gap: 10px }
.trg .row { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 10px; align-items: start }
.trg .acts { display: flex; gap: 8px; flex-wrap: wrap; align-items: center; justify-content: flex-end }
.trg .when { font-weight: 600 } .trg .msg { white-space: pre-wrap; color: var(--ink-2); font-size: 13px; margin-top: 4px }
.sys .kindsel { display: grid; gap: 12px; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)) }
.sys fieldset { border: 1px solid var(--rule); border-radius: 10px; padding: 10px 12px; margin: 0; min-width: 0 }
.sys legend { font-size: 13px; color: var(--ink-2); padding: 0 4px }
.sys .warnbox { border-left: 3px solid var(--warn); padding: 6px 10px; background: color-mix(in srgb, var(--warn) 8%, transparent);
  border-radius: 6px; font-size: 13px }
`

func (s *Server) triggersPage(w http.ResponseWriter, r *http.Request, agentID int64) {
	ctx, t := r.Context(), r.URL.Query().Get("t")
	base := fmt.Sprintf("/system/agents/%d/triggers", agentID)
	var agentName string
	if s.Pool.QueryRow(ctx, "SELECT name FROM agents WHERE id=$1", agentID).Scan(&agentName) != nil {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		s.triggerPost(w, r, agentID, base)
		return
	}
	rows, err := s.Pool.Query(ctx, "SELECT "+triggerCols+" FROM agent_triggers WHERE agent_id=$1 ORDER BY id", agentID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var list []trigger
	for rows.Next() {
		tr, err := scanTrigger(rows)
		if err == nil {
			list = append(list, tr)
		}
	}
	rows.Close()
	editID, _ := strconv.ParseInt(r.URL.Query().Get("edit"), 10, 64)
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head(agentName+": triggers", `Run `+H(agentName)+` by itself, on a schedule or when something happens in the library. Each run is a turn in a conversation you can read in Chat. <a href="`+H(Q(t, fmt.Sprintf("/system/agents/%d", agentID)))+`">← agent settings</a>`, "") + flashHTML(r))
	b.WriteString(`<section class="card"><h2>Triggers <span class="note">` + strconv.Itoa(len(list)) + `</span></h2><div class="trg">`)
	if len(list) == 0 {
		b.WriteString(`<p class="note">None yet. Add one below.</p>`)
	}
	for _, tr := range list {
		state := `<span class="pill dot ok">on</span>`
		if !tr.Enabled {
			state = `<span class="pill dot muted">off</span>`
		}
		extra := ""
		if tr.LastRun != nil {
			extra += " · last run " + tr.LastRun.UTC().Format("2 Jan 15:04") + " UTC"
		}
		if tr.PendingSince != nil {
			extra += " · events waiting"
		}
		conv := ""
		if tr.ConvID != nil {
			conv = ` · <a href="` + H(Q(t, "/chat", "c", strconv.FormatInt(*tr.ConvID, 10))) + `">open its conversation</a>`
		}
		warn := ""
		if tr.LastError != nil && *tr.LastError != "" {
			warn = `<div class="note" style="color:var(--bad)">` + H(*tr.LastError) + `</div>`
		}
		if tr.AllowApproval {
			warn += `<div class="note" style="color:var(--warn)">may use tools that normally ask first</div>`
		}
		msg := tr.Message
		if msg == "" {
			msg = "(default message)"
		}
		form := func(do, label, cls, confirm string) string {
			oc := ` title="` + map[string]string{"run": "Run this trigger once now, without waiting for it to fire",
				"toggle": map[bool]string{true: "Stop this trigger from firing until you switch it on again", false: "Let this trigger fire again"}[tr.Enabled],
				"delete": "Delete this trigger for good"}[do] + `"`
			if confirm != "" {
				oc += ` onclick="return confirm('` + H(confirm) + `')"`
			}
			return `<form class="inline" method="post" action="` + H(Q(t, base)) + `"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="id" value="` + strconv.FormatInt(tr.ID, 10) + `"><button class="` + cls + `" name="do" value="` + do + `"` + oc + `>` + label + `</button></form>`
		}
		toggle := map[bool]string{true: "Switch off", false: "Switch on"}[tr.Enabled]
		fmt.Fprintf(&b, `<div class="card row"><div><span class="when">%s</span> %s <span class="pill muted">%s</span> <span class="pill muted">%s</span>
			<div class="note">%s · %s run · up to %d a day%s%s</div><div class="msg">%s</div>%s</div>
			<div class="acts">%s%s<a class="btn ghost" href="%s">Edit</a>%s</div></div>`,
			H(tr.Name), state, H(tr.describe()), map[string]string{"thread": "one conversation", "new": "new conversation each run"}[tr.ConvMode],
			map[string]string{"serial": "one at a time", "parallel": "parallel"}[tr.RunMode],
			map[bool]string{true: fmt.Sprintf("events merged over %ds", tr.Merge), false: "scheduled"}[tr.Kind == "event"],
			tr.MaxPerDay, extra, conv, H(clipText(msg, 300)), warn,
			form("run", "Run now", "btn", ""), form("toggle", toggle, "btn ghost", ""),
			H(Q(t, base, "edit", strconv.FormatInt(tr.ID, 10))+"#form"), form("delete", "Delete", "link bad", "Delete this trigger?"))
	}
	b.WriteString(`</div></section>`)

	// recent runs
	runs, err := s.Pool.Query(ctx, `SELECT j.id, j.status, j.created_at, j.finished_at, coalesce(j.result->>'summary', ''), coalesce(j.error, ''),
		(j.result->>'conversation_id')::int, tr.name FROM jobs j JOIN agent_triggers tr ON tr.id = (j.args->>'trigger_id')::int
		WHERE j.kind='agent.run' AND tr.agent_id=$1 ORDER BY j.id DESC LIMIT 20`, agentID)
	if err == nil {
		b.WriteString(`<section class="card"><h2>Recent runs</h2><div class="tblwrap"><table class="tbl" style="border:0"><thead><tr><th>Trigger</th><th>Status</th><th>Queued (UTC)</th><th>Outcome</th></tr></thead><tbody>`)
		n := 0
		for runs.Next() {
			var id int64
			var st, summary, jerr, name string
			var created time.Time
			var finished *time.Time
			var conv *int
			runs.Scan(&id, &st, &created, &finished, &summary, &jerr, &conv, &name)
			n++
			out := H(clipText(summary, 200))
			if jerr != "" {
				out += `<div style="color:var(--bad)">` + H(clipText(jerr, 200)) + `</div>`
			}
			if conv != nil {
				out += ` <a href="` + H(Q(t, "/chat", "c", strconv.Itoa(*conv))) + `">read it</a>`
			}
			cls := map[string]string{"done": "ok", "failed": "bad", "running": "info"}[st]
			if cls == "" {
				cls = "muted"
			}
			fmt.Fprintf(&b, `<tr><td>%s <span class="note">#%d</span></td><td><span class="pill dot %s">%s</span></td><td class="note">%s</td><td>%s</td></tr>`,
				H(name), id, cls, H(st), created.UTC().Format("2 Jan 15:04"), out)
		}
		runs.Close()
		if n == 0 {
			b.WriteString(`<tr><td colspan="4" class="note">No runs yet.</td></tr>`)
		}
		b.WriteString(`</tbody></table></div></section>`)
	}

	// add / edit form
	cur := trigger{Kind: "event", ConvMode: "thread", RunMode: "serial", Merge: 120, MaxPerDay: 12, Enabled: true, Filter: map[string]any{}}
	ev := "news_sighting"
	cur.Event = &ev
	title := "Add a trigger"
	for _, tr := range list {
		if tr.ID == editID {
			cur, title = tr, "Edit “"+tr.Name+"”"
		}
	}
	val := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	every, unit := "", "60"
	if cur.Every != nil {
		m := *cur.Every
		switch {
		case m%1440 == 0:
			every, unit = strconv.Itoa(m/1440), "1440"
		case m%60 == 0:
			every, unit = strconv.Itoa(m/60), "60"
		default:
			every, unit = strconv.Itoa(m), "1"
		}
	}
	b.WriteString(`<form class="card grid" id="form" method="post" action="` + H(Q(t, base)) + `"><input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="do" value="save"><input type="hidden" name="id" value="` + strconv.FormatInt(cur.ID, 10) + `">`)
	b.WriteString(`<h2 class="full" style="grid-column:1/-1;margin:0">` + H(title) + `</h2>`)
	b.WriteString(`<label>Name<input type="text" name="name" required value="` + H(cur.Name) + `" placeholder="e.g. New sightings in the news"></label>`)
	b.WriteString(`<label>Fires<select name="kind" id="kindsel" title="Fire when something happens, or at set times"><option value="event"` + selected(cur.Kind, "event") + `>when something happens</option><option value="schedule"` + selected(cur.Kind, "schedule") + `>on a schedule</option></select></label>`)
	b.WriteString(`<fieldset data-kind="event" class="full" style="grid-column:1/-1"><legend>When</legend><div class="kindsel"><label>Event<select name="event" title="The kind of event that fires this trigger">`)
	for _, k := range eventOrder {
		b.WriteString(`<option value="` + k + `"` + selected(val(cur.Event), k) + `>` + H(eventSources[k].Label) + `</option>`)
	}
	b.WriteString(`</select></label><label>Collection (documents, sightings, drops)<input type="text" name="collection" list="colls" value="` + H(cur.filterText("collection")) + `" placeholder="any"></label>`)
	b.WriteString(`<label>Job kind (job events)<input type="text" name="job_kind" value="` + H(cur.filterText("job_kind")) + `" placeholder="any, e.g. news.process"></label>`)
	minRel := cur.filterNum("min_relevance")
	if minRel == 0 {
		minRel = 2
	}
	fmt.Fprintf(&b, `<label>Minimum relevance (news)<input type="number" name="min_relevance" min="1" max="3" value="%d"></label>`, minRel)
	fmt.Fprintf(&b, `<label>Merge events arriving within (seconds)<input type="number" name="merge_seconds" min="0" max="86400" value="%d"></label></div></fieldset>`, cur.Merge)
	b.WriteString(`<datalist id="colls">`)
	if cr, err := s.Pool.Query(ctx, "SELECT name FROM collections ORDER BY name"); err == nil {
		for cr.Next() {
			var n string
			cr.Scan(&n)
			b.WriteString(`<option value="` + H(n) + `">`)
		}
		cr.Close()
	}
	b.WriteString(`</datalist>`)
	b.WriteString(`<fieldset data-kind="schedule" class="full" style="grid-column:1/-1"><legend>Schedule</legend><div class="kindsel">`)
	b.WriteString(`<label>Every<input type="number" name="every" min="1" max="10000" value="` + H(every) + `"></label><label>Unit<select name="unit" title="Minutes, hours or days between runs"><option value="1"` + selected(unit, "1") + `>minutes</option><option value="60"` + selected(unit, "60") + `>hours</option><option value="1440"` + selected(unit, "1440") + `>days</option></select></label>`)
	b.WriteString(`<label>…or daily at (HH:MM, UTC)<input type="text" name="at_time" pattern="[0-2][0-9]:[0-5][0-9]" value="` + H(val(cur.At)) + `" placeholder="07:30"></label></div></fieldset>`)
	b.WriteString(`<label class="full">What the agent is told<textarea name="message" style="min-height:120px" placeholder="Default: says the trigger fired and lists the new items, asking the agent to look into them and report what matters.">` + H(cur.Message) + `</textarea><span class="note">{events} is replaced by the list of new items, {count} by how many, {trigger} by this trigger's name.</span></label>`)
	b.WriteString(`<label>Conversation<select name="conversation_mode" title="Keep every run in one conversation, or start a new one each time"><option value="thread"` + selected(cur.ConvMode, "thread") + `>one conversation for all runs</option><option value="new"` + selected(cur.ConvMode, "new") + `>a new conversation each run</option></select></label>`)
	b.WriteString(`<label>Run mode<select name="run_mode" title="Whether a run waits for the one before it to finish"><option value="serial"` + selected(cur.RunMode, "serial") + `>one at a time (queued)</option><option value="parallel"` + selected(cur.RunMode, "parallel") + `>in parallel</option></select></label>`)
	fmt.Fprintf(&b, `<label>Most runs per day<input type="number" name="max_runs_per_day" min="1" max="500" value="%d"></label>`, cur.MaxPerDay)
	b.WriteString(`<label class="check full"><input type="checkbox" name="enabled" value="1"` + checked(cur.Enabled) + `> Switched on</label>`)
	b.WriteString(`<div class="full warnbox" style="grid-column:1/-1"><label class="check"><input type="checkbox" name="allow_approval_tools" value="1"` + checked(cur.AllowApproval) + `> Let it use tools that normally ask you first</label>Nobody is there to approve during a triggered run, so those tools are refused unless you tick this. Every run is in its conversation and on the Jobs page.</div>`)
	b.WriteString(`<div class="actions"><button class="btn" type="submit" title="Save this trigger for the agent">Save trigger</button>`)
	if cur.ID != 0 {
		b.WriteString(`<a class="btn ghost" href="` + H(Q(t, base)) + `">Cancel</a>`)
	}
	b.WriteString(`</div></form><script>(function(){var k=document.getElementById("kindsel");function f(){document.querySelectorAll("fieldset[data-kind]").forEach(function(x){x.hidden=x.getAttribute("data-kind")!==k.value})}k.addEventListener("change",f);f()})()</script></main>`)
	s.Page(w, r, agentName+" triggers", "Agents", "agents", sysCSS+triggerCSS, b.String())
}

func (s *Server) triggerPost(w http.ResponseWriter, r *http.Request, agentID int64, base string) {
	ctx, f := r.Context(), r.PostForm
	id, _ := strconv.ParseInt(f.Get("id"), 10, 64)
	owned := func() bool {
		var n int
		s.Pool.QueryRow(ctx, "SELECT count(*) FROM agent_triggers WHERE id=$1 AND agent_id=$2", id, agentID).Scan(&n)
		return n == 1
	}
	switch f.Get("do") {
	case "toggle":
		if owned() {
			s.Pool.Exec(ctx, "UPDATE agent_triggers SET enabled = NOT enabled, pending_since=NULL WHERE id=$1", id)
		}
		redirect(w, r, base, "saved")
	case "delete":
		if owned() {
			s.Pool.Exec(ctx, "DELETE FROM agent_triggers WHERE id=$1", id)
		}
		redirect(w, r, base, "trigger deleted")
	case "run":
		tr, err := scanTrigger(s.Pool.QueryRow(ctx, "SELECT "+triggerCols+" FROM agent_triggers WHERE id=$1 AND agent_id=$2", id, agentID))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		tr.RunMode, tr.MaxPerDay = "parallel", 0 // a manual run isn't held back by the queue or the cap
		ok, err := fire(ctx, s.Pool, tr, []string{"(run by hand from the Triggers page)"}, "run now", time.Now().UTC(), nil)
		switch {
		case err != nil:
			redirect(w, r, base, "!"+err.Error())
		case ok:
			redirect(w, r, base, "queued: the run appears below and in its conversation")
		default:
			redirect(w, r, base, "!not queued")
		}
	default:
		s.saveTrigger(w, r, agentID, id, base)
	}
}

func (s *Server) saveTrigger(w http.ResponseWriter, r *http.Request, agentID, id int64, base string) {
	ctx, f := r.Context(), r.PostForm
	name := strings.TrimSpace(f.Get("name"))
	kind := f.Get("kind")
	bad := func(msg string) { redirect(w, r, base+"?edit="+strconv.FormatInt(id, 10), "!"+msg) }
	if name == "" || (kind != "event" && kind != "schedule") {
		bad("a name and when it fires are needed")
		return
	}
	num := func(k string, lo, hi, def int) int {
		n, err := strconv.Atoi(strings.TrimSpace(f.Get(k)))
		if err != nil || n < lo || n > hi {
			return def
		}
		return n
	}
	var every *int
	var at, event *string
	filter := map[string]any{}
	if kind == "schedule" {
		if a := strings.TrimSpace(f.Get("at_time")); a != "" {
			if _, err := time.Parse("15:04", a); err != nil {
				bad("daily time must be HH:MM")
				return
			}
			at = &a
		} else if n := num("every", 1, 10000, 0); n > 0 {
			m := n * num("unit", 1, 1440, 60)
			if m < 5 {
				m = 5
			}
			every = &m
		} else {
			bad("give an interval or a daily time")
			return
		}
	} else {
		e := f.Get("event")
		if _, ok := eventSources[e]; !ok {
			bad("unknown event")
			return
		}
		event = &e
		if c := strings.TrimSpace(f.Get("collection")); c != "" {
			filter["collection"] = c
		}
		if k := strings.TrimSpace(f.Get("job_kind")); k != "" {
			filter["job_kind"] = k
		}
		filter["min_relevance"] = num("min_relevance", 1, 3, 2)
	}
	fj, _ := json.Marshal(filter)
	conv, run := f.Get("conversation_mode"), f.Get("run_mode")
	if conv != "new" {
		conv = "thread"
	}
	if run != "parallel" {
		run = "serial"
	}
	var err error
	if id == 0 {
		// a new schedule starts counting now; a new event trigger starts from the current rows (watermark NULL)
		_, err = s.Pool.Exec(ctx, `INSERT INTO agent_triggers(agent_id, name, enabled, kind, every_minutes, at_time, event, filter,
			message, conversation_mode, run_mode, merge_seconds, max_runs_per_day, allow_approval_tools, last_run_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14, CASE WHEN $4='schedule' AND $6::text IS NULL THEN now() END)`,
			agentID, name, f.Get("enabled") == "1", kind, every, at, event, fj, f.Get("message"), conv, run,
			num("merge_seconds", 0, 86400, 120), num("max_runs_per_day", 1, 500, 12), f.Get("allow_approval_tools") == "1")
	} else {
		_, err = s.Pool.Exec(ctx, `UPDATE agent_triggers SET name=$3, enabled=$4, kind=$5, every_minutes=$6, at_time=$7,
			event=$8, filter=$9, message=$10, conversation_mode=$11, run_mode=$12, merge_seconds=$13, max_runs_per_day=$14,
			allow_approval_tools=$15, pending_since=NULL,
			watermark = CASE WHEN event IS DISTINCT FROM $8 THEN NULL ELSE watermark END
			WHERE id=$1 AND agent_id=$2`,
			id, agentID, name, f.Get("enabled") == "1", kind, every, at, event, fj, f.Get("message"), conv, run,
			num("merge_seconds", 0, 86400, 120), num("max_runs_per_day", 1, 500, 12), f.Get("allow_approval_tools") == "1")
	}
	if err != nil {
		bad(err.Error())
		return
	}
	redirect(w, r, base, "trigger saved")
}
