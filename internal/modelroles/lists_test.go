package modelroles

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeLists serves the three providers' model lists as they answer (shapes of router.huggingface.co/v1/models,
// api.openai.com/v1/models, api.anthropic.com/v1/models); fail makes them answer 500.
func fakeLists(t *testing.T, fail *atomic.Bool) (*Discoverer, *atomic.Int32, *atomic.Value) {
	var calls atomic.Int32
	var ua atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		ua.Store(r.Header.Get("User-Agent"))
		if fail != nil && fail.Load() {
			w.WriteHeader(500)
			return
		}
		switch {
		case r.URL.Path == "/huggingface/models":
			if r.Header.Get("Authorization") != "Bearer hf-key" {
				w.WriteHeader(401)
				return
			}
			w.Write([]byte(`{"object":"list","data":[
{"id":"zai-org/GLM-5.3","owned_by":"zai-org","architecture":{"input_modalities":["text"],"output_modalities":["text"]},"providers":[{"provider":"novita","status":"live","supports_tools":true}]},
{"id":"zai-org/GLM-5.3-Flash","owned_by":"zai-org","architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"providers":[{"provider":"baseten","status":"live","supports_tools":true}]},
{"id":"Qwen/Qwen3-VL-30B-A3B-Instruct","owned_by":"Qwen","architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"providers":[{"provider":"novita","status":"live","supports_tools":false}]},
{"id":"meta-llama/Llama-5-Scout","owned_by":"meta-llama","architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"providers":[{"provider":"groq","status":"live"}]},
{"id":"deepseek-ai/DeepSeek-V4","owned_by":"deepseek-ai","providers":[{"provider":"together","status":"live","supports_tools":true}]},
{"id":"old/Gone-Model","owned_by":"old","providers":[{"provider":"x","status":"staging","supports_tools":true}]},
{"id":"black-forest-labs/FLUX.3","owned_by":"black-forest-labs","architecture":{"input_modalities":["text"],"output_modalities":["image"]},"providers":[{"provider":"fal","status":"live"}]}]}`))
		case r.URL.Path == "/openai/models":
			w.Write([]byte(`{"object":"list","data":[{"id":"gpt-6.2-sol","owned_by":"openai"},{"id":"gpt-4o-mini","owned_by":"openai"},
{"id":"gpt-4o-2024-08-06","owned_by":"openai"},{"id":"text-embedding-3-large","owned_by":"openai"},{"id":"gpt-4o-realtime-preview","owned_by":"openai"},
{"id":"o5-mini","owned_by":"openai"},{"id":"dall-e-3","owned_by":"openai"},{"id":"gpt-3.5-turbo","owned_by":"openai"}]}`))
		case r.URL.Path == "/anthropic/v1/models":
			if r.Header.Get("x-api-key") == "" || r.Header.Get("anthropic-version") == "" {
				w.WriteHeader(401)
				return
			}
			w.Write([]byte(`{"data":[{"type":"model","id":"claude-sonnet-5-5","display_name":"Claude Sonnet 5.5"},{"type":"model","id":"claude-haiku-5-5","display_name":"Claude Haiku 5.5"},
{"type":"model","id":"claude-sonnet-5-6-preview","display_name":"Claude Sonnet 5.6 Preview"}],"has_more":false}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(ts.Close)
	b := map[string]string{}
	for _, p := range Providers {
		b[p.ID] = ts.URL + "/" + p.ID
	}
	return &Discoverer{Bases: b}, &calls, &ua
}

func noKeys(t *testing.T) {
	for _, p := range Providers {
		t.Setenv(p.KeyVar, "")
	}
	for _, v := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
		t.Setenv(v, "")
	}
}

func byModel(l ProviderList) map[string]Listed {
	out := map[string]Listed{}
	for _, m := range l.Models {
		out[m.Model] = m
	}
	return out
}

// The live lists: what each provider lists, what it says the models can do, the catalog's entries first.
func TestProviderListsLive(t *testing.T) {
	noKeys(t)
	d, calls, ua := fakeLists(t, nil)
	ctx := context.Background()
	t.Setenv("HF_TOKEN", "hf-key")
	t.Setenv("OPENAI_API_KEY", "oa-key")
	t.Setenv("ANTHROPIC_API_KEY", "an-key")

	hf := d.List(ctx, "huggingface")
	if !hf.Live || hf.Note != "" {
		t.Fatalf("hf: %+v", hf)
	}
	got := byModel(hf)
	if _, ok := got["huggingface/black-forest-labs/FLUX.3"]; ok {
		t.Error("an image generator is listed")
	}
	if _, ok := got["huggingface/old/Gone-Model"]; ok {
		t.Error("a model with no live route is listed")
	}
	// the catalog's entries come first, with the abilities checked by hand (the Flash route stands for its model)
	if hf.Models[0].Model != "huggingface/zai-org/GLM-5.3" || !hf.Models[0].Catalog {
		t.Errorf("first: %+v", hf.Models[0])
	}
	if m, ok := got["huggingface/baseten/zai-org/GLM-5.3-Flash"]; !ok || !m.Catalog {
		t.Error("the catalog's routed Flash is not offered")
	}
	if _, ok := got["huggingface/zai-org/GLM-5.3-Flash"]; ok {
		t.Error("the Flash model is listed twice")
	}
	scout := got["huggingface/meta-llama/Llama-5-Scout"]
	if scout.Name != "Llama-5-Scout" || scout.By != "meta-llama" || scout.Vision != CapYes || scout.Tools != CapUnknown {
		t.Errorf("scout: %+v", scout)
	}
	if scout.For("vision") != "yes" || scout.For("chat") != "?" || scout.For("decision") != "?" || scout.For("offline") != "yes" {
		t.Errorf("scout can: vision %s chat %s decision %s", scout.For("vision"), scout.For("chat"), scout.For("decision"))
	}
	if ds := got["huggingface/deepseek-ai/DeepSeek-V4"]; ds.Tools != CapYes || ds.Vision != CapUnknown || ds.For("vision") != "?" {
		t.Errorf("deepseek: %+v", ds)
	}
	if vl := got["huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct"]; vl.For("chat") != "no" || vl.For("vision") != "yes" {
		t.Errorf("qwen vl: %+v", vl)
	}
	if u, _ := ua.Load().(string); !strings.HasPrefix(u, "InvisibleCollege/") {
		t.Errorf("user agent %q", u)
	}

	oa := byModel(d.List(ctx, "openai"))
	for _, no := range []string{"openai/text-embedding-3-large", "openai/gpt-4o-realtime-preview", "openai/dall-e-3"} {
		if _, ok := oa[no]; ok {
			t.Errorf("%s is listed", no)
		}
	}
	if m := oa["openai/gpt-4o-2024-08-06"]; m.Name != "GPT-4o (2024-08-06)" || m.Tools != CapYes {
		t.Errorf("dated: %+v", m)
	}
	if m := oa["openai/o5-mini"]; m.Name != "o5 mini" {
		t.Errorf("o5: %+v", m)
	}
	if m := oa["openai/gpt-3.5-turbo"]; m.For("vision") != "no" {
		t.Errorf("3.5: %+v", m)
	}
	if m := oa["openai/gpt-4o-mini"]; !m.Catalog || m.For("decision") != "yes" {
		t.Errorf("4o mini from the catalog: %+v", m)
	}

	an := byModel(d.List(ctx, "anthropic"))
	if m := an["anthropic/claude-sonnet-5-6-preview"]; m.Name != "Claude Sonnet 5.6 Preview" || m.For("vision") != "yes" || m.For("decision") != "no" {
		t.Errorf("anthropic live: %+v", m)
	}
	if _, ok := an["anthropic/claude-opus-5-5"]; ok {
		t.Error("a catalog model the key's list lacks is offered")
	}

	// cached: no more calls for 6 h
	n := calls.Load()
	d.List(ctx, "huggingface")
	d.List(ctx, "openai")
	d.List(ctx, "anthropic")
	if calls.Load() != n {
		t.Errorf("the lists were fetched again: %d calls, then %d", n, calls.Load())
	}
	// a changed key is a new list
	t.Setenv("HF_TOKEN", "other-key")
	if l := d.List(ctx, "huggingface"); l.Live || !strings.Contains(l.Note, "the key was rejected") {
		t.Errorf("rejected key: %+v", l.Note)
	}
}

// Without a key, or when the provider does not answer: the built-in catalog, with a note.
func TestProviderListsFallback(t *testing.T) {
	noKeys(t)
	var fail atomic.Bool
	d, calls, _ := fakeLists(t, &fail)
	ctx := context.Background()
	l := d.List(ctx, "huggingface")
	if l.Live || !strings.Contains(l.Note, "add a Hugging Face key to see all its models") || calls.Load() != 0 {
		t.Errorf("no key: %+v, %d calls", l, calls.Load())
	}
	if len(l.Models) != 3 || l.Models[0].Model != "huggingface/zai-org/GLM-5.3" {
		t.Errorf("the catalog: %+v", l.Models)
	}
	fail.Store(true)
	t.Setenv("OPENAI_API_KEY", "oa-key")
	l = d.List(ctx, "openai")
	if l.Live || !strings.Contains(l.Note, "could not get OpenAI's list (it answered 500)") || len(l.Models) != 3 {
		t.Errorf("failed: %+v", l)
	}
	// the failure is remembered for a while (no call per page view), and the next try after it works
	n := calls.Load()
	d.List(ctx, "openai")
	if calls.Load() != n {
		t.Error("a failed list is asked again at once")
	}
	fail.Store(false)
	d.Forget()
	if l := d.List(ctx, "openai"); !l.Live {
		t.Errorf("after Forget: %+v", l.Note)
	}
	// providers without a list of their own: the catalog, no note
	t.Setenv("OPENROUTER_API_KEY", "or-key")
	if l := d.List(ctx, "openrouter"); l.Live || l.Note != "" || len(l.Models) != 3 {
		t.Errorf("openrouter: %+v", l)
	}
}
