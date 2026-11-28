// Package llm is Dixie's model client: alias resolution, streaming chat with tools, JSON tool mode, plain
// completions, option-logprob decisions, usage accounting and the hosted-provider breaker. It replaces the Python
// layer built on LiteLLM (dixie/llm.py, agent_loop._stream_step/_json_step, usage.py, tools._decide_direct).
//
// Transcripts are OpenAI-shaped (role system/user/assistant/tool, tool_calls, tool_call_id), as Dixie stores
// them. The Anthropic provider converts to and from the Messages API internally.
package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Message is one OpenAI-style chat message. Content is plain text; Parts, when non-nil, replaces it with a
// content array (text and image_url parts, as the vision calls send).
type Message struct {
	Role       string
	Content    string
	Parts      []Part
	ToolCalls  []ToolCall
	ToolCallID string
	Name       string
	// ThinkingBlocks are Anthropic thinking blocks (with signatures) from an assistant turn. Anthropic needs them
	// sent back when a thinking turn called tools; other providers ignore them. Stored as "thinking_blocks", the
	// key LiteLLM uses.
	ThinkingBlocks []ThinkingBlock
}

// Part is one element of a content array.
type Part struct {
	Type     string    `json:"type"` // text | image_url
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type ThinkingBlock struct {
	Type      string `json:"type"` // thinking | redacted_thinking
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
}

// ToolCall is an assistant tool call in OpenAI shape. It is also the streaming event for a completed call.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"` // "function"
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON text; "{}" when the model sent none
}

// Tool is an OpenAI-style tool schema: {"type":"function","function":{name, description, parameters}}.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// Text messages, for brevity at call sites.
func System(s string) Message    { return Message{Role: "system", Content: s} }
func User(s string) Message      { return Message{Role: "user", Content: s} }
func Assistant(s string) Message { return Message{Role: "assistant", Content: s} }
func ToolResult(id, output string) Message {
	return Message{Role: "tool", ToolCallID: id, Content: output}
}

// Text is the message's text: Content, or the text parts joined.
func (m Message) Text() string {
	if m.Parts == nil {
		return m.Content
	}
	var b bytes.Buffer
	for _, p := range m.Parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

type messageJSON struct {
	Role           string          `json:"role"`
	Content        json.RawMessage `json:"content"`
	ToolCalls      []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID     string          `json:"tool_call_id,omitempty"`
	Name           string          `json:"name,omitempty"`
	ThinkingBlocks []ThinkingBlock `json:"thinking_blocks,omitempty"`
}

func (m Message) contentJSON() json.RawMessage {
	var raw []byte
	if m.Parts != nil {
		raw, _ = json.Marshal(m.Parts)
	} else {
		raw, _ = json.Marshal(m.Content)
	}
	return raw
}

// MarshalJSON writes the transcript form (OpenAI shape plus thinking_blocks).
func (m Message) MarshalJSON() ([]byte, error) {
	return json.Marshal(messageJSON{Role: m.Role, Content: m.contentJSON(), ToolCalls: m.ToolCalls,
		ToolCallID: m.ToolCallID, Name: m.Name, ThinkingBlocks: m.ThinkingBlocks})
}

// UnmarshalJSON accepts content as a string, null or a parts array.
func (m *Message) UnmarshalJSON(data []byte) error {
	var j messageJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return err
	}
	*m = Message{Role: j.Role, ToolCalls: j.ToolCalls, ToolCallID: j.ToolCallID, Name: j.Name,
		ThinkingBlocks: j.ThinkingBlocks}
	c := bytes.TrimSpace(j.Content)
	switch {
	case len(c) == 0 || string(c) == "null":
	case c[0] == '"':
		return json.Unmarshal(c, &m.Content)
	case c[0] == '[':
		m.Parts = []Part{}
		return json.Unmarshal(c, &m.Parts)
	default:
		return fmt.Errorf("message content must be a string or an array")
	}
	return nil
}

// ResponseFormat is OpenAI's response_format. Only json_schema (and json_object) are used by Dixie.
type ResponseFormat struct {
	Type       string      `json:"type"` // json_schema | json_object
	JSONSchema *JSONSchema `json:"json_schema,omitempty"`
}

type JSONSchema struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
	Strict *bool           `json:"strict,omitempty"`
}

// Meta says what a call is for, for the llm_usage row.
type Meta struct {
	Kind   string // chat | task | delegate | ask_model | decide | ask | a job name (news_score, dossier...)
	Agent  string // "" = NULL
	TaskID int    // 0 = NULL
}

// Options for Stream and Complete. The zero value is LiteLLM's defaults as Dixie called it.
type Options struct {
	// Temperature; nil means 0.7, the default of every Python entry point (stream_chat, complete, run_agent).
	Temperature *float64
	// MaxTokens; 0 leaves it to the provider (Anthropic needs one: 4096, LiteLLM's default).
	MaxTokens      int
	ResponseFormat *ResponseFormat
	// OmitStreamUsage stops Stream sending stream_options {"include_usage": true}, which Python always sent.
	OmitStreamUsage bool
	// ThinkingBudget enables Anthropic extended thinking with this many budget tokens (then temperature is not
	// sent, as the API requires). Python never enabled it; it is here so thinking blocks can be used.
	ThinkingBudget int
	// Extra fields merged into an OpenAI-compatible request body (e.g. chat_template_kwargs). Ignored by Anthropic.
	Extra map[string]any
	Meta  Meta
}

// Temp returns a pointer for Options.Temperature.
func Temp(t float64) *float64 { return &t }

func (o Options) temperature() float64 {
	if o.Temperature == nil {
		return 0.7
	}
	return *o.Temperature
}

// Event is one item from Stream: TextDelta, ReasoningDelta, ToolCall, Usage or Done (always last on success).
type Event interface{ isEvent() }

type TextDelta struct{ Text string }

// ReasoningDelta is reasoning text: reasoning_content from OpenAI-compatible servers, thinking from Anthropic.
type ReasoningDelta struct{ Text string }

// Usage is the token count of one call. Estimated is set when the provider returned no usage and the counts
// were approximated from the text (len/4).
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	ReasoningTokens  int
	Estimated        bool
}

// Done ends a successful stream with the assembled assistant message, ready to append to the transcript.
type Done struct {
	Message      Message
	Reasoning    string
	FinishReason string // stop | tool_calls | length | ... (Anthropic stop reasons mapped to these)
	Usage        Usage
}

func (TextDelta) isEvent()      {}
func (ReasoningDelta) isEvent() {}
func (ToolCall) isEvent()       {}
func (Usage) isEvent()          {}
func (Done) isEvent()           {}

// Result is a non-streaming completion.
type Result struct {
	Text         string
	Reasoning    string
	ToolCalls    []ToolCall
	Message      Message
	FinishReason string
	Usage        Usage
}
