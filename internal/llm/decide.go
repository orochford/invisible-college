package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
)

// Labels are the option letters of a decision (tools.LABELS).
const Labels = "ABCDEFGHIJKLMNOPQRST"

const decideSystem = "Make the requested decision from the supplied state. Follow the output format exactly."

// DecisionMessages is the OpenJev decision prompt (tools.decision_messages), verbatim. mode is "direct" (reply
// with one letter, for Decide) or "generation" (JSON probabilities).
func DecisionMessages(state, question string, options []string, mode string) []Message {
	n := min(len(options), len(Labels))
	labels := strings.Split(Labels[:n], "")
	lines := make([]string, n)
	for i := range n {
		lines[i] = labels[i] + ". " + options[i]
	}
	var instruction string
	if mode == "direct" {
		instruction = "Reply with exactly one option letter from: " + strings.Join(labels, ", ") + "."
	} else {
		instruction = "Estimate the probability that each allowed option is the correct decision.\n" +
			"Return only one JSON object mapping each option to its probability. Form every key as " +
			"\"<label>: <full option text>\" using the allowed options above.\n" +
			"For example, if the unrelated options were \"A. Route north\" and \"B. Route south\", valid output would be:\n" +
			"{\"A: Route north\": 0.65, \"B: Route south\": 0.35}\n" +
			"For the actual decision, include every supplied option exactly once and in order. Each value must be " +
			"a JSON number from 0 to 1, and the probabilities must sum to 1. Output JSON only, with no markdown or " +
			"explanation."
	}
	return []Message{System(decideSystem),
		User("State:\n" + state + "\n\nQuestion:\n" + question + "\n\nAllowed options:\n" + strings.Join(lines, "\n") +
			"\n\n" + instruction)}
}

// ErrNoLogprobs means Decide could not read option probabilities (the model or endpoint doesn't expose
// logprobs, or no option letter was among the top tokens). Callers fall back to a generated decision.
var ErrNoLogprobs = errors.New("option logprobs unavailable")

// DecideTimeout bounds one Decide request (the Python httpx timeout).
const DecideTimeout = 120 * time.Second

// Decide reads the option-letter logprobs of a one-token reply and softmaxes over the n supplied options only
// (tools._decide_direct). It talks to the OpenAI-compatible endpoint directly: a self-hosted server (openai/ or
// hosted_vllm/ with an api_base, where a grammar pins the token to the labels) or the HF router. Other refs return
// ErrNoLogprobs without a call. Options missing from the top 20 get a floor 2 nats below the smallest observed
// logprob. Any error means "fall back"; the call is recorded in llm_usage (kind defaults to "decide").
func (c *Client) Decide(ctx context.Context, ref ModelRef, messages []Message, n int, meta Meta) ([]float64, error) {
	n = min(n, len(Labels))
	if n < 1 {
		return nil, fmt.Errorf("decide needs at least one option")
	}
	isLocal := (ref.APIBase != "" && (strings.HasPrefix(ref.Model, "hosted_vllm/") || strings.HasPrefix(ref.Model, "openai/"))) ||
		IsLocalModel(ref.Model)
	if !isLocal && !strings.HasPrefix(ref.Model, "huggingface/") {
		return nil, ErrNoLogprobs
	}
	ep, err := c.endpoint(ref)
	if err != nil {
		return nil, err
	}
	if !isLocal { // as openai_compatible_endpoint: the HF router, whatever the api_base
		ep, _ = c.endpoint(ModelRef{Model: ref.Model})
	}
	labels := strings.Split(Labels[:n], "")
	body := map[string]any{"model": ep.model, "messages": oaMessages(messages), "max_tokens": 1, "temperature": 1,
		"logprobs": true, "top_logprobs": 20, "chat_template_kwargs": map[string]any{"enable_thinking": false}}
	if isLocal { // self-hosted llama.cpp / LM Studio: constrain the sampled token to the labels, as OpenJev does
		alts := make([]string, n)
		for i, l := range labels {
			alts[i] = `"` + l + `"`
		}
		body["grammar"] = "root ::= " + strings.Join(alts, " | ")
	}
	started := time.Now()
	rctx, cancel := context.WithTimeout(ctx, DecideTimeout)
	defer cancel()
	resp, err := c.post(rctx, ep, ref, ep.base+"/chat/completions", body, oaHeaders(ep))
	if err != nil {
		c.record(ctx, ref, meta, "decide", started, Usage{Estimated: true}, false)
		return nil, err
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	var r oaResponse
	if err == nil {
		err = json.Unmarshal(raw, &r)
	}
	if err != nil {
		c.record(ctx, ref, meta, "decide", started, Usage{Estimated: true}, false)
		return nil, readErr(ctx, ep, err)
	}
	u := Usage{Estimated: true}
	if ru := r.Usage.usage(); ru != nil {
		u = *ru
	}
	c.record(ctx, ref, meta, "decide", started, u, true)
	if len(r.Choices) == 0 || r.Choices[0].Logprobs == nil || len(r.Choices[0].Logprobs.Content) == 0 {
		return nil, ErrNoLogprobs
	}
	tops := r.Choices[0].Logprobs.Content[0].TopLogprobs
	return optionProbs(tops, labels)
}

func optionProbs(tops []oaTopLogprob, labels []string) ([]float64, error) {
	found := map[string]float64{}
	floor := math.Inf(1)
	for _, t := range tops {
		tok := strings.TrimSpace(t.Token)
		if _, seen := found[tok]; !seen && indexOf(labels, tok) >= 0 {
			found[tok] = t.Logprob
		}
		floor = math.Min(floor, t.Logprob)
	}
	if len(found) == 0 {
		return nil, ErrNoLogprobs
	}
	floor -= 2.0
	logits := make([]float64, len(labels))
	m := math.Inf(-1)
	for i, l := range labels {
		v, ok := found[l]
		if !ok {
			v = floor
		}
		logits[i] = v
		m = math.Max(m, v)
	}
	total := 0.0
	for i, v := range logits {
		logits[i] = math.Exp(v - m)
		total += logits[i]
	}
	for i := range logits {
		logits[i] /= total
	}
	return logits, nil
}

func indexOf(xs []string, s string) int {
	for i, x := range xs {
		if x == s {
			return i
		}
	}
	return -1
}
