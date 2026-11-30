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
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/internal/gpuinfo"
	"dixie/internal/llm"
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
	// Source is where a local model comes from: app (the app's library), file (a GGUF added from disk), lmstudio
	// or ollama (their files, in the library or found on disk), or the kind of a running server (ollama,
	// lmstudio, llamacpp, vllm, jan). "" for hosted models.
	Source string `json:"source,omitempty"`
	// File is a GGUF of LM Studio or Ollama found on disk and not in the library yet: choosing the model adds
	// it to the library by reference (Adopt), nothing is copied.
	File string `json:"file,omitempty"`
}

// Where says in plain words where a model runs: "Anthropic", "on this computer", "on this computer · LM Studio".
func (m Model) Where() string {
	if !m.Local() {
		return m.ProviderLabel
	}
	switch m.Source {
	case "lmstudio":
		return "on this computer · LM Studio"
	case "ollama":
		return "on this computer · Ollama"
	case "llamacpp":
		return "on this computer · llama.cpp"
	case "vllm":
		return "on this computer · vLLM"
	case "jan":
		return "on this computer · Jan"
	}
	return "on this computer"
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
			return false, "cannot use the app's tools"
		}
	case "vision":
		if !m.Vision {
			return false, "does not read images"
		}
	case "logprobs":
		if !m.JEV && !m.Logprobs {
			return false, "cannot score choices"
		}
		if m.Local() && !m.JEV && !m.DecisionTuned {
			return false, "not made for decisions"
		}
	}
	if role != "decision" && m.JEV {
		return false, "only for decisions"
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
	Found     func() []localmodels.Found                     // nil = localmodels.FindInstalled, cached 60 s
	GPUFreeMB func(ctx context.Context) int                  // nil = the device the local models use; -1 = no GPU

	mu      sync.Mutex
	keys    map[string]KeyState
	srvAt   time.Time
	srvList []localdetect.Server
	fndAt   time.Time
	fndList []localmodels.Found
	lists   map[string]listCache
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
	d.lists = nil
	d.srvAt = time.Time{}
	d.fndAt = time.Time{}
	d.mu.Unlock()
	llm.Failures.Clear("")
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

func (d *Discoverer) found() []localmodels.Found {
	if d.Found != nil {
		return d.Found()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fndAt.IsZero() || time.Since(d.fndAt) > time.Minute {
		d.fndList, d.fndAt = localmodels.FindInstalled(), time.Now()
	}
	return d.fndList
}

var (
	paramsRE = regexp.MustCompile(`(?i)(?:^|[^a-z0-9.])(\d+(?:\.\d+)?)\s*b(?:$|[^a-z0-9])`)
	visionRE = regexp.MustCompile(`(?i)(^|[^a-z])(vl|vision|llava|vlm)([^a-z]|$)`)
)

// ParamsFromName reads the parameter count (billions) from a model name: "qwen3:8b", "Qwen3-4B-Instruct",
// "llama3.2:3b" (0 = not in the name). A mixture of experts ("30B-A3B") counts its total.
func ParamsFromName(name string) float64 {
	best := 0.0
	for _, m := range paramsRE.FindAllStringSubmatch(name, -1) {
		var f float64
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			f = v
		}
		if f > best && f < 2000 {
			best = f
		}
	}
	return best
}

// prettyFile is a found file's display name: "OpenJEV-9B-Q4_K_M" for ".../OpenJEV-9B-Q4_K_M.gguf".
func prettyFile(f localmodels.Found) string {
	if f.Source == "ollama" {
		return f.Name
	}
	n := f.Name
	if i := strings.LastIndex(n, "/"); i >= 0 {
		n = n[i+1:]
	}
	return strings.TrimSuffix(strings.TrimSuffix(n, ".gguf"), ".GGUF")
}

// fit says whether a local model fits the graphics card (free MB; -1 = none).
func fit(m *Model, size int64, pb float64, ctxTok, free int) {
	need := NeedMB(size, pb, ctxTok)
	switch {
	case free < 0:
		m.Fits, m.FitNote = false, "no graphics card: slower"
	case need <= free-300:
		m.Fits, m.FitNote = true, "fits your graphics card"
	default:
		m.Fits, m.FitNote = false, "too big for your graphics card: slower"
	}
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
			case llm.Failures.Get(p.ID) != "":
				m.Status = llm.Failures.Get(p.ID)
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
			pb := ParamsFromName(name)
			m := Model{Provider: "server", ProviderLabel: sv.Name + " (this computer)", Model: sv.AliasModel(sm), APIBase: sv.APIBase,
				ToolMode: localdetect.ToolMode(sm), Name: name, Tools: sm.Tools, Cost: "free (this computer)", Fits: true,
				Available: true, Status: "running in " + sv.Name, JEV: IsJEV(name), Source: sv.Kind, ParamsB: pb,
				SmallLocal: pb > 0 && pb <= 4.5, Logprobs: sv.Kind == "llamacpp" || sv.Kind == "vllm",
				Vision: visionRE.MatchString(name)}
			out = append(out, m)
		}
	}
	lib := localmodels.Library
	if d.Library != nil {
		lib = d.Library
	}
	free := -2 // not looked up yet
	gpu := func() int {
		if free == -2 {
			free = d.gpuFree(ctx)
		}
		return free
	}
	inLib := map[string]bool{}
	for _, lm := range lib() {
		inLib[lm.ID], inLib[lm.Path] = true, true
		src := lm.Source
		if src == "catalog" || src == "" {
			src = "app"
		}
		m := Model{Provider: "local", ProviderLabel: "This computer", Model: lm.Ref(), ToolMode: lm.ToolMode(),
			Name: lm.Label, Tools: lm.Tools, Logprobs: true, Ctx: lm.Ctx, Cost: "free (this computer)", ParamsB: lm.ParamsB,
			SizeMB: int(lm.Size >> 20), JEV: IsJEV(lm.ID, lm.Label, lm.Path), Vision: slices.Contains(lm.Args, "--mmproj"),
			Source: src}
		if e := localmodels.CatalogEntry(lm.ID); e != nil && slices.Contains(e.Roles, "decider") {
			m.DecisionTuned = true
		}
		pb := lm.ParamsB
		if pb == 0 {
			pb = ParamsFromName(lm.Label + " " + lm.ID)
		}
		if pb == 0 && lm.Size > 0 { // a file added from disk: about 0.6 GB per billion parameters at Q4
			pb = float64(lm.Size) / (0.6 * (1 << 30))
		}
		m.ParamsB = float64(int(pb*10)) / 10
		m.SmallLocal = pb > 0 && pb <= 4.5
		if _, err := os.Stat(lm.Path); err != nil {
			m.Status = "its file is gone"
			out = append(out, m)
			continue
		}
		m.Available, m.Status = true, "installed"
		fit(&m, lm.Size, pb, lm.Ctx, gpu())
		out = append(out, m)
	}
	// LM Studio's and Ollama's model files: usable as they are (the app's llama-server runs them, LM Studio or
	// Ollama need not be open); choosing one adds it to the library by reference
	for _, f := range d.found() {
		if inLib[f.ID] || inLib[f.Path] {
			continue
		}
		name := prettyFile(f)
		pb := ParamsFromName(name)
		if pb == 0 && f.Size > 0 {
			pb = float64(int(float64(f.Size)/(0.6*(1<<30))*10)) / 10
		}
		m := Model{Provider: "local", ProviderLabel: "This computer", Model: "local/" + f.ID, ToolMode: "json", Name: name,
			Logprobs: true, Ctx: localmodels.DefaultChatCtx, Cost: "free (this computer)", ParamsB: pb, SizeMB: int(f.Size >> 20),
			JEV: IsJEV(f.Name, f.Path), Vision: visionRE.MatchString(f.Name), Source: f.Source, File: f.Path,
			SmallLocal: pb > 0 && pb <= 4.5, Available: true, Status: "found on this computer"}
		fit(&m, f.Size, pb, localmodels.DefaultChatCtx, gpu())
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
