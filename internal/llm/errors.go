package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"dixie/internal/httperr"
)

// APIError is a provider's error reply: an HTTP error status, or an error event inside a stream.
type APIError struct {
	Provider string // huggingface | openai | local | anthropic | ...
	Model    string
	Status   int    // HTTP status; for stream error events the status the error type implies (0 if none)
	Type     string // provider error type/code when given (e.g. overloaded_error, rate_limit_error)
	Message  string
	Hint     string // what to do, in plain words (httperr.Hint: "Anthropic credit balance is too low: top up at ...")
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("%s %s", e.Provider, e.Model)
	if e.Status != 0 {
		s += fmt.Sprintf(": HTTP %d", e.Status)
	}
	if e.Type != "" {
		s += " " + e.Type
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Hint != "" && !strings.Contains(e.Message, e.Hint) {
		s += " (" + e.Hint + ")"
	}
	return s
}

// ConnError is a transport failure: the request couldn't be sent, or the response broke off.
type ConnError struct {
	Provider string
	Err      error
}

func (e *ConnError) Error() string { return e.Provider + " connection error: " + e.Err.Error() }
func (e *ConnError) Unwrap() error { return e.Err }

// apiErrorFromBody builds an APIError from a non-2xx response body, pulling out the provider's message.
func apiErrorFromBody(ep endpoint, ref ModelRef, status int, body []byte) *APIError {
	e := &APIError{Provider: ep.name, Model: ref.Model, Status: status, Type: httperr.ErrorType(body)}
	if m := httperr.Reason(0, body); m != "status 0" && json.Valid(body) {
		e.Message = m
	}
	if e.Message == "" { // not the provider's JSON (an HTML error page, say): the status text, never the raw body
		e.Message = httperr.Reason(status, nil)
		if status == 0 {
			e.Message = truncRunes(strings.Join(strings.Fields(string(body)), " "), 200)
		}
	}
	e.Hint = httperr.Hint(ep.name, status, e.Type, e.Message)
	if status == 401 || status == 403 {
		if h := httperr.AuthHint(ep.name); h != "" {
			e.Message += ". " + h
		}
	}
	if t := truncRunes(e.Message, 500); t != e.Message {
		e.Message = t + "…"
	}
	Failures.record(e)
	return e
}

// ── what the providers last said ────────────────────────────────────────────────────────────────────────

// FailureRegistry remembers, per provider, the last account problem a call met (credit used up, quota, a
// rejected key): System → Models shows it on the roles that use the provider, and Automatic stops picking its
// models until a call works again, the key changes (Forget), or 6 hours pass.
type FailureRegistry struct {
	mu  sync.Mutex
	m   map[string]Failure
	Now func() time.Time
	// File, when set (by serve), keeps the problems across restarts: without it a restart made a provider whose
	// credit had run out look fine again ("works", "Use it for all jobs") until the next call failed.
	File string
}

// Load reads the problems saved in File (a missing or broken file = none).
func (f *FailureRegistry) Load() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.File == "" {
		return
	}
	b, err := os.ReadFile(f.File)
	if err != nil {
		return
	}
	var m map[string]Failure
	if json.Unmarshal(b, &m) == nil {
		f.m = m
	}
}

// save writes the problems to File (caller holds mu).
func (f *FailureRegistry) save() {
	if f.File == "" {
		return
	}
	b, err := json.Marshal(f.m)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(f.File), 0o700)
	tmp := f.File + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, f.File)
	}
}

// Failure is one provider's last account problem.
type Failure struct {
	Hint string
	At   time.Time
}

// Failures is the process-wide registry.
var Failures = &FailureRegistry{}

// FailureTTL is how long a failure counts without a new call.
const FailureTTL = 6 * time.Hour

func (f *FailureRegistry) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *FailureRegistry) record(e *APIError) {
	if e == nil || !httperr.Account(e.Hint) || e.Provider == "local" || e.Provider == "ollama" || e.Provider == "" {
		return
	}
	f.Record(e.Provider, e.Hint)
}

// Record notes a provider's account problem.
func (f *FailureRegistry) Record(provider, hint string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m == nil {
		f.m = map[string]Failure{}
	}
	f.m[provider] = Failure{Hint: hint, At: f.now()}
	f.save()
}

// Clear forgets a provider's problem (a call worked, or its key changed; "" = every provider).
func (f *FailureRegistry) Clear(provider string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if provider == "" {
		f.m = nil
		f.save()
		return
	}
	if _, ok := f.m[provider]; !ok {
		return
	}
	delete(f.m, provider)
	f.save()
}

// Get is a provider's current problem ("" = none).
func (f *FailureRegistry) Get(provider string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.m[provider]
	if !ok || f.now().Sub(x.At) > FailureTTL {
		return ""
	}
	return x.Hint
}

// anthropicErrorStatus maps an Anthropic error type to its documented HTTP status (for stream error events).
func anthropicErrorStatus(typ string) int {
	switch typ {
	case "invalid_request_error":
		return 400
	case "authentication_error":
		return 401
	case "billing_error":
		return 402
	case "permission_error":
		return 403
	case "not_found_error":
		return 404
	case "request_too_large":
		return 413
	case "rate_limit_error":
		return 429
	case "api_error":
		return 500
	case "timeout_error":
		return 504
	case "overloaded_error":
		return 529
	}
	return 0
}

// DownReason is agent_loop.provider_down: why a hosted model can't be reached (out of credits, auth, outage,
// network), or "" if err is some other error, there is no fallback model, or ref is already local (has an
// api_base) or is the fallback itself. Only then does a turn fall back to the offline model.
func DownReason(ref ModelRef, err error, fallback string) string {
	if fallback == "" || ref.IsLocal() || ref.Alias == fallback {
		return ""
	}
	return downClass(err)
}

// ProviderDown reports whether err is the kind of failure that marks hosted providers down: HTTP
// 401/402/403/429/5xx, an out-of-credits message, a connection error or a timeout. Cancellation is not.
func ProviderDown(err error) bool { return downClass(err) != "" }

func downClass(err error) string {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	var ae *APIError
	if errors.As(err, &ae) {
		if strings.Contains(ae.Hint, "credit") || strings.Contains(ae.Hint, "quota") {
			return "HTTP 402 Payment Required: out of credits"
		}
		if s := ae.Status; s == 401 || s == 402 || s == 403 || s == 429 || s >= 500 {
			r := fmt.Sprintf("HTTP %d", s)
			if s == 402 {
				r += " Payment Required: out of credits"
			}
			return r
		}
	}
	text := err.Error()
	if strings.Contains(text, "Payment Required") || strings.Contains(text, "pre-paid credits") {
		return "HTTP 402 Payment Required: out of credits"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var ce *ConnError
	var ue *url.Error
	var oe *net.OpError
	if errors.As(err, &ce) || errors.As(err, &ue) || errors.As(err, &oe) {
		return "connection error"
	}
	return ""
}

// DownFor is how long hosted models count as down after a failure (agent_loop.DOWN_FOR).
const DownFor = 300 * time.Second

// DownRegistry remembers that hosted models were found down (agent_loop._down / mark_down / hosted_down).
type DownRegistry struct {
	mu     sync.Mutex
	until  time.Time
	reason string
	at     time.Time
	Now    func() time.Time // nil = time.Now
}

// Down is the process-wide registry, as the Python module global.
var Down = &DownRegistry{}

func (d *DownRegistry) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// MarkDown records that hosted models are down for DownFor.
func (d *DownRegistry) MarkDown(reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := d.now()
	d.until, d.reason, d.at = n.Add(DownFor), reason, n
}

// Clear forgets a failure.
func (d *DownRegistry) Clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.until, d.reason = time.Time{}, ""
}

// HostedDown is the reason hosted models were found down in the last DownFor, as
// "HTTP 402 ..., since 14:05; retrying in 5 min", or "".
func (d *DownRegistry) HostedDown() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := d.now()
	if d.reason == "" || !n.Before(d.until) {
		return ""
	}
	mins := int(d.until.Sub(n).Seconds())/60 + 1
	return fmt.Sprintf("%s, since %s; retrying in %d min", d.reason, d.at.Format("15:04"), mins)
}

// Check classifies err for ref (DownReason) and, if it means hosted models are down, marks them down.
// It returns the reason, or "".
func (d *DownRegistry) Check(ref ModelRef, err error, fallback string) string {
	r := DownReason(ref, err, fallback)
	if r != "" {
		d.MarkDown(r)
	}
	return r
}

// OfflineRoute is agent_loop.offline_route: "chosen" when ref is the fallback alias itself, the HostedDown
// reason when ref is hosted and hosted models were just found down, else "" (a normal call).
func (d *DownRegistry) OfflineRoute(ref ModelRef, fallback string) string {
	if fallback == "" {
		return ""
	}
	if ref.Alias == fallback {
		return "chosen"
	}
	if !ref.IsLocal() {
		return d.HostedDown()
	}
	return ""
}
