package clijobs

// Model calls for the ported commands that ask a model, as the Python code makes them: an alias resolved from
// model_aliases (llm.resolve), one user message through llm.complete with the call's own temperature, max_tokens
// and usage kind (one llm_usage row per attempt, ok=false for a failed one), llm._retry around it, and the
// tolerant JSON readers of graph_tools (_json_object and friends) on the reply. No fallback model: an alias that
// can't be called fails the call, and the command fails or records it exactly where Python does.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"dixie/internal/llm"
)

// Completer is what the commands need from a model client; *llm.Client is one. Tests give a stub.
type Completer interface {
	Complete(ctx context.Context, ref llm.ModelRef, messages []llm.Message, opts llm.Options) (llm.Result, error)
}

func (e *Env) model() Completer {
	if e.LLM == nil {
		e.LLM = llm.New(llm.PGRecorder{DB: e.Pool})
	}
	return e.LLM
}

// resolve is llm.resolve(repo, name): an alias from model_aliases, or a model string passed through.
func (e *Env) resolve(ctx context.Context, name string) (llm.ModelRef, error) {
	return llm.Resolve(ctx, e.Pool, name, "")
}

// call is one llm.complete(ref, [{"role": "user", "content": prompt}], temperature=temp, max_tokens=maxTokens,
// usage_meta=(kind, None, None)) -> the reply's text ("" for none). maxTokens 0 sends none.
type call struct {
	Temp      float64
	MaxTokens int
	Kind      string
	Format    *llm.ResponseFormat
	System    string // a system message first ("" = none)
	Extra     map[string]any
}

func (e *Env) complete(ctx context.Context, ref llm.ModelRef, prompt string, c call) (string, error) {
	msgs := []llm.Message{llm.User(prompt)}
	if c.System != "" {
		msgs = []llm.Message{llm.System(c.System), llm.User(prompt)}
	}
	extra := c.Extra
	if extra == nil && strings.HasPrefix(ref.Model, "huggingface/") {
		// Batch jobs (news scoring, extraction, the chronicle) ask for short, structured answers. Reasoning models
		// on Hugging Face (GLM-5.3-Flash) otherwise often think until the token limit and return no answer at all
		// (news items were left "Not scored"). Only Hugging Face's router is sent the field: some other
		// OpenAI-compatible servers reject fields they don't know.
		extra = map[string]any{"reasoning_effort": "low"}
	}
	res, err := e.model().Complete(ctx, ref, msgs, llm.Options{Temperature: llm.Temp(c.Temp), MaxTokens: c.MaxTokens,
		ResponseFormat: c.Format, Extra: extra, Meta: llm.Meta{Kind: c.Kind}})
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

// retryScale scales llm._retry's waits; tests set it to 0.
var retryScale = 1.0

// transient is llm._transient: server errors, rate limits, timeouts and connection errors are worth retrying;
// bad requests and auth errors are not.
func transient(err error) bool {
	var ae *llm.APIError
	if errors.As(err, &ae) {
		return ae.Status >= 500 || ae.Status == 429
	}
	var ce *llm.ConnError
	return errors.As(err, &ce) || errors.Is(err, context.DeadlineExceeded)
}

// retry is llm._retry(call, attempts, base): waits base, 2·base, 4·base ... seconds between transient failures.
func retry(ctx context.Context, attempts int, base float64, fn func() (string, error)) (string, error) {
	for n := 0; ; n++ {
		out, err := fn()
		if err == nil {
			return out, nil
		}
		if n == attempts-1 || !transient(err) {
			return "", err
		}
		d := time.Duration(base * math.Pow(2, float64(n)) * retryScale * float64(time.Second))
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(d):
		}
	}
}

// pyExc is an exception as Python prints it (`f"{type(exc).__name__}: {exc}"`). Model errors keep their Go text
// (LiteLLM's exception names have no Go counterpart).
func pyExc(err error) string {
	var pe *PyError
	if errors.As(err, &pe) {
		return pe.Error()
	}
	var ae *llm.APIError
	if errors.As(err, &ae) {
		return "APIError: " + err.Error()
	}
	var ce *llm.ConnError
	if errors.As(err, &ce) {
		return "APIConnectionError: " + err.Error()
	}
	if errors.Is(err, llm.ErrModelUnavailable) {
		return "ModelUnavailable: " + err.Error()
	}
	return "Exception: " + err.Error()
}

// ── JSON as json.loads reads it ─────────────────────────────────────────────────────────────────────────────

// jkv/jdict: a JSON object with its keys in order (Python dicts keep it). Values are nil, bool, string, int64,
// PyFloat, []any or jdict.
type jkv struct {
	K string
	V any
}
type jdict []jkv

func (d jdict) get(k string) (any, bool) {
	for _, kv := range d {
		if kv.K == k {
			return kv.V, true
		}
	}
	return nil, false
}

// g is d.get(k) (nil when missing).
func (d jdict) g(k string) any { v, _ := d.get(k); return v }

func (d jdict) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, kv := range d {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(kv.K)
		b.Write(k)
		b.WriteByte(':')
		v, err := json.Marshal(kv.V)
		if err != nil {
			return nil, err
		}
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// pyLoads is json.loads; the error is json's ("JSONDecodeError: ..."). Like Python it accepts NaN and
// Infinity; unlike Python it ignores text after the first value (more tolerant, never less).
func pyLoads(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(nanFix(s)))
	dec.UseNumber()
	v, err := jtok(dec)
	if err != nil {
		return nil, &PyError{"JSONDecodeError", err.Error()}
	}
	return v, nil
}

var nanRe = regexp.MustCompile(`(:\s*|\[\s*|,\s*)(-?Infinity|NaN)\b`)

// nanFix turns the NaN/Infinity json.loads accepts into strings Go can read; they come back as floats in jnum.
func nanFix(s string) string {
	if !strings.Contains(s, "NaN") && !strings.Contains(s, "Infinity") {
		return s
	}
	return nanRe.ReplaceAllString(s, `$1"\u0000$2"`)
}

func jtok(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch x := t.(type) {
	case json.Delim:
		switch x {
		case '{':
			o := jdict{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := jtok(dec)
				if err != nil {
					return nil, err
				}
				k, _ := kt.(string)
				replaced := false
				for i := range o { // a repeated key keeps its first place and its last value
					if o[i].K == k {
						o[i].V, replaced = v, true
					}
				}
				if !replaced {
					o = append(o, jkv{k, v})
				}
			}
			_, err := dec.Token()
			return o, err
		case '[':
			out := []any{}
			for dec.More() {
				v, err := jtok(dec)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			_, err := dec.Token()
			return out, err
		}
		return nil, fmt.Errorf("unexpected %v", x)
	case json.Number:
		return jnum(x), nil
	case string:
		switch x {
		case "\x00NaN":
			return PyFloat(math.NaN()), nil
		case "\x00Infinity":
			return PyFloat(math.Inf(1)), nil
		case "\x00-Infinity":
			return PyFloat(math.Inf(-1)), nil
		}
		return x, nil
	}
	return t, nil
}

func jnum(x json.Number) any {
	s := x.String()
	if !strings.ContainsAny(s, ".eE") {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	}
	f, _ := strconv.ParseFloat(s, 64)
	return PyFloat(f)
}

var (
	thinkRe   = regexp.MustCompile(`(?i)^<think>[\s\S]*?</think>\s*`)
	fenceRe   = regexp.MustCompile("(?m)^```(?:json)?|```$")
	objRe     = regexp.MustCompile(`\{[\s\S]*\}`)
	arrRe     = regexp.MustCompile(`\[[\s\S]*\]`)
	errNoJSON = &PyError{"ValueError", "no JSON object in the model's reply"}
)

// stripReply removes a leading <think> block and code fences, as _json_object does.
func stripReply(text string) string {
	t := thinkRe.ReplaceAllString(PyStrip(text), "")
	return PyStrip(fenceRe.ReplaceAllString(PyStrip(t), ""))
}

// jsonObject is graph_tools._json_object: the outermost {...} of the reply, parsed. Like Python, the value is
// whatever json.loads makes of it (always an object, since the match starts with "{").
func jsonObject(text string) (jdict, error) {
	m := objRe.FindString(stripReply(text))
	if m == "" {
		return nil, errNoJSON
	}
	v, err := pyLoads(m)
	if err != nil {
		return nil, err
	}
	d, _ := v.(jdict)
	return d, nil
}

// ── Python values of decoded JSON ───────────────────────────────────────────────────────────────────────────

// jTruthy is bool(v) for a decoded JSON value.
func jTruthy(v any) bool {
	switch x := v.(type) {
	case jdict:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return pyTruthy(v)
}

// jStr is str(v) for a decoded JSON value.
func jStr(v any) string {
	switch x := v.(type) {
	case []any, jdict:
		return jRepr(x)
	}
	return pyStr(v)
}

// jRepr is repr(v) for a decoded JSON value.
func jRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return PyRepr(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = jRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case jdict:
		parts := make([]string, len(x))
		for i, kv := range x {
			parts[i] = PyRepr(kv.K) + ": " + jRepr(kv.V)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return pyStr(v)
}

// jOrStr is str(v or "").
func jOrStr(v any) string {
	if !jTruthy(v) {
		return ""
	}
	return jStr(v)
}

// jInt is int(v): ints, floats (truncated), bools and numeric strings; ok=false where Python raises.
func jInt(v any) (int, bool) {
	switch x := v.(type) {
	case int64:
		return int(x), true
	case int:
		return x, true
	case PyFloat:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return int(f), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		return pyInt(x)
	}
	return 0, false
}

// jFloat is float(v); ok=false where Python raises.
func jFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case PyFloat:
		return float64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		t := PyStrip(x)
		switch strings.ToLower(t) {
		case "nan", "+nan", "-nan":
			return math.NaN(), true
		case "inf", "+inf", "infinity", "+infinity":
			return math.Inf(1), true
		case "-inf", "-infinity":
			return math.Inf(-1), true
		}
		return pyFloat(x)
	}
	return 0, false
}

// sortedByCountDesc is sorted(d.items(), key=lambda x: -x[1]) for a dict of counts (stable on the dict's order).
func sortedByCountDesc(d jdict) jdict {
	out := append(jdict(nil), d...)
	sort.SliceStable(out, func(i, j int) bool {
		a, _ := jFloat(out[i].V)
		b, _ := jFloat(out[j].V)
		return a > b
	})
	return out
}
