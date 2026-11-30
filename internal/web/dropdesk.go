package web

// The drop desk: when a watched page brings in new files (a check that imported something: feed_checks, the
// trigger event "drop"), the UAP area's stock agent "drop-desk" (profiles/invisible-college/profile.toml) reads
// the new documents and writes a short drop report into a dossier named after the source and the date. Its
// trigger is seeded once (SeedDropTrigger, by `serve`), switched on, and runs on the area's default model.
//
// The job (AgentRunJob, kind agent.run) does around the agent's turn what must not depend on the model: it
// makes the dossier, gives the agent the list of what arrived and the dossier's slug, lets the agent's
// add_to_dossier through without an approval (only that tool), and afterwards makes sure the dossier has the
// report: the agent's answer is filed when the agent did not file it. With no chat model ready, no model is
// called: the dossier gets the plain file list, and the run and the trigger say "drop report skipped: no chat
// model ready".

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/dossierchat"
)

// DropDeskAgent is the stock agent's name.
const DropDeskAgent = "drop-desk"

const dropTriggerKey = "drop_trigger_seeded"

// DropSkipped is what a drop run records when no chat model can run.
const DropSkipped = "drop report skipped: no chat model ready"

// dropTriggerMessage is what the drop desk is told ({events}: one line per check; the job adds the file list).
const dropTriggerMessage = "A watched source brought in new files ({count} check(s)):\n\n{events}\n\n" +
	"Write the drop report as your instructions say: what arrived, what is new, how it links to what the " +
	"library already has, and file it into the drop's dossier."

// SeedDropTrigger gives the drop desk (where the area has it) its trigger on the "drop" event, once: switched
// on, one conversation for all drops, events merged over five minutes. A trigger the person deleted stays
// deleted (the setting drop_trigger_seeded). It returns what it did ("" when nothing).
func SeedDropTrigger(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var v string
	if err := pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", dropTriggerKey).Scan(&v); err == nil {
		return "", nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var aid int64
	if err := pool.QueryRow(ctx, "SELECT id FROM agents WHERE name=$1", DropDeskAgent).Scan(&aid); errors.Is(err, pgx.ErrNoRows) {
		return "", nil // not this area's agent (or not seeded yet)
	} else if err != nil {
		return "", err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var n int
	tx.QueryRow(ctx, "SELECT count(*) FROM agent_triggers WHERE agent_id=$1 AND event='drop'", aid).Scan(&n)
	if n == 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO agent_triggers(agent_id, name, enabled, kind, event, filter, message,
			conversation_mode, run_mode, merge_seconds, max_runs_per_day, allow_approval_tools)
			VALUES($1, 'New files from watched pages', true, 'event', 'drop', '{"min_relevance": 2}', $2, 'thread', 'serial', 300, 12, false)`,
			aid, dropTriggerMessage); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec(ctx, "INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO NOTHING", dropTriggerKey,
		time.Now().UTC().Format("2006-01-02")); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	if n > 0 {
		return "", nil
	}
	return "the drop desk now reports on new files from watched pages (trigger added, switched on)", nil
}

type dropDoc struct {
	ID          int64
	Title, Kind string
	Pages       int
}

type dropCheck struct {
	ID                                     int64
	Feed, Collection, URL                  string
	At                                     time.Time
	NewLinks, Downloaded, Failed, Imported int
	Docs                                   []dropDoc
}

// dropRun is one drop desk run: the checks, their documents and the dossier the report goes into.
type dropRun struct {
	checks      []dropCheck
	slug, label string
	started     time.Time
}

// dropChecks reads the checks the trigger fired for (none given: the latest drop, for "Run now").
func (s *Server) dropChecks(ctx context.Context, ids []int64) ([]dropCheck, error) {
	q := `SELECT c.id, c.feed_name, c.collection, coalesce(f.url, ''), c.checked_at, c.new_links, c.downloaded, c.failed,
		c.imported, c.document_ids FROM feed_checks c LEFT JOIN feeds f ON f.id = c.feed_id WHERE `
	args := []any{}
	if len(ids) > 0 {
		q += "c.id = ANY($1) ORDER BY c.id"
		args = append(args, ids)
	} else {
		q += "c.imported > 0 ORDER BY c.id DESC LIMIT 1"
	}
	rows, err := s.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []dropCheck
	var docIDs [][]int32
	for rows.Next() {
		var c dropCheck
		var ids []int32
		if err := rows.Scan(&c.ID, &c.Feed, &c.Collection, &c.URL, &c.At, &c.NewLinks, &c.Downloaded, &c.Failed, &c.Imported,
			&ids); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
		docIDs = append(docIDs, ids)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if len(docIDs[i]) == 0 {
			continue
		}
		dr, err := s.Pool.Query(ctx, `SELECT d.id, d.title, coalesce(d.kind, ''), (SELECT count(*) FROM doc_pages p WHERE p.document_id = d.id)
			FROM documents d WHERE d.id = ANY($1) ORDER BY d.id`, docIDs[i])
		if err != nil {
			return nil, err
		}
		for dr.Next() {
			var d dropDoc
			if err := dr.Scan(&d.ID, &d.Title, &d.Kind, &d.Pages); err != nil {
				dr.Close()
				return nil, err
			}
			out[i].Docs = append(out[i].Docs, d)
		}
		dr.Close()
	}
	return out, nil
}

// dropTitle is the dossier's title: "Drop: pursue, 2026-11-30" (the sources of the run, the first check's date).
func dropTitle(checks []dropCheck) string {
	var feeds []string
	for _, c := range checks {
		if !contains(feeds, c.Feed) {
			feeds = append(feeds, c.Feed)
		}
	}
	return "Drop: " + strings.Join(feeds, ", ") + ", " + checks[0].At.UTC().Format("2006-01-02")
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// fileList is the plain list of what arrived: for the agent each document as "doc 12: Title" (what it cites); for
// the dossier (links) as a link to the reader, not as a citation (a title is not a claim the page can verify).
func (d *dropRun) fileList(links bool) string {
	var b strings.Builder
	for _, c := range d.checks {
		fmt.Fprintf(&b, "**%s** (check %d, %s UTC, into %s", c.Feed, c.ID, c.At.UTC().Format("2006-01-02 15:04"), c.Collection)
		if c.URL != "" {
			b.WriteString(", from " + c.URL)
		}
		fmt.Fprintf(&b, "): %s, %d downloaded, %s imported", plural(c.NewLinks, "new link", "new links"), c.Downloaded,
			plural(c.Imported, "document", "documents"))
		if c.Failed > 0 {
			fmt.Fprintf(&b, ", %d failed", c.Failed)
		}
		b.WriteString(".\n\n")
		for _, doc := range c.Docs {
			kind := doc.Kind
			if kind == "" {
				kind = "file"
			}
			if links {
				fmt.Fprintf(&b, "- [%s](/doc/%d) (%s, %s; document %d)\n", strings.NewReplacer("[", "(", "]", ")").Replace(doc.Title),
					doc.ID, kind, plural(doc.Pages, "page", "pages"), doc.ID)
			} else {
				fmt.Fprintf(&b, "- doc %d: %s (%s, %s)\n", doc.ID, doc.Title, kind, plural(doc.Pages, "page", "pages"))
			}
		}
		if len(c.Docs) == 0 {
			b.WriteString("- (the documents are no longer in the library)\n")
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// dropPrepare makes the run's dossier (or finds today's for the same source). nil when there is no drop.
func (s *Server) dropPrepare(ctx context.Context, ids []int64) (*dropRun, error) {
	checks, err := s.dropChecks(ctx, ids)
	if err != nil || len(checks) == 0 {
		return nil, err
	}
	d := &dropRun{checks: checks, label: dropTitle(checks), started: time.Now()}
	ws := s.chWorkspace()
	if found, ok := dossierchat.ReadDossier(ws, dossierchat.Slugify(d.label)); ok && found.ChatOnly {
		d.slug, d.label = found.Slug, found.Label
		return d, nil
	}
	if d.slug, err = dossierchat.CreateChatOnly(ws, d.label); err != nil {
		return nil, fmt.Errorf("the drop's dossier: %w", err)
	}
	return d, nil
}

// prompt is what the job adds to the trigger's message.
func (d *dropRun) prompt() string {
	return "\n\nWhat arrived:\n\n" + d.fileList(false) + "\n\nFile the drop report with add_to_dossier, dossier \"" + d.slug +
		"\" (" + d.label + "), giving the report as the answer. Cite documents as [doc N p. X]."
}

// dropFile adds an answer to the drop's dossier as the given agent. warn is set when the answer is stored but the
// dossier's files or library copy could not be rewritten (as add_to_dossier reports it).
func (s *Server) dropFile(ctx context.Context, d *dropRun, cid int64, agentName, model, answer, note string) (warn string, err error) {
	att := &dossierchat.Attachment{Question: "What arrived in " + d.label + "?", Answer: answer, Agent: agentName, Model: model}
	now := time.Now().UTC()
	att.AnsweredAt = &now
	if cid != 0 {
		c := cid
		att.ConversationID = &c
	}
	dossierchat.Finish(att)
	env := s.dcEnv()
	env.Workspace, env.By = s.chWorkspace(), agentName
	res, err := dossierchat.Add(ctx, env, dossierchat.Target{Slug: d.slug}, []*dossierchat.Attachment{att}, note, agentName, dcCheckOpts(s))
	if err != nil {
		return "", err
	}
	if res.Refresh != nil && !errors.Is(res.Refresh, dossierchat.ErrNoRefresh) {
		return "filed, but the dossier's files or library copy were not rewritten: " + dcErrText(res.Refresh), nil
	}
	return "", nil
}

// filed is how many attachments the conversation added to the drop's dossier since the run started.
func (s *Server) dropFiled(ctx context.Context, d *dropRun, cid int64) int {
	var n int
	s.Pool.QueryRow(ctx, `SELECT count(*) FROM dossier_attachments WHERE dossier_slug=$1 AND conversation_id=$2 AND added_at >= $3`,
		d.slug, cid, d.started.Add(-time.Second)).Scan(&n)
	return n
}

// dropNoModel is the run without a model: the file list into the dossier, the skip recorded on the trigger.
func (s *Server) dropNoModel(ctx context.Context, d *dropRun, tid int64, agentName string, ms ModelState) (map[string]any, error) {
	why := DropSkipped + " (" + ms.Label + ": " + ms.Problem + ")"
	warn, err := s.dropFile(ctx, d, 0, agentName, "", why+".\n\n"+d.fileList(true), "the file list only: no model was called")
	if err != nil {
		return nil, fmt.Errorf("%s, and the file list could not be filed: %w", DropSkipped, err)
	}
	errs := []string{}
	if warn != "" {
		errs = append(errs, warn)
	}
	s.Pool.Exec(ctx, "UPDATE agent_triggers SET last_error=$2 WHERE id=$1", tid, clipText(why, 500))
	docs := 0
	for _, c := range d.checks {
		docs += len(c.Docs)
	}
	return map[string]any{"summary": agentName + ": " + DropSkipped + "; the list of " + plural(docs, "document", "documents") +
		" is in the dossier “" + d.label + "”", "skipped": DropSkipped, "dossier": d.slug, "tool_calls": 0,
		"refused": []string{}, "errors": errs, "events": len(d.checks)}, nil
}

// dropCheckIDs reads check_ids from an agent.run job's arguments.
func dropCheckIDs(raw json.RawMessage) []int64 {
	var a struct {
		CheckIDs []int64 `json:"check_ids"`
	}
	json.Unmarshal(raw, &a)
	return a.CheckIDs
}
