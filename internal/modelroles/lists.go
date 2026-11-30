package modelroles

// The model lists the Models page offers per provider: Hugging Face's router, OpenAI's and Anthropic's own
// lists when their key is there (fetched with a models-list call, nothing generated or paid for, cached 6 h),
// else the built-in catalog (catalog.go) with a note. A listed model carries what it can do where the list
// says so (Hugging Face: tools on a live route, image input; Anthropic: every Claude model does tools and
// images); what a list does not say is unknown, and the page offers the model marked "(not checked)".

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Cap is what a list says about one ability: unknown, yes or no.
type Cap int8

const (
	CapUnknown Cap = iota
	CapYes
	CapNo
)

func capOf(b bool) Cap {
	if b {
		return CapYes
	}
	return CapNo
}

// Listed is one model of a provider's list.
type Listed struct {
	Model    string // the model string an alias holds ("huggingface/zai-org/GLM-5.3")
	Name     string // "GLM-5.3"
	By       string // who made it, where the list says ("zai-org"); "" otherwise
	Tools    Cap
	Vision   Cap
	Logprobs Cap
	Catalog  bool // from the built-in catalog (its abilities were checked by hand)
}

// For says whether the model can do role: yes, no, or not known ("?").
func (l Listed) For(role string) string {
	r, _ := RoleByID(role)
	c := CapYes
	switch r.Needs {
	case "tools":
		c = l.Tools
	case "vision":
		c = l.Vision
	case "logprobs":
		c = l.Logprobs
	}
	switch c {
	case CapYes:
		return "yes"
	case CapNo:
		return "no"
	}
	return "?"
}

// ProviderList is a provider's models as the page offers them.
type ProviderList struct {
	Models []Listed
	Live   bool   // from the provider's own list (else the built-in catalog)
	Note   string // why it is the built-in list ("" when live)
}

// UserAgent is what the list calls say they are.
var UserAgent = "InvisibleCollege/1 (model list)"

type listCache struct {
	hash string
	at   time.Time
	ttl  time.Duration
	list ProviderList
}

// ListedProviders are the providers whose own model list the page fetches.
var ListedProviders = []string{"huggingface", "openai", "anthropic"}

// List is provider's models: its own list when its key is set (cached 6 h, 2 min after a failure), else the
// built-in catalog with a note saying why.
func (d *Discoverer) List(ctx context.Context, provider string) ProviderList {
	p, ok := ProviderByID(provider)
	if !ok {
		return ProviderList{}
	}
	catalog := catalogList(p)
	key := os.Getenv(p.KeyVar)
	fetchable := false
	for _, id := range ListedProviders {
		fetchable = fetchable || id == provider
	}
	if !fetchable {
		return ProviderList{Models: catalog}
	}
	if key == "" {
		return ProviderList{Models: catalog, Note: "the app's suggestions: add " + article(p.Label) + " " + p.Label + " key to see all its models"}
	}
	h := KeyHash(key)
	d.mu.Lock()
	if d.lists == nil {
		d.lists = map[string]listCache{}
	}
	c, ok := d.lists[provider]
	d.mu.Unlock()
	if ok && c.hash == h && time.Since(c.at) < c.ttl {
		return c.list
	}
	live, err := d.fetchList(ctx, p, key)
	out := ProviderList{Models: catalog}
	ttl := 2 * time.Minute
	if err != nil {
		out.Note = "the app's suggestions: could not get " + p.Label + "'s list (" + err.Error() + ")"
	} else {
		out = mergeLists(catalog, live)
		out.Live, ttl = true, 6*time.Hour
	}
	d.mu.Lock()
	d.lists[provider] = listCache{hash: h, at: time.Now(), ttl: ttl, list: out}
	d.mu.Unlock()
	return out
}

// catalogList is the built-in catalog of a provider as a list.
func catalogList(p Provider) []Listed {
	var out []Listed
	for _, e := range p.Models {
		out = append(out, Listed{Model: e.Model, Name: e.Name, Tools: capOf(e.Tools), Vision: capOf(e.Vision),
			Logprobs: capOf(e.Logprobs), Catalog: true})
	}
	return out
}

// mergeLists: the catalog entries the provider lists (their abilities checked by hand), then the rest of its
// list by name.
func mergeLists(catalog, live []Listed) ProviderList {
	have := map[string]bool{}
	for _, l := range live {
		have[l.Model] = true
	}
	var out ProviderList
	seen := map[string]bool{}
	for _, c := range catalog {
		_, rest, _ := cutPrefix(c.Model)
		// a Hugging Face catalog entry may name a route ("huggingface/baseten/zai-org/GLM-5.3-Flash"): it
		// stands for the listed model it routes to
		listed := have[c.Model]
		for _, l := range live {
			if !listed && strings.HasSuffix(rest, "/"+strings.TrimPrefix(l.Model, "huggingface/")) {
				listed, seen[l.Model] = true, true
			}
		}
		if listed {
			out.Models = append(out.Models, c)
			seen[c.Model] = true
		}
	}
	var rest []Listed
	for _, l := range live {
		if !seen[l.Model] {
			rest = append(rest, l)
		}
	}
	sort.SliceStable(rest, func(i, j int) bool { return strings.ToLower(rest[i].Name) < strings.ToLower(rest[j].Name) })
	out.Models = append(out.Models, rest...)
	return out
}

func (d *Discoverer) fetchList(ctx context.Context, p Provider, key string) ([]Listed, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var u string
	hdr := map[string]string{"Authorization": "Bearer " + key}
	switch p.ID {
	case "huggingface":
		u = d.base("huggingface") + "/models"
	case "openai":
		u = d.base("openai") + "/models"
	case "anthropic":
		u = d.base("anthropic") + "/v1/models?limit=1000"
		hdr = map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"}
	default:
		return nil, fmt.Errorf("no list")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := d.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("no answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("the key was rejected")
	}
	if resp.StatusCode/100 != 2 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("it answered %d", resp.StatusCode)
	}
	var body struct {
		Data []struct {
			ID           string `json:"id"`
			DisplayName  string `json:"display_name"`
			OwnedBy      string `json:"owned_by"`
			Architecture *struct {
				In  []string `json:"input_modalities"`
				Out []string `json:"output_modalities"`
			} `json:"architecture"`
			Providers []struct {
				Status string `json:"status"`
				Tools  *bool  `json:"supports_tools"`
			} `json:"providers"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("an unreadable list")
	}
	var out []Listed
	for _, m := range body.Data {
		if m.ID == "" {
			continue
		}
		switch p.ID {
		case "huggingface":
			if m.Architecture != nil && len(m.Architecture.Out) > 0 && !contains(m.Architecture.Out, "text") {
				continue // makes images, speech: not a chat model
			}
			l := Listed{Model: "huggingface/" + m.ID, Name: m.ID, By: m.OwnedBy}
			if i := strings.LastIndex(m.ID, "/"); i >= 0 {
				l.Name, l.By = m.ID[i+1:], orDefault(m.OwnedBy, m.ID[:i])
			}
			if m.Architecture != nil && len(m.Architecture.In) > 0 {
				l.Vision = capOf(contains(m.Architecture.In, "image"))
			}
			live, known, tools := len(m.Providers) == 0, false, false
			for _, pr := range m.Providers {
				if pr.Status != "" && pr.Status != "live" {
					continue
				}
				live = true
				if pr.Tools != nil {
					known = true
					tools = tools || *pr.Tools
				}
			}
			if !live {
				continue
			}
			if known {
				l.Tools = capOf(tools)
			}
			out = append(out, l)
		case "openai":
			if !openAIChatRE.MatchString(m.ID) || openAINotChatRE.MatchString(m.ID) {
				continue
			}
			l := Listed{Model: "openai/" + m.ID, Name: prettyOpenAI(m.ID), Tools: CapYes}
			if strings.HasPrefix(m.ID, "gpt-3.5") {
				l.Vision = CapNo
			}
			out = append(out, l)
		case "anthropic":
			// every Claude model on the API takes tools and images; none returns logprobs
			out = append(out, Listed{Model: "anthropic/" + m.ID, Name: orDefault(m.DisplayName, m.ID), Tools: CapYes,
				Vision: CapYes, Logprobs: CapNo})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("an empty list")
	}
	return out, nil
}

var (
	openAIChatRE    = regexp.MustCompile(`^(gpt-|chatgpt-|o\d)`)
	openAINotChatRE = regexp.MustCompile(`(audio|realtime|transcribe|tts|image|search|embedding|moderation|instruct|codex)`)
	dateSuffixRE    = regexp.MustCompile(`-(\d{4}-\d{2}-\d{2})$`)
)

// prettyOpenAI: "gpt-4o-mini" → "GPT-4o mini", "gpt-4o-2024-08-06" → "GPT-4o (2024-08-06)".
func prettyOpenAI(id string) string {
	date := ""
	if m := dateSuffixRE.FindStringSubmatch(id); m != nil {
		date, id = " ("+m[1]+")", strings.TrimSuffix(id, m[0])
	}
	parts := strings.Split(id, "-")
	if parts[0] == "gpt" && len(parts) > 1 {
		parts = append([]string{"GPT-" + parts[1]}, parts[2:]...)
	} else if parts[0] == "chatgpt" {
		parts[0] = "ChatGPT"
	}
	for i := 1; i < len(parts); i++ {
		r := []rune(parts[i])
		if len(r) > 0 && unicode.IsLetter(r[0]) && i > 0 && parts[i] != "mini" && parts[i] != "nano" {
			r[0] = unicode.ToUpper(r[0])
		}
		parts[i] = string(r)
	}
	return strings.Join(parts, " ") + date
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
