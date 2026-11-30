package modelroles

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"dixie/internal/localdetect"
	"dixie/internal/localmodels"
)

// clearKeys unsets every provider key (and the XDG dirs, as CI does).
func clearKeys(t *testing.T) {
	t.Helper()
	for _, p := range Providers {
		t.Setenv(p.KeyVar, "")
	}
	for _, v := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "DIXIE_DEFAULT_MODEL"} {
		t.Setenv(v, "")
	}
}

// fakeProviders serves every provider's key check and model list; keys other than "good-*" are rejected.
type fakeProviders struct {
	srv   *httptest.Server
	calls atomic.Int32
	lists map[string][]string // provider -> its model ids (nil = the catalog's)
}

func newFake(t *testing.T) *fakeProviders {
	f := &fakeProviders{lists: map[string][]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("a key check sent %s %s: only GETs (no paid calls)", r.Method, r.URL.Path)
		}
		prov := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")[0]
		key := r.Header.Get("x-api-key")
		if key == "" {
			key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		public := strings.HasSuffix(r.URL.Path, "/models") && (prov == "huggingface" || prov == "openrouter")
		if !public && !strings.HasPrefix(key, "good-") {
			w.WriteHeader(401)
			return
		}
		if !strings.Contains(r.URL.Path, "models") {
			w.Write([]byte(`{}`))
			return
		}
		ids := f.lists[prov]
		if ids == nil {
			p, _ := ProviderByID(prov)
			for _, e := range p.Models {
				ids = append(ids, e.listID())
			}
		}
		var data []map[string]string
		for _, id := range ids {
			data = append(data, map[string]string{"id": id})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// discoverer: fake providers, no model servers, a library of these models, and a GPU with gpuMB free (-1 none).
func (f *fakeProviders) discoverer(lib []localmodels.ChatModel, gpuMB int, servers ...localdetect.Server) *Discoverer {
	b := map[string]string{}
	for _, p := range Providers {
		b[p.ID] = f.srv.URL + "/" + p.ID
	}
	b["hfhub"] = f.srv.URL + "/hfhub"
	return &Discoverer{Bases: b, Servers: func(context.Context) []localdetect.Server { return servers },
		Library: func() []localmodels.ChatModel { return lib }, GPUFreeMB: func(context.Context) int { return gpuMB }}
}

// library writes GGUF stand-ins and returns their library entries.
func library(t *testing.T, ms ...localmodels.ChatModel) []localmodels.ChatModel {
	dir := t.TempDir()
	for i := range ms {
		ms[i].Path = filepath.Join(dir, ms[i].ID+".gguf")
		os.WriteFile(ms[i].Path, []byte("GGUF"), 0o644)
		if ms[i].Ctx == 0 {
			ms[i].Ctx = 16384
		}
	}
	return ms
}

var (
	qwen4b  = localmodels.ChatModel{ID: "qwen3.5-4b", Label: "Qwen3.5 4B", ParamsB: 4, Size: 2700 << 20, Tools: true, Source: "catalog"}
	qwen8b  = localmodels.ChatModel{ID: "qwen3-8b", Label: "Qwen3 8B", ParamsB: 8, Size: 5000 << 20, Tools: true, Source: "catalog"}
	openjev = localmodels.ChatModel{ID: "openjev-9b-q4", Label: "OpenJEV 9B", Size: 5400 << 20, Tools: false, Source: "lmstudio"}
)

func picks(models []Model) map[string]string {
	out := map[string]string{}
	for _, r := range Roles {
		if c := Pick(r.ID, models); c.Model != nil {
			out[r.ID] = c.Model.Model
		} else {
			out[r.ID] = ""
		}
	}
	return out
}

func TestPolicyKeysOnly(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	t.Setenv("ANTHROPIC_API_KEY", "good-anthropic")
	got := picks(f.discoverer(nil, -1).Discover(context.Background()))
	want := map[string]string{"chat": "anthropic/claude-sonnet-5-5", "small": "anthropic/claude-haiku-5-5",
		"vision": "anthropic/claude-sonnet-5-5", "extraction": "anthropic/claude-sonnet-5-5", "offline": "", "decision": ""}
	for r, w := range want {
		if got[r] != w {
			t.Errorf("%s = %q, want %q", r, got[r], w)
		}
	}
	// Hugging Face only: its own suggestions
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("HF_TOKEN", "good-hf")
	got = picks(f.discoverer(nil, -1).Discover(context.Background()))
	if got["chat"] != "huggingface/zai-org/GLM-5.3" || got["small"] != "huggingface/baseten/zai-org/GLM-5.3-Flash" ||
		got["vision"] != "huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct" {
		t.Errorf("HF only: %v", got)
	}
}

func TestPolicyLocalOnly6GB(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	lib := library(t, qwen4b, qwen8b)
	got := picks(f.discoverer(lib, 6144).Discover(context.Background()))
	// the 8B needs ~7.3 GB with its context: on a 6 GB GPU the 4B is the one that fits
	if got["chat"] != "local/qwen3.5-4b" || got["offline"] != "local/qwen3.5-4b" || got["small"] != "local/qwen3.5-4b" ||
		got["extraction"] != "local/qwen3.5-4b" || got["vision"] != "" || got["decision"] != "" {
		t.Errorf("local only: %v", got)
	}
	if f.calls.Load() != 0 {
		t.Errorf("no keys, yet %d calls to providers", f.calls.Load())
	}
	// a 12 GB GPU takes the 8B
	if got := picks(f.discoverer(lib, 12288).Discover(context.Background())); got["chat"] != "local/qwen3-8b" || got["small"] != "local/qwen3.5-4b" {
		t.Errorf("12 GB: %v", got)
	}
}

func TestPolicyBothAndNothing(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	lib := library(t, qwen4b)
	t.Setenv("OPENAI_API_KEY", "good-openai")
	t.Setenv("HF_TOKEN", "good-hf")
	got := picks(f.discoverer(lib, 6144).Discover(context.Background()))
	// OpenAI before Hugging Face; the local model is the offline fallback only
	if got["chat"] != "openai/gpt-6.2-sol" || got["small"] != "openai/gpt-6-luna" || got["offline"] != "local/qwen3.5-4b" ||
		got["decision"] != "openai/gpt-4o-mini" {
		t.Errorf("both: %v", got)
	}
	clearKeys(t)
	for r, m := range picks(f.discoverer(nil, -1).Discover(context.Background())) {
		if m != "" {
			t.Errorf("nothing available, yet %s = %s", r, m)
		}
	}
	if c := Pick("vision", nil); !strings.Contains(c.Why, "Tesseract") {
		t.Errorf("vision with nothing: %q", c.Why)
	}
}

func TestPolicyRejectedKeyFallsBack(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	lib := library(t, qwen4b)
	t.Setenv("ANTHROPIC_API_KEY", "bad-key")
	ms := f.discoverer(lib, 6144).Discover(context.Background())
	if got := picks(ms); got["chat"] != "local/qwen3.5-4b" {
		t.Errorf("rejected key: %v", got)
	}
	for _, m := range ms {
		if m.Provider == "anthropic" && (m.Available || !strings.Contains(m.Status, "rejected")) {
			t.Errorf("%s: %+v", m.Model, m)
		}
	}
}

func TestPolicyUnlistedModelUnavailable(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	f.lists["openai"] = []string{"gpt-6-luna"} // the key's account lacks gpt-6.2-sol
	t.Setenv("OPENAI_API_KEY", "good-openai")
	ms := f.discoverer(nil, -1).Discover(context.Background())
	for _, m := range ms {
		if m.Model == "openai/gpt-6.2-sol" && (m.Available || !strings.Contains(m.Status, "not offered")) {
			t.Errorf("unlisted: %+v", m)
		}
	}
	if got := picks(ms); got["chat"] != "" || got["small"] != "openai/gpt-6-luna" {
		t.Errorf("picks %v", got)
	}
}

// Oliver's machine: an OpenJEV GGUF and a Qwen chat model in the library.
func TestPolicyOpenJEV(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	lib := library(t, qwen4b, openjev)
	got := picks(f.discoverer(lib, 6144).Discover(context.Background()))
	if got["decision"] != "local/openjev-9b-q4" || got["chat"] != "local/qwen3.5-4b" || got["offline"] != "local/qwen3.5-4b" {
		t.Errorf("OpenJEV: %v", got)
	}
	// with a key, chat goes hosted and decisions stay on OpenJEV
	t.Setenv("ANTHROPIC_API_KEY", "good-a")
	got = picks(f.discoverer(lib, 6144).Discover(context.Background()))
	if got["decision"] != "local/openjev-9b-q4" || got["chat"] != "anthropic/claude-sonnet-5-5" {
		t.Errorf("OpenJEV with a key: %v", got)
	}
	// a generic chat model is never the decision model, even served by llama.cpp (logprobs)
	clearKeys(t)
	srv := localdetect.Server{Kind: "llamacpp", Name: "llama.cpp server", APIBase: "http://127.0.0.1:8080/v1",
		Models: []localdetect.Model{{ID: "qwen3.5-4b-instruct", Tools: true}}}
	if got := picks(f.discoverer(nil, -1, srv).Discover(context.Background())); got["decision"] != "" || got["chat"] != "openai/qwen3.5-4b-instruct" {
		t.Errorf("server: %v", got)
	}
	// an OpenJEV model served by LM Studio is found
	srv = localdetect.Server{Kind: "lmstudio", Name: "LM Studio", APIBase: "http://127.0.0.1:1234/v1",
		Models: []localdetect.Model{{ID: "autotrust/OpenJEV-9B-GGUF"}, {ID: "qwen3.5-4b"}}}
	ms := f.discoverer(nil, -1, srv).Discover(context.Background())
	if got := picks(ms); got["decision"] != "openai/autotrust/OpenJEV-9B-GGUF" || got["chat"] != "openai/qwen3.5-4b" {
		t.Errorf("LM Studio: %v", got)
	}
	for _, m := range ms {
		if ok, why := m.Can("vision"); m.JEV && (ok || why == "") {
			t.Errorf("JEV for vision: %v %q", ok, why)
		}
	}
}

func TestKeyCheckCachedAndNeverPrinted(t *testing.T) {
	clearKeys(t)
	f := newFake(t)
	t.Setenv("OPENAI_API_KEY", "good-secret-value")
	d := f.discoverer(nil, -1)
	k1 := d.Keys(context.Background())
	n := f.calls.Load()
	d.Keys(context.Background())
	if f.calls.Load() != n {
		t.Errorf("checked again without a change")
	}
	t.Setenv("OPENAI_API_KEY", "good-other")
	k2 := d.Keys(context.Background())
	if f.calls.Load() == n || k1["openai"].Hash == k2["openai"].Hash {
		t.Errorf("a changed key was not checked again")
	}
	b, _ := json.Marshal(k2)
	if strings.Contains(string(b), "good-other") || strings.Contains(string(b), "secret") {
		t.Errorf("a key in the state: %s", b)
	}
}

func TestParamsFromName(t *testing.T) {
	for name, want := range map[string]float64{"qwen3:8b": 8, "llama3.2:3b": 3, "Qwen3-4B-Instruct-2507": 4, "OpenJEV-9B-Q4_K_M": 9,
		"Qwen3-VL-30B-A3B-Instruct": 30, "gemma-3n-E2B": 0, "phi4-mini": 0, "qwen2.5:0.5b": 0.5} {
		if got := ParamsFromName(name); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}
