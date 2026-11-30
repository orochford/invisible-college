package web

// Chat turns (web_chat.Turn, run_turn and the /chat/send, /live, /stop, /approve routes): one agent turn runs in
// the background with its events kept in memory, so a reloaded page re-attaches to a reply still being written,
// and the messages are saved as they stream (each assistant segment before a tool call, reasoning, tool results
// as role "tool" notes, the model per message). Stop cancels the turn's context: what was written so far is kept,
// then "_Stopped before the reply was finished._". Approvals wait for the page, denied after APPROVAL_TIMEOUT.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/internal/agent"
	"dixie/internal/rag"
)

// chatTurn is one running turn's events (web_chat.Turn).
type chatTurn struct {
	conv   int64
	mu     sync.Mutex
	events []grObj
	lines  []string
	done   bool
	wake   chan struct{}
	cancel context.CancelFunc
}

func newChatTurn(conv int64) *chatTurn { return &chatTurn{conv: conv, wake: make(chan struct{})} }

func (t *chatTurn) emit(ev grObj) {
	line := chDumps(ev) + "\n"
	t.mu.Lock()
	t.events = append(t.events, ev)
	t.lines = append(t.lines, line)
	close(t.wake)
	t.wake = make(chan struct{})
	t.mu.Unlock()
}

func (t *chatTurn) finish() {
	t.mu.Lock()
	t.done = true
	close(t.wake)
	t.wake = make(chan struct{})
	t.mu.Unlock()
}

func (t *chatTurn) isDone() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.done
}

// all returns the events so far.
func (t *chatTurn) all() []grObj {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]grObj(nil), t.events...)
}

// stream writes the events from start as NDJSON until the turn is done or the client goes away (the turn goes on).
func (t *chatTurn) stream(w http.ResponseWriter, r *http.Request, start int) {
	w.Header().Set("Content-Security-Policy", pyCSP)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	i := start
	for {
		t.mu.Lock()
		var batch []string
		if i < len(t.lines) {
			batch = append(batch, t.lines[i:]...)
		}
		done, wake := t.done, t.wake
		t.mu.Unlock()
		for _, l := range batch {
			if _, err := w.Write([]byte(l)); err != nil {
				return
			}
		}
		i += len(batch)
		if fl != nil && len(batch) > 0 {
			fl.Flush()
		}
		if done {
			t.mu.Lock()
			rest := i >= len(t.lines)
			t.mu.Unlock()
			if rest {
				return
			}
			continue
		}
		select {
		case <-wake:
		case <-r.Context().Done():
			return
		}
	}
}

func ev(t string, kv ...any) grObj {
	o := grObj{{"t", t}}
	for i := 0; i+1 < len(kv); i += 2 {
		o = append(o, grKV{kv[i].(string), kv[i+1]})
	}
	return o
}

// chDoc is the Ask panel's {id, page, scope}.
type chDoc struct {
	ID    int64
	Page  *int64
	Scope string
}

var errChatStopped = errors.New("stopped")

// chatRunTurn is web_chat.run_turn: one turn through the agent loop; events go to turn, messages to the database.
// With doc it is the reader's Ask panel (document context, document-first search, read-only). A side-question
// thread (parent_id set) sees its parent's recent messages, uses the parent's agent and model, and runs read-only.
// It returns errChatStopped when ctx was cancelled (Stop), after saving what was written.
func (s *Server) chatRunTurn(ctx context.Context, cid int64, text string, turn *chatTurn, approve agent.ApproveFunc,
	doc *chDoc, onCall func(*agent.ToolCall)) error {
	st := s.chat()
	db := context.WithoutCancel(ctx) // writes go through after a Stop
	fail := func(err error) error {
		turn.emit(ev("error", "v", chErrName(err)+": "+err.Error()))
		return nil
	}
	ov, err := agent.LoadOverrides(db, s.Pool)
	if err != nil {
		return fail(err)
	}
	crow, err := chConvRow(db, s.Pool, cid)
	if err != nil {
		return fail(err)
	}
	var parent *chConv
	if crow != nil && crow.ParentID != nil {
		if parent, err = chConvRow(db, s.Pool, *crow.ParentID); err != nil {
			return fail(err)
		}
	}
	base := crow
	if parent != nil {
		base = parent
	}
	cfg, err := s.chatConvSettings(db, base)
	if err != nil {
		return fail(err)
	}
	if cfg.agent == nil {
		turn.emit(ev("error", "v", "No agent is set up. Create one in the terminal's Agents tab."))
		return nil
	}
	stripped := chStrip(text)
	if strings.SplitN(stripped, " ", 2)[0] == "/model" {
		out, err := s.chModelCommand(db, cfg, chStrip(stripped[len("/model"):]))
		if err != nil {
			return fail(err)
		}
		turn.emit(ev("text", "v", out))
		return nil
	}
	reg, err := st.registry(ctx, s)
	if err != nil {
		return fail(err)
	}
	ag, dropped := reg.WebAgent(*cfg.agent)
	if parent != nil {
		ag, dropped = reg.ReaderAgent(ag, ov), nil
	}
	var dctx *chDocCtx
	scope := ""
	collections, documents := cfg.libraryScope, []int64(nil)
	if doc != nil {
		if dctx, err = chDocContext(db, s.Pool, doc.ID, doc.Page); err != nil {
			return fail(err)
		}
		if dctx == nil {
			turn.emit(ev("error", "v", fmt.Sprintf("No document %d.", doc.ID)))
			return nil
		}
		ag, dropped = reg.ReaderAgent(ag, ov), nil
		scope = doc.Scope
		switch {
		case scope == "collection" && dctx.CollectionID != nil && *dctx.CollectionID != 0:
			collections, documents = []int64{*dctx.CollectionID}, []int64{}
		case scope == "library":
			collections, documents = []int64{}, []int64{}
		default:
			scope = "doc"
			collections, documents = []int64{}, []int64{dctx.ID}
		}
	}
	msgs, err := chMessages(db, s.Pool, cid)
	if err != nil {
		return fail(err)
	}
	history := chHistoryFrom(msgs)
	if parent != nil {
		main, err := chMessages(db, s.Pool, parent.ID)
		if err != nil {
			return fail(err)
		}
		history = append(chHistoryFrom(chLast(main, chSideContext)), history...)
	}
	uid, _, err := chAddMessage(db, s.Pool, cid, "user", text, 0, "")
	if err != nil {
		return fail(err)
	}
	ref, err := agent.ResolveModel(db, s.Pool, ag, cfg.defaultModel)
	if st.checkModels() {
		// no key for the model's provider and no offline model: say so, with the page that fixes it, rather
		// than a provider's error
		ms := s.modelState(db, agent.ModelName(ag, cfg.defaultModel))
		if !ms.OK() && !s.fallbackState(db).OK() {
			msg := noModelText(s.Token(db), ms)
			id, at, _ := chAddMessage(db, s.Pool, cid, "assistant", msg, ag.ID, "")
			turn.emit(ev("meta", "agent", ag.Name, "agent_id", ag.ID, "model", ms.Label, "user_id", uid, "conversation_id", cid,
				"trimmed", chTrimmed(msgs), "note", ""))
			turn.emit(ev("text", "v", msg))
			turn.emit(ev("saved", "id", id, "at", chTime(at)))
			turn.emit(ev("final", "steps", 0, "budget_hit", false, "max_steps", cfg.maxSteps))
			return nil
		}
	}
	if err != nil {
		turn.emit(ev("error", "v", err.Error()))
		return nil
	}
	label := ref.Label()
	note := ""
	if len(dropped) > 0 {
		note = "MCP tools (" + strings.Join(dropped, ", ") + ") only work in the terminal."
	}
	turn.emit(ev("meta", "agent", ag.Name, "agent_id", ag.ID, "model", label, "user_id", uid, "conversation_id", cid,
		"trimmed", chTrimmed(msgs), "note", note))
	models := st.models(s)
	built := agent.BuildMessages(ctx, s.Pool, models, ag, text, agent.BuildOptions{History: history, UseRAG: true,
		Workspace: s.chWorkspace(), Scope: cfg.scope, Search: rag.Options{Collections: collections, Documents: documents}})
	if ctx.Err() != nil {
		return errChatStopped
	}
	turn.emit(ev("ctx", "n", built.NContext))
	messages := built.Messages
	if dctx != nil {
		messages[0].Content += "\n\n" + chDocNote(dctx, scope)
	}
	if parent != nil {
		messages[0].Content += "\n\n" + chSideNote
	}
	mentioned, err := chExpandMentions(db, s.Pool, text)
	if err != nil {
		return fail(err)
	}
	if mentioned != "" {
		messages[0].Content += "\n\n" + mentioned
	}
	deps := agent.Deps{LLM: st.llmClient(s), Registry: reg, DB: s.Pool, Models: models, Approve: approve,
		Fallback: st.options().Fallback}
	opts := agent.Options{Model: ref, MaxSteps: cfg.maxSteps, Kind: "chat", Scope: cfg.scope, Collections: collections,
		Documents: documents, DefaultModel: cfg.defaultModel, Overrides: ov, Conversation: cid}

	var buf, think strings.Builder
	pieces := 0
	labels := map[string]string{}
	var saveErr error
	add := func(role, content string) (int64, time.Time) {
		id, at, err := chAddMessage(db, s.Pool, cid, role, content, ag.ID, label)
		if err != nil && saveErr == nil {
			saveErr = err
		}
		return id, at
	}
	flushText := func() {
		if pieces > 0 {
			id, at := add("assistant", buf.String())
			buf.Reset()
			pieces = 0
			turn.emit(ev("saved", "id", id, "at", chTime(at)))
		}
	}
	flushThink := func() {
		if t := chStrip(think.String()); t != "" {
			add("reasoning", t)
		}
		think.Reset()
	}
	var runErr error
	for e, err := range agent.Run(ctx, deps, ag, messages, opts) {
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			runErr = err
			break
		}
		switch e := e.(type) {
		case agent.ReasoningDelta:
			think.WriteString(e.Text)
			turn.emit(ev("think", "v", e.Text))
		case agent.TextDelta:
			flushThink()
			buf.WriteString(e.Text)
			pieces++
			turn.emit(ev("text", "v", e.Text))
		case agent.ToolCall:
			flushThink()
			flushText()
			labels[e.ID] = e.Label
			if onCall != nil {
				c := e
				onCall(&c)
			}
			turn.emit(ev("call", "id", e.ID, "name", e.Name, "label", e.Label))
		case agent.ToolResult:
			out := chStrip(e.Output)
			first := ""
			if out != "" {
				if ls := pySplitlines(out); len(ls) > 0 {
					first = chSlice(ls[0], 0, 160)
				}
			}
			icon := "✗"
			if e.OK {
				icon = "⚙"
			}
			lbl, ok := labels[e.ID]
			if !ok {
				lbl = e.Name
			}
			// the terminal's format, so both show it the same
			add("tool", fmt.Sprintf("%s **%s** — %s\n\n```\n%s\n```", icon, lbl, first, chSlice(out, 0, 700)))
			turn.emit(ev("result", "id", e.ID, "ok", e.OK, "v", chSlice(out, 0, chResultChars),
				"more", max(0, chLen(out)-chResultChars)))
		case agent.Final:
			flushThink()
			flushText()
			turn.emit(ev("final", "steps", e.Steps, "budget_hit", e.BudgetHit, "max_steps", cfg.maxSteps))
		}
	}
	if ctx.Err() != nil { // Stop: keep what was written so far
		flushThink()
		flushText()
		return errChatStopped
	}
	if runErr != nil {
		flushThink()
		flushText()
		msg := chErrName(runErr) + ": " + runErr.Error()
		chAddMessage(db, s.Pool, cid, "system", "**Error:** `"+msg+"`", 0, "")
		turn.emit(ev("error", "v", msg))
	}
	if saveErr != nil {
		turn.emit(ev("error", "v", "saving the conversation failed: "+saveErr.Error()))
	}
	return nil
}

// ---- routes

func (s *Server) chatSend(w http.ResponseWriter, r *http.Request) {
	data := s.chBody(r)
	if data == nil {
		chBad(w, r, chNeedsOrigin, 403)
		return
	}
	ctx := r.Context()
	text := ""
	if chTruthy(data["text"]) {
		text = chStrip(chPyStr(data["text"]))
	}
	st := s.chat()
	var cid int64
	side := false
	if v, ok := data["side_of"]; ok && v != nil { // a side question: into the conversation's side thread
		side = true
		pid, ok := chPyInt(v)
		if !ok {
			chBad(w, r, "bad side_of", 400)
			return
		}
		parent, err := chConvRow(ctx, s.Pool, pid)
		if err != nil {
			chFail(w, err)
			return
		}
		if parent == nil || parent.ParentID != nil {
			chBad(w, r, "no such conversation", 404)
			return
		}
		if d, ok := data["doc"]; ok && d != nil {
			chBad(w, r, "side questions don't take doc", 400)
			return
		}
		if text == "" {
			chBad(w, r, "empty message", 400)
			return
		}
		var sid *int64
		s.Pool.QueryRow(ctx, "SELECT id FROM conversations WHERE parent_id=$1 ORDER BY id DESC LIMIT 1", parent.ID).Scan(&sid)
		if sid == nil {
			var n int64
			if err := s.Pool.QueryRow(ctx, "INSERT INTO conversations(title, parent_id, updated_at) VALUES($1, $2, now()) RETURNING id",
				chSlice("Side question · "+parent.Title, 0, 120), parent.ID).Scan(&n); err != nil {
				chFail(w, err)
				return
			}
			sid = &n
		}
		cid = *sid
	} else {
		n, ok := chPyInt(data["conversation_id"])
		if !ok {
			chBad(w, r, "conversation_id needed", 400)
			return
		}
		cid = n
		if text == "" {
			chBad(w, r, "empty message", 400)
			return
		}
		row, err := chConvRow(ctx, s.Pool, cid)
		if err != nil {
			chFail(w, err)
			return
		}
		if row == nil {
			chBad(w, r, "no such conversation", 404)
			return
		}
	}
	var doc *chDoc
	if d, ok := data["doc"]; ok && d != nil {
		m, isMap := d.(map[string]any)
		id, okID := chPyInt(m["id"])
		if !isMap || !okID {
			chBad(w, r, "doc must be {id, page}", 400)
			return
		}
		doc = &chDoc{ID: id, Scope: "doc"}
		if p := m["page"]; p != nil {
			n, ok := chPyInt(p)
			if !ok {
				chBad(w, r, "doc must be {id, page}", 400)
				return
			}
			doc.Page = &n
		}
		if sc, _ := m["scope"].(string); sc == "doc" || sc == "collection" || sc == "library" {
			doc.Scope = sc
		}
	}
	st.mu.Lock()
	old := st.turns[cid]
	st.mu.Unlock()
	if old != nil && !old.isDone() {
		chBad(w, r, "a reply is still being written in this conversation", 409)
		return
	}
	if v, ok := data["from"]; ok && v != nil { // retry / edit: replace that prompt and everything after it
		fromID, ok := chPyInt(v)
		if !ok {
			chBad(w, r, "bad from", 400)
			return
		}
		var role string
		s.Pool.QueryRow(ctx, "SELECT role FROM messages WHERE id=$1 AND conversation_id=$2", fromID, cid).Scan(&role)
		if role != "user" {
			chBad(w, r, "from must be one of this conversation's prompts", 404)
			return
		}
		if _, err := s.Pool.Exec(ctx, "DELETE FROM messages WHERE conversation_id=$1 AND id >= $2", cid, fromID); err != nil {
			chFail(w, err)
			return
		}
	}
	if _, err := s.Pool.Exec(ctx, "UPDATE conversations SET updated_at=now() WHERE id=$1", cid); err != nil {
		chFail(w, err)
		return
	}
	turn := newChatTurn(cid)
	tctx, cancel := context.WithCancel(context.WithoutCancel(ctx)) // keeps going if the page is closed
	turn.cancel = cancel
	st.mu.Lock()
	if old := st.turns[cid]; old != nil && !old.isDone() { // lost a race with another send
		st.mu.Unlock()
		cancel()
		chBad(w, r, "a reply is still being written in this conversation", 409)
		return
	}
	st.turns[cid] = turn
	st.mu.Unlock()

	var curMu sync.Mutex
	var cur *agent.ToolCall
	onCall := func(c *agent.ToolCall) {
		curMu.Lock()
		cur = c
		curMu.Unlock()
	}
	approve := func(actx context.Context, _ agent.Agent, tool string, args map[string]any) bool {
		if doc != nil || side { // the Ask panel and side questions only have read-only tools
			return false
		}
		curMu.Lock()
		c := cur
		curMu.Unlock()
		reg, _ := st.registry(actx, s)
		label, shown := chApprovalShow(reg, tool, args, c)
		aid := chToken()
		a := &chatApproval{ch: make(chan bool, 1), conv: cid}
		st.mu.Lock()
		st.approvals[aid] = a
		st.mu.Unlock()
		defer func() {
			st.mu.Lock()
			delete(st.approvals, aid)
			st.mu.Unlock()
		}()
		turn.emit(ev("approve", "id", aid, "tool", tool, "label", label, "args", chSlice(shown, 0, 3000),
			"timeout", int64(chApprovalTimeout/time.Second)))
		ok := false
		timer := time.NewTimer(chApprovalTimeout)
		defer timer.Stop()
		select {
		case ok = <-a.ch:
		case <-timer.C:
		case <-actx.Done(): // a pending approval is dropped with the turn
			return false
		}
		turn.emit(ev("approved", "id", aid, "ok", ok))
		return ok
	}
	go func() {
		defer turn.finish()
		defer cancel()
		err := s.chatRunTurn(tctx, cid, text, turn, approve, doc, onCall)
		if errors.Is(err, errChatStopped) {
			chAddMessage(context.Background(), s.Pool, cid, "system", "_Stopped before the reply was finished._", 0, "")
			turn.emit(ev("stopped"))
		}
	}()
	turn.stream(w, r, 0)
}

// chApprovalShow is what the approval card shows: the tool's describe_call label and the arguments as
// json.dumps(args, indent=1) in the model's key order. call_api shows the request it would make.
func chApprovalShow(reg *agent.Registry, tool string, args map[string]any, cur *agent.ToolCall) (string, string) {
	var ordered agent.OrderedArgs
	if cur != nil {
		ordered, _ = agent.PreviewArgs(cur.Raw)
	}
	if strings.HasPrefix(tool, "call_api:") {
		get := func(k string) string {
			if ordered != nil {
				if v, ok := ordered.Get(k); ok {
					return chCompact(v)
				}
			}
			return "null"
		}
		js := "{" + `"method":` + grDumps(args["method"]) + `,"url":` + grDumps(args["url"]) + `,"query":` + get("query") +
			`,"json_body":` + get("json_body") + "}"
		ordered, _ = agent.PreviewArgs(js)
	} else if ordered == nil {
		ordered, _ = agent.PreviewArgs(grDumps(args)) // keys sorted: no call to take the order from
	}
	label := tool
	if reg != nil {
		if t, ok := reg.Get(strings.SplitN(tool, ":", 2)[0]); ok {
			label = t.DescribeCall(ordered)
		}
	}
	return label, chIndent1(ordered)
}

func (s *Server) chatLive(w http.ResponseWriter, r *http.Request, seg string) {
	cid, ok := chPathID(seg)
	start, err := strconv.Atoi(chStrip(pyLastQ(r, "from", "0")))
	if !ok || err != nil {
		chBad(w, r, "bad id", 400)
		return
	}
	st := s.chat()
	st.mu.Lock()
	turn := st.turns[cid]
	st.mu.Unlock()
	if turn == nil || turn.isDone() {
		chBad(w, r, "nothing running", 404)
		return
	}
	turn.stream(w, r, max(0, start))
}

func (s *Server) chatStop(w http.ResponseWriter, r *http.Request) {
	data := s.chBody(r)
	if data == nil {
		chBad(w, r, chNeedsOrigin, 403)
		return
	}
	cid, ok := chPyInt(data["conversation_id"])
	if !ok {
		chBad(w, r, "conversation_id needed", 400)
		return
	}
	st := s.chat()
	st.mu.Lock()
	turn := st.turns[cid]
	st.mu.Unlock()
	if turn == nil || turn.isDone() || turn.cancel == nil {
		chBad(w, r, "nothing running", 404)
		return
	}
	turn.cancel()
	chOK(w, r, grObj{{"ok", true}})
}

func (s *Server) chatApprove(w http.ResponseWriter, r *http.Request) {
	data := s.chBody(r)
	if data == nil {
		chBad(w, r, chNeedsOrigin, 403)
		return
	}
	id := ""
	if chTruthy(data["id"]) {
		id = chPyStr(data["id"])
	}
	st := s.chat()
	st.mu.Lock()
	a := st.approvals[id]
	st.mu.Unlock()
	if a == nil {
		chBad(w, r, "no such request (already answered or timed out)", 404)
		return
	}
	allow, _ := data["allow"].(bool)
	select {
	case a.ch <- allow:
	default: // already answered
	}
	chOK(w, r, grObj{{"ok", true}})
}
