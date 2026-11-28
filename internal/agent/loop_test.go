package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"dixie/internal/llm"
)

func TestMultiStepToolRun(t *testing.T) {
	noKeys(t)
	m := newLLM(t,
		turn{reasoning: "Need the library.", text: []string{"Let me ", "look."}, calls: [][2]string{
			{"search_knowledge", `{"query": "Socorro 1964", "top_k": 3}`}}},
		turn{calls: [][2]string{{"read_document", `{"document_id": 42}`}, {"search_knowledge", `{"query":"Zamora"}`}}},
		turn{text: []string{"Zamora saw ", "an egg-shaped craft [1]."}},
	)
	b := newBridge(t, nil)
	rec := &memRecorder{}
	deps := Deps{LLM: &llm.Client{Recorder: rec}, Registry: registry(t, b), Fallback: &Fallback{}}
	msgs := []llm.Message{llm.System("sys"), llm.User("What happened at Socorro?")}
	evs, err := collect(t, Run(context.Background(), deps, researcher, msgs, Options{Model: m.ref(), Kind: "task", TaskID: 9,
		Collections: []int64{4}, Scope: "example.org", DefaultModel: "big", MaxSteps: 5, Overrides: Overrides{}}))
	if err != nil {
		t.Fatal(err)
	}

	var kinds []string
	var calls []ToolCall
	var results []ToolResult
	for _, e := range evs {
		switch v := e.(type) {
		case TextDelta:
			kinds = append(kinds, "text")
		case ReasoningDelta:
			kinds = append(kinds, "think")
		case ToolCall:
			kinds = append(kinds, "call")
			calls = append(calls, v)
		case ToolResult:
			kinds = append(kinds, "result")
			results = append(results, v)
		case Final:
			kinds = append(kinds, "final")
		}
	}
	want := []string{"think", "text", "text", "call", "result", "call", "result", "call", "result", "text", "text", "final"}
	if !reflect.DeepEqual(kinds, want) {
		t.Errorf("events %v", kinds)
	}
	if len(calls) != 3 || calls[0].Label != "search_knowledge(query=Socorro 1964)" ||
		calls[1].Label != "read_document(document_id=42)" || calls[2].Label != "search_knowledge(query=Zamora)" {
		t.Errorf("labels %+v", calls)
	}
	if calls[0].Args["top_k"] != 3.0 || calls[0].ID != results[0].ID || !results[0].OK || results[0].Output != "result of search_knowledge" {
		t.Errorf("call/result %+v %+v", calls[0], results[0])
	}
	f := finalOf(t, evs)
	if f.Text != "Zamora saw an egg-shaped craft [1]." || f.FullText != "Let me look.\n\nZamora saw an egg-shaped craft [1]." ||
		f.Steps != 3 || f.BudgetHit {
		t.Errorf("final %+v", f)
	}
	// transcript: system, user, assistant(tool call), tool, assistant(2 calls), tool, tool, assistant
	roles := []string{}
	for _, x := range f.Messages {
		roles = append(roles, x.Role)
	}
	if !reflect.DeepEqual(roles, []string{"system", "user", "assistant", "tool", "assistant", "tool", "tool", "assistant"}) {
		t.Errorf("roles %v", roles)
	}
	if f.Messages[2].Content != "Let me look." || len(f.Messages[2].ToolCalls) != 1 || f.Messages[3].ToolCallID != calls[0].ID ||
		f.Messages[3].Content != "result of search_knowledge" {
		t.Errorf("transcript %+v", f.Messages[2:4])
	}
	if len(msgs) != 2 {
		t.Error("Run changed the caller's messages")
	}

	// The second request carried the first tool result; tools were offered (web_search is disabled in the catalog
	// but Overrides{} says enabled: an explicit Overrides wins over the catalog).
	reqs := m.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d model requests", len(reqs))
	}
	if got := toolNames(reqs[0].Body); !reflect.DeepEqual(got, []string{"search_knowledge", "read_document", "run_shell", "call_api", "web_search"}) {
		t.Errorf("offered tools %v", got)
	}
	if reqs[0].Body["temperature"] != 0.4 {
		t.Errorf("temperature %v", reqs[0].Body["temperature"])
	}
	ms, _ := reqs[1].Body["messages"].([]any)
	if last := ms[len(ms)-1].(map[string]any); last["role"] != "tool" || last["content"] != "result of search_knowledge" {
		t.Errorf("second request ends with %v", last)
	}

	// Bridge requests: the agent, effective grants, approved, library scope, kind, task, scope, default model.
	got := b.got()
	if len(got) != 3 {
		t.Fatalf("%d bridge calls", len(got))
	}
	c := got[0]
	if c.AgentID != 7 || c.Name != "search_knowledge" || c.Approved || !reflect.DeepEqual(c.Tools, researcher.Tools) ||
		!reflect.DeepEqual(c.LibraryScope, []int64{4}) || c.Kind != "task" || c.TaskID == nil || *c.TaskID != 9 ||
		c.Scope == nil || *c.Scope != "example.org" || c.DefaultModel == nil || *c.DefaultModel != "big" || c.MaxSteps != 5 {
		t.Errorf("bridge request %+v", c)
	}
	var args map[string]any
	json.Unmarshal(c.Args, &args)
	if args["query"] != "Socorro 1964" {
		t.Errorf("bridged args %s", c.Args)
	}

	// Usage: one row per step, with kind, agent and task.
	recs := rec.all()
	if len(recs) != 3 {
		t.Fatalf("%d usage records", len(recs))
	}
	for _, r := range recs {
		if r.Kind != "task" || r.Agent != "researcher" || r.TaskID != 9 || r.Model != "openai/test-model" || !r.OK {
			t.Errorf("usage %+v", r)
		}
	}
}

func TestApproval(t *testing.T) {
	noKeys(t)
	type asked struct {
		tool string
		args map[string]any
	}
	cases := []struct {
		name     string
		ov       Overrides
		answer   bool
		wantAsk  bool
		wantCall bool
	}{
		{"denied", Overrides{}, false, true, false},
		{"approved", Overrides{}, true, true, true},
		{"override never asks", Overrides{"run_shell": {Enabled: true, Approval: "never"}}, false, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newLLM(t, turn{calls: [][2]string{{"run_shell", `{"command": "ls -la"}`}}}, turn{text: []string{"done"}})
			b := newBridge(t, nil)
			var got []asked
			deps := Deps{LLM: &llm.Client{}, Registry: registry(t, b), Fallback: &Fallback{},
				Approve: func(_ context.Context, a Agent, tool string, args map[string]any) bool {
					got = append(got, asked{tool, args})
					return tc.answer
				}}
			evs, err := collect(t, Run(context.Background(), deps, researcher, []llm.Message{llm.User("list files")},
				Options{Model: m.ref(), Overrides: tc.ov}))
			if err != nil {
				t.Fatal(err)
			}
			if (len(got) == 1) != tc.wantAsk || (tc.wantAsk && (got[0].tool != "run_shell" || got[0].args["command"] != "ls -la")) {
				t.Errorf("approval asked %+v", got)
			}
			if (len(b.got()) == 1) != tc.wantCall {
				t.Errorf("bridge calls %+v", b.got())
			}
			var res ToolResult
			for _, e := range evs {
				if r, ok := e.(ToolResult); ok {
					res = r
				}
			}
			if tc.wantCall {
				if !res.OK || b.got()[0].Approved != tc.wantAsk {
					t.Errorf("result %+v", res)
				}
			} else if res.OK || res.Output != DeniedText {
				t.Errorf("denied result %+v", res)
			}
		})
	}
}

func TestSelfApprovingTool(t *testing.T) {
	noKeys(t)
	m := newLLM(t, turn{calls: [][2]string{{"call_api", `{"integration": "shodan", "method": "post", "path": "/scan"}`}}},
		turn{text: []string{"ok"}})
	b := newBridge(t, nil)
	var asked []string
	deps := Deps{LLM: &llm.Client{}, Registry: registry(t, b), Fallback: &Fallback{},
		Approve: func(_ context.Context, _ Agent, tool string, args map[string]any) bool {
			asked = append(asked, tool+" "+args["method"].(string))
			return false
		}}
	if _, err := collect(t, Run(context.Background(), deps, researcher, []llm.Message{llm.User("scan")},
		Options{Model: m.ref(), Overrides: Overrides{}})); err != nil {
		t.Fatal(err)
	}
	// No database: the integration's mode is unknown, so the operator is asked; the tool is still bridged,
	// with the answer, and refuses itself.
	if !reflect.DeepEqual(asked, []string{"call_api:shodan POST"}) {
		t.Errorf("asked %v", asked)
	}
	if c := b.got(); len(c) != 1 || c[0].Approved {
		t.Errorf("bridge %+v", c)
	}
	// An operator override of never: no question, bridged with approved=false.
	asked = nil
	m2 := newLLM(t, turn{calls: [][2]string{{"call_api", `{"integration": "shodan", "method": "GET", "path": "/x"}`}}},
		turn{text: []string{"ok"}})
	if _, err := collect(t, Run(context.Background(), deps, researcher, []llm.Message{llm.User("scan")},
		Options{Model: m2.ref(), Overrides: Overrides{"call_api": {Enabled: true, Approval: "never"}}})); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 0 || len(b.got()) != 2 {
		t.Errorf("asked %v, calls %d", asked, len(b.got()))
	}
}

func TestDisabledAndUngrantedTools(t *testing.T) {
	noKeys(t)
	m := newLLM(t, turn{calls: [][2]string{{"web_search", `{"query": "x"}`}, {"mcp_thing", `{}`}, {"nope", ``}}},
		turn{text: []string{"fine"}})
	b := newBridge(t, nil)
	reg := registry(t, b)
	deps := Deps{LLM: &llm.Client{}, Registry: reg, Fallback: &Fallback{}}
	// Overrides nil and no DB: the catalog's (web_search disabled).
	evs, err := collect(t, Run(context.Background(), deps, researcher, []llm.Message{llm.User("q")}, Options{Model: m.ref()}))
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(m.requests()[0].Body); !reflect.DeepEqual(got, []string{"search_knowledge", "read_document", "run_shell", "call_api"}) {
		t.Errorf("offered %v", got)
	}
	var outs []string
	var labels []string
	for _, e := range evs {
		switch v := e.(type) {
		case ToolResult:
			if v.OK {
				t.Errorf("%s ran", v.Name)
			}
			outs = append(outs, v.Output)
		case ToolCall:
			labels = append(labels, v.Label)
		}
	}
	want := []string{"Error: tool 'web_search' has been disabled by the operator.",
		"Error: tool 'mcp_thing' is not available to this agent.",
		"Error: tool 'nope' is not available to this agent."}
	if !reflect.DeepEqual(outs, want) {
		t.Errorf("outputs %q", outs)
	}
	if !reflect.DeepEqual(labels, []string{"web_search(query=x)", "mcp_thing()", "nope(?)"}) {
		t.Errorf("labels %q", labels)
	}
	if len(b.got()) != 0 {
		t.Errorf("bridge called: %+v", b.got())
	}
}

func TestMaxStepsForcesFinal(t *testing.T) {
	noKeys(t)
	m := newLLM(t,
		turn{text: []string{"step one"}, calls: [][2]string{{"search_knowledge", `{"query": "a"}`}}},
		turn{calls: [][2]string{{"search_knowledge", `{"query": "b"}`}}},
		turn{text: []string{"Established a and b. Still to do: c."}},
	)
	b := newBridge(t, nil)
	deps := Deps{LLM: &llm.Client{}, Registry: registry(t, b), Fallback: &Fallback{}}
	t.Setenv("DIXIE_MAX_TOOL_STEPS", "2")
	evs, err := collect(t, Run(context.Background(), deps, researcher, []llm.Message{llm.User("dig")}, Options{Model: m.ref(), Overrides: Overrides{}}))
	if err != nil {
		t.Fatal(err)
	}
	f := finalOf(t, evs)
	if !f.BudgetHit || f.Steps != 3 || f.Text != "Established a and b. Still to do: c." ||
		f.FullText != "step one\n\nEstablished a and b. Still to do: c." {
		t.Errorf("final %+v", f)
	}
	reqs := m.requests()
	if len(reqs) != 3 || len(b.got()) != 2 {
		t.Fatalf("%d requests, %d tool calls", len(reqs), len(b.got()))
	}
	if _, has := reqs[2].Body["tools"]; has {
		t.Error("forced final offered tools")
	}
	ms := reqs[2].Body["messages"].([]any)
	if last := ms[len(ms)-1].(map[string]any); last["role"] != "user" || last["content"] != ForcedFinalPrompt {
		t.Errorf("forced final prompt %v", last)
	}
	if n := len(f.Messages); f.Messages[n-2].Content != ForcedFinalPrompt || f.Messages[n-1].Role != "assistant" {
		t.Errorf("transcript tail %+v", f.Messages[n-2:])
	}
}

func TestJSONToolMode(t *testing.T) {
	noKeys(t)
	m := newLLM(t,
		turn{content: `{"thought": "search first", "action": "search_knowledge", "args": {"query": "Arnold"}}`},
		turn{content: `{"thought": "enough", "action": "final", "answer": "Kenneth Arnold saw nine objects."}`},
	)
	b := newBridge(t, nil)
	deps := Deps{LLM: &llm.Client{}, Registry: registry(t, b), Fallback: &Fallback{}}
	ref := m.ref()
	ref.ToolMode = "json"
	a := researcher
	a.Tools = []string{"search_knowledge"}
	evs, err := collect(t, Run(context.Background(), deps, a, []llm.Message{llm.System("sys"), llm.User("Arnold?")},
		Options{Model: ref, Overrides: Overrides{}}))
	if err != nil {
		t.Fatal(err)
	}
	f := finalOf(t, evs)
	if f.Text != "Kenneth Arnold saw nine objects." || f.FullText != f.Text || f.Steps != 2 {
		t.Errorf("final %+v", f)
	}
	if texts(evs) != f.Text { // the thought of a tool step is not streamed
		t.Errorf("streamed %q", texts(evs))
	}
	var jargs map[string]any
	if c := b.got(); len(c) != 1 || json.Unmarshal(c[0].Args, &jargs) != nil || jargs["query"] != "Arnold" {
		t.Errorf("bridge %+v", c)
	}
	reqs := m.requests()
	if reqs[0].Body["stream"] == true || reqs[0].Body["response_format"] == nil {
		t.Errorf("json step request %v", reqs[0].Body)
	}
	sys := reqs[0].Body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(sys, "- search_knowledge(query: string, top_k?: integer): Search the library.") {
		t.Errorf("protocol %q", sys)
	}
	// the tool step's assistant message keeps the thought, and comes back as JSON in the next request
	if f.Messages[2].Content != "search first" || len(f.Messages[2].ToolCalls) != 1 {
		t.Errorf("assistant %+v", f.Messages[2])
	}
	ms := reqs[1].Body["messages"].([]any)
	if ms[2].(map[string]any)["content"] != `{"thought": "search first", "action": "search_knowledge", "args": {"query": "Arnold"}}` ||
		ms[3].(map[string]any)["content"] != "TOOL RESULT:\nresult of search_knowledge" {
		t.Errorf("json transcript %v", ms[2:])
	}
}

func TestProviderDownFallsBackOffline(t *testing.T) {
	noKeys(t)
	t.Setenv("HF_TOKEN", "hf_test")
	hosted := newLLM(t, turn{status: 402, errBody: `{"error": "You have exceeded your monthly included credits"}`})
	offline := newLLM(t, turn{text: []string{"From the library: ", "nothing on that."}})
	b := newBridge(t, nil)
	rec := &memRecorder{}
	down := &llm.DownRegistry{Now: func() time.Time { return time.Date(2026, 11, 28, 14, 5, 0, 0, time.UTC) }}
	deps := Deps{LLM: &llm.Client{Recorder: rec, HFBase: hosted.URL + "/v1"}, Registry: registry(t, b), Down: down,
		Fallback: &Fallback{Alias: "openai/qwen-offline", Passages: 4, MaxTokens: 500}}
	// The fallback alias resolves without a database to a raw model on the "OpenAI" base: the offline server.
	deps.LLM.OpenAIBase = offline.URL + "/v1"
	t.Setenv("OPENAI_API_KEY", "sk-test")
	ref := llm.ModelRef{Model: "huggingface/zai-org/GLM-5.3", Alias: "big", ToolMode: "native"}
	msgs := []llm.Message{llm.System("sys"), llm.User("Anything on the 1897 airship?")}
	evs, err := collect(t, Run(context.Background(), deps, researcher, msgs, Options{Model: ref, Overrides: Overrides{}}))
	if err != nil {
		t.Fatal(err)
	}
	f := finalOf(t, evs)
	notice := "_Hosted model unavailable (HTTP 402 Payment Required: out of credits). Answering offline with " +
		"**openai/qwen-offline** from the 0 best library passage(s), without tools or earlier messages: slower and less " +
		"thorough than usual._\n\n"
	if f.Text != notice+"From the library: nothing on that." || f.Steps != 1 || f.Offline != "HTTP 402 Payment Required: out of credits" {
		t.Errorf("final %q %+v", f.Text, f)
	}
	if texts(evs) != f.Text {
		t.Errorf("streamed %q", texts(evs))
	}
	or := offline.requests()
	if len(or) != 1 || or[0].Body["temperature"] != 0.3 || or[0].Body["max_tokens"] != 500.0 {
		t.Fatalf("offline requests %+v", or)
	}
	om := or[0].Body["messages"].([]any)
	if om[0].(map[string]any)["content"] != OfflinePrompt ||
		om[1].(map[string]any)["content"] != "Passages:\n\n(no passages found)\n\nQuestion: Anything on the 1897 airship?" {
		t.Errorf("offline prompt %v", om)
	}
	if down.HostedDown() == "" {
		t.Error("hosted models not marked down")
	}
	// Both calls were recorded: the failed hosted one and the offline one.
	if r := rec.all(); len(r) != 2 || r[0].OK || r[0].Model != "huggingface/zai-org/GLM-5.3" || !r[1].OK || r[1].Model != "openai/qwen-offline" {
		t.Errorf("usage %+v", r)
	}

	// Within the down window the next turn goes straight to the offline model.
	evs, err = collect(t, Run(context.Background(), deps, researcher, msgs, Options{Model: ref, Overrides: Overrides{}}))
	if err != nil {
		t.Fatal(err)
	}
	f = finalOf(t, evs)
	if len(hosted.requests()) != 1 || !strings.HasPrefix(f.Text, "_Hosted model unavailable (HTTP 402 Payment Required: out of credits, since 14:05; retrying in 6 min)") {
		t.Errorf("second turn %q, hosted requests %d", f.Text, len(hosted.requests()))
	}

	// Choosing the offline alias itself: the "selected" notice.
	chosen := llm.ModelRef{Model: "openai/qwen-offline", Alias: "openai/qwen-offline", APIBase: offline.URL + "/v1"}
	evs, err = collect(t, Run(context.Background(), deps, researcher, msgs, Options{Model: chosen, Overrides: Overrides{}}))
	if err != nil {
		t.Fatal(err)
	}
	if f = finalOf(t, evs); !strings.HasPrefix(f.Text, "_Offline model selected: answering with **openai/qwen-offline** from the 0") ||
		f.Offline != "chosen" {
		t.Errorf("chosen %q", f.Text)
	}
}

func TestProviderErrorWithoutFallback(t *testing.T) {
	noKeys(t)
	t.Setenv("HF_TOKEN", "hf_test")
	hosted := newLLM(t, turn{status: 503, errBody: `{"error": "overloaded"}`})
	b := newBridge(t, nil)
	down := &llm.DownRegistry{}
	deps := Deps{LLM: &llm.Client{HFBase: hosted.URL + "/v1"}, Registry: registry(t, b), Down: down, Fallback: &Fallback{}}
	ref := llm.ModelRef{Model: "huggingface/zai-org/GLM-5.3", Alias: "big", ToolMode: "native"}
	_, err := collect(t, Run(context.Background(), deps, researcher, []llm.Message{llm.User("q")}, Options{Model: ref}))
	var ae *llm.APIError
	if !errors.As(err, &ae) || ae.Status != 503 {
		t.Errorf("err %v", err)
	}
	if down.HostedDown() != "" {
		t.Error("marked down without a fallback")
	}
}

func TestFallbackNotSetUp(t *testing.T) {
	noKeys(t)
	t.Setenv("HF_TOKEN", "hf_test")
	hosted := newLLM(t, turn{status: 429, errBody: `{"error": "rate limited"}`})
	b := newBridge(t, nil)
	deps := Deps{LLM: &llm.Client{HFBase: hosted.URL + "/v1"}, Registry: registry(t, b), Down: &llm.DownRegistry{},
		Fallback: &Fallback{Alias: "offline", Passages: 4, MaxTokens: 500}}
	// "offline" with no database resolves to a bare model on api.openai.com with no key: the offline call fails.
	deps.LLM.OpenAIBase = "http://127.0.0.1:1/v1"
	ref := llm.ModelRef{Model: "huggingface/zai-org/GLM-5.3", Alias: "big", ToolMode: "native"}
	evs, err := collect(t, Run(context.Background(), deps, researcher, []llm.Message{llm.User("q")}, Options{Model: ref}))
	if err != nil {
		t.Fatal(err)
	}
	f := finalOf(t, evs)
	if !strings.Contains(f.Text, "_The offline model failed too: APIError: openai offline: HTTP 401 missing_api_key") {
		t.Errorf("final %q", f.Text)
	}
}

func TestNativeToolReplacesBridged(t *testing.T) {
	noKeys(t)
	m := newLLM(t, turn{calls: [][2]string{{"read_document", `{"document_id": 3}`}}}, turn{text: []string{"ok"}})
	b := newBridge(t, nil)
	reg := registry(t, b)
	long := strings.Repeat("x", MaxOutput+5)
	if !reg.Replace("read_document", Native(func(_ context.Context, c Call) (string, error) {
		var a struct {
			DocumentID int `json:"document_id"`
		}
		json.Unmarshal(c.Args, &a)
		if a.DocumentID != 3 {
			return "", Errorf("no document %d", a.DocumentID)
		}
		return long, nil
	})) {
		t.Fatal("read_document not registered")
	}
	if tl, _ := reg.Get("read_document"); tl.Bridged || tl.Description != "Read a document." {
		t.Errorf("replaced tool %+v", tl)
	}
	deps := Deps{LLM: &llm.Client{}, Registry: reg, Fallback: &Fallback{}}
	evs, err := collect(t, Run(context.Background(), deps, researcher, []llm.Message{llm.User("q")}, Options{Model: m.ref(), Overrides: Overrides{}}))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if r, ok := e.(ToolResult); ok && (!r.OK || r.Output != strings.Repeat("x", MaxOutput)+"\n\n[truncated 5 chars]") {
			t.Errorf("native result ok=%v len=%d", r.OK, len(r.Output))
		}
	}
	if len(b.got()) != 0 {
		t.Error("the bridge was called for a native tool")
	}
}

func TestBridgeFailureIsAToolError(t *testing.T) {
	noKeys(t)
	m := newLLM(t, turn{calls: [][2]string{{"search_knowledge", `{"query": "x"}`}}}, turn{text: []string{"ok"}})
	b := newBridge(t, nil)
	reg := registry(t, b)
	b.Close() // the Python side goes away mid-turn
	deps := Deps{LLM: &llm.Client{}, Registry: reg, Fallback: &Fallback{}}
	evs, err := collect(t, Run(context.Background(), deps, researcher, []llm.Message{llm.User("q")}, Options{Model: m.ref(), Overrides: Overrides{}}))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if r, ok := e.(ToolResult); ok {
			if r.OK || !strings.HasPrefix(r.Output, "Error: tool bridge /api/tools/call: ") || strings.Contains(r.Output, b.token) {
				t.Errorf("result %+v", r)
			}
		}
	}
}

func TestStopEarly(t *testing.T) {
	noKeys(t)
	m := newLLM(t, turn{text: []string{"a", "b", "c"}})
	deps := Deps{LLM: &llm.Client{}, Registry: NewRegistry(), Fallback: &Fallback{}}
	n := 0
	for ev, err := range Run(context.Background(), deps, researcher, []llm.Message{llm.User("q")}, Options{Model: m.ref()}) {
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := ev.(TextDelta); ok {
			n++
			break
		}
	}
	if n != 1 {
		t.Errorf("%d", n)
	}
}
