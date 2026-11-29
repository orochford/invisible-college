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
