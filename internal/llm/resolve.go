package llm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ModelRef is a concrete model to call: a LiteLLM-style model string ("huggingface/zai-org/GLM-5.3",
// "openai/qwen3.5-4b", "anthropic/claude-sonnet-5-5") plus an optional endpoint override, as llm.ModelRef.
type ModelRef struct {
	Model    string
	APIBase  string // expanded endpoint ("" = the provider's own)
	Alias    string // the alias it was resolved from, if any
	ToolMode string // native | json
	PriceIn  *float64
	PriceOut *float64 // USD per 1M tokens, from the alias
}

// Ref is a raw model string with no alias.
func Ref(model string) ModelRef { return ModelRef{Model: model, ToolMode: "native"} }

// Label is "alias→model", or the model string.
func (r ModelRef) Label() string {
	if r.Alias != "" {
		return r.Alias + "→" + r.Model
	}
	return r.Model
}

// JSONMode reports whether tool calls go through the constrained-JSON protocol for this model.
func (r ModelRef) JSONMode() bool { return r.ToolMode == "json" }

// ErrModelUnavailable is matched (errors.Is) by *ModelUnavailableError.
var ErrModelUnavailable = errors.New("model unavailable")

// ModelUnavailableError: an alias's endpoint comes from an environment variable that is unset.
type ModelUnavailableError struct {
	Alias, Var, Model string
}

func (e *ModelUnavailableError) Error() string {
	return fmt.Sprintf("model alias '%s' needs %s to be set (endpoint for %s)", e.Alias, e.Var, e.Model)
}

func (e *ModelUnavailableError) Is(target error) bool { return target == ErrModelUnavailable }

// ExpandAPIBase: "env:VAR" -> $VAR ("" if unset); literal URLs pass through.
func ExpandAPIBase(v string) string {
	if strings.HasPrefix(v, "env:") {
		return os.Getenv(v[4:])
	}
	return v
}

// LocalChat starts (if needed) the llama-server for library model id and returns its OpenAI base URL (…/v1):
// "local/<id>" model strings (internal/localmodels; set by cmd/dixie). LocalToolMode is that model's tool mode.
var (
	LocalChat     func(ctx context.Context, id string) (string, error)
	LocalToolMode func(id string) string
)

// IsLocalModel reports whether a model string is a local library model ("local/<id>").
func IsLocalModel(model string) bool { return strings.HasPrefix(model, "local/") }

// IsLocal reports whether ref runs on this machine or the user's own server (an api_base, or a local/ model).
func (r ModelRef) IsLocal() bool { return r.APIBase != "" || IsLocalModel(r.Model) }

// Querier is what Resolve needs from a pool (*pgxpool.Pool, *pgx.Conn, pgx.Tx).
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Resolve an alias ("small", "jev", case-insensitive) from model_aliases, or pass a model string containing "/"
// through as is (as does a name that is not an alias). An empty name means defaultModel (DIXIE_DEFAULT_MODEL).
// q may be nil (no alias lookup). An alias whose api_base is "env:VAR" with VAR unset is a
// *ModelUnavailableError.
func Resolve(ctx context.Context, q Querier, name, defaultModel string) (ModelRef, error) {
	if name == "" {
		name = defaultModel
	}
	if role, ok := strings.CutPrefix(name, RolePrefix); ok {
		return resolveRole(ctx, q, role, defaultModel)
	}
	if IsLocalModel(name) {
		ref := Ref(name)
		if LocalToolMode != nil {
			if m := LocalToolMode(strings.TrimPrefix(name, "local/")); m != "" {
				ref.ToolMode = m
			}
		}
		return ref, nil
	}
	if q == nil || strings.Contains(name, "/") {
		return Ref(name), nil
	}
	var (
		alias, model, toolMode string
		apiBase                *string
		pin, pout              *float64
	)
	err := q.QueryRow(ctx, "SELECT alias, model, api_base, tool_mode, price_in, price_out FROM model_aliases "+
		"WHERE lower(alias)=lower($1)", name).Scan(&alias, &model, &apiBase, &toolMode, &pin, &pout)
	if errors.Is(err, pgx.ErrNoRows) {
		if role := roleOfAlias(name); role != "" {
			return ModelRef{}, &RoleUnsetError{Alias: name, Role: role}
		}
		return Ref(name), nil
	}
	if err != nil {
		return ModelRef{}, fmt.Errorf("resolve model %q: %w", name, err)
	}
	ref := ModelRef{Model: model, Alias: alias, ToolMode: toolMode, PriceIn: pin, PriceOut: pout}
	if ref.ToolMode == "" {
		ref.ToolMode = "native"
	}
	if apiBase != nil && *apiBase != "" {
		ref.APIBase = ExpandAPIBase(*apiBase)
		if ref.APIBase == "" {
			return ModelRef{}, &ModelUnavailableError{Alias: alias, Var: strings.TrimPrefix(*apiBase, "env:"), Model: model}
		}
	}
	return ref, nil
}

// Provider kinds.
const (
	ProviderOpenAI    = "openai"    // any OpenAI-compatible /chat/completions server
	ProviderAnthropic = "anthropic" // Anthropic Messages API
)

// endpoint is where and how a ModelRef is called.
type endpoint struct {
	provider string // ProviderOpenAI | ProviderAnthropic
	name     string // for errors: huggingface, openai, local, anthropic, ...
	base     string // without trailing slash; OpenAI: .../v1, Anthropic: host root or .../v1
	model    string // the id sent in the request body
	key      string // "" = no auth header
	keyVar   string // the env var a missing key should be set in ("" = a key is optional)
}

// Default endpoints, overridable on the Client (tests point them at httptest servers).
const (
	DefaultAnthropicBase = "https://api.anthropic.com"
	DefaultHFRouterBase  = "https://router.huggingface.co/v1"
	DefaultOpenAIBase    = "https://api.openai.com/v1"
)

// Other OpenAI-compatible prefixes LiteLLM routed for Dixie's provider list (llm.PROVIDERS).
var compatPrefixes = map[string]struct{ base, keyVar string }{
	"gemini/":     {"https://generativelanguage.googleapis.com/v1beta/openai", "GEMINI_API_KEY"},
	"groq/":       {"https://api.groq.com/openai/v1", "GROQ_API_KEY"},
	"openrouter/": {"https://openrouter.ai/api/v1", "OPENROUTER_API_KEY"},
	"mistral/":    {"https://api.mistral.ai/v1", "MISTRAL_API_KEY"},
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// HFModelID is the router model id for a "huggingface/..." model string, as llm.openai_compatible_endpoint
// builds it: "huggingface/<provider>/<org>/<model>" -> "<org>/<model>:<provider>"; two parts pass through and
// the router picks the provider.
func HFModelID(model string) string {
	parts := strings.Split(strings.TrimPrefix(model, "huggingface/"), "/")
	if len(parts) == 3 {
		return parts[1] + "/" + parts[2] + ":" + parts[0]
	}
	return strings.Join(parts, "/")
}

// localKey is the key for a self-hosted OpenAI-compatible server (llama.cpp, LM Studio), as ModelRef.kwargs.
func localKey() string {
	if k := firstEnv("JEV_API_KEY", "OPENAI_API_KEY"); k != "" {
		return k
	}
	return "none"
}

func (c *Client) endpoint(ref ModelRef) (endpoint, error) {
	m := ref.Model
	prefix, rest, hasPrefix := strings.Cut(m, "/")
	if !hasPrefix {
		// LiteLLM infers the provider of a bare model name: claude-* is Anthropic, gpt-*/o-series OpenAI.
		rest = m
		if strings.HasPrefix(m, "claude") {
			prefix = "anthropic"
		} else {
			prefix = "openai"
		}
	}
	trim := func(s string) string { return strings.TrimRight(s, "/") }
	switch prefix {
	case "anthropic":
		base := firstNonEmpty(ref.APIBase, firstEnv("ANTHROPIC_API_BASE", "ANTHROPIC_BASE_URL"), c.AnthropicBase, DefaultAnthropicBase)
		return endpoint{provider: ProviderAnthropic, name: "anthropic", base: trim(base), model: rest,
			key: os.Getenv("ANTHROPIC_API_KEY"), keyVar: "ANTHROPIC_API_KEY"}, nil
	case "huggingface":
		if ref.APIBase != "" { // a dedicated endpoint (TGI / Inference Endpoint) speaking the OpenAI API
			return endpoint{provider: ProviderOpenAI, name: "huggingface", base: trim(ref.APIBase), model: HFModelID(m),
				key: os.Getenv("HF_TOKEN")}, nil
		}
		return endpoint{provider: ProviderOpenAI, name: "huggingface", base: trim(firstNonEmpty(c.HFBase, DefaultHFRouterBase)),
			model: HFModelID(m), key: os.Getenv("HF_TOKEN"), keyVar: "HF_TOKEN"}, nil
	case "openai", "hosted_vllm":
		if ref.APIBase != "" {
			return endpoint{provider: ProviderOpenAI, name: "local", base: trim(ref.APIBase), model: rest, key: localKey()}, nil
		}
		if prefix == "hosted_vllm" {
			base := os.Getenv("HOSTED_VLLM_API_BASE")
			if base == "" {
				return endpoint{}, fmt.Errorf("%s needs an api_base (or HOSTED_VLLM_API_BASE)", m)
			}
			return endpoint{provider: ProviderOpenAI, name: "local", base: trim(base), model: rest, key: localKey()}, nil
		}
		base := firstNonEmpty(firstEnv("OPENAI_BASE_URL", "OPENAI_API_BASE"), c.OpenAIBase, DefaultOpenAIBase)
		return endpoint{provider: ProviderOpenAI, name: "openai", base: trim(base), model: rest,
			key: os.Getenv("OPENAI_API_KEY"), keyVar: "OPENAI_API_KEY"}, nil
	case "local":
		if LocalChat == nil {
			return endpoint{}, fmt.Errorf("%s: local models are not available in this program", m)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		base, err := LocalChat(ctx, rest)
		if err != nil {
			return endpoint{}, err
		}
		return endpoint{provider: ProviderOpenAI, name: "local", base: trim(base), model: rest, key: "none"}, nil
	case "ollama", "ollama_chat":
		base := firstNonEmpty(ref.APIBase, os.Getenv("OLLAMA_API_BASE"), "http://localhost:11434")
		return endpoint{provider: ProviderOpenAI, name: "ollama", base: trim(base) + "/v1", model: rest}, nil
	}
	if p, ok := compatPrefixes[prefix+"/"]; ok {
		return endpoint{provider: ProviderOpenAI, name: prefix, base: trim(firstNonEmpty(ref.APIBase, p.base)), model: rest,
			key: os.Getenv(p.keyVar), keyVar: p.keyVar}, nil
	}
	return endpoint{}, fmt.Errorf("unsupported model provider %q in %s", prefix, m)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Provider returns ProviderOpenAI or ProviderAnthropic for a ref, or an error for an unknown prefix.
func (c *Client) Provider(ref ModelRef) (string, error) {
	ep, err := c.endpoint(ref)
	return ep.provider, err
}

// MissingKey is the environment variable ref's hosted provider needs and that is not set ("" = nothing missing:
// a key is there, or none is needed). It starts nothing: a local/ model is not looked at (its file is the
// library's business). err is an unknown provider.
func MissingKey(ref ModelRef) (string, error) {
	if IsLocalModel(ref.Model) {
		return "", nil
	}
	ep, err := (&Client{}).endpoint(ref)
	if err != nil {
		return "", err
	}
	if ep.keyVar != "" && ep.key == "" {
		return ep.keyVar, nil
	}
	return "", nil
}
