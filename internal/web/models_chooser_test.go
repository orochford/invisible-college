package web

import (
	"context"
	"dixie/internal/llm"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dixie/internal/localmodels"
	"dixie/internal/modelroles"
	"dixie/internal/paths"
)

// richLists makes the page's discovery list Hugging Face's router as it answers (with models the catalog lacks,
// what each can do, and models that are not chat models), on top of the package's fake providers.
func richLists(t *testing.T) {
	t.Helper()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/huggingface/models" {
			w.Write([]byte(`{"object":"list","data":[
{"id":"zai-org/GLM-5.3","owned_by":"zai-org","architecture":{"input_modalities":["text"],"output_modalities":["text"]},"providers":[{"provider":"novita","status":"live","supports_tools":true}]},
{"id":"zai-org/GLM-5.3-Flash","owned_by":"zai-org","architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"providers":[{"provider":"baseten","status":"live","supports_tools":true}]},
{"id":"Qwen/Qwen3-VL-30B-A3B-Instruct","owned_by":"Qwen","architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"providers":[{"provider":"novita","status":"live","supports_tools":false}]},
{"id":"meta-llama/Llama-5-Scout","owned_by":"meta-llama","architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"providers":[{"provider":"groq","status":"live"}]},
{"id":"deepseek-ai/DeepSeek-V4","owned_by":"deepseek-ai","providers":[{"provider":"together","status":"live","supports_tools":true}]},
{"id":"black-forest-labs/FLUX.3","owned_by":"black-forest-labs","architecture":{"input_modalities":["text"],"output_modalities":["image"]},"providers":[{"provider":"fal","status":"live"}]}]}`))
			return
		}
		fakeProvider(w, r)
	}))
	t.Cleanup(fake.Close)
	b := map[string]string{"hfhub": fake.URL + "/hfhub"}
	for _, p := range modelroles.Providers {
		b[p.ID] = fake.URL + "/" + p.ID
	}
	old := Roles
	Roles = &modelroles.Discoverer{Bases: b, Servers: old.Servers, GPUFreeMB: old.GPUFreeMB}
	t.Cleanup(func() { Roles = old })
}

// optsFor are the Model dropdown's options of provider for job role.
func optsFor(t *testing.T, s *Server, provider, role string) string {
	t.Helper()
	d := s.chooserData(context.Background(), Roles.Snap(context.Background()))
	p, ok := d.prov(provider)
	if !ok {
		t.Fatalf("no provider %s", provider)
	}
	return modelOptions(p, role, "", "")
}

// Each provider's list in the Model dropdown, filtered by what the job needs: Hugging Face's live list (models
// whose ability is not known are offered "(not checked)"), the built-in catalog without a key (with a note).
func TestChooserListsAndCapabilities(t *testing.T) {
	s, _, ts := startFixture(t)
	noProviderKeys(t)
	richLists(t)
	installLocal(t, localmodels.ChatModel{ID: "qwen-test", Label: "Qwen Test 4B", ParamsB: 4, Size: 2700 << 20, Tools: true, Source: "catalog"})
	ctx := context.Background()
	// without keys: the catalog, with a note saying why
	d := s.chooserData(ctx, Roles.Snap(ctx))
	hf, _ := d.prov("huggingface")
	if hf.Key || hf.Label != "Hugging Face (needs a key)" || !strings.Contains(hf.Note, "add a Hugging Face key to see all its models") || len(hf.Opts) != 3 {
		t.Errorf("hf without a key: %+v", hf)
	}
	if o := optsFor(t, s, "anthropic", "decision"); !strings.Contains(o, "none of its models can do this") || strings.Contains(o, "Claude") {
		t.Errorf("anthropic for decisions: %s", o)
	}
	// with a key: Hugging Face's own list
	t.Setenv("HF_TOKEN", "good-hf")
	Roles.Forget()
	ApplyRoles(ctx, []*Server{s})
	d = s.chooserData(ctx, Roles.Snap(ctx))
	if hf, _ = d.prov("huggingface"); !hf.Key || hf.Label != "Hugging Face" || hf.Note != "" {
		t.Errorf("hf with a key: %+v", hf)
	}
	vision := optsFor(t, s, "huggingface", "vision")
	for _, want := range []string{">Llama-5-Scout · meta-llama<", ">Qwen3-VL 30B · low cost<", ">DeepSeek-V4 · deepseek-ai (not checked)<"} {
		if !strings.Contains(vision, want) {
			t.Errorf("hf for images lacks %q: %s", want, vision)
		}
	}
	if strings.Contains(vision, ">GLM-5.3 · ") || strings.Contains(vision, "FLUX") {
		t.Errorf("hf for images offers a model that does not read images: %s", vision)
	}
	chat := optsFor(t, s, "huggingface", "chat")
	for _, want := range []string{">GLM-5.3 · low cost<", ">DeepSeek-V4 · deepseek-ai<", ">Llama-5-Scout · meta-llama (not checked)<", `value="__other">Other model id…<`} {
		if !strings.Contains(chat, want) {
			t.Errorf("hf for chat lacks %q: %s", want, chat)
		}
	}
	if strings.Contains(chat, "Qwen3-VL") {
		t.Error("hf for chat offers a model without tool calls")
	}
	dec := optsFor(t, s, "huggingface", "decision")
	if strings.Contains(dec, ">GLM-5.3") || !strings.Contains(dec, "Llama-5-Scout · meta-llama (not checked)") {
		t.Errorf("hf for decisions: %s", dec)
	}
	if o := optsFor(t, s, "local", "vision"); !strings.Contains(o, "none of its models can do this") {
		t.Errorf("local for images (a text model only): %s", o)
	}
	// the page carries the lists for the script, with the jobs each model can do
	page := startGet(t, ts, "/system/models?t=tok")
	for _, want := range []string{`<script type="application/json" class="mx-data">`, `"v":"huggingface/meta-llama/Llama-5-Scout","l":"Llama-5-Scout · meta-llama","ok":"vision offline","nc":"chat small extraction decision"`,
		`"id":"openai","label":"OpenAI (needs a key)","name":"OpenAI","key":false,"key_url":"https://platform.openai.com/api-keys"`} {
		if !strings.Contains(page, want) {
			t.Errorf("page data lacks %q", want)
		}
	}
	// the inline key field shows for a provider without a key
	if f := pickFields(d, "openai", "chat", "", ""); !strings.Contains(f, `<div class="mx-key"><input type="password" name="key" autocomplete="off" placeholder="paste your OpenAI key"`) ||
		!strings.Contains(f, "add an OpenAI key to see all its models") {
		t.Errorf("openai fields: %s", f)
	}
	if f := pickFields(d, "huggingface", "chat", "", ""); !strings.Contains(f, `<div class="mx-key" hidden>`) {
		t.Errorf("hf fields: %s", f)
	}
	// a service other than the four appears once it has a key
	if strings.Contains(page, `<option value="openrouter">`) {
		t.Error("OpenRouter without a key")
	}
	t.Setenv("OPENROUTER_API_KEY", "good-or")
	Roles.Forget()
	if page = startGet(t, ts, "/system/models?t=tok"); !strings.Contains(roleRow(page, "chat"), `<option value="openrouter">OpenRouter</option>`) {
		t.Error("OpenRouter with a key is not offered")
	}
}

// Saving a row for each kind of provider sets the job as before: its aliases hold the model (a local server's
// address with it), and the job is the person's choice.
func TestChooserSaveEachProvider(t *testing.T) {
	s, pool, ts := startFixture(t)
	noProviderKeys(t)
	localMachine(t)
	richLists(t)
	t.Setenv("HF_TOKEN", "good-hf")
	t.Setenv("OPENAI_API_KEY", "good-openai")
	t.Setenv("ANTHROPIC_API_KEY", "good-anthropic")
	Roles.Forget()
	ctx := context.Background()
	ApplyRoles(ctx, []*Server{s})
	gguf := filepath.Join(t.TempDir(), "My-Model-3B-Q4_K_M.gguf")
	testGGUF(t, gguf, "llama", "My Model 3B")
	cases := []struct {
		role, prov, model, other, alias, want, base, msg string
	}{
		{"vision", "huggingface", "huggingface/meta-llama/Llama-5-Scout", "", "vision", "huggingface/meta-llama/Llama-5-Scout", "", "Reading images now uses Llama-5-Scout"},
		{"small", "openai", otherValue, "gpt-9-test", "small", "openai/gpt-9-test", "", "Quick jobs now uses gpt-9-test"},
		{"extraction", "anthropic", "anthropic/claude-sonnet-5-5", "", "extraction", "anthropic/claude-sonnet-5-5", "", "Extraction now uses Claude Sonnet 5.5"},
		{"offline", "local", "local/qwen3.5-4b", "", "offline", "local/qwen3.5-4b", "", "Backup now uses Qwen3.5 4B"},
		{"chat", "local", "openai/qwen3:14b@" + ollamaBase(t), "", "chat", "openai/qwen3:14b", ollamaBase(t), "Chat now uses qwen3:14b"},
		{"decision", "local", "local/lms-openjev-9b-q4_k_m", "", "jev", "local/lms-openjev-9b-q4_k_m", "", "Decisions now uses OpenJEV-9B-Q4_K_M"},
		{"small", "local", otherValue, gguf, "small", "local/my-model-3b-q4_k_m", "", "Quick jobs now uses My Model 3B"},
	}
	for _, c := range cases {
		ok, msg, _ := postMX(t, ts, url.Values{"do": {"role_save"}, "role": {c.role}, "provider": {c.prov}, "model": {c.model}, "other": {c.other}})
		if !ok || msg != c.msg {
			t.Errorf("%s on %s: %v %s", c.role, c.prov, ok, msg)
			continue
		}
		m, base := aliasModel(t, pool, c.alias)
		if m != c.want || base != c.base {
			t.Errorf("%s: alias %s = %q @ %q, want %q @ %q", c.role, c.alias, m, base, c.want, c.base)
		}
		if st := modelroles.Load(ctx, pool).Mode(c.role); !st.Pinned() || st.Model != c.want || st.APIBase != c.base {
			t.Errorf("%s: mode %+v", c.role, st)
		}
	}
	// the LM Studio file and the .gguf were added to the library where they are
	if m, ok := localmodels.LibraryModel("lms-openjev-9b-q4_k_m"); !ok || !strings.Contains(m.Path, ".lmstudio") {
		t.Errorf("OpenJEV: %+v", m)
	}
	if m, ok := localmodels.LibraryModel("my-model-3b-q4_k_m"); !ok || m.Path != gguf {
		t.Errorf("the .gguf: %+v", m)
	}
	// the page shows each choice in its row
	page := startGet(t, ts, "/system/models?t=tok")
	for role, want := range map[string][2]string{"vision": {"huggingface", "huggingface/meta-llama/Llama-5-Scout"}, "small": {"local", "local/my-model-3b-q4_k_m"},
		"chat": {"local", "openai/qwen3:14b@" + ollamaBase(t)}, "decision": {"local", "local/lms-openjev-9b-q4_k_m"}, "extraction": {"anthropic", "anthropic/claude-sonnet-5-5"}} {
		row := roleRow(page, role)
		if selectedOpt(row, "provider") != want[0] || selectedOpt(row, "model") != want[1] {
			t.Errorf("%s row: provider %q model %q", role, selectedOpt(row, "provider"), selectedOpt(row, "model"))
		}
	}
	// refused: a model without tool calls for chat, an unknown local model, no model
	for _, c := range []url.Values{
		{"role": {"chat"}, "provider": {"huggingface"}, "model": {"huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct"}},
		{"role": {"chat"}, "provider": {"local"}, "model": {"local/nothing-here"}},
		{"role": {"chat"}, "provider": {"openai"}, "model": {otherValue}, "other": {""}},
	} {
		c.Set("do", "role_save")
		if ok, msg, _ := postMX(t, ts, c); ok {
			t.Errorf("%v saved: %s", c, msg)
		}
	}
	// Automatic again: the app picks, and the row says what it uses now
	ok, msg, html := postMX(t, ts, url.Values{"do": {"role_save"}, "role": {"chat"}, "provider": {"auto"}})
	if !ok || !strings.HasPrefix(msg, "Chat: the app picks (now ") || !strings.Contains(roleRow(html, "chat"), `<span class="mx-now">now: `) {
		t.Errorf("auto: %v %s", ok, msg)
	}
}

// A key pasted in a row: saved, checked, and the job set to the provider's model in one go; then the line under
// the table offers the key for the other jobs.
func TestChooserInlineKey(t *testing.T) {
	s, pool, ts := startFixture(t)
	noProviderKeys(t)
	installLocal(t, localmodels.ChatModel{ID: "qwen-test", Label: "Qwen Test 4B", ParamsB: 4, Size: 2700 << 20, Tools: true, Source: "catalog"})
	ctx := context.Background()
	ApplyRoles(ctx, []*Server{s})
	save := url.Values{"do": {"role_save"}, "role": {"chat"}, "provider": {"openai"}, "model": {"openai/gpt-6.2-sol"}}
	if ok, msg, _ := postMX(t, ts, save); ok || msg != "paste your OpenAI key in this row first (or choose another provider)" {
		t.Errorf("no key: %v %s", ok, msg)
	}
	save.Set("key", "bad-openai")
	if ok, msg, _ := postMX(t, ts, save); ok || !strings.Contains(msg, "OpenAI rejected the key") {
		t.Errorf("bad key: %v %s", ok, msg)
	}
	save.Set("key", "good-openai")
	ok, msg, html := postMX(t, ts, save)
	if !ok || msg != "OpenAI key saved; Chat now uses GPT-6.2 Sol" {
		t.Fatalf("good key: %v %s", ok, msg)
	}
	if b, _ := os.ReadFile(paths.EnvFile()); !strings.Contains(string(b), "OPENAI_API_KEY=good-openai") {
		t.Error("the key is not in the settings file")
	}
	if m, _ := aliasModel(t, pool, "chat"); m != "openai/gpt-6.2-sol" {
		t.Errorf("chat %q", m)
	}
	row := roleRow(html, "chat")
	if !strings.Contains(row, `<option value="openai" selected>OpenAI</option>`) || !strings.Contains(row, `<div class="mx-key" hidden>`) {
		t.Errorf("chat row: %s", row)
	}
	if !strings.Contains(html, "<span>Your OpenAI key works.</span>") || !strings.Contains(html, "Use OpenAI for all jobs") {
		t.Error("no line offering the key for the other jobs")
	}
	// a provider whose credit ran out is never offered for all jobs, and its key row says so
	llm.Failures.Record("openai", "OpenAI quota used up")
	if resp, err := http.Get(ts.URL + "/system/models?t=tok"); err == nil {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(b), "Use OpenAI for all jobs") {
			t.Error("offered OpenAI for all jobs while its quota is used up")
		}
		if !strings.Contains(string(b), "not working: OpenAI quota used up") {
			t.Error("the OpenAI key row does not show the problem")
		}
	} else {
		t.Fatal(err)
	}
	llm.Failures.Clear("openai")
	if ok, _, html := postMX(t, ts, url.Values{"do": {"offer_all"}, "provider": {"openai"}, "hash": {modelroles.KeyHash("good-openai")}}); !ok ||
		strings.Contains(html, "Your OpenAI key works.") {
		t.Error("Use OpenAI for all jobs")
	}
	if m, _ := aliasModel(t, pool, "small"); m != "openai/gpt-6-luna" {
		t.Errorf("small after Use OpenAI for all jobs: %q", m)
	}
}
