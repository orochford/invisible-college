package web

// Job agent.run (was dixie/jobs_runner.run_agent_run): an agent trigger (triggers.go) queues it, and one chat turn
// by the trigger's agent runs headless into the trigger's conversation (or a new one), with no one there to
// approve tools: tools that need approval are refused unless the trigger allows them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/agent"
)

// DefaultTriggerMessage is jobs_runner.DEFAULT_TRIGGER_MESSAGE.
const DefaultTriggerMessage = "The trigger \"{trigger}\" fired: {reason}.\n\n{events}\n\n" +
	"Look into these, using the library and your tools, and report briefly what matters and " +
	"what (if anything) should be done next."

// chatTriggerRun is the turn runner the job uses (tests replace it, as the Python test replaced run_turn).
var chatTriggerRun = func(s *Server, ctx context.Context, cid int64, text string, turn *chatTurn, approve agent.ApproveFunc) error {
	return s.chatRunTurn(ctx, cid, text, turn, approve, nil, nil)
}

// AgentRunJob runs one agent.run job: {trigger_id, agent_id, events: [...], reason}.
func (s *Server) AgentRunJob(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TriggerID json.Number `json:"trigger_id"`
		Events    []any       `json:"events"`
		Reason    any         `json:"reason"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&args); err != nil && len(raw) > 0 {
		return nil, fmt.Errorf("agent.run: bad arguments: %w", err)
	}
	tid, _ := chPyInt(args.TriggerID)
	if args.TriggerID == "" {
		tid = 0
	}
	var (
		name, mode, message, agentName string
		event, agentModel              string
		agentID                        int64
		convID                         *int64
		allow                          bool
	)
	err := s.Pool.QueryRow(ctx, `SELECT t.name, t.conversation_mode, t.message, t.agent_id, t.conversation_id,
		t.allow_approval_tools, a.name AS agent_name, coalesce(t.event, ''), coalesce(a.model, '')
		FROM agent_triggers t JOIN agents a ON a.id = t.agent_id WHERE t.id=$1`, tid).
		Scan(&name, &mode, &message, &agentID, &convID, &allow, &agentName, &event, &agentModel)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("trigger %d no longer exists", tid)
	}
	if err != nil {
		return nil, err
	}
	// new files from a watched page (dropdesk.go): the dossier and the file list first; no model, no turn
	var drop *dropRun
	if event == "drop" {
		if drop, err = s.dropPrepare(ctx, dropCheckIDs(raw)); err != nil {
			return nil, err
		}
		if drop != nil && s.chat().checkModels() {
			ms := s.modelState(ctx, agent.ModelName(agent.Agent{Model: agentModel}, s.defaultModelName(ctx)))
			if !ms.OK() && !s.fallbackState(ctx).OK() {
				return s.dropNoModel(ctx, drop, tid, agentName, ms)
			}
		}
	}
	var cid int64
	have := false
	if mode == "thread" && convID != nil {
		var one int
		if s.Pool.QueryRow(ctx, "SELECT 1 FROM conversations WHERE id=$1", *convID).Scan(&one) == nil {
			cid, have = *convID, true
		}
	}
	if !have {
		stamp := ""
		if mode != "thread" {
			stamp = " · " + time.Now().UTC().Format("2 Jan 15:04")
		}
		if err := s.Pool.QueryRow(ctx, "INSERT INTO conversations(title, agent_id, updated_at) VALUES($1, $2, now()) RETURNING id",
			"⚡ "+name+stamp, agentID).Scan(&cid); err != nil {
			return nil, err
		}
		if mode == "thread" {
			if _, err := s.Pool.Exec(ctx, "UPDATE agent_triggers SET conversation_id=$2 WHERE id=$1", tid, cid); err != nil {
				return nil, err
			}
		}
	} else if _, err := s.Pool.Exec(ctx, "UPDATE conversations SET agent_id=$2, updated_at=now() WHERE id=$1", cid, agentID); err != nil {
		return nil, err
	}
	events := make([]string, len(args.Events))
	for i, e := range args.Events {
		events[i] = chPyStr(e)
	}
	var items []string
	for _, e := range events[:min(len(events), 50)] {
		items = append(items, "- "+e)
	}
	listing := strings.Join(items, "\n")
	if listing == "" {
		listing = "- (no items: a scheduled run)"
	}
	template := chStrip(message)
	if template == "" {
		template = DefaultTriggerMessage
	}
	reason := ""
	if args.Reason != nil {
		reason = chPyStr(args.Reason)
	}
	text := strings.ReplaceAll(template, "{events}", listing)
	text = strings.ReplaceAll(text, "{count}", strconv.Itoa(len(events)))
	text = strings.ReplaceAll(text, "{trigger}", name)
	text = strings.ReplaceAll(text, "{reason}", reason)
	if !strings.Contains(template, "{events}") && len(events) > 0 && chStrip(message) != "" {
		text += "\n\nNew items:\n" + listing
	}
	if drop != nil {
		text += drop.prompt()
	}
	text = "[Automatic run · trigger “" + name + "”]\n\n" + text

	refusedSet := map[string]bool{}
	approve := func(_ context.Context, _ agent.Agent, tool string, _ map[string]any) bool {
		if drop != nil && tool == "add_to_dossier" { // filing the drop report is the run's job
			return true
		}
		if !allow {
			refusedSet[tool] = true
		}
		return allow
	}
	turn := newChatTurn(cid)
	runErr := chatTriggerRun(s, ctx, cid, text, turn, approve)
	turn.finish()
	if runErr != nil {
		return nil, runErr
	}
	var final strings.Builder
	var errs []string
	calls := 0
	for _, e := range turn.all() {
		switch e.get("t") {
		case "text":
			if v, ok := e.get("v").(string); ok {
				final.WriteString(v)
			}
		case "error":
			errs = append(errs, fmt.Sprint(e.get("v")))
		case "call":
			calls++
		}
	}
	if len(errs) > 0 && chStrip(final.String()) == "" {
		return nil, errors.New(chSlice(strings.Join(errs, "; "), 0, 1000))
	}
	summary := chSlice(chFlat(final.String()), 0, 240)
	if summary == "" {
		summary = "(no text answer)"
	}
	refused := make([]string, 0, len(refusedSet))
	for t := range refusedSet {
		refused = append(refused, t)
	}
	sort.Strings(refused)
	if len(refused) > 0 {
		summary += " — refused (needs approval): " + strings.Join(refused, ", ")
	}
	if errs == nil {
		errs = []string{}
	}
	out := map[string]any{"summary": agentName + ": " + summary, "conversation_id": cid, "tool_calls": calls,
		"refused": refused, "errors": errs, "events": len(events)}
	if drop != nil { // the report is in the dossier, whether the agent filed it or not
		out["dossier"] = drop.slug
		if s.dropFiled(ctx, drop, cid) == 0 {
			answer, note := chStrip(final.String()), "filed by the trigger: the agent did not file its report itself"
			if answer == "" {
				answer, note = "The drop desk wrote no report.\n\n"+drop.fileList(true), "the file list only: the agent wrote no report"
			}
			if warn, err := s.dropFile(ctx, drop, cid, agentName, "", answer, note); err != nil {
				out["errors"] = append(errs, "filing the drop report: "+err.Error())
				out["summary"] = agentName + ": " + summary + " — the drop report could not be filed: " + err.Error()
			} else if warn != "" {
				out["errors"] = append(errs, warn)
			}
		}
	}
	return out, nil
}
