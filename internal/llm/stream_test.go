package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

var searchTool = Tool{Type: "function", Function: ToolFunction{Name: "search_knowledge", Description: "Search the library.",
	Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"k":{"type":"integer"}},"required":["query"]}`)}}

func TestOpenAICompatibleStream(t *testing.T) {
	noKeys(t)
	f := newFake(t, sseFile(t, "openai_stream.sse"))
	rec := &memRecorder{}
	c := &Client{Recorder: rec}
	ref := ModelRef{Model: "openai/qwen3.5-4b", APIBase: f.URL + "/v1/", Alias: "offline", ToolMode: "native"}
	msgs := []Message{System("Be brief."), User("Roswell?")}
	evs, err := drain(c.Stream(context.Background(), ref, msgs, []Tool{searchTool},
		Options{MaxTokens: 500, Meta: Meta{Kind: "chat", Agent: "curator", TaskID: 7}}))
	if err != nil {
		t.Fatal(err)
	}

	var text, reasoning strings.Builder
	var calls []ToolCall
	var usage *Usage
	var done *Done
	for i, e := range evs {
		switch v := e.(type) {
		case TextDelta:
			text.WriteString(v.Text)
		case ReasoningDelta:
			reasoning.WriteString(v.Text)
		case ToolCall:
			calls = append(calls, v)
		case Usage:
			usage = &v
		case Done:
			done = &v
			if i != len(evs)-1 {
				t.Error("Done is not the last event")
			}
		}
	}
	if text.String() != "Let me check." || reasoning.String() != "The user wants a search." {
		t.Errorf("text %q reasoning %q", text.String(), reasoning.String())
	}
	want := []ToolCall{
		{ID: "call_abc", Type: "function", Function: FunctionCall{Name: "search_knowledge", Arguments: `{"query": "Roswell 1947"}`}},
		{ID: "call_def", Type: "function", Function: FunctionCall{Name: "list_documents", Arguments: "{}"}},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("tool calls %+v", calls)
	}
	if usage == nil || *usage != (Usage{PromptTokens: 812, CompletionTokens: 64, ReasoningTokens: 21}) {
		t.Errorf("usage %+v", usage)
	}
	if done == nil || done.FinishReason != "tool_calls" || done.Message.Content != "Let me check." ||
		!reflect.DeepEqual(done.Message.ToolCalls, want) || done.Message.Role != "assistant" {
		t.Errorf("done %+v", done)
	}

	r := f.last(t)
	if r.Path != "/v1/chat/completions" {
		t.Errorf("path %s", r.Path)
	}
	if r.Header.Get("Authorization") != "Bearer none" {
		t.Errorf("auth header for a local server without a key: %q", r.Header.Get("Authorization"))
	}
	if r.Body["model"] != "qwen3.5-4b" || r.Body["stream"] != true || r.Body["temperature"] != 0.7 ||
		r.Body["max_tokens"] != 500.0 || get(r.Body, "stream_options", "include_usage") != true {
		t.Errorf("body %s", r.Raw)
	}
	if tools, _ := r.Body["tools"].([]any); len(tools) != 1 || get(tools[0].(map[string]any), "function", "name") != "search_knowledge" {
		t.Errorf("tools %v", r.Body["tools"])
	}

	recs := rec.all()
	if len(recs) != 1 {
		t.Fatalf("%d usage records", len(recs))
	}
	got := recs[0]
	if got.Model != "openai/qwen3.5-4b" || got.Kind != "chat" || got.Agent != "curator" || got.TaskID != 7 ||
		got.PromptTokens != 812 || got.CompletionTokens != 64 || got.ReasoningTokens != 21 || !got.OK || got.Estimated {
		t.Errorf("usage record %+v", got)
	}
}

func TestOpenAIStreamWithoutUsageIsEstimated(t *testing.T) {
	noKeys(t)
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hello there, friend.\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	})
	rec := &memRecorder{}
	c := &Client{Recorder: rec}
	d, err := Collect(c.Stream(context.Background(), ModelRef{Model: "openai/x", APIBase: f.URL}, []Message{User("Say hello please")}, nil, Options{OmitStreamUsage: true}))
	if err != nil {
		t.Fatal(err)
	}
	if d.Message.Content != "Hello there, friend." || !d.Usage.Estimated || d.Usage.CompletionTokens != 5 || d.Usage.PromptTokens != 4 {
		t.Errorf("done %+v", d)
	}
	if _, has := f.last(t).Body["stream_options"]; has {
		t.Error("stream_options sent despite OmitStreamUsage")
	}
	if r := rec.all(); len(r) != 1 || r[0].Kind != "chat" || !r[0].Estimated || !r[0].OK {
		t.Errorf("records %+v", r)
	}
}

func TestHuggingFaceRouter(t *testing.T) {
	noKeys(t)
	t.Setenv("HF_TOKEN", "hf_test_token")
	f := newFake(t, jsonReply(200, map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "42",
			"reasoning_content": "thinking"}, "finish_reason": "stop"}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 3}}))
	rec := &memRecorder{}
	c := &Client{Recorder: rec, HFBase: f.URL + "/v1"}
	ref := ModelRef{Model: "huggingface/baseten/zai-org/GLM-5.3-Flash", Alias: "small"}
	res, err := c.Complete(context.Background(), ref, []Message{User("6*7?")}, Options{Temperature: Temp(0), MaxTokens: 100,
		ResponseFormat: &ResponseFormat{Type: "json_schema", JSONSchema: &JSONSchema{Name: "x", Schema: json.RawMessage(`{"type":"object"}`)}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "42" || res.Reasoning != "thinking" || res.Usage.PromptTokens != 10 || res.FinishReason != "stop" {
		t.Errorf("result %+v", res)
	}
	r := f.last(t)
	if r.Path != "/v1/chat/completions" || r.Body["model"] != "zai-org/GLM-5.3-Flash:baseten" || r.Body["temperature"] != 0.0 ||
		r.Body["stream"] != nil || get(r.Body, "response_format", "json_schema", "name") != "x" {
		t.Errorf("request %s %s", r.Path, r.Raw)
	}
	if r.Header.Get("Authorization") != "Bearer hf_test_token" {
		t.Error("HF token not sent")
	}
	if recs := rec.all(); len(recs) != 1 || recs[0].Kind != "ask_model" || recs[0].CompletionTokens != 3 {
		t.Errorf("records %+v", recs)
	}

	// Two-part names go to the router as is, which picks the provider.
	if got := HFModelID("huggingface/zai-org/GLM-5.3"); got != "zai-org/GLM-5.3" {
		t.Errorf("HFModelID = %s", got)
	}

	// No token: refused before any request, counted as the provider being down, recorded as failed.
	t.Setenv("HF_TOKEN", "")
	n := f.count()
	_, err = c.Complete(context.Background(), ref, []Message{User("hi")}, Options{})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 401 || !strings.Contains(err.Error(), "HF_TOKEN is not set") {
		t.Fatalf("err %v", err)
	}
	if f.count() != n {
		t.Error("request sent without a token")
	}
	if !ProviderDown(err) {
		t.Error("missing key should count as provider down")
	}
	if recs := rec.all(); len(recs) != 2 || recs[1].OK || !recs[1].Estimated {
		t.Errorf("failed call record %+v", recs)
	}
}

func TestEndpoints(t *testing.T) {
	noKeys(t)
	t.Setenv("JEV_API_KEY", "jev-key")
	t.Setenv("OPENAI_API_KEY", "oa-key")
	c := &Client{}
	cases := []struct {
		ref                        ModelRef
		provider, base, model, key string
	}{
		{ModelRef{Model: "anthropic/claude-sonnet-5-5"}, ProviderAnthropic, DefaultAnthropicBase, "claude-sonnet-5-5", ""},
		{ModelRef{Model: "claude-haiku-5-5"}, ProviderAnthropic, DefaultAnthropicBase, "claude-haiku-5-5", ""},
		{ModelRef{Model: "huggingface/novita/meta-llama/Llama-3.1-8B-Instruct"}, ProviderOpenAI, DefaultHFRouterBase, "meta-llama/Llama-3.1-8B-Instruct:novita", ""},
		{ModelRef{Model: "openai/minicpm5-2b", APIBase: "http://127.0.0.1:8081/v1/"}, ProviderOpenAI, "http://127.0.0.1:8081/v1", "minicpm5-2b", "jev-key"},
		{ModelRef{Model: "hosted_vllm/autotrust/JEV-9B", APIBase: "http://gpu:8000/v1"}, ProviderOpenAI, "http://gpu:8000/v1", "autotrust/JEV-9B", "jev-key"},
		{ModelRef{Model: "openai/gpt-4o"}, ProviderOpenAI, DefaultOpenAIBase, "gpt-4o", "oa-key"},
		{ModelRef{Model: "gpt-4o-mini"}, ProviderOpenAI, DefaultOpenAIBase, "gpt-4o-mini", "oa-key"},
		{ModelRef{Model: "groq/llama-3.3-70b-versatile"}, ProviderOpenAI, "https://api.groq.com/openai/v1", "llama-3.3-70b-versatile", ""},
	}
	for _, tc := range cases {
		ep, err := c.endpoint(tc.ref)
		if err != nil {
			t.Errorf("%s: %v", tc.ref.Model, err)
			continue
		}
		if ep.provider != tc.provider || ep.base != tc.base || ep.model != tc.model || ep.key != tc.key {
			t.Errorf("%s: got %s %s %s key=%q", tc.ref.Model, ep.provider, ep.base, ep.model, ep.key)
		}
	}
	if _, err := c.endpoint(ModelRef{Model: "bedrock/x"}); err == nil {
		t.Error("unknown prefix accepted")
	}
	if _, err := c.endpoint(ModelRef{Model: "hosted_vllm/x"}); err == nil {
		t.Error("hosted_vllm without api_base accepted")
	}
	// LiteLLM's env override for the Anthropic endpoint.
	t.Setenv("ANTHROPIC_BASE_URL", "http://proxy:9000/")
	if ep, _ := c.endpoint(ModelRef{Model: "anthropic/claude-sonnet-5-5"}); ep.base != "http://proxy:9000" {
		t.Errorf("ANTHROPIC_BASE_URL ignored: %s", ep.base)
	}
	if anthropicURL("http://proxy:9000") != "http://proxy:9000/v1/messages" || anthropicURL("http://p/v1") != "http://p/v1/messages" {
		t.Error("anthropicURL")
	}
}

func TestAnthropicStream(t *testing.T) {
	noKeys(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	f := newFake(t, sseFile(t, "anthropic_stream.sse"))
	rec := &memRecorder{}
	c := &Client{Recorder: rec, AnthropicBase: f.URL}
	ref := ModelRef{Model: "anthropic/claude-sonnet-5-5", Alias: "claude"}
	msgs := []Message{
		System("You are Dixie."),
		System("Cite sources."),
		User("What happened at Roswell?"),
		{Role: "assistant", Content: "Two searches.", ToolCalls: []ToolCall{
			{ID: "toolu_a", Type: "function", Function: FunctionCall{Name: "search_knowledge", Arguments: `{"query":"Roswell"}`}},
			{ID: "toolu_b", Type: "function", Function: FunctionCall{Name: "list_documents", Arguments: ""}}}},
		ToolResult("toolu_a", "[1] Roswell Daily Record"),
		ToolResult("toolu_b", "3 documents"),
		{Role: "user", Parts: []Part{{Type: "text", Text: "And this scan?"},
			{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/png;base64,iVBORw0KGgo="}}}},
	}
	evs, err := drain(c.Stream(context.Background(), ref, msgs, []Tool{searchTool}, Options{Meta: Meta{Kind: "task"}}))
	if err != nil {
		t.Fatal(err)
	}
	var text, reasoning strings.Builder
	var calls []ToolCall
	var done Done
	for _, e := range evs {
		switch v := e.(type) {
		case TextDelta:
			text.WriteString(v.Text)
		case ReasoningDelta:
			reasoning.WriteString(v.Text)
		case ToolCall:
			calls = append(calls, v)
		case Done:
			done = v
		}
	}
	if text.String() != "Searching now." || reasoning.String() != "I should search the library." {
		t.Errorf("text %q reasoning %q", text.String(), reasoning.String())
	}
	want := []ToolCall{{ID: "toolu_01T1x", Type: "function", Function: FunctionCall{Name: "search_knowledge", Arguments: `{"query": "Roswell", "k": 3}`}}}
	if !reflect.DeepEqual(calls, want) || !reflect.DeepEqual(done.Message.ToolCalls, want) {
		t.Errorf("calls %+v", calls)
	}
	if done.FinishReason != "tool_calls" || done.Usage != (Usage{PromptTokens: 572, CompletionTokens: 89}) {
		t.Errorf("done %+v", done)
	}
	if len(done.Message.ThinkingBlocks) != 1 || done.Message.ThinkingBlocks[0].Signature != "EqQBCgIYAhIM1gbcDa9GJwZA2b3h" ||
		done.Message.ThinkingBlocks[0].Thinking != "I should search the library." {
		t.Errorf("thinking blocks %+v", done.Message.ThinkingBlocks)
	}

	r := f.last(t)
	if r.Path != "/v1/messages" || r.Header.Get("x-api-key") != "sk-ant-test" || r.Header.Get("anthropic-version") != "2023-06-01" {
		t.Errorf("request %s %v", r.Path, r.Header)
	}
	if r.Body["model"] != "claude-sonnet-5-5" || r.Body["max_tokens"] != 4096.0 || r.Body["stream"] != true || r.Body["temperature"] != nil { // sonnet-5-5 takes no temperature (LiteLLM dropped it)
		t.Errorf("body %s", r.Raw)
	}
	wantSystem := `[{"text":"You are Dixie.","type":"text"},{"text":"Cite sources.","type":"text"}]`
	if s, _ := json.Marshal(r.Body["system"]); string(s) != wantSystem {
		t.Errorf("system %s", s)
	}
	wantMsgs := `[{"content":[{"text":"What happened at Roswell?","type":"text"}],"role":"user"},` +
		`{"content":[{"text":"Two searches.","type":"text"},{"id":"toolu_a","input":{"query":"Roswell"},"name":"search_knowledge","type":"tool_use"},` +
		`{"id":"toolu_b","input":{},"name":"list_documents","type":"tool_use"}],"role":"assistant"},` +
		`{"content":[{"content":"[1] Roswell Daily Record","tool_use_id":"toolu_a","type":"tool_result"},` +
		`{"content":"3 documents","tool_use_id":"toolu_b","type":"tool_result"},{"text":"And this scan?","type":"text"},` +
		`{"source":{"data":"iVBORw0KGgo=","media_type":"image/png","type":"base64"},"type":"image"}],"role":"user"}]`
	if s, _ := json.Marshal(r.Body["messages"]); string(s) != wantMsgs {
		t.Errorf("messages\n got %s\nwant %s", s, wantMsgs)
	}
	if tools, _ := r.Body["tools"].([]any); len(tools) != 1 || get(tools[0].(map[string]any), "input_schema", "type") != "object" {
		t.Errorf("tools %v", r.Body["tools"])
	}
	if recs := rec.all(); len(recs) != 1 || recs[0].Kind != "task" || recs[0].PromptTokens != 572 || recs[0].CompletionTokens != 89 {
		t.Errorf("records %+v", recs)
	}

	// The thinking block goes back first in the assistant turn, so a thinking turn with tools can continue.
	_, back := toAnthropic([]Message{User("q"), done.Message, ToolResult("toolu_01T1x", "ok")})
	if b := back[1].Content[0]; b["type"] != "thinking" || b["signature"] != "EqQBCgIYAhIM1gbcDa9GJwZA2b3h" {
		t.Errorf("thinking not replayed: %+v", back[1].Content)
	}
}

func TestAnthropicCompleteJSONSchema(t *testing.T) {
	noKeys(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	f := newFake(t, jsonReply(200, map[string]any{
		"content":     []any{map[string]any{"type": "tool_use", "id": "toolu_1", "name": "json_tool_call", "input": map[string]any{"values": []any{1, 2}}}},
		"stop_reason": "tool_use",
		"usage":       map[string]any{"input_tokens": 20, "output_tokens": 5}}))
	c := &Client{Recorder: &memRecorder{}, AnthropicBase: f.URL}
	res, err := c.Complete(context.Background(), Ref("anthropic/claude-haiku-5-5"), []Message{User("two numbers")},
		Options{MaxTokens: 50, ResponseFormat: &ResponseFormat{Type: "json_schema", JSONSchema: &JSONSchema{Name: "n",
			Schema: json.RawMessage(`{"type":"array","items":{"type":"integer"}}`)}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "[1,2]" || res.FinishReason != "stop" || len(res.ToolCalls) != 0 || res.Usage.PromptTokens != 20 {
		t.Errorf("result %+v", res)
	}
	r := f.last(t)
	if get(r.Body, "tool_choice", "name") != "json_tool_call" || r.Body["stream"] != nil {
		t.Errorf("body %s", r.Raw)
	}
	tools := r.Body["tools"].([]any)
	if get(tools[0].(map[string]any), "input_schema", "properties", "values", "type") != "array" {
		t.Errorf("non-object schema not wrapped: %s", r.Raw)
	}
}

func TestMessageJSON(t *testing.T) {
	in := `[{"role":"system","content":"s"},{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"http://x/y.png"}}]},
	{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
	{"role":"tool","tool_call_id":"c1","content":"out"}]`
	var msgs []Message
	if err := json.Unmarshal([]byte(in), &msgs); err != nil {
		t.Fatal(err)
	}
	if msgs[1].Parts[1].ImageURL.URL != "http://x/y.png" || msgs[2].Content != "" || msgs[2].ToolCalls[0].ID != "c1" || msgs[3].ToolCallID != "c1" {
		t.Errorf("decoded %+v", msgs)
	}
	out, _ := json.Marshal(msgs)
	want := `[{"role":"system","content":"s"},{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"http://x/y.png"}}]},` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},` +
		`{"role":"tool","content":"out","tool_call_id":"c1"}]`
	if string(out) != want {
		t.Errorf("encoded\n got %s\nwant %s", out, want)
	}
}

func TestStreamConsumerStopsEarly(t *testing.T) {
	noKeys(t)
	f := newFake(t, sseFile(t, "openai_stream.sse"))
	rec := &memRecorder{}
	c := &Client{Recorder: rec}
	for ev, err := range c.Stream(context.Background(), ModelRef{Model: "openai/x", APIBase: f.URL}, []Message{User("q")}, nil, Options{}) {
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := ev.(TextDelta); ok {
			break
		}
	}
	if r := rec.all(); len(r) != 1 || !r[0].OK {
		t.Errorf("early stop records %+v", r)
	}
}
