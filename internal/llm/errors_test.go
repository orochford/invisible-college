package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestErrorStatusesAndBreaker(t *testing.T) {
	noKeys(t)
	t.Setenv("HF_TOKEN", "hf_x")
	hosted := ModelRef{Model: "huggingface/zai-org/GLM-5.3", Alias: "big"}
	local := ModelRef{Model: "openai/qwen3.5-4b", APIBase: "http://127.0.0.1:1", Alias: "local"}
	offline := ModelRef{Model: "openai/qwen3.5-4b", Alias: "offline"}

	cases := []struct {
		status int
		body   string
		reason string
	}{
		{402, `{"error":"You have exceeded your monthly included credits for Inference Providers. Subscribe to PRO to get 20x more included usage, or add pre-paid credits to your account."}`, "HTTP 402 Payment Required: out of credits"},
		{401, `{"error":"Invalid credentials in Authorization header"}`, "HTTP 401"},
		{403, `{"error":{"message":"forbidden"}}`, "HTTP 403"},
		{429, `{"error":{"message":"rate limited","type":"rate_limit"}}`, "HTTP 429"},
		{500, `internal error`, "HTTP 500"},
		{503, `{"error":"Service Unavailable"}`, "HTTP 503"},
		{400, `{"error":{"message":"context length exceeded"}}`, ""},
		{404, `{"error":"Model not found"}`, ""},
		{422, `{"error":"Payment Required"}`, "HTTP 402 Payment Required: out of credits"}, // the text check
	}
	for _, tc := range cases {
		f := newFake(t, jsonReply(tc.status, tc.body))
		rec := &memRecorder{}
		c := &Client{Recorder: rec, HFBase: f.URL}
		evs, err := drain(c.Stream(context.Background(), hosted, []Message{User("hi")}, nil, Options{}))
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != tc.status || len(evs) != 0 {
			t.Errorf("%d: err %v events %v", tc.status, err, evs)
			continue
		}
		if got := DownReason(hosted, err, "offline"); got != tc.reason {
			t.Errorf("%d: reason %q want %q", tc.status, got, tc.reason)
		}
		if ProviderDown(err) != (tc.reason != "") {
			t.Errorf("%d: ProviderDown = %v", tc.status, ProviderDown(err))
		}
		// Local models and the fallback itself never fall back; nor does anything without a fallback configured.
		if DownReason(local, err, "offline") != "" || DownReason(offline, err, "offline") != "" || DownReason(hosted, err, "") != "" {
			t.Errorf("%d: fallback for a local/offline ref or without a fallback", tc.status)
		}
		if r := rec.all(); len(r) != 1 || r[0].OK || !r[0].Estimated || r[0].Kind != "chat" {
			t.Errorf("%d: records %+v", tc.status, r)
		}
	}
	// The provider's message is in the error; HF's string-valued "error" is unpacked.
	f := newFake(t, jsonReply(402, cases[0].body))
	_, err := (&Client{HFBase: f.URL}).Complete(context.Background(), hosted, []Message{User("x")}, Options{})
	if !strings.Contains(err.Error(), "HTTP 402: You have exceeded your monthly included credits") {
		t.Errorf("error text %q", err)
	}

	// Connection refused.
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	c := &Client{Recorder: &memRecorder{}, HFBase: dead.URL}
	_, err = c.Complete(context.Background(), hosted, []Message{User("x")}, Options{})
	var ce *ConnError
	if !errors.As(err, &ce) || DownReason(hosted, err, "offline") != "connection error" {
		t.Errorf("connection error: %v -> %q", err, DownReason(hosted, err, "offline"))
	}

	// Timeout counts; the caller cancelling does not.
	slow := newFake(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	c.HFBase = slow.URL
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, err = c.Complete(ctx, hosted, []Message{User("x")}, Options{})
	cancel()
	if DownReason(hosted, err, "offline") != "timeout" {
		t.Errorf("timeout: %v -> %q", err, DownReason(hosted, err, "offline"))
	}
	ctx, cancel = context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	_, err = c.Complete(ctx, hosted, []Message{User("x")}, Options{})
	if !errors.Is(err, context.Canceled) || ProviderDown(err) {
		t.Errorf("cancel: %v down=%v", err, ProviderDown(err))
	}
	if ProviderDown(fmt.Errorf("some bug")) {
		t.Error("plain error counted as down")
	}
}

func TestMidStreamErrors(t *testing.T) {
	noKeys(t)
	t.Setenv("HF_TOKEN", "hf_x")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	hosted := ModelRef{Model: "huggingface/zai-org/GLM-5.3"}

	f := newFake(t, sseFile(t, "openai_stream_error.sse"))
	rec := &memRecorder{}
	c := &Client{Recorder: rec, HFBase: f.URL}
	evs, err := drain(c.Stream(context.Background(), hosted, []Message{User("hi")}, nil, Options{}))
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 503 || !strings.Contains(ae.Message, "overloaded") {
		t.Fatalf("err %v", err)
	}
	// Text already streamed stays streamed: the agent loop only falls back when there was none.
	if len(evs) != 1 || evs[0] != (TextDelta{"Partial"}) {
		t.Errorf("events before the error %+v", evs)
	}
	if DownReason(hosted, err, "offline") != "HTTP 503" {
		t.Errorf("reason %q", DownReason(hosted, err, "offline"))
	}

	fa := newFake(t, sseFile(t, "anthropic_stream_error.sse"))
	c.AnthropicBase = fa.URL
	_, err = drain(c.Stream(context.Background(), Ref("anthropic/claude-sonnet-5-5"), []Message{User("hi")}, nil, Options{}))
	if !errors.As(err, &ae) || ae.Status != 529 || ae.Type != "overloaded_error" || !ProviderDown(err) {
		t.Errorf("anthropic overloaded: %v", err)
	}
	if r := rec.all(); len(r) != 2 || r[0].OK || r[1].OK {
		t.Errorf("records %+v", r)
	}

	// A stream cut off mid-way is a connection error.
	cut := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hal\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
	})
	c.HFBase = cut.URL
	_, err = drain(c.Stream(context.Background(), hosted, []Message{User("hi")}, nil, Options{}))
	if err == nil || DownReason(hosted, err, "offline") != "connection error" {
		t.Errorf("cut stream: %v", err)
	}
}

func TestDownRegistry(t *testing.T) {
	now := time.Date(2026, 11, 28, 14, 5, 0, 0, time.Local)
	d := &DownRegistry{Now: func() time.Time { return now }}
	hosted := ModelRef{Model: "huggingface/zai-org/GLM-5.3", Alias: "big"}
	local := ModelRef{Model: "openai/minicpm5-2b", APIBase: "http://x", Alias: "local"}
	offline := ModelRef{Model: "openai/qwen3.5-4b", APIBase: "http://y", Alias: "offline"}

	if d.HostedDown() != "" || d.OfflineRoute(hosted, "offline") != "" {
		t.Error("down before any failure")
	}
	if d.OfflineRoute(offline, "offline") != "chosen" || d.OfflineRoute(offline, "") != "" {
		t.Error("offline route for the fallback alias")
	}
	err := &APIError{Provider: "huggingface", Status: 402}
	if r := d.Check(local, err, "offline"); r != "" || d.HostedDown() != "" {
		t.Error("a local model's failure marked hosted models down")
	}
	if r := d.Check(hosted, err, "offline"); r != "HTTP 402 Payment Required: out of credits" {
		t.Errorf("check %q", r)
	}
	now = now.Add(time.Second)
	if got := d.HostedDown(); got != "HTTP 402 Payment Required: out of credits, since 14:05; retrying in 5 min" {
		t.Errorf("hosted down %q", got)
	}
	if d.OfflineRoute(hosted, "offline") == "" || d.OfflineRoute(local, "offline") != "" {
		t.Error("offline route while down")
	}
	now = now.Add(298 * time.Second)
	if got := d.HostedDown(); !strings.HasSuffix(got, "retrying in 1 min") {
		t.Errorf("near the end %q", got)
	}
	now = now.Add(time.Second)
	if d.HostedDown() != "" {
		t.Error("still down after DownFor")
	}
	d.MarkDown("HTTP 503")
	d.Clear()
	if d.HostedDown() != "" {
		t.Error("Clear")
	}
}
