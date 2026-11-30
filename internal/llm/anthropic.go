package llm

import (
	"dixie/internal/httperr"

	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Anthropic Messages API. Transcripts stay OpenAI-shaped; this file converts both ways: system messages become
// the top-level system parameter, assistant tool_calls become tool_use blocks, tool messages become tool_result
// blocks, and consecutive turns of the same role (several tool results, or tool results then user text) are
// merged into one turn. response_format json_schema is served as a forced "json_tool_call" tool whose input is
// returned as the text, as LiteLLM did.

const (
	anthropicVersion   = "2023-06-01"
	anthropicMaxTokens = 4096 // LiteLLM's default when the caller sets none
	jsonToolName       = "json_tool_call"
)

type anBlock map[string]any

type anMessage struct {
	Role    string    `json:"role"`
	Content []anBlock `json:"content"`
}

func anthropicURL(base string) string {
	switch {
	case strings.HasSuffix(base, "/v1/messages"):
		return base
	case strings.HasSuffix(base, "/v1"):
		return base + "/messages"
	}
	return base + "/v1/messages"
}

func anImage(url string) anBlock {
	if rest, ok := strings.CutPrefix(url, "data:"); ok {
		meta, data, _ := strings.Cut(rest, ",")
		mediaType, enc, _ := strings.Cut(meta, ";")
		if enc != "base64" {
			data = base64.StdEncoding.EncodeToString([]byte(data))
		}
		return anBlock{"type": "image", "source": map[string]any{"type": "base64", "media_type": mediaType, "data": data}}
	}
	return anBlock{"type": "image", "source": map[string]any{"type": "url", "url": url}}
}

func anUserBlocks(m Message) []anBlock {
	var out []anBlock
	if m.Parts == nil {
		if m.Content != "" {
			out = append(out, anBlock{"type": "text", "text": m.Content})
		}
		return out
	}
	for _, p := range m.Parts {
		switch {
		case p.Type == "text" && p.Text != "":
			out = append(out, anBlock{"type": "text", "text": p.Text})
		case p.Type == "image_url" && p.ImageURL != nil:
			out = append(out, anImage(p.ImageURL.URL))
		}
	}
	return out
}

// toAnthropic converts an OpenAI-shaped transcript to (system blocks, messages).
func toAnthropic(msgs []Message) ([]anBlock, []anMessage) {
	var system []anBlock
	var out []anMessage
	add := func(role string, blocks []anBlock) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			return
		}
		out = append(out, anMessage{Role: role, Content: blocks})
	}
	for _, m := range msgs {
		switch m.Role {
		case "system":
			if t := m.Text(); t != "" {
				system = append(system, anBlock{"type": "text", "text": t})
			}
		case "assistant":
			var blocks []anBlock
			for _, tb := range m.ThinkingBlocks {
				if tb.Type == "redacted_thinking" {
					blocks = append(blocks, anBlock{"type": "redacted_thinking", "data": tb.Data})
				} else {
					blocks = append(blocks, anBlock{"type": "thinking", "thinking": tb.Thinking, "signature": tb.Signature})
				}
			}
			if t := m.Text(); t != "" {
				blocks = append(blocks, anBlock{"type": "text", "text": t})
			}
			for _, tc := range m.ToolCalls {
				input := json.RawMessage(tc.Function.Arguments)
				if v, err := decodeOrdered(input); err != nil {
					input = json.RawMessage("{}")
				} else if _, ok := v.(ordObj); !ok {
					input = json.RawMessage("{}")
				}
				blocks = append(blocks, anBlock{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": input})
			}
			add("assistant", blocks)
		case "tool":
			add("user", []anBlock{{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": m.Text()}})
		default:
			add("user", anUserBlocks(m))
		}
	}
	return system, out
}

// jsonToolSchema returns the input schema for a response_format schema and whether it was wrapped (Anthropic
// tool inputs must be objects, so anything else goes under "values").
func jsonToolSchema(schema json.RawMessage) (json.RawMessage, bool) {
	var probe struct {
		Type any `json:"type"`
	}
	if json.Unmarshal(schema, &probe) == nil && probe.Type == "object" {
		return schema, false
	}
	wrapped, _ := json.Marshal(ordObj{{"type", "object"}, {"properties", ordObj{{"values", schema}}},
		{"required", []any{"values"}}})
	return wrapped, true
}

func anBody(ep endpoint, messages []Message, tools []Tool, opts Options, stream bool) (map[string]any, bool) {
	system, msgs := toAnthropic(messages)
	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = anthropicMaxTokens
	}
	body := map[string]any{"model": ep.model, "max_tokens": maxTokens, "messages": msgs}
	if len(system) > 0 {
		body["system"] = system
	}
	if stream {
		body["stream"] = true
	}
	if opts.ThinkingBudget > 0 {
		body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": opts.ThinkingBudget}
	} else if anthropicSampling(ep.model, opts.temperature()) {
		body["temperature"] = opts.temperature()
	}
	var atools []map[string]any
	for _, t := range tools {
		params := t.Function.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		atools = append(atools, map[string]any{"name": t.Function.Name, "description": t.Function.Description,
			"input_schema": params})
	}
	wrapped := false
	if rf := opts.ResponseFormat; rf != nil && rf.Type == "json_schema" && rf.JSONSchema != nil {
		var schema json.RawMessage
		schema, wrapped = jsonToolSchema(rf.JSONSchema.Schema)
		atools = append(atools, map[string]any{"name": jsonToolName, "description": "Respond with this JSON.",
			"input_schema": schema})
		body["tool_choice"] = map[string]any{"type": "tool", "name": jsonToolName}
		delete(body, "thinking") // a forced tool can't be combined with extended thinking
		if anthropicSampling(ep.model, opts.temperature()) {
			body["temperature"] = opts.temperature()
		}
	}
	if len(atools) > 0 {
		body["tools"] = atools
	}
	return body, wrapped
}

func anHeaders(ep endpoint) map[string]string {
	return map[string]string{"x-api-key": ep.key, "anthropic-version": anthropicVersion}
}

type anUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

func (u anUsage) prompt() int {
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
}

func anFinish(stop string, jsonTool bool) string {
	switch stop {
	case "end_turn", "stop_sequence":
		return "stop"
	case "tool_use":
		if jsonTool {
			return "stop"
		}
		return "tool_calls"
	case "max_tokens":
		return "length"
	}
	return stop
}

// unwrapJSONTool turns the forced tool's input into the reply text.
func unwrapJSONTool(input string, wrapped bool) string {
	if !wrapped {
		return input
	}
	var v struct {
		Values json.RawMessage `json:"values"`
	}
	if json.Unmarshal([]byte(input), &v) == nil && len(v.Values) > 0 {
		return string(v.Values)
	}
	return input
}

type anStreamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message struct {
		Usage anUsage `json:"usage"`
	} `json:"message"`
	ContentBlock struct {
		Type     string `json:"type"`
		ID       string `json:"id"`
		Name     string `json:"name"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
		Data     string `json:"data"`
	} `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
		Signature   string `json:"signature"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *anUsage `json:"usage"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type anOpenBlock struct {
	kind     string // text | thinking | redacted_thinking | tool_use | json
	call     *ToolCall
	thinking int // index into acc.thinking
	json     strings.Builder
}

func (c *Client) anthropicStream(ctx context.Context, ep endpoint, ref ModelRef, messages []Message, tools []Tool,
	opts Options, acc *streamAcc, emit func(Event) bool) error {
	body, wrapped := anBody(ep, messages, tools, opts, true)
	resp, err := c.post(ctx, ep, ref, anthropicURL(ep.base), body, anHeaders(ep))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	jsonTool := opts.ResponseFormat != nil && opts.ResponseFormat.Type == "json_schema"
	blocks := map[int]*anOpenBlock{}
	var u anUsage
	gotUsage := false
	for ev, err := range sseEvents(resp.Body) {
		if err != nil {
			return readErr(ctx, ep, err)
		}
		var e anStreamEvent
		if err := json.Unmarshal([]byte(ev.data), &e); err != nil {
			return fmt.Errorf("anthropic %s: bad stream event: %w", ref.Model, err)
		}
		switch e.Type {
		case "message_start":
			u = e.Message.Usage
			gotUsage = true
		case "content_block_start":
			b := &anOpenBlock{kind: e.ContentBlock.Type}
			switch b.kind {
			case "tool_use":
				if e.ContentBlock.Name == jsonToolName && jsonTool {
					b.kind = "json"
				} else {
					b.call = &ToolCall{ID: e.ContentBlock.ID, Type: "function", Function: FunctionCall{Name: e.ContentBlock.Name}}
					acc.calls = append(acc.calls, b.call)
				}
			case "thinking":
				b.thinking = len(acc.thinking)
				acc.thinking = append(acc.thinking, ThinkingBlock{Type: "thinking"})
				if t := e.ContentBlock.Thinking; t != "" {
					acc.thinking[b.thinking].Thinking += t
					acc.reasoning.WriteString(t)
					if !emit(ReasoningDelta{t}) {
						return nil
					}
				}
			case "redacted_thinking":
				acc.thinking = append(acc.thinking, ThinkingBlock{Type: "redacted_thinking", Data: e.ContentBlock.Data})
			case "text":
				if t := e.ContentBlock.Text; t != "" {
					acc.text.WriteString(t)
					if !emit(TextDelta{t}) {
						return nil
					}
				}
			}
			blocks[e.Index] = b
		case "content_block_delta":
			b := blocks[e.Index]
			if b == nil {
				continue
			}
			switch e.Delta.Type {
			case "text_delta":
				acc.text.WriteString(e.Delta.Text)
				if !emit(TextDelta{e.Delta.Text}) {
					return nil
				}
			case "thinking_delta":
				acc.thinking[b.thinking].Thinking += e.Delta.Thinking
				acc.reasoning.WriteString(e.Delta.Thinking)
				if !emit(ReasoningDelta{e.Delta.Thinking}) {
					return nil
				}
			case "signature_delta":
				if b.kind == "thinking" {
					acc.thinking[b.thinking].Signature += e.Delta.Signature
				}
			case "input_json_delta":
				if b.call != nil {
					b.call.Function.Arguments += e.Delta.PartialJSON
				} else {
					b.json.WriteString(e.Delta.PartialJSON)
				}
			}
		case "content_block_stop":
			if b := blocks[e.Index]; b != nil && b.kind == "json" {
				t := unwrapJSONTool(b.json.String(), wrapped)
				acc.text.WriteString(t)
				if !emit(TextDelta{t}) {
					return nil
				}
			}
		case "message_delta":
			if e.Delta.StopReason != "" {
				acc.finish = anFinish(e.Delta.StopReason, jsonTool)
			}
			if e.Usage != nil {
				u.OutputTokens = e.Usage.OutputTokens
				if e.Usage.InputTokens > 0 {
					u.InputTokens = e.Usage.InputTokens
				}
				gotUsage = true
			}
		case "error":
			ae := &APIError{Provider: ep.name, Model: ref.Model, Status: anthropicErrorStatus(e.Error.Type),
				Type: e.Error.Type, Message: e.Error.Message}
			if ae.Message == "" {
				ae.Message = httperr.Reason(0, []byte(ev.data))
			}
			ae.Hint = httperr.Hint(ep.name, ae.Status, ae.Type, ae.Message)
			Failures.record(ae)
			return ae
		}
	}
	finishCalls(acc.calls)
	if gotUsage {
		acc.usage = &Usage{PromptTokens: u.prompt(), CompletionTokens: u.OutputTokens}
	}
	return nil
}

func (c *Client) anthropicComplete(ctx context.Context, ep endpoint, ref ModelRef, messages []Message, tools []Tool,
	opts Options) (Result, error) {
	body, wrapped := anBody(ep, messages, tools, opts, false)
	resp, err := c.post(ctx, ep, ref, anthropicURL(ep.base), body, anHeaders(ep))
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return Result{}, readErr(ctx, ep, err)
	}
	var r struct {
		Content []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Thinking  string          `json:"thinking"`
			Signature string          `json:"signature"`
			Data      string          `json:"data"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string  `json:"stop_reason"`
		Usage      anUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Result{}, fmt.Errorf("anthropic %s: bad response: %w", ref.Model, err)
	}
	jsonTool := opts.ResponseFormat != nil && opts.ResponseFormat.Type == "json_schema"
	var text, reasoning strings.Builder
	var thinking []ThinkingBlock
	var calls []*ToolCall
	for _, b := range r.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "thinking":
			reasoning.WriteString(b.Thinking)
			thinking = append(thinking, ThinkingBlock{Type: "thinking", Thinking: b.Thinking, Signature: b.Signature})
		case "redacted_thinking":
			thinking = append(thinking, ThinkingBlock{Type: "redacted_thinking", Data: b.Data})
		case "tool_use":
			if jsonTool && b.Name == jsonToolName {
				text.WriteString(unwrapJSONTool(string(b.Input), wrapped))
				continue
			}
			calls = append(calls, &ToolCall{ID: b.ID, Type: "function", Function: FunctionCall{Name: b.Name, Arguments: string(b.Input)}})
		}
	}
	finishCalls(calls)
	res := Result{Text: text.String(), Reasoning: reasoning.String(), FinishReason: anFinish(r.StopReason, jsonTool),
		Usage: Usage{PromptTokens: r.Usage.prompt(), CompletionTokens: r.Usage.OutputTokens}}
	for _, tc := range calls {
		res.ToolCalls = append(res.ToolCalls, *tc)
	}
	res.Message = Message{Role: "assistant", Content: res.Text, ToolCalls: res.ToolCalls, ThinkingBlocks: thinking}
	return res, nil
}

// anthropicNoSampling are the models that removed sampling parameters: the API answers any temperature but 1
// with a 400 ("`temperature` is deprecated for this model"). LiteLLM (drop_params=True, as Dixie set it) left
// temperature out for them (AnthropicModelInfo._supports_sampling_params: the model map's
// supports_sampling_params=false, else these name parts).
var anthropicNoSampling = []string{"fable", "mythos", "opus-4-7", "opus-4.7", "opus_4_7", "opus-4-8", "opus-4.8",
	"opus_4_8", "opus-5", "sonnet-5", "haiku-5"}

// anthropicSampling reports whether a request to this model carries the temperature t.
func anthropicSampling(model string, t float64) bool {
	if t == 1 {
		return true
	}
	m := strings.ToLower(model)
	for _, v := range anthropicNoSampling {
		if strings.Contains(m, v) {
			return false
		}
	}
	return true
}
