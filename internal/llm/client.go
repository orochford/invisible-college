package llm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"strings"
	"time"
)

// Client calls models. The zero value works: default http.Client, provider endpoints and no usage recording
// (a one-time warning is logged). Set Recorder to PGRecorder{pool} to fill llm_usage.
type Client struct {
	HTTP     *http.Client
	Recorder Recorder
	// Provider endpoints when the model has no api_base ("" = Default*Base). The environment variables LiteLLM
	// honoured (ANTHROPIC_API_BASE/ANTHROPIC_BASE_URL, OPENAI_BASE_URL/OPENAI_API_BASE) take precedence over
	// AnthropicBase and OpenAIBase.
	AnthropicBase string
	HFBase        string
	OpenAIBase    string
}

// New returns a Client recording to rec (may be nil).
func New(rec Recorder) *Client { return &Client{Recorder: rec} }

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// post sends a JSON body and returns the response if 2xx; otherwise an *APIError or *ConnError.
func (c *Client) post(ctx context.Context, ep endpoint, ref ModelRef, url string, body any, headers map[string]string) (*http.Response, error) {
	if ep.keyVar != "" && ep.key == "" {
		// LiteLLM refused before sending (AuthenticationError), which counted as the provider being down.
		return nil, &APIError{Provider: ep.name, Model: ref.Model, Status: 401, Type: "missing_api_key",
			Message: ep.keyVar + " is not set"}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &ConnError{Provider: ep.name, Err: err}
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, apiErrorFromBody(ep, ref, resp.StatusCode, b)
	}
	Failures.Clear(ep.name)
	return resp, nil
}

// readErr wraps an error reading a response body.
func readErr(ctx context.Context, ep endpoint, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &ConnError{Provider: ep.name, Err: err}
}

// sseEvent is one server-sent event: its event name (Anthropic) and joined data lines.
type sseEvent struct {
	name, data string
}

// sseEvents reads server-sent events from r until EOF.
func sseEvents(r io.Reader) iter.Seq2[sseEvent, error] {
	return func(yield func(sseEvent, error) bool) {
		br := bufio.NewReaderSize(r, 64<<10)
		var ev sseEvent
		var data []string
		flush := func() bool {
			if len(data) == 0 {
				ev = sseEvent{}
				return true
			}
			ev.data = strings.Join(data, "\n")
			out := ev
			ev, data = sseEvent{}, nil
			return yield(out, nil)
		}
		for {
			line, err := br.ReadString('\n')
			if len(line) > 0 {
				line = strings.TrimRight(line, "\r\n")
				switch {
				case line == "":
					if !flush() {
						return
					}
				case strings.HasPrefix(line, ":"): // comment / keep-alive
				default:
					field, val, _ := strings.Cut(line, ":")
					val = strings.TrimPrefix(val, " ")
					switch field {
					case "data":
						data = append(data, val)
					case "event":
						ev.name = val
					}
				}
			}
			if err == io.EOF {
				flush()
				return
			}
			if err != nil {
				yield(sseEvent{}, err)
				return
			}
		}
	}
}

func newCallID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return "call_" + hex.EncodeToString(b)
}

// Stream runs one streaming chat completion and yields its events: TextDelta and ReasoningDelta as they arrive,
// then each completed ToolCall, then Usage, then Done with the assembled assistant message. On failure it yields
// (nil, err) once and stops; text already yielded stays yielded (the agent loop only falls back when none was).
//
// With tools and a ref whose tool_mode is "json", the step runs the constrained-JSON protocol instead
// (agent_loop._json_step): one non-streaming call, then the same events.
//
// Every call records one llm_usage row (kind defaults to "chat"), with ok=false if it failed.
func (c *Client) Stream(ctx context.Context, ref ModelRef, messages []Message, tools []Tool, opts Options) iter.Seq2[Event, error] {
	if ref.JSONMode() && len(tools) > 0 {
		return c.jsonStep(ctx, ref, messages, tools, opts)
	}
	return func(yield func(Event, error) bool) {
		started := time.Now()
		var acc streamAcc
		ok := false
		defer func() {
			// Also reached when the consumer stops early: record what was seen.
			c.record(ctx, ref, opts.Meta, "chat", started, acc.usageOrEstimate(messages), ok || acc.stopped)
		}()
		ep, err := c.endpoint(ref)
		if err != nil {
			acc.failed = true
			yield(nil, err)
			return
		}
		emit := func(e Event) bool {
			if !yield(e, nil) {
				acc.stopped = true
				return false
			}
			return true
		}
		if ep.provider == ProviderAnthropic {
			err = c.anthropicStream(ctx, ep, ref, messages, tools, opts, &acc, emit)
		} else {
			err = c.openaiStream(ctx, ep, ref, messages, tools, opts, &acc, emit)
		}
		if acc.stopped {
			return
		}
		if err != nil {
			acc.failed = true
			yield(nil, err)
			return
		}
		ok = true
		done := acc.done(messages)
		for _, tc := range done.Message.ToolCalls {
			if !emit(tc) {
				return
			}
		}
		if !emit(done.Usage) {
			return
		}
		emit(done)
	}
}

// streamAcc assembles a streamed reply.
type streamAcc struct {
	text, reasoning strings.Builder
	calls           []*ToolCall
	thinking        []ThinkingBlock
	finish          string
	usage           *Usage
	stopped, failed bool
}

func (a *streamAcc) usageOrEstimate(messages []Message) Usage {
	if a.failed {
		return Usage{Estimated: true} // usage.from_usage(None, ...) for a failed call
	}
	if a.usage != nil {
		return *a.usage
	}
	// No usage reported: approximate, and say so (LiteLLM's stream_chunk_builder counted with a tokenizer).
	var in strings.Builder
	for _, m := range messages {
		in.WriteString(m.Text())
		for _, tc := range m.ToolCalls {
			in.WriteString(tc.Function.Arguments)
		}
	}
	out := a.text.String() + a.reasoning.String()
	for _, tc := range a.calls {
		out += tc.Function.Name + tc.Function.Arguments
	}
	u := Usage{PromptTokens: EstimateTokens(in.String()), Estimated: true}
	if out != "" {
		u.CompletionTokens = EstimateTokens(out)
	}
	return u
}

func (a *streamAcc) done(messages []Message) Done {
	msg := Message{Role: "assistant", Content: a.text.String(), ThinkingBlocks: a.thinking}
	for _, tc := range a.calls {
		msg.ToolCalls = append(msg.ToolCalls, *tc)
	}
	finish := a.finish
	if finish == "" {
		finish = "stop"
		if len(msg.ToolCalls) > 0 {
			finish = "tool_calls"
		}
	}
	return Done{Message: msg, Reasoning: a.reasoning.String(), FinishReason: finish, Usage: a.usageOrEstimate(messages)}
}

// finishCalls fills in what a server may leave out of a tool call.
func finishCalls(calls []*ToolCall) {
	for _, tc := range calls {
		if tc.ID == "" {
			tc.ID = newCallID()
		}
		tc.Type = "function"
		if strings.TrimSpace(tc.Function.Arguments) == "" {
			tc.Function.Arguments = "{}"
		}
	}
}

// Complete runs one non-streaming completion (llm.complete) and returns its text, reasoning and any tool calls.
// The kind defaults to "ask_model". Tools are not offered; use Stream for tool calls.
func (c *Client) Complete(ctx context.Context, ref ModelRef, messages []Message, opts Options) (Result, error) {
	return c.complete(ctx, ref, messages, nil, opts, "ask_model")
}

func (c *Client) complete(ctx context.Context, ref ModelRef, messages []Message, tools []Tool, opts Options, defaultKind string) (Result, error) {
	started := time.Now()
	ep, err := c.endpoint(ref)
	var res Result
	if err == nil {
		if ep.provider == ProviderAnthropic {
			res, err = c.anthropicComplete(ctx, ep, ref, messages, tools, opts)
		} else {
			res, err = c.openaiComplete(ctx, ep, ref, messages, tools, opts)
		}
	}
	if err != nil {
		c.record(ctx, ref, opts.Meta, defaultKind, started, Usage{Estimated: true}, false)
		return Result{}, err
	}
	c.record(ctx, ref, opts.Meta, defaultKind, started, res.Usage, true)
	return res, nil
}

// Collect drains a Stream into its Done event (for callers that don't need the deltas).
func Collect(seq iter.Seq2[Event, error]) (Done, error) {
	for ev, err := range seq {
		if err != nil {
			return Done{}, err
		}
		if d, ok := ev.(Done); ok {
			return d, nil
		}
	}
	return Done{}, errors.New("llm: stream ended without a result")
}
