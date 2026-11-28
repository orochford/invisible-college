package llm

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
)

// golden is produced by the Python code itself (dixie.agent_loop._json_mode_messages and _json_step's schema).
type golden struct {
	Tools    []Tool    `json:"tools"`
	Messages []Message `json:"messages"`
	Out      []Message `json:"out"`
	Schema   string    `json:"schema"`
}

func loadGolden(t *testing.T) golden {
	raw, err := os.ReadFile("testdata/jsonmode_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestJSONModeMessagesMatchPython(t *testing.T) {
	g := loadGolden(t)
	got := JSONModeMessages(g.Messages, g.Tools)
	if len(got) != len(g.Out) {
		t.Fatalf("%d messages, want %d", len(got), len(g.Out))
	}
	for i := range got {
		if got[i].Role != g.Out[i].Role || got[i].Content != g.Out[i].Content {
			t.Errorf("message %d\n got %s %q\nwant %s %q", i, got[i].Role, got[i].Content, g.Out[i].Role, g.Out[i].Content)
		}
	}
}

func TestJSONModeSchemaMatchesPython(t *testing.T) {
	g := loadGolden(t)
	// Compare with key order: both re-serialised through the same ordered writer.
	gv, err := decodeOrdered(JSONModeSchema(g.Tools))
	if err != nil {
		t.Fatal(err)
	}
	pv, _ := decodeOrdered([]byte(g.Schema))
	if pyDumps(gv) != pyDumps(pv) {
		t.Errorf("schema\n got %s\nwant %s", pyDumps(gv), pyDumps(pv))
	}
}

func TestJSONModeStep(t *testing.T) {
	noKeys(t)
	replies := []string{
		`{"thought": "need the library", "action": "search_knowledge", "args": {"query": "Roswell", "k": 3}}`,
		`{"thought": "done", "action": "final", "answer": "It was a balloon."}`,
		`not json at all`,
		`{"thought": "hmm", "action": "rm_rf", "args": {}}`,
	}
	n := 0
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply := replies[n]
		n++
		jsonReply(200, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": reply}}},
			"usage": map[string]any{"prompt_tokens": 300, "completion_tokens": 30}})(w, nil, nil)
	})
	rec := &memRecorder{}
	c := &Client{Recorder: rec}
	ref := ModelRef{Model: "openai/phi-4-mini", APIBase: f.URL, Alias: "phi", ToolMode: "json"}
	msgs := []Message{System("You are the admin."), User("Roswell?")}

	// 1. a tool call: ToolCall event, then Usage and Done carrying the thought as content
	evs, err := drain(c.Stream(context.Background(), ref, msgs, []Tool{searchTool}, Options{Temperature: Temp(0.2), Meta: Meta{Kind: "chat", Agent: "admin"}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 3 {
		t.Fatalf("events %+v", evs)
	}
	call, ok := evs[0].(ToolCall)
	if !ok || call.Function.Name != "search_knowledge" || call.Function.Arguments != `{"query": "Roswell", "k": 3}` ||
		!strings.HasPrefix(call.ID, "call_") || len(call.ID) != 13 {
		t.Errorf("call %+v", evs[0])
	}
	done := evs[2].(Done)
	if done.Message.Content != "need the library" || len(done.Message.ToolCalls) != 1 || done.FinishReason != "tool_calls" {
		t.Errorf("done %+v", done)
	}
	r := f.last(t)
	if r.Body["max_tokens"] != 1024.0 || r.Body["temperature"] != 0.2 || r.Body["stream"] != nil || r.Body["tools"] != nil {
		t.Errorf("body %s", r.Raw)
	}
	if get(r.Body, "response_format", "type") != "json_schema" || get(r.Body, "response_format", "json_schema", "name") != "action" {
		t.Errorf("response_format %v", r.Body["response_format"])
	}
	anyOf, _ := get(r.Body, "response_format", "json_schema", "schema", "anyOf").([]any)
	if len(anyOf) != 2 {
		t.Errorf("anyOf branches: %d", len(anyOf))
	}
	// The schema keeps property order on the wire (llama.cpp generates in schema order).
	if !strings.Contains(string(r.Raw), `"properties":{"thought":{"type":"string"},"action":{"const":"search_knowledge"},"args":{"type":"object","properties":{"query"`) {
		t.Errorf("schema order lost: %s", r.Raw)
	}
	sys := get(r.Body, "messages").([]any)[0].(map[string]any)["content"].(string)
	if !strings.HasPrefix(sys, "You are the admin.\n\nYou act by replying with ONE JSON object") ||
		!strings.HasSuffix(sys, "- search_knowledge(query: string, k?: integer): Search the library.") {
		t.Errorf("system prompt %q", sys)
	}

	// 2. the final answer: a TextDelta with the answer
	msgs = append(msgs, done.Message, ToolResult(call.ID, "[1] Roswell"))
	evs, err = drain(c.Stream(context.Background(), ref, msgs, []Tool{searchTool}, Options{}))
	if err != nil {
		t.Fatal(err)
	}
	if td, ok := evs[0].(TextDelta); !ok || td.Text != "It was a balloon." {
		t.Errorf("final %+v", evs)
	}
	sent := get(f.last(t).Body, "messages").([]any)
	if c := sent[2].(map[string]any)["content"]; c != `{"thought": "need the library", "action": "search_knowledge", "args": {"query": "Roswell", "k": 3}}` {
		t.Errorf("assistant turn rewritten as %q", c)
	}
	if c := sent[3].(map[string]any); c["role"] != "user" || c["content"] != "TOOL RESULT:\n[1] Roswell" {
		t.Errorf("tool turn rewritten as %v", c)
	}

	// 3. unparsable reply and 4. unknown tool: both are final answers
	d, _ := Collect(c.Stream(context.Background(), ref, msgs, []Tool{searchTool}, Options{}))
	if d.Message.Content != "not json at all" || len(d.Message.ToolCalls) != 0 {
		t.Errorf("unparsable: %+v", d)
	}
	d, _ = Collect(c.Stream(context.Background(), ref, msgs, []Tool{searchTool}, Options{}))
	if d.Message.Content != "hmm" || len(d.Message.ToolCalls) != 0 {
		t.Errorf("unknown tool: %+v", d)
	}
	if recs := rec.all(); len(recs) != 4 || recs[0].Kind != "chat" || recs[0].Agent != "admin" || recs[0].PromptTokens != 300 {
		t.Errorf("records %+v", recs)
	}

	// Without tools a json-mode model streams normally.
	f2 := newFake(t, sseFile(t, "openai_stream.sse"))
	ref.APIBase = f2.URL
	if _, err := Collect(c.Stream(context.Background(), ref, msgs, nil, Options{})); err != nil || f2.last(t).Body["stream"] != true {
		t.Errorf("tool-less json-mode call did not stream: %v", err)
	}
}

func TestParseJSONAction(t *testing.T) {
	tools := []Tool{searchTool}
	if c, txt := ParseJSONAction(`{"action":"search_knowledge"}`, tools); c == nil || c.Function.Arguments != "{}" || txt != "" {
		t.Errorf("missing args: %+v %q", c, txt)
	}
	if c, txt := ParseJSONAction(`{"action":"final","thought":"only a thought"}`, tools); c != nil || txt != "only a thought" {
		t.Errorf("thought fallback: %q", txt)
	}
	if c, txt := ParseJSONAction(``, tools); c != nil || txt != "{}" {
		t.Errorf("empty reply: %q", txt)
	}
	if c, txt := ParseJSONAction(`[1,2]`, tools); c != nil || txt != "[1,2]" {
		t.Errorf("array reply: %q", txt)
	}
}

func TestPyDumps(t *testing.T) {
	v, _ := decodeOrdered([]byte(`{"b": "\u00e9\u2014\ud83d\ude00\n\"<&>", "a": [1, 2.50, 1e-7, 1e16, 100000.0, -0.0, true, null, {}], "z": []}`))
	want := `{"b": "\u00e9\u2014\ud83d\ude00\n\"<&>", "a": [1, 2.5, 1e-07, 1e+16, 100000.0, -0.0, true, null, {}], "z": []}`
	if got := pyDumps(v); got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
}

func TestDecide(t *testing.T) {
	noKeys(t)
	t.Setenv("HF_TOKEN", "hf_x")
	logprobs := func(tops []map[string]any) map[string]any {
		return map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "B"},
			"logprobs": map[string]any{"content": []any{map[string]any{"token": "B", "logprob": -0.1, "top_logprobs": tops}}}}},
			"usage": map[string]any{"prompt_tokens": 90, "completion_tokens": 1}}
	}
	tops := []map[string]any{{"token": "B", "logprob": -0.2}, {"token": " A", "logprob": -1.9}, {"token": "B", "logprob": -5.0},
		{"token": "Z", "logprob": -4.0}}
	f := newFake(t, jsonReply(200, logprobs(tops)))
	rec := &memRecorder{}
	c := &Client{Recorder: rec, HFBase: f.URL}
	msgs := DecisionMessages("It is raining.", "Take an umbrella?", []string{"no", "yes", "maybe"}, "direct")
	if !strings.HasSuffix(msgs[1].Content, "Allowed options:\nA. no\nB. yes\nC. maybe\n\nReply with exactly one option letter from: A, B, C.") {
		t.Errorf("prompt %q", msgs[1].Content)
	}

	// Local server: grammar pins the token to the labels.
	local := ModelRef{Model: "openai/minicpm5-2b", APIBase: f.URL + "/v1", Alias: "jev"}
	probs, err := c.Decide(context.Background(), local, msgs, 3, Meta{Agent: "curator"})
	if err != nil {
		t.Fatal(err)
	}
	// Softmax over A=-1.9, B=-0.2 (first occurrence), C=floor (min -5.0 minus 2).
	ea, eb, ec := math.Exp(-1.9), math.Exp(-0.2), math.Exp(-7.0)
	want := []float64{ea / (ea + eb + ec), eb / (ea + eb + ec), ec / (ea + eb + ec)}
	for i := range want {
		if math.Abs(probs[i]-want[i]) > 1e-12 {
			t.Errorf("probs %v want %v", probs, want)
			break
		}
	}
	r := f.last(t)
	if r.Path != "/v1/chat/completions" || r.Body["model"] != "minicpm5-2b" || r.Body["max_tokens"] != 1.0 || r.Body["temperature"] != 1.0 ||
		r.Body["logprobs"] != true || r.Body["top_logprobs"] != 20.0 || r.Body["grammar"] != `root ::= "A" | "B" | "C"` ||
		get(r.Body, "chat_template_kwargs", "enable_thinking") != false {
		t.Errorf("body %s", r.Raw)
	}
	if recs := rec.all(); len(recs) != 1 || recs[0].Kind != "decide" || recs[0].Agent != "curator" || recs[0].PromptTokens != 90 || !recs[0].OK {
		t.Errorf("records %+v", recs)
	}

	// HF router: model id with provider suffix, no grammar.
	hf := ModelRef{Model: "huggingface/novita/meta-llama/Llama-3.1-8B-Instruct", Alias: "decider"}
	if _, err := c.Decide(context.Background(), hf, msgs, 3, Meta{}); err != nil {
		t.Fatal(err)
	}
	r = f.last(t)
	if r.Body["model"] != "meta-llama/Llama-3.1-8B-Instruct:novita" || r.Body["grammar"] != nil || r.Header.Get("Authorization") != "Bearer hf_x" {
		t.Errorf("hf body %s", r.Raw)
	}

	// No logprob endpoint: Anthropic and hosted OpenAI fall back without a call.
	n := f.count()
	for _, ref := range []ModelRef{Ref("anthropic/claude-haiku-5-5"), Ref("openai/gpt-4o")} {
		if _, err := c.Decide(context.Background(), ref, msgs, 3, Meta{}); err != ErrNoLogprobs {
			t.Errorf("%s: %v", ref.Model, err)
		}
	}
	if f.count() != n {
		t.Error("request sent for a model without logprobs")
	}

	// No option letter among the top tokens.
	f2 := newFake(t, jsonReply(200, logprobs([]map[string]any{{"token": "Yes", "logprob": -0.1}})))
	if _, err := c.Decide(context.Background(), ModelRef{Model: "openai/x", APIBase: f2.URL}, msgs, 3, Meta{}); err != ErrNoLogprobs {
		t.Errorf("no labels: %v", err)
	}
	// HTTP error: an error (caller falls back) and a failed usage row.
	f3 := newFake(t, jsonReply(500, `{"error":{"message":"boom"}}`))
	before := len(rec.all())
	if _, err := c.Decide(context.Background(), ModelRef{Model: "openai/x", APIBase: f3.URL}, msgs, 3, Meta{}); err == nil {
		t.Error("500 accepted")
	}
	if recs := rec.all(); len(recs) != before+1 || recs[before].OK {
		t.Errorf("failed decide not recorded: %+v", recs[before:])
	}
}

func TestDecisionMessagesGeneration(t *testing.T) {
	m := DecisionMessages("s", "q", []string{"x", "y"}, "generation")
	if m[0].Content != decideSystem || !strings.Contains(m[1].Content, `{"A: Route north": 0.65, "B: Route south": 0.35}`) ||
		!reflect.DeepEqual(m[0].Role, "system") {
		t.Errorf("%+v", m)
	}
}
