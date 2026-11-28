package llm

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
)

// JSON tool mode, for models without native tool calling (alias tool_mode=json): the transcript is rewritten to
// plain text with a protocol appended to the system prompt, and the reply is constrained by a json_schema
// response_format with one anyOf branch per tool plus a final-answer branch. Port of agent_loop._json_mode_messages
// and _json_step; the prompt text is verbatim.

const jsonProtocolHead = "\n\nYou act by replying with ONE JSON object and nothing else.\n" +
	`To use a tool: {"thought": "<why>", "action": "<tool name>", "args": {...}}` + "\n" +
	`To answer the user: {"thought": "<why>", "action": "final", "answer": "<your answer in Markdown>"}` + "\n" +
	"Use a tool whenever you need facts about the system; never invent command output.\n" +
	"Available tools:\n"

// JSONModeMaxTokens is the fixed reply budget of a JSON-mode step (Python passed max_tokens=1024).
const JSONModeMaxTokens = 1024

func toolParams(t Tool) ordObj {
	if len(t.Function.Parameters) > 0 {
		if v, err := decodeOrdered(t.Function.Parameters); err == nil {
			if o, ok := v.(ordObj); ok {
				return o
			}
		}
	}
	return ordObj{{"type", "object"}, {"properties", ordObj{}}}
}

// pyTypeLabel is str(v.get('type', 'any')) for a property schema.
func pyTypeLabel(prop any) string {
	o, _ := prop.(ordObj)
	t, ok := o.get("type")
	if !ok {
		return "any"
	}
	switch tv := t.(type) {
	case string:
		return tv
	case []any:
		parts := make([]string, len(tv))
		for i, x := range tv {
			if s, ok := x.(string); ok {
				parts[i] = "'" + s + "'"
			} else {
				parts[i] = pyDumps(x)
			}
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return pyDumps(t)
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// jsonModeTools is the "Available tools" list: "- name(arg: type, opt?: type): description[:140]".
func jsonModeTools(tools []Tool) string {
	lines := make([]string, 0, len(tools))
	for _, t := range tools {
		p := toolParams(t)
		props, _ := p.get("properties")
		po, _ := props.(ordObj)
		req := map[string]bool{}
		if r, ok := p.get("required"); ok {
			if ra, ok := r.([]any); ok {
				for _, x := range ra {
					if s, ok := x.(string); ok {
						req[s] = true
					}
				}
			}
		}
		args := make([]string, 0, len(po))
		for _, kv := range po {
			opt := "?"
			if req[kv.Key] {
				opt = ""
			}
			args = append(args, kv.Key+opt+": "+pyTypeLabel(kv.Val))
		}
		lines = append(lines, "- "+t.Function.Name+"("+strings.Join(args, ", ")+"): "+truncRunes(t.Function.Description, 140))
	}
	return strings.Join(lines, "\n")
}

// JSONModeMessages rewrites an OpenAI-style transcript for a model without native tool calling.
func JSONModeMessages(messages []Message, tools []Tool) []Message {
	protocol := jsonProtocolHead + jsonModeTools(tools)
	out := make([]Message, 0, len(messages))
	for _, m := range messages {
		switch {
		case m.Role == "system":
			out = append(out, Message{Role: "system", Content: m.Text() + protocol})
		case m.Role == "tool":
			out = append(out, Message{Role: "user", Content: "TOOL RESULT:\n" + m.Text()})
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			tc := m.ToolCalls[0].Function
			argsRaw := tc.Arguments
			if argsRaw == "" {
				argsRaw = "{}"
			}
			args, err := decodeOrdered([]byte(argsRaw))
			if err != nil {
				args = ordObj{}
			}
			out = append(out, Message{Role: "assistant", Content: pyDumps(ordObj{
				{"thought", m.Text()}, {"action", tc.Name}, {"args", args}})})
		default:
			out = append(out, Message{Role: m.Role, Content: m.Content, Parts: m.Parts})
		}
	}
	return out
}

// JSONModeSchema is the anyOf schema: one branch per tool pinning its exact argument names and types, then final.
func JSONModeSchema(tools []Tool) json.RawMessage {
	branches := make([]any, 0, len(tools)+1)
	for _, t := range tools {
		args := append(ordObj{}, toolParams(t)...).set("additionalProperties", false)
		branches = append(branches, ordObj{
			{"type", "object"},
			{"properties", ordObj{
				{"thought", ordObj{{"type", "string"}}},
				{"action", ordObj{{"const", t.Function.Name}}},
				{"args", args}}},
			{"required", []any{"thought", "action", "args"}},
			{"additionalProperties", false}})
	}
	branches = append(branches, ordObj{
		{"type", "object"},
		{"properties", ordObj{
			{"thought", ordObj{{"type", "string"}}},
			{"action", ordObj{{"const", "final"}}},
			{"answer", ordObj{{"type", "string"}}}}},
		{"required", []any{"thought", "action", "answer"}},
		{"additionalProperties", false}})
	raw, _ := json.Marshal(ordObj{{"anyOf", branches}})
	return raw
}

// ParseJSONAction turns a JSON-mode reply into either a tool call (call != nil, text = the thought) or the final
// answer text: an unparsable reply, action "final" or an unknown action is a final answer (answer, else thought,
// else the raw reply).
func ParseJSONAction(raw string, tools []Tool) (call *ToolCall, text string) {
	if raw == "" {
		raw = "{}"
	}
	v, err := decodeOrdered([]byte(raw))
	data, isObj := v.(ordObj)
	if err != nil || !isObj {
		return nil, raw
	}
	str := func(k string) string {
		x, _ := data.get(k)
		s, _ := x.(string)
		return s
	}
	action := "final"
	if a, ok := data.get("action"); ok {
		action, _ = a.(string) // a non-string action is no tool name: final
	}
	known := false
	for _, t := range tools {
		if t.Function.Name == action {
			known = true
		}
	}
	if action == "final" || !known {
		return nil, firstNonEmpty(str("answer"), str("thought"), raw)
	}
	args, _ := data.get("args")
	if pyFalsy(args) {
		args = ordObj{}
	}
	return &ToolCall{ID: newCallID(), Type: "function", Function: FunctionCall{Name: action, Arguments: pyDumps(args)}},
		str("thought")
}

func pyFalsy(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case bool:
		return !t
	case string:
		return t == ""
	case ordObj:
		return len(t) == 0
	case []any:
		return len(t) == 0
	case json.Number:
		f, _ := t.Float64()
		return f == 0
	}
	return false
}

func (c *Client) jsonStep(ctx context.Context, ref ModelRef, messages []Message, tools []Tool, opts Options) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		o := opts
		if o.MaxTokens == 0 {
			o.MaxTokens = JSONModeMaxTokens
		}
		o.ResponseFormat = &ResponseFormat{Type: "json_schema", JSONSchema: &JSONSchema{Name: "action", Schema: JSONModeSchema(tools)}}
		res, err := c.complete(ctx, ref, JSONModeMessages(messages, tools), nil, o, "chat")
		if err != nil {
			yield(nil, err)
			return
		}
		if res.Reasoning != "" && !yield(ReasoningDelta{res.Reasoning}, nil) {
			return
		}
		call, text := ParseJSONAction(res.Text, tools)
		done := Done{Message: Message{Role: "assistant", Content: text}, Reasoning: res.Reasoning, Usage: res.Usage,
			FinishReason: "stop"}
		if call != nil {
			done.Message.ToolCalls = []ToolCall{*call}
			done.FinishReason = "tool_calls"
			if !yield(*call, nil) {
				return
			}
		} else if !yield(TextDelta{text}, nil) {
			return
		}
		if !yield(res.Usage, nil) {
			return
		}
		yield(done, nil)
	}
}
