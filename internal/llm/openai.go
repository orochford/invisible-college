package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
)

// OpenAI-compatible chat completions: the HF router, OpenAI, and self-hosted llama.cpp / vLLM / LM Studio.

type oaWireMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

func oaMessages(msgs []Message) []oaWireMessage {
	out := make([]oaWireMessage, len(msgs))
	for i, m := range msgs {
		out[i] = oaWireMessage{Role: m.Role, Content: m.contentJSON(), ToolCalls: m.ToolCalls,
			ToolCallID: m.ToolCallID, Name: m.Name}
	}
	return out
}

func oaBody(ep endpoint, messages []Message, tools []Tool, opts Options, stream bool) map[string]any {
	body := map[string]any{"model": ep.model, "messages": oaMessages(messages), "temperature": opts.temperature()}
	if stream {
		body["stream"] = true
		if !opts.OmitStreamUsage {
			body["stream_options"] = map[string]any{"include_usage": true}
		}
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if opts.MaxTokens > 0 {
		body["max_tokens"] = opts.MaxTokens
	}
	if opts.ResponseFormat != nil {
		body["response_format"] = opts.ResponseFormat
	}
	for k, v := range opts.Extra {
		body[k] = v
	}
	return body
}

func oaHeaders(ep endpoint) map[string]string {
	if ep.key == "" {
		return nil
	}
	return map[string]string{"Authorization": "Bearer " + ep.key}
}

type oaUsage struct {
	PromptTokens            int `json:"prompt_tokens"`
	CompletionTokens        int `json:"completion_tokens"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *oaUsage) usage() *Usage {
	if u == nil {
		return nil
	}
	out := &Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens}
	if u.CompletionTokensDetails != nil {
		out.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
	return out
}

type oaToolCallDelta struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaChunk struct {
	Choices []struct {
		Delta struct {
			Content          *string           `json:"content"`
			ReasoningContent *string           `json:"reasoning_content"`
			Reasoning        *string           `json:"reasoning"` // vLLM / OpenRouter spelling
			ToolCalls        []oaToolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *oaUsage        `json:"usage"`
	Error json.RawMessage `json:"error"`
}

func (c *Client) openaiStream(ctx context.Context, ep endpoint, ref ModelRef, messages []Message, tools []Tool,
	opts Options, acc *streamAcc, emit func(Event) bool) error {
	resp, err := c.post(ctx, ep, ref, ep.base+"/chat/completions", oaBody(ep, messages, tools, opts, true), oaHeaders(ep))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	byIndex := map[int]*ToolCall{}
	for ev, err := range sseEvents(resp.Body) {
		if err != nil {
			return readErr(ctx, ep, err)
		}
		if ev.data == "[DONE]" {
			break
		}
		var ch oaChunk
		if err := json.Unmarshal([]byte(ev.data), &ch); err != nil {
			return fmt.Errorf("%s %s: bad stream chunk: %w", ep.name, ref.Model, err)
		}
		if len(ch.Error) > 0 && string(ch.Error) != "null" {
			e := apiErrorFromBody(ep, ref, 0, []byte(ev.data))
			var code struct {
				Error struct {
					Code any `json:"code"`
				} `json:"error"`
			}
			if json.Unmarshal([]byte(ev.data), &code) == nil {
				if f, ok := code.Error.Code.(float64); ok {
					e.Status = int(f)
				}
			}
			return e
		}
		if u := ch.Usage.usage(); u != nil {
			acc.usage = u
		}
		if len(ch.Choices) == 0 {
			continue
		}
		ci := ch.Choices[0]
		d := ci.Delta
		thought := d.ReasoningContent
		if thought == nil {
			thought = d.Reasoning
		}
		if thought != nil && *thought != "" {
			acc.reasoning.WriteString(*thought)
			if !emit(ReasoningDelta{*thought}) {
				return nil
			}
		}
		if d.Content != nil && *d.Content != "" {
			acc.text.WriteString(*d.Content)
			if !emit(TextDelta{*d.Content}) {
				return nil
			}
		}
		for _, td := range d.ToolCalls {
			// Deltas carry an index; a server that sends whole calls without one starts a new call per new id.
			var tc *ToolCall
			switch {
			case td.Index != nil:
				tc = byIndex[*td.Index]
			case len(acc.calls) > 0 && (td.ID == "" || td.ID == acc.calls[len(acc.calls)-1].ID):
				tc = acc.calls[len(acc.calls)-1]
			}
			if tc == nil {
				tc = &ToolCall{Type: "function"}
				acc.calls = append(acc.calls, tc)
				if td.Index != nil {
					byIndex[*td.Index] = tc
				}
			}
			if td.ID != "" {
				tc.ID = td.ID
			}
			if td.Function.Name != "" {
				tc.Function.Name += td.Function.Name
			}
			tc.Function.Arguments += td.Function.Arguments
		}
		if ci.FinishReason != nil && *ci.FinishReason != "" {
			acc.finish = *ci.FinishReason
		}
	}
	finishCalls(acc.calls)
	return nil
}

type oaTopLogprob struct {
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
}

type oaResponse struct {
	Choices []struct {
		Message struct {
			Content          *string    `json:"content"`
			ReasoningContent *string    `json:"reasoning_content"`
			Reasoning        *string    `json:"reasoning"`
			ToolCalls        []ToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
		Logprobs     *struct {
			Content []struct {
				Token       string         `json:"token"`
				Logprob     float64        `json:"logprob"`
				TopLogprobs []oaTopLogprob `json:"top_logprobs"`
			} `json:"content"`
		} `json:"logprobs"`
	} `json:"choices"`
	Usage *oaUsage `json:"usage"`
}

func (c *Client) openaiComplete(ctx context.Context, ep endpoint, ref ModelRef, messages []Message, tools []Tool,
	opts Options) (Result, error) {
	resp, err := c.post(ctx, ep, ref, ep.base+"/chat/completions", oaBody(ep, messages, tools, opts, false), oaHeaders(ep))
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return Result{}, readErr(ctx, ep, err)
	}
	var r oaResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return Result{}, fmt.Errorf("%s %s: bad response: %w", ep.name, ref.Model, err)
	}
	if len(r.Choices) == 0 {
		return Result{}, fmt.Errorf("%s %s: response has no choices", ep.name, ref.Model)
	}
	m := r.Choices[0].Message
	res := Result{FinishReason: r.Choices[0].FinishReason}
	if m.Content != nil {
		res.Text = *m.Content
	}
	switch {
	case m.ReasoningContent != nil:
		res.Reasoning = *m.ReasoningContent
	case m.Reasoning != nil:
		res.Reasoning = *m.Reasoning
	}
	calls := make([]*ToolCall, len(m.ToolCalls))
	for i := range m.ToolCalls {
		calls[i] = &m.ToolCalls[i]
	}
	finishCalls(calls)
	res.ToolCalls = m.ToolCalls
	res.Message = Message{Role: "assistant", Content: res.Text, ToolCalls: res.ToolCalls}
	if u := r.Usage.usage(); u != nil {
		res.Usage = *u
	} else {
		in := 0
		for _, msg := range messages {
			in += len([]rune(msg.Text()))
		}
		res.Usage = Usage{PromptTokens: max(1, in/4), CompletionTokens: EstimateTokens(res.Text), Estimated: true}
	}
	return res, nil
}
