package modelroles

// The hosted models the app suggests and picks, per provider: a reviewed list in the style of the local chat
// catalog (localmodels.ChatCatalog), with exact model ids. Nothing is guessed at runtime: where a provider lists
// its models (the key check fetches the list), an entry the list lacks shows as unavailable, never as broken.
//
// Checked 2026-11-30 against the public model lists of the Hugging Face router (router.huggingface.co/v1/models:
// providers live, supports_tools, input modalities) and OpenRouter (openrouter.ai/api/v1/models: tools, logprobs,
// image input). Anthropic and OpenAI ids are their direct API ids; OpenRouter's are "<vendor>/<model>".
//
// Roles lists the roles an entry is the provider's suggestion for, best first within a provider.

// HostedEntry is one hosted model.
type HostedEntry struct {
	Model    string   // the model string an alias holds ("anthropic/claude-sonnet-5-5")
	ListID   string   // its id in the provider's model list ("" = Model without the provider prefix)
	Name     string   // "Claude Sonnet 5.5"
	Tools    bool     // native tool calls (on at least one live route for the HF router)
	Vision   bool     // image input
	Logprobs bool     // the route returns token logprobs (decide's option probabilities)
	Ctx      int      // context, tokens
	Cost     string   // "$" (under $0.5 per 1M input tokens), "$$" (under $3), "$$$"
	PriceIn  float64  // USD per 1M tokens, rough
	PriceOut float64  //
	Roles    []string // the roles it is the suggestion for
	Why      string   // why it suits them
}

// Provider is a hosted provider the app can call (internal/llm routes its model strings).
type Provider struct {
	ID, Label string
	KeyVar    string
	KeyURL    string
	Models    []HostedEntry
}

// Providers in the order Automatic prefers them when several keys work.
var Providers = []Provider{
	{ID: "anthropic", Label: "Anthropic", KeyVar: "ANTHROPIC_API_KEY", KeyURL: "https://console.anthropic.com/settings/keys",
		Models: []HostedEntry{
			{Model: "anthropic/claude-sonnet-5-5", Name: "Claude Sonnet 5.5", Tools: true, Vision: true, Ctx: 1000000, Cost: "$$",
				PriceIn: 2, PriceOut: 10, Roles: []string{"chat", "extraction", "vision"},
				Why: "strong reasoning and reliable tool calls; reads images"},
			{Model: "anthropic/claude-haiku-5-5", Name: "Claude Haiku 5.5", Tools: true, Vision: true, Ctx: 1000000, Cost: "$",
				PriceIn: 0.1, PriceOut: 0.5, Roles: []string{"small"}, Why: "fast and cheap, with tool calls"},
			{Model: "anthropic/claude-opus-5-5", Name: "Claude Opus 5.5", Tools: true, Vision: true, Ctx: 1000000, Cost: "$$$",
				PriceIn: 4, PriceOut: 20, Why: "the strongest Claude model; costs more"},
		}},
	{ID: "openai", Label: "OpenAI", KeyVar: "OPENAI_API_KEY", KeyURL: "https://platform.openai.com/api-keys",
		Models: []HostedEntry{
			{Model: "openai/gpt-6.2-sol", Name: "GPT-6.2 Sol", Tools: true, Vision: true, Ctx: 1050000, Cost: "$$",
				PriceIn: 2, PriceOut: 8, Roles: []string{"chat", "extraction", "vision"}, Why: "OpenAI's current general model; tools and images"},
			{Model: "openai/gpt-6-luna", Name: "GPT-6 Luna", Tools: true, Vision: true, Ctx: 1050000, Cost: "$",
				PriceIn: 0.1, PriceOut: 0.4, Roles: []string{"small"}, Why: "small, fast and cheap"},
			{Model: "openai/gpt-4o-mini", Name: "GPT-4o mini", Tools: true, Vision: true, Logprobs: true, Ctx: 128000, Cost: "$",
				PriceIn: 0.15, PriceOut: 0.6, Roles: []string{"decision"}, Why: "returns token logprobs, so decide gets real option probabilities"},
		}},
	{ID: "openrouter", Label: "OpenRouter", KeyVar: "OPENROUTER_API_KEY", KeyURL: "https://openrouter.ai/settings/keys",
		Models: []HostedEntry{
			{Model: "openrouter/anthropic/claude-sonnet-5.5", Name: "Claude Sonnet 5.5 (OpenRouter)", Tools: true, Vision: true,
				Ctx: 1000000, Cost: "$$", PriceIn: 2, PriceOut: 10, Roles: []string{"chat", "extraction", "vision"},
				Why: "Claude Sonnet through OpenRouter: tools and images"},
			{Model: "openrouter/anthropic/claude-haiku-5.5", Name: "Claude Haiku 5.5 (OpenRouter)", Tools: true, Vision: true,
				Ctx: 1000000, Cost: "$", PriceIn: 0.1, PriceOut: 0.5, Roles: []string{"small"}, Why: "fast and cheap, with tool calls"},
			{Model: "openrouter/z-ai/glm-5.3-flash", Name: "GLM-5.3 Flash (OpenRouter)", Tools: true, Vision: true, Logprobs: true,
				Ctx: 1048576, Cost: "$", PriceIn: 0.04, PriceOut: 0.2, Roles: []string{"decision"},
				Why: "very cheap, and OpenRouter returns its logprobs for decide"},
		}},
	{ID: "huggingface", Label: "Hugging Face", KeyVar: "HF_TOKEN", KeyURL: "https://huggingface.co/settings/tokens",
		Models: []HostedEntry{
			{Model: "huggingface/zai-org/GLM-5.3", Name: "GLM-5.3", Tools: true, Ctx: 1048576, Cost: "$", PriceIn: 0.07,
				PriceOut: 0.3, Roles: []string{"chat", "extraction"}, Why: "a strong open model with tool calls on several live providers"},
			{Model: "huggingface/baseten/zai-org/GLM-5.3-Flash", ListID: "zai-org/GLM-5.3-Flash", Name: "GLM-5.3 Flash (Baseten)",
				Tools: true, Vision: true, Ctx: 1048576, Cost: "$", PriceIn: 0.04, PriceOut: 0.2, Roles: []string{"small"},
				Why: "fast and cheap, tool calls on Baseten"},
			{Model: "huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct", Name: "Qwen3-VL 30B", Vision: true, Ctx: 262144, Cost: "$",
				PriceIn: 0.15, PriceOut: 0.6, Roles: []string{"vision"}, Why: "an open vision-language model: scans, photos and video frames"},
		}},
	{ID: "gemini", Label: "Google Gemini", KeyVar: "GEMINI_API_KEY", KeyURL: "https://aistudio.google.com/apikey",
		Models: []HostedEntry{
			{Model: "gemini/gemini-3.8-flash", Name: "Gemini 3.8 Flash", Tools: true, Vision: true, Ctx: 1048576, Cost: "$$",
				PriceIn: 0.8, PriceOut: 3.2, Roles: []string{"chat", "extraction", "vision"}, Why: "fast, long context, tools and images"},
			{Model: "gemini/gemini-3.5-flash-lite", Name: "Gemini 3.5 Flash Lite", Tools: true, Vision: true, Ctx: 1048576, Cost: "$",
				PriceIn: 0.3, PriceOut: 1.2, Roles: []string{"small"}, Why: "the cheapest Gemini with tool calls"},
		}},
}

// ProviderByID finds a provider.
func ProviderByID(id string) (Provider, bool) {
	for _, p := range Providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

// listID is the id an entry has in its provider's model list.
func (e HostedEntry) listID() string {
	if e.ListID != "" {
		return e.ListID
	}
	_, rest, _ := cutPrefix(e.Model)
	return rest
}

func cutPrefix(model string) (string, string, bool) {
	for i := 0; i < len(model); i++ {
		if model[i] == '/' {
			return model[:i], model[i+1:], true
		}
	}
	return "", model, false
}

// suits reports whether the entry is the provider's suggestion for role.
func (e HostedEntry) suits(role string) bool {
	for _, r := range e.Roles {
		if r == role {
			return true
		}
	}
	return false
}
