package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// Anthropic out of credit: the error keeps Anthropic's message, adds the plain hint, counts as "down" (so a
// turn falls back to the offline model), and is remembered for System → Models until a call works again.
func TestAnthropicCreditError(t *testing.T) {
	noKeys(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	Failures.Clear("")
	t.Cleanup(func() { Failures.Clear("") })
	body := `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits."},"request_id":"req_1"}`
	f := newFake(t, jsonReply(400, body))
	c := &Client{Recorder: &memRecorder{}, AnthropicBase: f.URL}
	ref := ModelRef{Model: "anthropic/claude-sonnet-5-5", Alias: "chat"}
	_, err := c.Complete(context.Background(), ref, []Message{User("hi")}, Options{MaxTokens: 8})
	var ae *APIError
	if !errors.As(err, &ae) {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(err.Error(), "HTTP 400 invalid_request_error: Your credit balance is too low") ||
		!strings.Contains(err.Error(), "(Anthropic credit balance is too low: top up at console.anthropic.com → Plans & Billing)") {
		t.Errorf("error text: %s", err)
	}
	if ae.Hint != "Anthropic credit balance is too low: top up at console.anthropic.com → Plans & Billing" {
		t.Errorf("hint %q", ae.Hint)
	}
	if got := DownReason(ref, err, "offline"); got != "HTTP 402 Payment Required: out of credits" {
		t.Errorf("down reason %q", got)
	}
	if Failures.Get("anthropic") != ae.Hint {
		t.Errorf("not remembered: %q", Failures.Get("anthropic"))
	}
	// an error event inside the stream says the same
	f2 := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: error\ndata: "+body+"\n\n")
	})
	c2 := &Client{Recorder: &memRecorder{}, AnthropicBase: f2.URL}
	if _, err := drain(c2.Stream(context.Background(), ref, []Message{User("hi")}, nil, Options{})); err == nil ||
		!strings.Contains(err.Error(), "Your credit balance is too low") || !strings.Contains(err.Error(), "top up at console.anthropic.com") {
		t.Errorf("stream error: %v", err)
	}
}
