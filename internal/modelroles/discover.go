package modelroles

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"dixie/internal/gpuinfo"
	"dixie/internal/localdetect"
	"dixie/internal/localmodels"
)

// Model is one model this install could use, available or not (never hidden: an unavailable one says why).
type Model struct {
	Provider      string `json:"provider"`       // anthropic | openai | openrouter | huggingface | gemini | local | server
	ProviderLabel string `json:"provider_label"` // "Anthropic", "This computer", "LM Studio"
	Model         string `json:"model"`          // the model string an alias holds
	APIBase       string `json:"api_base,omitempty"`
	ToolMode      string `json:"tool_mode"` // native | json
	Name          string `json:"name"`
	Tools         bool   `json:"tools"`  // native tool calls (json mode still lets a model use tools)
	Vision        bool   `json:"vision"` // image input
	Logprobs      bool   `json:"logprobs"`
	Ctx           int    `json:"ctx,omitempty"`
	Paid          bool   `json:"paid"`
	Cost          string `json:"cost"` // "free (this computer)", "$", "$$", "$$$"
	PriceIn       float64
	PriceOut      float64
	ParamsB       float64 `json:"params_b,omitempty"` // local models
	SizeMB        int     `json:"size_mb,omitempty"`
	Fits          bool    `json:"fits"` // local: fits the GPU budget (hosted: true)
	FitNote       string  `json:"fit_note,omitempty"`
	Available     bool    `json:"available"`
	Status        string  `json:"status"` // why not, or "key works", "installed", "running"
	JEV           bool    `json:"jev"`    // an OpenJEV / JEV decision model
	DecisionTuned bool    `json:"decision_tuned"`
	SmallLocal    bool    `json:"small_local"`
	Suggest       []string
	Why           string
}

// ID identifies a model across the lists: the model string, with its server's base when it has one.
func (m Model) ID() string {
	if m.APIBase != "" {
		return m.Model + "@" + m.APIBase
	}
	return m.Model
}

// Local reports whether it runs on this computer.
func (m Model) Local() bool { return m.Provider == "local" || m.Provider == "server" }

// Can reports whether the model can do what a role needs, and why not.
func (m Model) Can(role string) (bool, string) {
	r, _ := RoleByID(role)
	switch r.Needs {
	case "tools":
		if !m.Tools && !m.Local() {
			return false, "no tool calls on this route"
		}
	case "vision":
		if !m.Vision {
			return false, "does not read images"
		}
	case "logprobs":
		if !m.JEV && !m.Logprobs {
			return false, "returns no logprobs"
		}
		if m.Local() && !m.JEV && !m.DecisionTuned {
			return false, "a general chat model, not a decision model"
		}
	}
	if role != "decision" && m.JEV {
		return false, "a decision model (JEV)"
	}
	return true, ""
}

// KeyState is what the last check of a provider's key found.
type KeyState struct {
	Provider string    `json:"provider"`
	Set      bool      `json:"set"`
	Hash     string    `json:"hash,omitempty"`   // sha256 of the key, first 12 hex digits (never the key)
	Status   string    `json:"status"`           // missing | ok | rejected | unchecked (could not reach it)
	Detail   string    `json:"detail,omitempty"` // the HTTP status of a rejection, or the connection error
	IDs      []string  `json:"-"`                // the provider's model list (nil = not fetched)
	At       time.Time `json:"at"`
}

// Works reports whether calls with the key are expected to work (a key that could not be checked counts).
func (k KeyState) Works() bool { return k.Set && k.Status != "rejected" }

// Discoverer finds the models. The zero value works with the real endpoints and this computer.
type Discoverer struct {
	HTTP *http.Client
	// Bases overrides endpoints by provider id ("anthropic", "openai", "openrouter", "huggingface" (the router),
	// "hfhub" (whoami), "gemini"), for tests.
	Bases     map[string]string
	Servers   func(ctx context.Context) []localdetect.Server // nil = localdetect.Detect, cached 20 s
	Library   func() []localmodels.ChatModel                 // nil = localmodels.Library
	GPUFreeMB func(ctx context.Context) int                  // nil = the device the local models use; -1 = no GPU

	mu      sync.Mutex
	keys    map[string]KeyState
	srvAt   time.Time
	srvList []localdetect.Server
}

// Default is the app's discoverer.
var Default = &Discoverer{}

var defaultBases = map[string]string{
	"anthropic":   "https://api.anthropic.com",
	"openai":      "https://api.openai.com/v1",
	"openrouter":  "https://openrouter.ai/api/v1",
	"huggingface": "https://router.huggingface.co/v1",
	"hfhub":       "https://huggingface.co",
	"gemini":      "https://generativelanguage.googleapis.com/v1beta/openai",
}

func (d *Discoverer) base(id string) string {
	if b := d.Bases[id]; b != "" {
		return strings.TrimRight(b, "/")
	}
	return defaultBases[id]
}

func (d *Discoverer) client() *http.Client {
	if d.HTTP != nil {
		return d.HTTP
	}
	return &http.Client{Timeout: 8 * time.Second}
}

// KeyHash is the short fingerprint of a key (sha256, 12 hex digits): it tells a changed key, and shows nothing.
func KeyHash(key string) string {
	if key == "" {
		return ""
	}
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:6])
}

// Keys checks every provider's key (cached: a key is checked again when it changes, after 6 h, or after 2 min
// when its provider could not be reached). The check is a models-list call: nothing is generated or paid for.
func (d *Discoverer) Keys(ctx context.Context) map[string]KeyState {
	out := map[string]KeyState{}
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, p := range Providers {
		key := os.Getenv(p.KeyVar)
		h := KeyHash(key)
		d.mu.Lock()
		if d.keys == nil {
			d.keys = map[string]KeyState{}
		}
		old, ok := d.keys[p.ID]
		d.mu.Unlock()
		ttl := 6 * time.Hour
		if old.Status == "unchecked" {
			ttl = 2 * time.Minute
		}
		if key == "" {
			out[p.ID] = KeyState{Provider: p.ID, Status: "missing"}
			continue
		}
		if ok && old.Hash == h && time.Since(old.At) < ttl {
			out[p.ID] = old
			continue
		}
		wg.Add(1)
		go func(p Provider, key, h string) {
			defer wg.Done()
			ks := d.check(ctx, p, key)
			ks.Provider, ks.Set, ks.Hash, ks.At = p.ID, true, h, time.Now()
			d.mu.Lock()
			d.keys[p.ID] = ks
			d.mu.Unlock()
			mu.Lock()
			out[p.ID] = ks
			mu.Unlock()
		}(p, key, h)
	}
	wg.Wait()
	return out
}

// Forget drops the cached checks (a key was saved): the next Keys checks again.
func (d *Discoverer) Forget() {
	d.mu.Lock()
	d.keys = nil
	d.srvAt = time.Time{}
	d.mu.Unlock()
}

func (d *Discoverer) check(ctx context.Context, p Provider, key string) KeyState {
	get := func(u string, hdr map[string]string, v any) (int, error) {
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return 0, err
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := d.client().Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 || v == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			return resp.StatusCode, nil
		}
		return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(v)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	bearer := map[string]string{"Authorization": "Bearer " + key}
	var code int
	var err error
	switch p.ID {
	case "anthropic":
		code, err = get(d.base("anthropic")+"/v1/models?limit=1000", map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"}, &list)
	case "huggingface", "openrouter":
		// the model lists are public: the key is checked on its own endpoint
		check := d.base("hfhub") + "/api/whoami-v2"
		if p.ID == "openrouter" {
			check = d.base("openrouter") + "/key"
		}
		if code, err = get(check, bearer, nil); err == nil && code/100 == 2 {
			if c, e := get(d.base(p.ID)+"/models", bearer, &list); e != nil || c/100 != 2 {
				list.Data = nil
			}
		}
	default: // openai, gemini: GET /models with the key
		code, err = get(d.base(p.ID)+"/models", bearer, &list)
	}
	switch {
	case err != nil && code == 0:
		return KeyState{Status: "unchecked", Detail: "could not reach " + p.Label}
	case code == 401 || code == 403:
		return KeyState{Status: "rejected", Detail: http.StatusText(code)}
	case code/100 != 2:
		return KeyState{Status: "unchecked", Detail: p.Label + " answered " + http.StatusText(code)}
	}
	ks := KeyState{Status: "ok"}
	if len(list.Data) > 0 {
		for _, m := range list.Data {
			ks.IDs = append(ks.IDs, strings.TrimPrefix(m.ID, "models/"))
		}
	}
	return ks
}

func (d *Discoverer) servers(ctx context.Context) []localdetect.Server {
	if d.Servers != nil {
		return d.Servers(ctx)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.srvAt.IsZero() || time.Since(d.srvAt) > 20*time.Second {
		d.srvList, d.srvAt = localdetect.Detect(ctx, nil), time.Now()
	}
	return d.srvList
}

func (d *Discoverer) gpuFree(ctx context.Context) int {
	if d.GPUFreeMB != nil {
		return d.GPUFreeMB(ctx)
	}
	best := -1
	for _, dv := range localmodels.Devices(ctx) {
		best = max(best, dv.FreeMB)
	}
	if best < 0 {
		if g, ok := gpuinfo.Detect(ctx).Best(); ok {
			best = g.FreeMB
		}
	}
	return best
}

var jevRE = regexp.MustCompile(`(?i)(^|[^a-z])(open-?jev|jev)([^a-z]|$)`)

// IsJEV reports whether a model name or path names an OpenJEV / JEV decision model.
func IsJEV(names ...string) bool {
	for _, n := range names {
		if jevRE.MatchString(n) {
			return true
		}
	}
	return false
}

// Discover lists every model: the hosted catalog (available where the key works and the provider lists it),
// the model servers running on this computer, and the app's local models.
func (d *Discoverer) Discover(ctx context.Context) []Model {
	keys := d.Keys(ctx)
	var out []Model
	for _, p := range Providers {
		ks := keys[p.ID]
		for _, e := range p.Models {
			m := Model{Provider: p.ID, ProviderLabel: p.Label, Model: e.Model, ToolMode: "native", Name: e.Name, Tools: e.Tools,
				Vision: e.Vision, Logprobs: e.Logprobs, Ctx: e.Ctx, Paid: true, Cost: e.Cost, PriceIn: e.PriceIn,
				PriceOut: e.PriceOut, Fits: true, Suggest: e.Roles, Why: e.Why}
			switch {
			case !ks.Set:
				m.Status = "needs " + article(p.Label) + " " + p.Label + " key (" + p.KeyVar + ")"
			case ks.Status == "rejected":
				m.Status = "the " + p.Label + " key was rejected (" + ks.Detail + ")"
			case ks.IDs != nil && !slices.Contains(ks.IDs, e.listID()):
				m.Status = "not offered to this " + p.Label + " key"
			default:
				m.Available = true
				m.Status = "key works"
				if ks.Status == "unchecked" {
					m.Status = "key not checked yet (" + ks.Detail + ")"
				}
			}
			out = append(out, m)
		}
	}
	for _, sv := range d.servers(ctx) {
		for _, sm := range sv.Models {
			name := sm.ID
			m := Model{Provider: "server", ProviderLabel: sv.Name + " (this computer)", Model: sv.AliasModel(sm), APIBase: sv.APIBase,
				ToolMode: localdetect.ToolMode(sm), Name: name, Tools: sm.Tools, Cost: "free (this computer)", Fits: true,
				Available: true, Status: "running in " + sv.Name, JEV: IsJEV(name),
				Logprobs: sv.Kind == "llamacpp" || sv.Kind == "vllm",
				Vision:   regexp.MustCompile(`(?i)(^|[^a-z])(vl|vision|llava)([^a-z]|$)`).MatchString(name)}
			out = append(out, m)
		}
	}
	lib := localmodels.Library
	if d.Library != nil {
		lib = d.Library
	}
	free := -2 // not looked up yet
	for _, lm := range lib() {
		m := Model{Provider: "local", ProviderLabel: "This computer (app library)", Model: lm.Ref(), ToolMode: lm.ToolMode(),
			Name: lm.Label, Tools: lm.Tools, Logprobs: true, Ctx: lm.Ctx, Cost: "free (this computer)", ParamsB: lm.ParamsB,
			SizeMB: int(lm.Size >> 20), JEV: IsJEV(lm.ID, lm.Label, lm.Path), Vision: slices.Contains(lm.Args, "--mmproj")}
		if e := localmodels.CatalogEntry(lm.ID); e != nil && slices.Contains(e.Roles, "decider") {
			m.DecisionTuned = true
		}
		pb := lm.ParamsB
		if pb == 0 && lm.Size > 0 { // a file added from disk: about 0.6 GB per billion parameters at Q4
			pb = float64(lm.Size) / (0.6 * (1 << 30))
			m.ParamsB = float64(int(pb*10)) / 10
		}
		m.SmallLocal = pb > 0 && pb <= 4.5
		if _, err := os.Stat(lm.Path); err != nil {
			m.Status = "its file is gone"
			out = append(out, m)
			continue
		}
		m.Available, m.Status = true, "installed"
		if free == -2 {
			free = d.gpuFree(ctx)
		}
		need := NeedMB(lm.Size, pb, lm.Ctx)
		switch {
		case free < 0:
			m.Fits, m.FitNote = false, "no GPU: runs on the CPU (slower)"
		case need <= free-300:
			m.Fits, m.FitNote = true, "fits your GPU"
		default:
			m.Fits, m.FitNote = false, "too big for your GPU: partly on the CPU (slower)"
		}
		out = append(out, m)
	}
	return out
}

// NeedMB is what a local model needs in GPU memory: its weights, the KV cache of its context, compute buffers.
func NeedMB(size int64, paramsB float64, ctxTok int) int {
	kv := int(paramsB * 120 * float64(max(ctxTok, 2048)) / 8192)
	return int(size>>20) + kv + 350
}

func article(label string) string {
	if strings.ContainsRune("AEIOU", rune(label[0])) {
		return "an"
	}
	return "a"
}

// Fingerprint summarises what is available, to tell when to pick again.
func Fingerprint(models []Model) string {
	var ids []string
	for _, m := range models {
		if m.Available {
			ids = append(ids, m.ID())
		}
	}
	sort.Strings(ids)
	return strings.Join(ids, "\n")
}
