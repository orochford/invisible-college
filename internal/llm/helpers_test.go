package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
)

// memRecorder keeps usage records in memory.
type memRecorder struct {
	mu   sync.Mutex
	recs []UsageRecord
}

func (m *memRecorder) RecordUsage(_ context.Context, r *UsageRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs = append(m.recs, *r)
	return nil
}

func (m *memRecorder) all() []UsageRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]UsageRecord(nil), m.recs...)
}

// captured is one request a fake provider received.
type captured struct {
	Path   string
	Header http.Header
	Body   map[string]any
	Raw    []byte
}

// fakeProvider serves respond for every request and remembers the requests.
type fakeProvider struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []captured
}

func newFake(t *testing.T, respond func(w http.ResponseWriter, r *http.Request, body map[string]any)) *fakeProvider {
	t.Helper()
	f := &fakeProvider{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.reqs = append(f.reqs, captured{Path: r.URL.Path, Header: r.Header.Clone(), Body: body, Raw: raw})
		f.mu.Unlock()
		respond(w, r, body)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeProvider) last(t *testing.T) captured {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		t.Fatal("provider received no request")
	}
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeProvider) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

// sseFile replays a recorded stream.
func sseFile(t *testing.T, name string) func(http.ResponseWriter, *http.Request, map[string]any) {
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		// Write in small pieces so events straddle reads.
		for i := 0; i < len(data); i += 37 {
			w.Write(data[i:min(i+37, len(data))])
			if fl != nil {
				fl.Flush()
			}
		}
	}
}

func jsonReply(status int, v any) func(http.ResponseWriter, *http.Request, map[string]any) {
	return func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if s, ok := v.(string); ok {
			io.WriteString(w, s)
			return
		}
		json.NewEncoder(w).Encode(v)
	}
}

// noKeys clears the provider keys and base overrides so tests never see the developer's environment.
func noKeys(t *testing.T) {
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_API_BASE", "ANTHROPIC_BASE_URL", "HF_TOKEN",
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_API_BASE", "JEV_API_KEY", "HOSTED_VLLM_API_BASE"} {
		t.Setenv(k, "")
	}
}

// drain collects a stream's events and its error.
func drain(seq func(func(Event, error) bool)) ([]Event, error) {
	var evs []Event
	var err error
	seq(func(e Event, e2 error) bool {
		if e2 != nil {
			err = e2
			return false
		}
		evs = append(evs, e)
		return true
	})
	return evs, err
}

func get(m map[string]any, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

func TestAnthropicSamplingDroppedAsLiteLLMDid(t *testing.T) {
	for model, want := range map[string]bool{"claude-haiku-5-5": false, "claude-sonnet-5-5": false, "claude-opus-5-5": false,
		"claude-fable-5-2": false, "claude-opus-4-8": false, "claude-opus-4-7-20260416": false, "claude-sonnet-4-6": true,
		"claude-haiku-4-5": true, "claude-3-7-sonnet-latest": true} {
		if got := anthropicSampling(model, 0); got != want {
			t.Errorf("%s: sends temperature 0 = %v, want %v", model, got, want)
		}
		if !anthropicSampling(model, 1) {
			t.Errorf("%s: temperature 1 is always accepted", model)
		}
	}
}
