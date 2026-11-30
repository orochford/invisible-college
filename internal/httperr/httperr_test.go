package httperr

import (
	"strings"
	"testing"
)

func TestReasonNeverRawHTML(t *testing.T) {
	html := []byte("<!DOCTYPE html><html><body><h1>401</h1>Unauthorized blah blah</body></html>")
	if got := Format("Hugging Face feature-extraction", 401, html, HFAuthHint); strings.Contains(got, "<") ||
		!strings.HasPrefix(got, "Hugging Face feature-extraction: HTTP 401: Unauthorized. Hugging Face rejected the request") {
		t.Errorf("%q", got)
	}
	for body, want := range map[string]string{
		`{"error":"Invalid credentials in Authorization header"}`: "Invalid credentials in Authorization header",
		`{"error":{"message":"model not found","type":"x"}}`:      "model not found",
		`{"detail":"Not Found"}`:                                   "Not Found",
		`not json at all`:                                          "Bad Gateway",
	} {
		if got := Reason(502, []byte(body)); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
	if got := Format("x", 500, []byte(`{"error":"boom"}`), HFAuthHint); got != "x: HTTP 500: boom" {
		t.Errorf("no hint outside 401/403: %q", got)
	}
}

// The providers' error bodies keep their message (an Anthropic error object used to come out as
// "HTTP 400 invalid_request_error:" with nothing after it), and well-known cases get a plain hint.
func TestProviderBodiesAndHints(t *testing.T) {
	credit := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits."},"request_id":"req_011"}`)
	if got := Reason(400, credit); !strings.HasPrefix(got, "Your credit balance is too low") {
		t.Errorf("anthropic reason: %q", got)
	}
	if got := ErrorType(credit); got != "invalid_request_error" {
		t.Errorf("anthropic type: %q", got)
	}
	for _, c := range []struct {
		provider string
		status   int
		body     string
		reason   string
		hint     string
	}{
		{"anthropic", 400, string(credit), "Your credit balance is too low",
			"Anthropic credit balance is too low: top up at console.anthropic.com → Plans & Billing"},
		{"openai", 429, `{"error":{"message":"You exceeded your current quota, please check your plan and billing details.","type":"insufficient_quota","param":null,"code":"insufficient_quota"}}`,
			"You exceeded your current quota", "OpenAI quota is used up: add credit at platform.openai.com → Settings → Billing"},
		{"huggingface", 402, `{"error":"You have exceeded your monthly included credits for Inference Providers. Subscribe to PRO to get 20x more monthly included credits."}`,
			"You have exceeded your monthly included credits", "Hugging Face credit is used up: top up at huggingface.co/settings/billing"},
		{"huggingface", 400, `{"error":{"message":"","type":"invalid_request_error"},"detail":[{"loc":["body"],"msg":"field required"}]}`,
			"field required", ""},
		{"anthropic", 401, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`,
			"invalid x-api-key", "Anthropic rejected the key: check it under Models → Keys"},
		{"anthropic", 529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, "Overloaded",
			"Anthropic is overloaded: try again shortly"},
		{"openai", 400, `{"error":{"message":"","type":"invalid_request_error"}}`, "Bad Request", ""},
	} {
		r := Reason(c.status, []byte(c.body))
		if !strings.HasPrefix(r, c.reason) {
			t.Errorf("%s %d: reason %q, want %q…", c.provider, c.status, r, c.reason)
		}
		if h := Hint(c.provider, c.status, ErrorType([]byte(c.body)), r); h != c.hint {
			t.Errorf("%s %d: hint %q, want %q", c.provider, c.status, h, c.hint)
		}
	}
	if !Account("Anthropic credit balance is too low: top up") || Account("Anthropic is overloaded: try again shortly") {
		t.Error("Account")
	}
}
