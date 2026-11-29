package webtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"dixie/internal/agent"
	"dixie/internal/llm"
)

// The models preset: list_models, ask_model, decide (tools.py).

func init() {
	add("list_models", listModels, hasDB)
	add("ask_model", askModel, hasDB)
	add("decide", decide, hasDB)
}

func client(env *agent.NativeEnv) *llm.Client {
	if env.LLM != nil {
		return env.LLM
	}
	return llm.New(llm.PGRecorder{DB: env.DB})
}

func listModels(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	rows, err := env.DB.Query(ctx, "SELECT alias, model, coalesce(api_base, ''), description FROM model_aliases ORDER BY alias")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var alias, model, base, desc string
		if err := rows.Scan(&alias, &model, &base, &desc); err != nil {
			return "", err
		}
		status := "available"
		if base != "" && llm.ExpandAPIBase(base) == "" {
			status = "UNAVAILABLE (set " + string([]rune(base)[min(4, len([]rune(base))):]) + ")"
		}
		lines = append(lines, fmt.Sprintf("- %s: %s [%s] %s", alias, model, status, desc))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "No aliases configured. Raw LiteLLM model strings also work.", nil
	}
	return strings.Join(lines, "\n"), nil
}

// resolve is llm.resolve: an unset endpoint variable is the tool's error.
func resolve(ctx context.Context, env *agent.NativeEnv, name string) (llm.ModelRef, error) {
	ref, err := llm.Resolve(ctx, env.DB, name, agent.DefaultModel())
	var mu *llm.ModelUnavailableError
	if errors.As(err, &mu) {
		return ref, agent.Errorf("%s", mu.Error())
	}
	return ref, err
}

func meta(kind string, call agent.Call) llm.Meta {
	return llm.Meta{Kind: kind, Agent: call.Agent.Name, TaskID: call.Turn.TaskID}
}

func askModel(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	maxTokens, err := intArg(a, "max_tokens", 1500)
	if err != nil {
		return "", err
	}
	ref, err := resolve(ctx, env, a.Str("model", ""))
	if err != nil {
		return "", err
	}
	var msgs []llm.Message
	if a.Bool("system", false) {
		msgs = append(msgs, llm.System(a.Str("system", "")))
	}
	msgs = append(msgs, llm.User(a.Str("prompt", "")))
	fb := agent.EnvFallback()
	reason := ""
	if ref.APIBase == "" && fb.Alias != "" {
		reason = llm.Down.HostedDown()
	}
	c := client(env)
	if reason == "" {
		res, err := c.Complete(ctx, ref, msgs, llm.Options{Temperature: llm.Temp(0.3), MaxTokens: maxTokens, Meta: meta("ask_model", call)})
		if err == nil {
			return truncate("[" + ref.Label() + "]\n" + res.Text), nil
		}
		if reason = llm.DownReason(ref, err, fb.Alias); reason == "" {
			return "", err
		}
		llm.Down.MarkDown(reason)
	}
	off, err := resolve(ctx, env, fb.Alias)
	if err != nil {
		return "", err
	}
	res, err := c.Complete(ctx, off, msgs, llm.Options{Temperature: llm.Temp(0.3), MaxTokens: min(maxTokens, fb.MaxTokens),
		Meta: meta("ask_model", call)})
	if err != nil {
		return "", err
	}
	return truncate(fmt.Sprintf("[%s, offline fallback: %s unavailable (%s)]\n%s", off.Label(), ref.Label(), reason, res.Text)), nil
}

var (
	thinkRe   = regexp.MustCompile(`(?i)^<think>[\s\S]*?</think>\s*`)
	jsonObjRe = regexp.MustCompile(`\{[\s\S]*\}`)
)

// decideGenerate is _decide_generate: JSON probabilities from a plain completion.
func decideGenerate(ctx context.Context, c *llm.Client, ref llm.ModelRef, msgs []llm.Message, options []string, m llm.Meta) ([]float64, error) {
	res, err := c.Complete(ctx, ref, msgs, llm.Options{Temperature: llm.Temp(0), MaxTokens: 800, Meta: m})
	if err != nil {
		return nil, err
	}
	text := thinkRe.ReplaceAllString(pyStripStr(res.Text), "")
	js := jsonObjRe.FindString(text)
	if js == "" {
		return nil, agent.Errorf("model did not return JSON probabilities: %s", string([]rune(text)[:min(200, len([]rune(text)))]))
	}
	parsed, _ := agent.PreviewArgs(js)
	if !json.Valid([]byte(js)) {
		return nil, &ValueError{"invalid JSON"}
	}
	labels := llm.Labels
	probs := make([]float64, 0, len(options))
	for i, o := range options {
		l := labels[i : i+1]
		v, ok := parsed.Get(l + ": " + o)
		if !ok || v == nil {
			v = any(json.Number("0"))
			for _, k := range parsed.Keys() {
				ks := pyStripStr(k)
				if strings.HasPrefix(ks, l+":") || ks == l || ks == o {
					v, _ = parsed.Get(k)
					break
				}
			}
		}
		f, err := pyFloat(v)
		if err != nil {
			return nil, err
		}
		probs = append(probs, max(f, 0))
	}
	total := 0.0
	for _, p := range probs {
		total += p
	}
	if total == 0 {
		total = 1
	}
	for i := range probs {
		probs[i] /= total
	}
	return probs, nil
}

// pyFloat is float(v) for a decoded JSON value.
func pyFloat(v any) (float64, error) {
	switch x := v.(type) {
	case json.Number:
		return x.Float64()
	case float64:
		return x, nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return 0, &ValueError{"could not convert string to float: " + agent.PyRepr(x)}
		}
		return f, nil
	}
	return 0, &TypeError{"float() argument must be a string or a real number"}
}

func decide(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	options := a.StrList("options")
	if len(options) < 2 || len(options) > 20 {
		return "", agent.Errorf("decide needs between 2 and 20 options")
	}
	state, question := a.Str("state", ""), a.Str("question", "")
	candidates := []string{"jev", "decider", "small"}
	if m := a.Str("model", ""); m != "" {
		candidates = []string{m}
	}
	c := client(env)
	var errs []string
	for _, name := range candidates {
		ref, err := resolve(ctx, env, name)
		if err != nil {
			var te *agent.ToolError
			if errors.As(err, &te) {
				errs = append(errs, te.Msg)
				continue
			}
			return "", err
		}
		m := meta("decide", call)
		probs, err := c.Decide(ctx, ref, llm.DecisionMessages(state, question, options, "direct"), len(options), m)
		mode := "option logprobs"
		if err != nil || probs == nil {
			probs, err = decideGenerate(ctx, c, ref, llm.DecisionMessages(state, question, options, "generation"), options, m)
			if err != nil {
				msg := err.Error()
				var te *agent.ToolError
				if errors.As(err, &te) {
					msg = te.Msg
				}
				errs = append(errs, ref.Label()+": "+msg)
				continue
			}
			mode = "generated JSON"
		}
		idx := make([]int, len(options))
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(i, j int) bool { return probs[idx[i]] > probs[idx[j]] })
		lines := make([]string, len(idx))
		for k, i := range idx {
			lines[k] = fmt.Sprintf("%c. %s: %.3f", llm.Labels[i], options[i], probs[i])
		}
		return "decision by " + ref.Label() + " via " + mode + "\n" + strings.Join(lines, "\n"), nil
	}
	return "", agent.Errorf("no decision model worked: %s", strings.Join(errs, "; "))
}

// pyStripStr is str.strip().
func pyStripStr(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return r == ' ' || (r >= '\t' && r <= '\r') || (r >= 0x1c && r <= 0x1f) || r == 0x85 || r == 0xa0 ||
			r == 0x1680 || (r >= 0x2000 && r <= 0x200a) || r == 0x2028 || r == 0x2029 || r == 0x202f || r == 0x205f || r == 0x3000
	})
}
