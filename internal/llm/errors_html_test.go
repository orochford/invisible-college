package llm

import (
	"strings"
	"testing"
)

func TestAPIErrorFromHTMLBody(t *testing.T) {
	e := apiErrorFromBody(endpoint{name: "huggingface"}, ModelRef{Model: "huggingface/x/y"}, 401,
		[]byte("<!DOCTYPE html><html><body>nope</body></html>"))
	s := e.Error()
	if strings.Contains(s, "<") || !strings.Contains(s, "HTTP 401") || !strings.Contains(s, "Unauthorized") || !strings.Contains(s, "HF_TOKEN") {
		t.Errorf("%q", s)
	}
}
