package web

// The chat (/chat), ported from dixie/web_chat.py: the page, its JSON routes, and the turns themselves
// (chat_turn.go), which run the Go agent loop (internal/agent) with tools still bridged to the Python worker.
//
//	GET  /chat                 the page (webassets/chat.html, the same bytes Python serves)
//	GET  /chat/list?q=&agent=  conversations, pinned first, then newest; q searches titles and messages
//	GET  /chat/c/<id>          one conversation; /chat/c/<id>/side its side thread; /chat/c/<id>/live?from=N
//	                           re-attaches to a running turn
//	POST /chat/new, /chat/update, /chat/delete, /chat/feedback, /chat/send, /chat/stop, /chat/approve
//	GET  /chat/mentions?q=, /chat/sources?refs=, /chat/todos
//	GET  /doc/<id>/chat        the reader's Ask panel; POST /doc/<id>/note keeps an answer as a page note
//
// Turns live in this process (as they lived in the Python web process): a reloaded page re-attaches to a running
// reply, and Stop cancels it. Every route needs the token; POSTs must be JSON from this site's own pages.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/agent"
	"dixie/internal/llm"
	"dixie/internal/profile"
	"dixie/internal/rag"
	"dixie/webassets"
)

const (
	chHistory      = 30   // user/assistant messages sent back to the model (web_chat.HISTORY)
	chResultChars  = 4000 // tool output shown in the page
	chConvCols     = "id, title, document_id, agent_id, model, pinned, parent_id, created_at, updated_at"
	chApprovalSecs = 600
)

// chApprovalTimeout: unanswered approval requests are denied after this (APPROVAL_TIMEOUT); tests shorten it.
var chApprovalTimeout = chApprovalSecs * time.Second

// ChatOptions are what the chat needs besides the database. Zero values pick the defaults.
type ChatOptions struct {
	DefaultModel string          // the profile's [models] default ("" = DIXIE_DEFAULT_MODEL)
	LLM          *llm.Client     // nil = a client recording usage in llm_usage
	Models       rag.Models      // embeddings and rerank; nil = the worker at Server.Worker
	Registry     *agent.Registry // tools; nil = the catalog of the worker's tool bridge (Worker)
	Fallback     *agent.Fallback // nil = agent.EnvFallback()
}

type chatApproval struct {
	ch   chan bool
	conv int64
}

type chatState struct {
	mu        sync.Mutex
	opts      ChatOptions
	fakeLLM   bool // SetChat was given an LLM client (tests): its models need no keys
	turns     map[int64]*chatTurn
	approvals map[string]*chatApproval
	reg       *agent.Registry
	regAt     time.Time
}

var chatStates sync.Map // *Server -> *chatState

func (s *Server) chat() *chatState {
	if v, ok := chatStates.Load(s); ok {
		return v.(*chatState)
	}
	v, _ := chatStates.LoadOrStore(s, &chatState{turns: map[int64]*chatTurn{}, approvals: map[string]*chatApproval{}})
	return v.(*chatState)
}

// SetChat configures the chat (the profile's default model; tests pass fakes).
func (s *Server) SetChat(o ChatOptions) {
	st := s.chat()
	st.mu.Lock()
	st.opts = o
	st.fakeLLM = o.LLM != nil
	st.reg = nil
	st.mu.Unlock()
}

// checkModels: check before a turn that its model can run (not with a client the tests gave).
func (st *chatState) checkModels() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return !st.fakeLLM
}

func (st *chatState) options() ChatOptions {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.opts
}

func (st *chatState) llmClient(s *Server) *llm.Client {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.opts.LLM == nil {
		st.opts.LLM = llm.New(llm.PGRecorder{DB: s.Pool})
	}
	return st.opts.LLM
}

func (st *chatState) models(s *Server) rag.Models {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.opts.Models == nil {
		w := rag.EnvWorker()
		if s.Worker != "" {
			w.URL = strings.TrimRight(s.Worker, "/")
		}
		w.Recorder = llm.PGRecorder{DB: s.Pool}
		st.opts.Models = w
	}
	return st.opts.Models
}

// registry is the tool catalog, built in Go (agent.GoCatalog: the Go tools, the presets, this area's overrides
// and feature modules), rebuilt at most once a minute. The worker's tool bridge is no longer used.
func (st *chatState) registry(ctx context.Context, s *Server) (*agent.Registry, error) {
	st.mu.Lock()
	if st.opts.Registry != nil {
		defer st.mu.Unlock()
		return st.opts.Registry, nil
	}
	reg, at := st.reg, st.regAt
	st.mu.Unlock()
	if reg != nil && time.Since(at) < time.Minute {
		return reg, nil
	}
	ov, err := agent.LoadOverrides(ctx, s.Pool)
	if err != nil {
		if reg != nil { // keep the last catalog while the database is unreachable
			return reg, nil
		}
		return nil, err
	}
	fresh := agent.GoCatalog(ctx, s.nativeEnv(st), ov,
		func(name string) bool { return s.Profile.Features.Has(profile.ToolModule(name)) },
		func(preset string) bool { return s.Profile.Features.Has(profile.PresetModule(preset)) })
	st.mu.Lock()
	st.reg, st.regAt = fresh, time.Now()
	st.mu.Unlock()
	return fresh, nil
}

// forgetRegistry makes the next turn rebuild the catalog (after the operator changed a tool's switches).
func (st *chatState) forgetRegistry() {
	st.mu.Lock()
	st.reg = nil
	st.mu.Unlock()
}

func (st *chatState) running(cid int64) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	t := st.turns[cid]
	return t != nil && !t.isDone()
}

func (st *chatState) runningIDs() map[int64]bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[int64]bool{}
	for id, t := range st.turns {
		if !t.isDone() {
			out[id] = true
		}
	}
	return out
}

func (s *Server) registerChat() {
	s.chat()
	s.Handle("/chat", http.HandlerFunc(s.chatRoute))
	s.Handle("/chat/", http.HandlerFunc(s.chatRoute))
	// /doc/<id>/chat and /doc/<id>/note, in front of the reader's /doc/ routes.
	s.mu.RLock()
	reader := s.handlers["/doc/"]
	s.mu.RUnlock()
	s.Handle("/doc/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/doc/"), "/")
		if len(parts) == 2 {
			if id, ok := pyPathInt(parts[0]); ok {
				switch {
				case parts[1] == "chat" && newsIsGet(r):
					s.chatDocChat(w, r, id)
					return
				case parts[1] == "note" && r.Method == http.MethodPost:
					s.chatSaveNote(w, r, id)
					return
				}
			}
		}
		if reader != nil {
			reader.ServeHTTP(w, r)
			return
		}
		s.notServed(w, r)
	}))
}

// chatRoute dispatches /chat and /chat/...; any other method or path is 404/405 (notServed).
func (s *Server) chatRoute(w http.ResponseWriter, r *http.Request) {
	get, post := newsIsGet(r), r.Method == http.MethodPost
	p := r.URL.Path
	switch {
	case p == "/chat" && get:
		s.chatPage(w, r)
		return
	case p == "/chat/list" && get:
		s.chatList(w, r)
		return
	case p == "/chat/mentions" && get:
		s.chatMentions(w, r)
		return
	case p == "/chat/sources" && get:
		s.chatSources(w, r)
		return
	case p == "/chat/todos" && get:
		s.chatTodos(w, r)
		return
	case p == "/chat/new" && post:
		s.chatNew(w, r)
		return
	case p == "/chat/update" && post:
		s.chatUpdate(w, r)
		return
	case p == "/chat/delete" && post:
		s.chatDelete(w, r)
		return
	case p == "/chat/feedback" && post:
		s.chatFeedback(w, r)
		return
	case p == "/chat/send" && post:
		s.chatSend(w, r)
		return
	case p == "/chat/stop" && post:
		s.chatStop(w, r)
		return
	case p == "/chat/approve" && post:
		s.chatApprove(w, r)
		return
	case strings.HasPrefix(p, "/chat/c/") && get:
		parts := strings.Split(strings.TrimPrefix(p, "/chat/c/"), "/")
		switch {
		case len(parts) == 1 && parts[0] != "":
			s.chatGet(w, r, parts[0])
			return
		case len(parts) == 2 && parts[0] != "" && parts[1] == "side":
			s.chatSide(w, r, parts[0])
			return
		case len(parts) == 2 && parts[0] != "" && parts[1] == "live":
			s.chatLive(w, r, parts[0])
			return
		}
	}
	s.notServed(w, r)
}

// ---- helpers

func chBad(w http.ResponseWriter, r *http.Request, msg string, code int) {
	nwWriteJSON(w, r, code, grObj{{"error", msg}})
}

func chOK(w http.ResponseWriter, r *http.Request, v any) { nwWriteJSON(w, r, http.StatusOK, v) }

func chFail(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	io.WriteString(w, "Internal Server Error: "+err.Error())
}

const chNeedsOrigin = "needs the token, JSON and this page's origin"

// chBody is web_chat's body(): the token, this page's origin (Origin or Referer host = Host), a JSON content type,
// and a JSON object. nil when any is missing.
func (s *Server) chBody(r *http.Request) map[string]any {
	if !s.Authorized(r) {
		return nil
	}
	if !nwSameOrigin(r) {
		return nil
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil
	}
	m, _ := v.(map[string]any)
	return m
}

func chTime(t time.Time) string { return pyDatetime(t, true, pyStrTime) }

func chTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return chTime(*t)
}

func chPtr[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func chSetting(ctx context.Context, q agent.Querier, key string) (string, bool) {
	var v *string
	if err := q.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", key).Scan(&v); err != nil || v == nil {
		return "", false
	}
	return *v, true
}

// ---- settings: the agent, model and scopes a turn runs with

type chatCfg struct {
	agent         *agent.Agent // nil = no agent set up
	defaultAgent  *agent.Agent
	defaultModel  string
	scope         string
	libraryScope  []int64
	maxSteps      int
	modelOverride string
}

type chAgentRow struct {
	ID     int64
	Name   string
	Model  *string
	Prompt string
}

func chListAgents(ctx context.Context, q agent.Querier) ([]chAgentRow, error) {
	rows, err := q.Query(ctx, "SELECT id, name, model, system_prompt FROM agents WHERE NOT archived ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chAgentRow
	for rows.Next() {
		var a chAgentRow
		if err := rows.Scan(&a.ID, &a.Name, &a.Model, &a.Prompt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// chatSettings is web_chat.chat_settings: the terminal's current agent, default model, scopes and step allowance.
func (s *Server) chatSettings(ctx context.Context) (*chatCfg, error) {
	name, ok := chSetting(ctx, s.Pool, s.settingKey("current_agent"))
	if !ok {
		name = s.Profile.DefaultAgent
	}
	agents, err := chListAgents(ctx, s.Pool)
	if err != nil {
		return nil, err
	}
	agents = s.chShownAgents(agents)
	cfg := &chatCfg{}
	var pick *chAgentRow
	for i := range agents {
		if agents[i].Name == name && (ok || s.Profile.DefaultAgent != "") {
			pick = &agents[i]
			break
		}
	}
	if pick == nil && len(agents) > 0 {
		pick = &agents[0]
	}
	if pick != nil {
		a, err := agent.GetAgent(ctx, s.Pool, pick.ID)
		if err != nil {
			return nil, err
		}
		cfg.agent = &a
	}
	base := s.chat().options().DefaultModel
	if base == "" {
		base = agent.DefaultModel()
	}
	cfg.libraryScope = []int64{}
	if v, ok := chSetting(ctx, s.Pool, "library_scope"); ok && v != "" {
		var raw []any
		dec := json.NewDecoder(strings.NewReader(v))
		dec.UseNumber()
		if dec.Decode(&raw) == nil {
			var ids []int64
			good := true
			for _, x := range raw {
				n, ok := chPyInt(x)
				if !ok {
					good = false
					break
				}
				ids = append(ids, n)
			}
			if good && ids != nil {
				cfg.libraryScope = ids
			}
		}
	}
	cfg.maxSteps = agent.MaxSteps()
	if v, ok := chSetting(ctx, s.Pool, "max_tool_steps"); ok && v != "" {
		if n, err := strconv.Atoi(chStrip(v)); err == nil {
			cfg.maxSteps = n
		}
	}
	cfg.defaultModel = base
	if v, ok := chSetting(ctx, s.Pool, "default_model"); ok && v != "" {
		cfg.defaultModel = v
	}
	cfg.scope, _ = chSetting(ctx, s.Pool, "scope")
	return cfg, nil
}

type chConv struct {
	ID         int64
	Title      string
	DocumentID *int64
	AgentID    *int64
	Model      *string
	Pinned     bool
	ParentID   *int64
	CreatedAt  time.Time
	UpdatedAt  *time.Time
}

func (c *chConv) obj() grObj {
	return grObj{{"id", c.ID}, {"title", c.Title}, {"document_id", chPtr(c.DocumentID)}, {"agent_id", chPtr(c.AgentID)},
		{"model", chPtr(c.Model)}, {"pinned", c.Pinned}, {"parent_id", chPtr(c.ParentID)},
		{"created_at", chTime(c.CreatedAt)}, {"updated_at", chTimePtr(c.UpdatedAt)}}
}

func chScanConv(row pgx.Row) (*chConv, error) {
	c := &chConv{}
	err := row.Scan(&c.ID, &c.Title, &c.DocumentID, &c.AgentID, &c.Model, &c.Pinned, &c.ParentID, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func chConvRow(ctx context.Context, q agent.Querier, id int64) (*chConv, error) {
	return chScanConv(q.QueryRow(ctx, "SELECT "+chConvCols+" FROM conversations WHERE id=$1", id))
}

// chatConvSettings is web_chat.conv_settings: chatSettings with the conversation's own agent and model.
func (s *Server) chatConvSettings(ctx context.Context, conv *chConv) (*chatCfg, error) {
	cfg, err := s.chatSettings(ctx)
	if err != nil {
		return nil, err
	}
	cfg.defaultAgent = cfg.agent
	if conv != nil && conv.AgentID != nil && *conv.AgentID != 0 {
		a, err := agent.GetAgent(ctx, s.Pool, *conv.AgentID)
		if err == nil {
			cfg.agent = &a
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	if conv != nil && conv.Model != nil && *conv.Model != "" && cfg.agent != nil {
		cfg.modelOverride = *conv.Model
		a := *cfg.agent
		a.Model = *conv.Model
		cfg.agent = &a
	}
	return cfg, nil
}

type chMsg struct {
	ID        int64
	Role      string
	Content   string
	AgentID   *int64
	Model     *string
	CreatedAt time.Time
}

func chMessages(ctx context.Context, q agent.Querier, cid int64) ([]chMsg, error) {
	rows, err := q.Query(ctx, "SELECT id, role, content, agent_id, model, created_at FROM messages WHERE conversation_id=$1 ORDER BY id", cid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chMsg
	for rows.Next() {
		var m chMsg
		if err := rows.Scan(&m.ID, &m.Role, &m.Content, &m.AgentID, &m.Model, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func chLast[T any](xs []T, n int) []T {
	if len(xs) > n {
		return xs[len(xs)-n:]
	}
	return xs
}

// chHistory is web_chat.history_from: the last HISTORY messages' user/assistant turns, consecutive assistant
// segments merged.
func chHistoryFrom(msgs []chMsg) []llm.Message {
	var out []llm.Message
	for _, m := range chLast(msgs, chHistory) {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Role == "assistant" && m.Role == "assistant" {
			out[n-1].Content += "\n\n" + m.Content
		} else {
			out = append(out, llm.Message{Role: m.Role, Content: m.Content})
		}
	}
	return out
}

// chTrimmed is web_chat.trimmed_count: earlier user/assistant messages the model no longer sees.
func chTrimmed(msgs []chMsg) int {
	if len(msgs) <= chHistory {
		return 0
	}
	n := 0
	for _, m := range msgs[:len(msgs)-chHistory] {
		if m.Role == "user" || m.Role == "assistant" {
			n++
		}
	}
	return n
}

func chAddMessage(ctx context.Context, q agent.Querier, cid int64, role, content string, agentID int64, model string) (int64, time.Time, error) {
	var aid, mdl any
	if agentID != 0 {
		aid = agentID
	}
	if model != "" {
		mdl = model
	}
	var id int64
	var at time.Time
	err := q.QueryRow(ctx, "INSERT INTO messages(conversation_id,role,content,agent_id,model) VALUES($1,$2,$3,$4,$5) RETURNING id, created_at",
		cid, role, content, aid, mdl).Scan(&id, &at)
	return id, at, err
}

// ---- the page

var chSlugRe = regexp.MustCompile(`[^a-z0-9]+`)

// chatOptions is web_chat's options(): agents and models the page offers.
func (s *Server) chatOptions(ctx context.Context) (grObj, error) {
	cfg, err := s.chatSettings(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := chListAgents(ctx, s.Pool)
	if err != nil {
		return nil, err
	}
	rows = s.chShownAgents(rows)
	agents := []any{}
	for _, a := range rows {
		agents = append(agents, grObj{{"id", a.ID}, {"name", a.Name},
			{"slug", strings.Trim(chSlugRe.ReplaceAllString(strings.ToLower(a.Name), "-"), "-")},
			{"model", chPtr(a.Model)}, {"desc", chAgentBlurb(a.Prompt, 140)}})
	}
	als, err := chAliases(ctx, s.Pool)
	if err != nil {
		return nil, err
	}
	models := []any{}
	for _, a := range als {
		models = append(models, grObj{{"alias", a.Alias}, {"desc", a.Desc}, {"ok", a.OK}})
	}
	var aid any
	aname := "agent"
	if cfg.agent != nil {
		aid, aname = cfg.agent.ID, cfg.agent.Name
	}
	return grObj{{"agents", agents}, {"models", models}, {"agent_id", aid}, {"agent", aname}, {"default_model", cfg.defaultModel}}, nil
}

func (s *Server) chatPage(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("t")
	bar := webassets.Get("topbar.html") + s.Nav(tok, "Chat", "chat", `<button id="toggle" class="tb" type="button" aria-controls="side" aria-expanded="true" title="Show or hide the list of conversations" aria-label="Show or hide the list of conversations">`+
		`☰<span class="tbl"> Conversations</span></button>`)
	site := s.Title
	if site == "" {
		site = "Dixie"
	}
	opts, err := s.chatOptions(r.Context())
	if err != nil {
		chFail(w, err)
		return
	}
	home := s.Profile.Conversation
	if home == "" {
		home = "console"
	}
	cfg := append(grObj{{"token", tok}, {"home", home}, {"initial", strings.ToUpper(chSlice(site, 0, 1))}}, opts...)
	html := strings.NewReplacer("__STYLE__", webassets.Get("style.css"), "__TOPBAR__", bar).Replace(webassets.Get("chat.html"))
	// in web_chat's order: each replace sees what the earlier ones put in
	html = strings.ReplaceAll(html, "__TITLE__", H(s.Title))
	html = strings.ReplaceAll(html, "__T__", H(tok))
	html = strings.ReplaceAll(html, "__CFG__", strings.ReplaceAll(chDumps(cfg), "<", `<`))
	nwHTML(w, pyCSP, html+webassets.Get("dossierpick.html"))
}

// ---- GET JSON

func (s *Server) chatList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := chSlice(chStrip(pyLastQ(r, "q", "")), 0, 200)
	var agentID any
	if v := pyLastQ(r, "agent", ""); v != "" {
		n, err := strconv.ParseInt(chStrip(v), 10, 32)
		if err != nil {
			chBad(w, r, "bad agent", 400)
			return
		}
		agentID = n
	}
	cfg, err := s.chatSettings(ctx)
	if err != nil {
		chFail(w, err)
		return
	}
	var def any
	if cfg.agent != nil {
		def = cfg.agent.ID
	}
	var pat any
	if q != "" {
		pat = "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(q) + "%"
	}
	rows, err := s.Pool.Query(ctx, `SELECT c.id, c.title, c.document_id, c.created_at, c.pinned, c.model, c.agent_id AS own_agent,
		coalesce(c.agent_id, $4::int) AS agent_id, count(m.id) AS n, max(m.created_at) AS last,
		(SELECT content FROM messages u WHERE u.conversation_id=c.id AND u.role='user'
		 ORDER BY u.id DESC LIMIT 1) AS last_user,
		(SELECT content FROM messages h WHERE $1::text IS NOT NULL AND h.conversation_id=c.id
		 AND h.role IN ('user','assistant') AND h.content ILIKE $1 ORDER BY h.id DESC LIMIT 1) AS hit
		FROM conversations c LEFT JOIN messages m ON m.conversation_id=c.id
		WHERE c.parent_id IS NULL AND ($3::int IS NULL OR coalesce(c.agent_id, $4::int) = $3::int)
		AND ($1::text IS NULL OR c.title ILIKE $1 OR EXISTS (SELECT 1 FROM messages s WHERE
		 s.conversation_id=c.id AND s.role IN ('user','assistant') AND s.content ILIKE $1))
		GROUP BY c.id ORDER BY c.pinned DESC, greatest(max(m.created_at), c.updated_at, c.created_at) DESC
		LIMIT $2`, pat, 200, agentID, def)
	if err != nil {
		chFail(w, err)
		return
	}
	running := s.chat().runningIDs()
	out := []any{}
	for rows.Next() {
		var id, n int64
		var title string
		var doc, own, aid *int64
		var created time.Time
		var last *time.Time
		var pinned bool
		var model, lastUser, hit *string
		if err := rows.Scan(&id, &title, &doc, &created, &pinned, &model, &own, &aid, &n, &last, &lastUser, &hit); err != nil {
			rows.Close()
			chFail(w, err)
			return
		}
		lu := ""
		if lastUser != nil {
			lu = chSlice(chFlat(*lastUser), 0, 120)
		}
		o := grObj{{"id", id}, {"title", title}, {"document_id", chPtr(doc)}, {"created_at", chTime(created)}, {"n", n},
			{"last", chTimePtr(last)}, {"pinned", pinned}, {"model", chPtr(model)}, {"agent_id", chPtr(aid)},
			{"own_agent", chPtr(own)}, {"last_user", lu}}
		if q != "" && hit != nil && *hit != "" {
			o = append(o, grKV{"match", chSnippet(*hit, q, 110)})
		}
		o = append(o, grKV{"running", running[id]})
		out = append(out, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		chFail(w, err)
		return
	}
	chOK(w, r, out)
}

func chPathID(seg string) (int64, bool) {
	n, err := strconv.ParseInt(chStrip(seg), 10, 64)
	return n, err == nil
}

func (s *Server) chatGet(w http.ResponseWriter, r *http.Request, seg string) {
	ctx := r.Context()
	cid, ok := chPathID(seg)
	if !ok {
		chBad(w, r, "bad id", 400)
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
	msgs, err := chMessages(ctx, s.Pool, cid)
	if err != nil {
		chFail(w, err)
		return
	}
	agents, err := chListAgents(ctx, s.Pool)
	if err != nil {
		chFail(w, err)
		return
	}
	names := map[int64]string{}
	for _, a := range agents {
		names[a.ID] = a.Name
	}
	shown := chLast(msgs, 400)
	var aids []int64
	for _, m := range shown {
		if m.Role == "assistant" {
			aids = append(aids, m.ID)
		}
	}
	fb := map[int64]int64{}
	frows, err := s.Pool.Query(ctx, "SELECT message_id, value FROM message_feedback WHERE message_id = ANY($1::int[])", aids)
	if err != nil {
		chFail(w, err)
		return
	}
	for frows.Next() {
		var id int64
		var v int16
		if err := frows.Scan(&id, &v); err != nil {
			frows.Close()
			chFail(w, err)
			return
		}
		fb[id] = int64(v)
	}
	frows.Close()
	var side *int64
	if err := s.Pool.QueryRow(ctx, "SELECT id FROM conversations WHERE parent_id=$1 ORDER BY id DESC LIMIT 1", cid).Scan(&side); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		chFail(w, err)
		return
	}
	cfg, err := s.chatConvSettings(ctx, row)
	if err != nil {
		chFail(w, err)
		return
	}
	list := []any{}
	for _, m := range shown {
		var an, f any
		if m.AgentID != nil {
			if n, ok := names[*m.AgentID]; ok {
				an = n
			}
		}
		if v, ok := fb[m.ID]; ok {
			f = v
		}
		list = append(list, grObj{{"id", m.ID}, {"role", m.Role}, {"content", m.Content}, {"agent", an},
			{"model", chPtr(m.Model)}, {"at", chTime(m.CreatedAt)}, {"feedback", f}})
	}
	trimmed := chTrimmed(msgs)
	var aid, aname, label, from any
	if a := cfg.agent; a != nil {
		aid, aname, label = a.ID, a.Name, agent.ModelName(*a, cfg.defaultModel)
	}
	if trimmed > 0 {
		from = msgs[len(msgs)-chHistory].ID
	}
	chOK(w, r, grObj{{"id", row.ID}, {"title", row.Title}, {"messages", list}, {"document_id", chPtr(row.DocumentID)},
		{"agent_id", aid}, {"agent", aname}, {"own_agent", chPtr(row.AgentID)}, {"model", chPtr(row.Model)},
		{"model_label", label}, {"pinned", row.Pinned}, {"parent_id", chPtr(row.ParentID)}, {"side_id", chPtr(side)},
		{"running", s.chat().running(cid)}, {"history", chHistory}, {"trimmed", trimmed}, {"context_from", from}})
}

// chThread is the {id, messages, running} answer of the side thread and the Ask panel.
func (s *Server) chThread(w http.ResponseWriter, r *http.Request, cid *int64, roles map[string]bool) {
	if cid == nil {
		chOK(w, r, grObj{{"id", nil}, {"messages", []any{}}, {"running", false}})
		return
	}
	msgs, err := chMessages(r.Context(), s.Pool, *cid)
	if err != nil {
		chFail(w, err)
		return
	}
	list := []any{}
	for _, m := range chLast(msgs, 200) {
		if roles != nil && !roles[m.Role] {
			continue
		}
		list = append(list, grObj{{"id", m.ID}, {"role", m.Role}, {"content", m.Content}, {"model", chPtr(m.Model)},
			{"at", chTime(m.CreatedAt)}})
	}
	chOK(w, r, grObj{{"id", *cid}, {"messages", list}, {"running", s.chat().running(*cid)}})
}

func (s *Server) chatSide(w http.ResponseWriter, r *http.Request, seg string) {
	cid, ok := chPathID(seg)
	if !ok {
		chBad(w, r, "bad id", 400)
		return
	}
	var sid *int64
	if err := s.Pool.QueryRow(r.Context(), "SELECT id FROM conversations WHERE parent_id=$1 ORDER BY id DESC LIMIT 1", cid).Scan(&sid); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		chFail(w, err)
		return
	}
	s.chThread(w, r, sid, nil)
}

func (s *Server) chatDocChat(w http.ResponseWriter, r *http.Request, docID int64) {
	var cid *int64
	if err := s.Pool.QueryRow(r.Context(), "SELECT id FROM conversations WHERE document_id=$1 ORDER BY id DESC LIMIT 1", docID).Scan(&cid); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		chFail(w, err)
		return
	}
	s.chThread(w, r, cid, map[string]bool{"user": true, "assistant": true, "tool": true, "system": true})
}

func (s *Server) chatTodos(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Pool.Query(r.Context(), `SELECT t.id, t.title, t.status, a.name AS agent FROM tasks t LEFT JOIN agents a
		ON a.id=t.agent_id WHERE t.status <> 'done'
		ORDER BY (t.status='in_progress') DESC, t.position, t.id LIMIT 30`)
	if err != nil {
		chFail(w, err)
		return
	}
	objs, err := pyRowObjs(rows, pyStrTime)
	if err != nil {
		chFail(w, err)
		return
	}
	if objs == nil {
		objs = []grObj{}
	}
	chOK(w, r, objs)
}

// chatMentions is the @ picker: web_chat.mention_search over web_home.search(q, limit=6).
func (s *Server) chatMentions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := chSlice(chFlat(pyLastQ(r, "q", "")), 0, 200)
	const limit = 6
	out := []any{}
	if chLen(q) < 2 {
		chOK(w, r, out)
		return
	}
	rows, err := s.Pool.Query(ctx, `SELECT d.id, d.title, d.author, coalesce(c.name, '') AS coll FROM documents d
		LEFT JOIN collections c ON c.id = d.collection_id
		WHERE d.title ILIKE '%'||$1||'%' OR d.author ILIKE '%'||$1||'%'
		ORDER BY (lower(d.title) = lower($1)) DESC, length(d.title), d.id LIMIT $2`, q, limit)
	if err != nil {
		chFail(w, err)
		return
	}
	for rows.Next() {
		var id int64
		var title, coll string
		var author *string
		if err := rows.Scan(&id, &title, &author, &coll); err != nil {
			rows.Close()
			chFail(w, err)
			return
		}
		var sub []string
		if author != nil && *author != "" {
			sub = append(sub, *author)
		}
		if coll != "" {
			sub = append(sub, coll)
		}
		out = append(out, grObj{{"kind", "doc"}, {"id", id}, {"label", title}, {"sub", strings.Join(sub, " · ")}})
	}
	rows.Close()
	ents, err := searchEntities(ctx, s.Pool, q, "", limit)
	if err != nil {
		chFail(w, err)
		return
	}
	for _, e := range ents {
		sub := e.Type + " · " + N(e.Degree) + " links"
		if e.Via != nil && *e.Via != "" {
			sub += " · alias " + *e.Via
		}
		out = append(out, grObj{{"kind", "entity"}, {"id", e.ID}, {"label", e.Name}, {"sub", sub}})
	}
	if homeRegclass(ctx, s, "events") {
		rows, err := s.Pool.Query(ctx, `SELECT ev.id, ev.date, ev.place, ev.country, ev.n_documents, ev.summary
			FROM events ev WHERE ev.place ILIKE '%'||$1||'%' OR ev.summary ILIKE '%'||$1||'%'
			ORDER BY ev.n_documents DESC, ev.date DESC NULLS LAST LIMIT $2`, q, limit)
		if err != nil {
			chFail(w, err)
			return
		}
		for rows.Next() {
			var id, nd int64
			var date, place, country, summary *string
			if err := rows.Scan(&id, &date, &place, &country, &nd, &summary); err != nil {
				rows.Close()
				chFail(w, err)
				return
			}
			var lp []string
			for _, x := range []*string{place, country} {
				if x != nil && *x != "" {
					lp = append(lp, *x)
				}
			}
			label := strings.Join(lp, ", ")
			if label == "" {
				label = "(no place)"
			}
			ds := "undated"
			if date != nil && *date != "" {
				ds = *date
			}
			plural := "s"
			if nd == 1 {
				plural = ""
			}
			sub := fmt.Sprintf("%s · %d document%s", ds, nd, plural)
			if summary != nil && *summary != "" {
				sub += " · " + chSlice(chFlat(*summary), 0, 90)
			}
			out = append(out, grObj{{"kind", "incident"}, {"id", id}, {"label", label}, {"sub", sub}})
		}
		rows.Close()
	}
	chOK(w, r, out)
}

// chatSources is web_chat.source_cards for ?refs=[{doc, page, quote}] (at most 60).
func (s *Server) chatSources(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	dec := json.NewDecoder(strings.NewReader(pyLastQ(r, "refs", "[]")))
	dec.UseNumber()
	var refs []any
	if err := dec.Decode(&refs); err != nil || dec.More() {
		chBad(w, r, "refs must be a JSON list", 400)
		return
	}
	if len(refs) > 60 {
		refs = refs[:60]
	}
	out := []any{}
	for _, x := range refs {
		ref, ok := x.(map[string]any)
		if !ok {
			continue
		}
		doc, ok := chPyInt(ref["doc"])
		if !ok || doc > 1<<31-1 || doc < -(1<<31) {
			continue
		}
		label := ""
		if chTruthy(ref["page"]) {
			label = chSlice(chStrip(chPyStr(ref["page"])), 0, 20)
		}
		quote := ""
		if chTruthy(ref["quote"]) {
			quote = chSlice(chFlat(chPyStr(ref["quote"])), 0, 300)
		}
		var title *string
		err := s.Pool.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", doc).Scan(&title)
		found := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			chFail(w, err)
			return
		}
		card := grObj{{"doc", doc}, {"page", label}, {"title", chPtr(title)}, {"idx", nil}, {"excerpt", ""}, {"found", false}}
		if found && label != "" {
			var idx int64
			var text string
			err := s.Pool.QueryRow(ctx, "SELECT idx, text FROM doc_pages WHERE document_id=$1 AND label=$2 ORDER BY idx LIMIT 1", doc, label).Scan(&idx, &text)
			if err == nil {
				flat := chFlat(text)
				card[3].V = idx
				i := -1
				if chLen(quote) >= 12 {
					i = chFind(flat, quote)
				}
				if i >= 0 {
					a := max(0, i-80)
					ex := chSlice(flat, a, i+chLen(quote)+80) + "…"
					if a > 0 {
						ex = "…" + ex
					}
					card[4].V, card[5].V = ex, true
				} else {
					ex := chSlice(flat, 0, 260)
					if chLen(flat) > 260 {
						ex += "…"
					}
					card[4].V = ex
				}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				chFail(w, err)
				return
			}
		}
		out = append(out, card)
	}
	chOK(w, r, out)
}

// ---- POST JSON

// chCheckAgentModel is web_chat.check_agent_model: the agent_id / model fields given, checked; null or "" clears.
func (s *Server) chCheckAgentModel(ctx context.Context, data map[string]any) (grObj, string) {
	out := grObj{}
	if v, ok := data["agent_id"]; ok {
		if v == nil || v == "" {
			out = append(out, grKV{"agent_id", nil})
		} else {
			aid, ok := chPyInt(v)
			if !ok {
				return nil, "bad agent_id"
			}
			var one int
			if err := s.Pool.QueryRow(ctx, "SELECT 1 FROM agents WHERE id=$1", aid).Scan(&one); err != nil {
				return nil, "no such agent"
			}
			out = append(out, grKV{"agent_id", aid})
		}
	}
	if v, ok := data["model"]; ok {
		m := ""
		if chTruthy(v) {
			m = chSlice(chStrip(chPyStr(v)), 0, 120)
		}
		if m != "" {
			var one int
			if err := s.Pool.QueryRow(ctx, "SELECT 1 FROM model_aliases WHERE lower(alias)=lower($1)", m).Scan(&one); err != nil {
				return nil, "no such model alias"
			}
			out = append(out, grKV{"model", m})
		} else {
			out = append(out, grKV{"model", nil})
		}
	}
	return out, ""
}

func chErrCode(msg string) int {
	if strings.HasPrefix(msg, "no such") {
		return 404
	}
	return 400
}

func (s *Server) chatNew(w http.ResponseWriter, r *http.Request) {
	data := s.chBody(r)
	if data == nil {
		chBad(w, r, chNeedsOrigin, 403)
		return
	}
	ctx := r.Context()
	title := ""
	if chTruthy(data["title"]) {
		title = chSlice(chStrip(chPyStr(data["title"])), 0, 120)
	}
	if title == "" {
		title = "web " + time.Now().Format("02 Jan 15:04")
	}
	am, msg := s.chCheckAgentModel(ctx, data)
	if msg != "" {
		chBad(w, r, msg, chErrCode(msg))
		return
	}
	var docID any
	if v, ok := data["doc_id"]; ok && v != nil {
		n, ok := chPyInt(v)
		if !ok {
			chBad(w, r, "bad doc_id", 400)
			return
		}
		var dt string
		if err := s.Pool.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", n).Scan(&dt); err != nil {
			chBad(w, r, "no such document", 404)
			return
		}
		docID = n
		title = chSlice("📖 "+dt, 0, 120)
	}
	var cid int64
	if err := s.Pool.QueryRow(ctx, `INSERT INTO conversations(title, document_id, agent_id, model, updated_at)
		VALUES($1, $2, $3, $4, now()) RETURNING id`, title, docID, am.get("agent_id"), am.get("model")).Scan(&cid); err != nil {
		chFail(w, err)
		return
	}
	chOK(w, r, append(grObj{{"id", cid}, {"title", title}}, am...))
}

func (s *Server) chatUpdate(w http.ResponseWriter, r *http.Request) {
	data := s.chBody(r)
	if data == nil {
		chBad(w, r, chNeedsOrigin, 403)
		return
	}
	ctx := r.Context()
	cid, ok := chPyInt(data["id"])
	if !ok {
		chBad(w, r, "id needed", 400)
		return
	}
	am, msg := s.chCheckAgentModel(ctx, data)
	if msg != "" {
		chBad(w, r, msg, chErrCode(msg))
		return
	}
	sets := append(grObj{}, am...)
	if v, ok := data["title"]; ok {
		t := ""
		if chTruthy(v) {
			t = chSlice(chFlat(chPyStr(v)), 0, 120)
		}
		if t == "" {
			chBad(w, r, "the title can't be empty", 400)
			return
		}
		sets = append(sets, grKV{"title", t})
	}
	if v, ok := data["pinned"]; ok {
		b, isBool := v.(bool)
		if !isBool {
			chBad(w, r, "pinned is true or false", 400)
			return
		}
		sets = append(sets, grKV{"pinned", b})
	}
	if len(sets) == 0 {
		chBad(w, r, "nothing to change", 400)
		return
	}
	var cols []string
	args := []any{cid}
	for i, kv := range sets {
		cols = append(cols, fmt.Sprintf("%s=$%d", kv.K, i+2))
		args = append(args, kv.V)
	}
	row, err := chScanConv(s.Pool.QueryRow(ctx, "UPDATE conversations SET "+strings.Join(cols, ", ")+", updated_at=now() WHERE id=$1 RETURNING "+chConvCols, args...))
	if err != nil {
		chFail(w, err)
		return
	}
	if row == nil {
		chBad(w, r, "no such conversation", 404)
		return
	}
	chOK(w, r, row.obj())
}

func (s *Server) chatDelete(w http.ResponseWriter, r *http.Request) {
	data := s.chBody(r)
	if data == nil {
		chBad(w, r, chNeedsOrigin, 403)
		return
	}
	ctx := r.Context()
	var raw []any
	if chTruthy(data["ids"]) {
		l, ok := data["ids"].([]any)
		if !ok {
			chBad(w, r, "ids must be a list of numbers", 400)
			return
		}
		raw = l
	}
	set := map[int64]bool{}
	for _, x := range raw {
		n, ok := chPyInt(x)
		if !ok {
			chBad(w, r, "ids must be a list of numbers", 400)
			return
		}
		set[n] = true
	}
	ids := make([]int64, 0, len(set))
	for n := range set {
		ids = append(ids, n)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if len(ids) == 0 || len(ids) > 500 {
		chBad(w, r, "give 1 to 500 ids", 400)
		return
	}
	st := s.chat()
	running := []int64{}
	for id := range st.runningIDs() {
		running = append(running, id)
	}
	rows, err := s.Pool.Query(ctx, `SELECT id FROM conversations WHERE (id = ANY($1::int[]) OR parent_id = ANY($1::int[]))
		AND id = ANY($2::int[])`, ids, running)
	if err != nil {
		chFail(w, err)
		return
	}
	busy, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		chFail(w, err)
		return
	}
	if len(busy) > 0 {
		ss := make([]string, len(busy))
		for i, b := range busy {
			ss[i] = strconv.FormatInt(b, 10)
		}
		chBad(w, r, "a reply is still being written in conversation "+strings.Join(ss, ", "), 409)
		return
	}
	rows, err = s.Pool.Query(ctx, "DELETE FROM conversations WHERE id = ANY($1::int[]) RETURNING id", ids)
	if err != nil {
		chFail(w, err)
		return
	}
	gone, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		chFail(w, err)
		return
	}
	if gone == nil {
		gone = []int64{}
	}
	st.mu.Lock()
	for _, id := range gone {
		delete(st.turns, id)
	}
	st.mu.Unlock()
	chOK(w, r, grObj{{"deleted", gone}})
}

func (s *Server) chatFeedback(w http.ResponseWriter, r *http.Request) {
	data := s.chBody(r)
	if data == nil {
		chBad(w, r, chNeedsOrigin, 403)
		return
	}
	ctx := r.Context()
	mid, ok1 := chPyInt(data["message_id"])
	value, ok2 := chPyInt(data["value"])
	if !ok1 || !ok2 {
		chBad(w, r, "message_id and value needed", 400)
		return
	}
	if value < -1 || value > 1 {
		chBad(w, r, "value is 1, -1 or 0", 400)
		return
	}
	var role string
	if err := s.Pool.QueryRow(ctx, "SELECT role FROM messages WHERE id=$1", mid).Scan(&role); err != nil || role != "assistant" {
		chBad(w, r, "no such answer", 404)
		return
	}
	var err error
	if value != 0 {
		_, err = s.Pool.Exec(ctx, `INSERT INTO message_feedback(message_id, value) VALUES($1, $2) ON CONFLICT
			(message_id) DO UPDATE SET value=EXCLUDED.value, at=now()`, mid, value)
	} else {
		_, err = s.Pool.Exec(ctx, "DELETE FROM message_feedback WHERE message_id=$1", mid)
	}
	if err != nil {
		chFail(w, err)
		return
	}
	chOK(w, r, grObj{{"ok", true}})
}

// chatSaveNote keeps an Ask answer with the document: a note on the page it was asked from (tag `ask`).
func (s *Server) chatSaveNote(w http.ResponseWriter, r *http.Request, docID int64) {
	data := s.chBody(r)
	if data == nil {
		chBad(w, r, chNeedsOrigin, 403)
		return
	}
	ctx := r.Context()
	idx, ok := chPyInt(data["page"])
	if !ok {
		chBad(w, r, "page needed", 400)
		return
	}
	question, answer := "", ""
	if chTruthy(data["question"]) {
		question = chSlice(chStrip(chPyStr(data["question"])), 0, 1000)
	}
	if chTruthy(data["answer"]) {
		answer = chStrip(chPyStr(data["answer"]))
	}
	if answer == "" {
		chBad(w, r, "nothing to save", 400)
		return
	}
	var one int
	if err := s.Pool.QueryRow(ctx, "SELECT 1 FROM doc_pages WHERE document_id=$1 AND idx=$2", docID, idx).Scan(&one); err != nil {
		chBad(w, r, "no such page", 404)
		return
	}
	model := ""
	if chTruthy(data["model"]) {
		model = chSlice(chStrip(chPyStr(data["model"])), 0, 80)
	}
	if model != "" {
		model = ", " + model
	}
	note := answer + fmt.Sprintf("\n\n(Ask panel%s, %s)", model, time.Now().Format("2006-01-02"))
	var vec any // saved either way; only annotation search misses it
	ectx, cancel := context.WithTimeout(ctx, 60*time.Second)
	if vs, err := s.chat().models(s).Embed(ectx, rag.Config(ctx, s.Pool).EmbeddingModel, []string{chSlice(question+"\n"+answer, 0, 4000)}); err == nil && len(vs) == 1 {
		vec = rag.VectorLiteral(vs[0])
	}
	cancel()
	quote := question
	if quote == "" {
		quote = "(Ask panel)"
	}
	var nid int64
	if err := s.Pool.QueryRow(ctx, `INSERT INTO annotations(document_id,page_idx,start_offset,end_offset,quote,note,kind,tags,created_by,
		embedding) VALUES($1,$2,NULL,NULL,$3,$4,'note',$5,'ask panel',$6::vector) RETURNING id`,
		docID, idx, quote, note, []string{"ask"}, vec).Scan(&nid); err != nil {
		chFail(w, err)
		return
	}
	chOK(w, r, grObj{{"id", nid}})
}

// chToken is secrets.token_urlsafe(9).
func chToken() string {
	b := make([]byte, 9)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// chWorkspace is the profile's workspace_path: absolute, symlinks resolved.
func (s *Server) chWorkspace() string {
	ws := s.Profile.Workspace
	if ws == "" {
		return agent.DefaultWorkspace()
	}
	if abs, err := filepath.Abs(ws); err == nil {
		ws = abs
	}
	if r, err := filepath.EvalSymlinks(ws); err == nil {
		return r
	}
	return ws
}
