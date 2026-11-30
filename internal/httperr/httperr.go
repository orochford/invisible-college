// Package httperr turns an HTTP error reply into a one-line reason fit for an error message: the JSON body's
// "error" (a string, or an object's "message") or "message"/"detail" field when there is one, else the status
// text. A raw body (an HTML error page, say) never ends up in an error.
package httperr

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// MaxReason caps a reason taken from a body (runes).
const MaxReason = 200

// Reason is the one-line reason for a non-2xx reply.
func Reason(status int, body []byte) string {
	if m := jsonMessage(body); m != "" {
		return oneLine(m)
	}
	if t := http.StatusText(status); t != "" {
		return t
	}
	return fmt.Sprintf("status %d", status)
}

func jsonMessage(body []byte) string {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return ""
	}
	return message(v, 0)
}

// message finds the human message in a decoded error body: a string, or an object's "error", "message",
// "detail", "error_description", "msg" or "errors" (an object or a list of them: the first with a message).
// Anthropic: {"type":"error","error":{"type":"invalid_request_error","message":"..."}}; OpenAI and the HF router:
// {"error":{"message":"...","type":"insufficient_quota"}}; FastAPI: {"detail":[{"msg":"..."}]}.
func message(v any, depth int) string {
	if depth > 4 {
		return ""
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []any:
		for _, e := range x {
			if m := message(e, depth+1); m != "" {
				return m
			}
		}
	case map[string]any:
		for _, k := range []string{"message", "error", "detail", "error_description", "msg", "errors", "title"} {
			if e, ok := x[k]; ok {
				if m := message(e, depth+1); m != "" {
					return m
				}
			}
		}
	}
	return ""
}

// ErrorType is the provider's error type or code in a body ("invalid_request_error", "insufficient_quota"), or "".
func ErrorType(body []byte) string {
	var j struct {
		Error json.RawMessage `json:"error"`
		Type  string          `json:"type"`
	}
	if json.Unmarshal(body, &j) != nil {
		return ""
	}
	var inner struct {
		Type string `json:"type"`
		Code any    `json:"code"`
	}
	if json.Unmarshal(j.Error, &inner) == nil {
		if inner.Type != "" {
			return inner.Type
		}
		if c, ok := inner.Code.(string); ok {
			return c
		}
	}
	if j.Type != "error" {
		return j.Type
	}
	return ""
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > MaxReason {
		r := []rune(s)
		s = string(r[:MaxReason]) + "…"
	}
	return s
}

// Format is "<what>: HTTP <status>: <reason>", plus what to do for 401/403 when hint is not empty.
func Format(what string, status int, body []byte, hint string) string {
	s := fmt.Sprintf("%s: HTTP %d: %s", what, status, Reason(status, body))
	if (status == 401 || status == 403) && hint != "" {
		s += ". " + hint
	}
	return s
}

// HFAuthHint is what to do when Hugging Face refuses a request.
const HFAuthHint = "Hugging Face rejected the request (no or invalid token). Set HF_TOKEN in the setup wizard " +
	"(System > Setup), or use the local embedding model (fastembed/BAAI/bge-m3)"

// AuthHint is what to do when a model provider refuses a request, by provider name.
func AuthHint(provider string) string {
	switch strings.ToLower(provider) {
	case "huggingface", "hf":
		return "Hugging Face rejected the request (no or invalid token). Set HF_TOKEN in the setup wizard (System > Setup), or use a local model"
	case "openai":
		return "OpenAI rejected the request (no or invalid key). Set OPENAI_API_KEY in the setup wizard (System > Setup)"
	case "anthropic":
		return "Anthropic rejected the request (no or invalid key). Set ANTHROPIC_API_KEY in the setup wizard (System > Setup)"
	case "local", "":
		return ""
	}
	return "the provider rejected the request (no or invalid API key): check its key in the setup wizard (System > Setup)"
}

// Hint is what to do about a provider's error, in plain words ("" = nothing well known): out of credit, a
// rejected key, a rate limit, an overloaded service. provider is an id (anthropic, openai, huggingface,
// openrouter, gemini); typ the provider's error type or code; msg its message.
func Hint(provider string, status int, typ, msg string) string {
	p := strings.ToLower(provider)
	low := strings.ToLower(msg + " " + typ)
	label, billing := providerBilling(p)
	switch {
	case strings.Contains(low, "credit balance is too low") || (p == "anthropic" && typ == "billing_error"):
		return label + " credit balance is too low: top up at " + billing
	case strings.Contains(low, "insufficient_quota") || strings.Contains(low, "exceeded your current quota"):
		return label + " quota is used up: add credit at " + billing
	case status == 402 || strings.Contains(low, "pre-paid credits") || strings.Contains(low, "included credits") ||
		strings.Contains(low, "insufficient credits") || strings.Contains(low, "payment required"):
		return label + " credit is used up: top up at " + billing
	case status == 401 || typ == "authentication_error" || strings.Contains(low, "invalid api key") ||
		strings.Contains(low, "invalid x-api-key") || strings.Contains(low, "incorrect api key"):
		return label + " rejected the key: check it under Models → Keys"
	case status == 403 || typ == "permission_error":
		return label + " refused the request: this key may not be allowed to use the model"
	case status == 429 || typ == "rate_limit_error":
		return label + " is limiting requests (rate limit): try again in a minute"
	case status == 529 || typ == "overloaded_error":
		return label + " is overloaded: try again shortly"
	}
	return ""
}

// Account reports whether a hint is about the account (credit, quota, the key): calls keep failing until the
// person does something, unlike a rate limit or an outage.
func Account(hint string) bool {
	return strings.Contains(hint, "credit") || strings.Contains(hint, "quota") || strings.Contains(hint, "rejected the key")
}

func providerBilling(p string) (string, string) {
	switch p {
	case "anthropic":
		return "Anthropic", "console.anthropic.com → Plans & Billing"
	case "openai":
		return "OpenAI", "platform.openai.com → Settings → Billing"
	case "huggingface", "hf":
		return "Hugging Face", "huggingface.co/settings/billing"
	case "openrouter":
		return "OpenRouter", "openrouter.ai/settings/credits"
	case "gemini":
		return "Google Gemini", "aistudio.google.com → Billing"
	}
	if p == "" {
		return "The provider", "the provider's billing page"
	}
	return strings.ToUpper(p[:1]) + p[1:], "the provider's billing page"
}
