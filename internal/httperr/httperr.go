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
	var j map[string]json.RawMessage
	if json.Unmarshal(body, &j) != nil {
		return ""
	}
	for _, k := range []string{"error", "message", "detail", "error_description"} {
		raw, ok := j[k]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
			return s
		}
		var inner map[string]json.RawMessage
		if json.Unmarshal(raw, &inner) == nil {
			for _, ik := range []string{"message", "msg", "detail"} {
				if json.Unmarshal(inner[ik], &s) == nil && strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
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
