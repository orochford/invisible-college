package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/llm"
	"dixie/internal/rag"
)

// Event is one item from Run: TextDelta, ReasoningDelta, ToolCall, ToolResult, or Final (last on success).
type Event interface{ isEvent() }

type TextDelta struct{ Text string }

// ReasoningDelta is the model's reasoning text, streamed before or between its answer and tool calls.
type ReasoningDelta struct{ Text string }

// ToolCall: the model called a tool. Label is the human-readable call (Spec.DescribeCall), Args the parsed
// arguments ({"raw": ...} when they were not a JSON object).
type ToolCall struct {
	ID, Name string
	Args     map[string]any
	Label    string
	Raw      string // the arguments as the model sent them ("{}" when it sent none)
}

// ToolResult is a tool's output as the model sees it.
type ToolResult struct {
	ID, Name string
	OK       bool
	Output   string
}

// Final ends a turn.
type Final struct {
	Text      string // the last assistant segment
	FullText  string // every assistant segment, joined by blank lines
	Steps     int
	BudgetHit bool // the turn ran out of tool steps before finishing
	// Offline is set when the answer came from the fallback model: "chosen" (it was selected) or why the
	// hosted model was unavailable.
	Offline string
	// Messages is the transcript: the messages Run was given plus this turn's assistant and tool messages.
	Messages []llm.Message
}

func (TextDelta) isEvent()      {}
func (ReasoningDelta) isEvent() {}
func (ToolCall) isEvent()       {}
func (ToolResult) isEvent()     {}
func (Final) isEvent()          {}

// Fallback is the offline model a chat turn falls back to when the hosted model is down
// (settings.dixie_fallback_*). Alias "" disables the fallback.
type Fallback struct {
	Alias     string
	Passages  int // library passages the offline model answers from
	MaxTokens int
}

// EnvFallback reads DIXIE_FALLBACK_MODEL ("offline"; set but empty = none), DIXIE_FALLBACK_PASSAGES (4) and
// DIXIE_FALLBACK_MAX_TOKENS (500).
func EnvFallback() Fallback {
	f := Fallback{Alias: "offline", Passages: 4, MaxTokens: 500}
	if v, ok := os.LookupEnv("DIXIE_FALLBACK_MODEL"); ok {
		f.Alias = v
	}
	if n, err := strconv.Atoi(os.Getenv("DIXIE_FALLBACK_PASSAGES")); err == nil {
		f.Passages = n
	}
	if n, err := strconv.Atoi(os.Getenv("DIXIE_FALLBACK_MAX_TOKENS")); err == nil {
		f.MaxTokens = n
	}
	return f
}

// MaxSteps is DIXIE_MAX_TOOL_STEPS (30).
func MaxSteps() int {
	if n, err := strconv.Atoi(os.Getenv("DIXIE_MAX_TOOL_STEPS")); err == nil && n > 0 {
		return n
	}
	return 30
}

// Deps are the services a turn uses.
type Deps struct {
	LLM      *llm.Client
	Registry *Registry
	// DB: model aliases (the fallback), tool_settings, integrations, and the library for the offline answer.
	// May be nil (then the registry's catalog overrides apply and the offline answer has no passages).
	DB *pgxpool.Pool
	// Models embed and rerank for the offline answer's passages (nil = no passages).
	Models rag.Models
	// Approve is asked before a tool that needs approval (nil denies).
	Approve ApproveFunc
	// Down is the hosted-provider breaker (nil = llm.Down, the process-wide one).
	Down *llm.DownRegistry
	// Fallback; nil = EnvFallback(). &Fallback{} disables it.
	Fallback *Fallback
	// SelfApprovals adds or replaces self-approval checks (see DefaultSelfApprovals).
	SelfApprovals map[string]SelfApproval
}

// Options for one turn.
type Options struct {
	Model llm.ModelRef // resolved (ResolveModel)
	// Temperature; nil = the agent's.
	Temperature  *float64
	MaxSteps     int    // 0 = MaxSteps()
	Kind         string // chat | task | delegate ("" = chat)
	TaskID       int
	Scope        string  // engagement scope, passed to tools
	Collections  []int64 // the library scope, for tools and the offline answer
	Documents    []int64 // documents searches are limited to (the reader's Ask panel): tools and the offline answer
	DefaultModel string
	Depth        int
	Conversation int64 // the chat conversation the turn runs in (0 = none), for tools that file from it
	// Overrides; nil = read tool_settings fresh from DB (or the catalog's, without a DB).
	Overrides Overrides
}

// ForcedFinalPrompt is appended when the step budget runs out.
const ForcedFinalPrompt = "Tool budget exhausted. Stop calling tools and give your best answer now: what you " +
	"established, then list plainly what is still to do, so the user can tell you to continue."

// OfflinePrompt is the fallback model's system prompt (agent_loop.OFFLINE_PROMPT).
const OfflinePrompt = "You are a research assistant answering from a private library while the main model is offline. Answer the " +
	"question only from the numbered passages below and cite them like [1]. If they don't answer it, say so " +
	"plainly and say what to search for. Be concise."

// Run is agent_loop.run_agent: stream a step, run its tool calls, feed the results back, until the model answers
// without tools or MaxSteps steps have run (then a final answer is forced without tools). When the hosted model
// is down (or was in the last 5 minutes) the turn is answered once by the fallback model from library passages.
// On failure Run yields (nil, err) once and stops.
func Run(ctx context.Context, deps Deps, agent Agent, messages []llm.Message, opts Options) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		r := &run{deps: deps, agent: agent, opts: opts, msgs: append([]llm.Message(nil), messages...), yield: yield}
		r.setup(ctx)
		if err := r.run(ctx); err != nil && !errors.Is(err, errStopped) {
			yield(nil, err)
		}
	}
}

var errStopped = errors.New("consumer stopped")

type run struct {
	deps     Deps
	agent    Agent
	opts     Options
	msgs     []llm.Message
	yield    func(Event, error) bool
	segments []string
	fb       Fallback
	down     *llm.DownRegistry
	ov       Overrides
	temp     float64
	meta     llm.Meta
	maxSteps int
}

func (r *run) emit(e Event) error {
	if !r.yield(e, nil) {
		return errStopped
	}
	return nil
}

func (r *run) setup(ctx context.Context) {
	if r.deps.Fallback != nil {
		r.fb = *r.deps.Fallback
	} else {
		r.fb = EnvFallback()
	}
	r.down = r.deps.Down
	if r.down == nil {
		r.down = llm.Down
	}
	r.temp = r.agent.Temperature
	if r.opts.Temperature != nil {
		r.temp = *r.opts.Temperature
	}
	r.maxSteps = r.opts.MaxSteps
	if r.maxSteps <= 0 {
		r.maxSteps = MaxSteps()
	}
	kind := r.opts.Kind
	if kind == "" {
		kind = "chat"
	}
	r.opts.Kind = kind
	r.meta = llm.Meta{Kind: kind, Agent: r.agent.Name, TaskID: r.opts.TaskID}
	r.ov = r.opts.Overrides
	if r.ov == nil && r.deps.DB != nil {
		// tool on/off and approval overrides: re-read each turn so changes apply at once
		if ov, err := LoadOverrides(ctx, r.deps.DB); err == nil {
			r.ov = ov
		}
	}
	if r.ov == nil && r.deps.Registry != nil {
		r.ov = r.deps.Registry.CatalogOverrides()
	}
	if r.ov == nil {
		r.ov = Overrides{}
	}
	if r.deps.LLM == nil {
		r.deps.LLM = &llm.Client{}
	}
	if r.deps.Registry == nil {
		r.deps.Registry = NewRegistry()
	}
}

func (r *run) final(text string, steps int, budget bool, offline string) error {
	return r.emit(Final{Text: text, FullText: strings.Join(r.segments, "\n\n"), Steps: steps, BudgetHit: budget,
		Offline: offline, Messages: r.msgs})
}

func (r *run) run(ctx context.Context) error {
	ref := r.opts.Model
	if route := r.down.OfflineRoute(ref, r.fb.Alias); route != "" {
		return r.offline(ctx, route, 1, route == "chosen")
	}
	schemas := r.deps.Registry.Schemas(r.agent.Tools, r.ov)
	jsonMode := ref.JSONMode() && len(schemas) > 0
	exec := Executing{Registry: r.deps.Registry, Overrides: r.ov, Approve: r.deps.Approve, SelfApprovals: r.deps.SelfApprovals,
		Turn: TurnContext{Kind: r.opts.Kind, TaskID: r.opts.TaskID, Scope: r.opts.Scope, Collections: r.opts.Collections,
			Documents: r.opts.Documents, DefaultModel: r.opts.DefaultModel, MaxSteps: r.maxSteps, Depth: r.opts.Depth,
			Conversation: r.opts.Conversation}}
	if r.deps.DB != nil {
		exec.DB = r.deps.DB
	}
	for step := 1; step <= r.maxSteps; step++ {
		var seg strings.Builder
		var done *llm.Done
		var stepErr error
		for ev, err := range r.deps.LLM.Stream(ctx, ref, r.msgs, schemas, llm.Options{Temperature: &r.temp, Meta: r.meta}) {
			if err != nil {
				stepErr = err
				break
			}
			switch e := ev.(type) {
			case llm.TextDelta:
				seg.WriteString(e.Text)
				if err := r.emit(TextDelta{e.Text}); err != nil {
					return err
				}
			case llm.ReasoningDelta:
				if err := r.emit(ReasoningDelta{e.Text}); err != nil {
					return err
				}
			case llm.Done:
				d := e
				done = &d
			}
		}
		if stepErr == nil && done == nil {
			stepErr = errors.New("llm: stream ended without a result")
		}
		if stepErr != nil {
			reason := llm.DownReason(ref, stepErr, r.fb.Alias)
			if reason == "" || seg.Len() > 0 {
				return stepErr
			}
			r.down.MarkDown(reason)
			return r.offline(ctx, reason, step, false)
		}
		text := seg.String()
		if text == "" && !jsonMode {
			text = done.Message.Content
		}
		if text != "" {
			r.segments = append(r.segments, text)
		}
		if len(done.Message.ToolCalls) == 0 {
			r.msgs = append(r.msgs, llm.Assistant(text))
			return r.final(text, step, false, "")
		}
		am := done.Message
		am.Role = "assistant"
		r.msgs = append(r.msgs, am)
		for _, tc := range done.Message.ToolCalls {
			name, raw := tc.Function.Name, tc.Function.Arguments
			if raw == "" {
				raw = "{}"
			}
			ordered, preview := PreviewArgs(raw)
			label := name + "(?)"
			if t, ok := r.deps.Registry.Get(name); ok {
				label = t.DescribeCall(ordered)
			}
			if err := r.emit(ToolCall{ID: tc.ID, Name: name, Args: preview, Label: label, Raw: raw}); err != nil {
				return err
			}
			ok, output, _ := Execute(ctx, exec, r.agent, name, raw)
			if err := r.emit(ToolResult{ID: tc.ID, Name: name, OK: ok, Output: output}); err != nil {
				return err
			}
			r.msgs = append(r.msgs, llm.ToolResult(tc.ID, output))
		}
	}

	// Step budget exhausted: force a final answer without tools.
	r.msgs = append(r.msgs, llm.User(ForcedFinalPrompt))
	var seg strings.Builder
	for ev, err := range r.deps.LLM.Stream(ctx, ref, r.msgs, nil, llm.Options{Temperature: &r.temp, Meta: r.meta}) {
		if err != nil {
			return err
		}
		switch e := ev.(type) {
		case llm.TextDelta:
			seg.WriteString(e.Text)
			if err := r.emit(TextDelta{e.Text}); err != nil {
				return err
			}
		case llm.ReasoningDelta:
			if err := r.emit(ReasoningDelta{e.Text}); err != nil {
				return err
			}
		}
	}
	text := seg.String()
	r.segments = append(r.segments, text)
	r.msgs = append(r.msgs, llm.Assistant(text))
	return r.final(text, r.maxSteps+1, true, "")
}

// offline is agent_loop.offline_answer: one answer from the fallback model, from the few best library passages,
// without tools or history, with a notice at the top so a weaker answer is never mistaken for the usual.
func (r *run) offline(ctx context.Context, reason string, step int, chosen bool) error {
	question := ""
	for i := len(r.msgs) - 1; i >= 0; i-- {
		if m := r.msgs[i]; m.Role == "user" && m.Parts == nil {
			question = m.Content
			break
		}
	}
	if q := []rune(question); len(q) > 4000 {
		question = string(q[:4000])
	}
	var q llm.Querier
	if r.deps.DB != nil {
		q = r.deps.DB
	}
	ref, err := llm.Resolve(ctx, q, r.fb.Alias, "")
	if err != nil {
		var mu *llm.ModelUnavailableError
		if !errors.As(err, &mu) {
			return err
		}
		text := fmt.Sprintf("_The hosted model is unavailable (%s) and the offline model isn't set up: %v_", reason, err)
		if err := r.emit(TextDelta{text}); err != nil {
			return err
		}
		r.segments = append(r.segments, text)
		return r.final(text, step, false, reason)
	}
	var passages []rag.Chunk
	if r.deps.DB != nil && r.deps.Models != nil && question != "" {
		if res, err := rag.Search(ctx, r.deps.DB, r.deps.Models, question,
			rag.Options{TopK: r.fb.Passages, Collections: r.opts.Collections, Documents: r.opts.Documents}); err == nil {
			passages = res.Chunks
		}
	}
	who := ref.Model + "**"
	if ref.Alias != "" {
		parts := strings.Split(ref.Model, "/")
		who = fmt.Sprintf("%s** (%s)", ref.Alias, parts[len(parts)-1])
	}
	how := fmt.Sprintf("from the %d best library passage(s), without tools or earlier messages: slower and "+
		"less thorough than usual.", len(passages))
	var notice string
	if chosen {
		notice = fmt.Sprintf("_Offline model selected: answering with **%s %s `/model big` switches back._\n\n", who, how)
	} else {
		notice = fmt.Sprintf("_Hosted model unavailable (%s). Answering offline with **%s %s_\n\n", reason, who, how)
	}
	if err := r.emit(TextDelta{notice}); err != nil {
		return err
	}
	var body []string
	for i, c := range passages {
		content := strings.Join(strings.Fields(c.Content), " ")
		if rc := []rune(content); len(rc) > 1200 {
			content = string(rc[:1200])
		}
		body = append(body, fmt.Sprintf("[%d] %s, %s:\n%s", i+1, c.DocumentTitle, c.Where(), content))
	}
	bodyText := strings.Join(body, "\n\n")
	if bodyText == "" {
		bodyText = "(no passages found)"
	}
	msgs := []llm.Message{llm.System(OfflinePrompt), llm.User("Passages:\n\n" + bodyText + "\n\nQuestion: " + question)}
	var seg strings.Builder
	for ev, err := range r.deps.LLM.Stream(ctx, ref, msgs, nil,
		llm.Options{Temperature: llm.Temp(0.3), MaxTokens: r.fb.MaxTokens, Meta: r.meta}) {
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			msg := []rune(err.Error())
			if len(msg) > 200 {
				msg = msg[:200]
			}
			e := fmt.Sprintf("\n\n_The offline model failed too: %s: %s_", errTypeName(err), string(msg))
			seg.WriteString(e)
			if err := r.emit(TextDelta{e}); err != nil {
				return err
			}
			break
		}
		if d, ok := ev.(llm.TextDelta); ok {
			seg.WriteString(d.Text)
			if err := r.emit(TextDelta{d.Text}); err != nil {
				return err
			}
		}
	}
	text := notice + seg.String()
	if len(passages) > 0 {
		refs := make([]string, len(passages))
		for i, c := range passages {
			refs[i] = fmt.Sprintf("[%d] doc %d: %s, %s", i+1, c.DocumentID, c.DocumentTitle, c.Where())
		}
		tail := "\n\n**Passages used**\n" + strings.Join(refs, "\n")
		text += tail
		if err := r.emit(TextDelta{tail}); err != nil {
			return err
		}
	}
	r.msgs = append(r.msgs, llm.Assistant(text))
	r.segments = append(r.segments, text)
	return r.final(text, step, false, reason)
}
