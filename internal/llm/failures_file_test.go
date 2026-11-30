package llm

import (
	"path/filepath"
	"testing"
)

func TestFailuresSurviveRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "run", "provider_problems.json")
	a := &FailureRegistry{File: file}
	a.Record("anthropic", "Anthropic credit balance is too low")
	b := &FailureRegistry{File: file}
	b.Load()
	if got := b.Get("anthropic"); got != "Anthropic credit balance is too low" {
		t.Fatalf("after a restart: %q", got)
	}
	b.Clear("anthropic") // a call worked
	c := &FailureRegistry{File: file}
	c.Load()
	if got := c.Get("anthropic"); got != "" {
		t.Fatalf("cleared problem came back: %q", got)
	}
	var none FailureRegistry // no file: nothing written, nothing read
	none.Record("openai", "x")
	none.Load()
	if none.Get("openai") != "x" {
		t.Fatal("in-memory registry lost its entry")
	}
}
