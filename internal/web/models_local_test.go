package web

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dixie/internal/llm"
	"dixie/internal/localdetect"
	"dixie/internal/localmodels"
	"dixie/internal/modelroles"
)

// testGGUF writes a small GGUF file with a header the library can read.
func testGGUF(t *testing.T, path, arch, name string) {
	t.Helper()
	var b []byte
	str := func(s string) { b = binary.LittleEndian.AppendUint64(b, uint64(len(s))); b = append(b, s...) }
	kvS := func(k, v string) { str(k); b = binary.LittleEndian.AppendUint32(b, 8); str(v) }
	kvU := func(k string, v uint32) {
		str(k)
		b = binary.LittleEndian.AppendUint32(b, 4)
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	b = binary.LittleEndian.AppendUint32(b, 0x46554747)
	b = binary.LittleEndian.AppendUint32(b, 3)
	b = binary.LittleEndian.AppendUint64(b, 0)
	b = binary.LittleEndian.AppendUint64(b, 5)
	kvS("general.architecture", arch)
	kvS("general.name", name)
	kvU("general.file_type", 15)
	kvU(arch+".context_length", 32768)
	kvS("tokenizer.chat_template", "{% if tools %}x{% endif %}")
	b = append(b, make([]byte, 4096)...)
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// localMachine is Oliver's machine: a 6 GB card, Ollama running with three models, LM Studio's server off but
// its files on disk (OpenJEV and Qwen3 8B), and one model installed in the app. It points the page's discovery
// at it (the real discoverer, with fake servers and a fake home), and restores it after.
func localMachine(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", "")
	t.Setenv("OLLAMA_MODELS", filepath.Join(home, "none"))
	testGGUF(t, filepath.Join(home, ".lmstudio", "models", "openjev", "OpenJEV-9B-GGUF", "OpenJEV-9B-Q4_K_M.gguf"), "qwen3", "OpenJEV 9B")
	testGGUF(t, filepath.Join(home, ".lmstudio", "models", "lmstudio-community", "Qwen3-8B-GGUF", "Qwen3-8B-Q4_K_M.gguf"), "qwen3", "Qwen3 8B")
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			w.Write([]byte(`{"models":[{"name":"qwen3:14b"},{"name":"llama3.2:3b"},{"name":"llava:7b"}]}`))
		case "/api/show":
			w.Write([]byte(`{"capabilities":["completion","tools"]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(ollama.Close)
	old := Roles
	Roles = &modelroles.Discoverer{Bases: old.Bases, GPUFreeMB: func(context.Context) int { return 5600 },
		Servers: func(ctx context.Context) []localdetect.Server {
			return localdetect.Detect(ctx, map[string]string{"ollama": ollama.URL, "lmstudio": "", "llamacpp": "", "vllm": "", "jan": ""})
		}}
	t.Cleanup(func() { Roles = old })
	installLocal(t, localmodels.ChatModel{ID: "qwen3.5-4b", Label: "Qwen3.5 4B", ParamsB: 4, Size: 2700 << 20, Tools: true, Source: "catalog"})
}

// In the app, discovery finds the app's models, LM Studio's files on disk and Ollama's running models; with no
// key, Automatic runs every job on them (the largest that fits for chat, a small one for quick jobs, OpenJEV for
// decisions), and the picker lists them under "On this computer".
func TestModelsLocalOptionsWithoutKeys(t *testing.T) {
	s, pool, ts := startFixture(t)
	noProviderKeys(t)
	localMachine(t)
	ctx := context.Background()
	snap := Roles.Snap(ctx)
	got := map[string]modelroles.Model{}
	for _, m := range snap.Models {
		if m.Local() {
			got[m.Name] = m
		}
	}
	for name, where := range map[string]string{"Qwen3.5 4B": "on this computer", "OpenJEV-9B-Q4_K_M": "on this computer · LM Studio",
		"Qwen3-8B-Q4_K_M": "on this computer · LM Studio", "qwen3:14b": "on this computer · Ollama", "llama3.2:3b": "on this computer · Ollama"} {
		if m, ok := got[name]; !ok || !m.Available || m.Where() != where {
			t.Errorf("%s: %+v", name, m)
		}
	}
	if m := got["OpenJEV-9B-Q4_K_M"]; !m.JEV || m.File == "" || m.ParamsB != 9 {
		t.Errorf("OpenJEV: %+v", m)
	}
	if m := got["llama3.2:3b"]; !m.SmallLocal || m.ParamsB != 3 {
		t.Errorf("llama3.2:3b: %+v", m)
	}
	if _, err := ApplyRoles(ctx, []*Server{s}); err != nil {
		t.Fatal(err)
	}
	alias := func(a string) string {
		var m string
		pool.QueryRow(ctx, "SELECT model FROM model_aliases WHERE alias=$1", a).Scan(&m)
		return m
	}
	for a, want := range map[string]string{"chat": "openai/qwen3:14b", "small": "local/qwen3.5-4b", "vision": "openai/llava:7b",
		"offline": "openai/qwen3:14b", "jev": "local/lms-openjev-9b-q4_k_m"} {
		if got := alias(a); got != want {
			t.Errorf("%s: %q, want %q", a, got, want)
		}
	}
	// OpenJEV was added to the library by reference (its file stays in LM Studio's folder)
	if m, ok := localmodels.LibraryModel("lms-openjev-9b-q4_k_m"); !ok || !strings.Contains(m.Path, ".lmstudio") || m.Source != "lmstudio" {
		t.Errorf("OpenJEV in the library: %+v %v", m, ok)
	}
	page := startGet(t, ts, "/system/models?t=tok")
	// the Local list of each job: what can do it, with whether it fits the graphics card
	d := s.chooserData(ctx, Roles.Snap(ctx))
	lp, _ := d.prov("local")
	chat := modelOptions(lp, "chat", "", "")
	for _, want := range []string{`qwen3:14b · Ollama`, `Qwen3-8B-Q4_K_M · LM Studio · fits your graphics card`, `Qwen3.5 4B · fits your graphics card`, `llama3.2:3b · Ollama`} {
		if !strings.Contains(chat, want) {
			t.Errorf("chat's local models lack %q", want)
		}
	}
	if strings.Contains(chat, "OpenJEV") {
		t.Error("OpenJEV is offered for chat")
	}
	dec := modelOptions(lp, "decision", "", "")
	if !strings.Contains(dec, "OpenJEV-9B-Q4_K_M · LM Studio") || strings.Contains(dec, "qwen3:14b") || strings.Contains(dec, "Qwen3.5 4B") {
		t.Errorf("decision's local models: %s", dec)
	}
	if vis := modelOptions(lp, "vision", "", ""); !strings.Contains(vis, "llava:7b") || strings.Contains(vis, "qwen3:14b") {
		t.Errorf("vision's local models: %s", vis)
	}
	if row := roleRow(page, "decision"); !strings.Contains(row, "now: OpenJEV") || strings.Contains(row, "not working") {
		t.Errorf("decision row: %s", row)
	}
	// "Models on this computer" lists them all, with what to do
	i := strings.Index(page, `id="local"`)
	local := page[i : i+strings.Index(page[i:], "</section>")]
	for _, want := range []string{"Qwen3-8B-Q4_K_M", "in LM Studio&#x27;s folder", "qwen3:14b", "Ollama (running)", "Qwen3.5 4B",
		"installed in the app", "Use for this", "Remove", "Download a model", "Add a model file (.gguf)"} {
		if !strings.Contains(local, want) {
			t.Errorf("local section lacks %q", want)
		}
	}
	// choosing an LM Studio file for a job adds it and pins it
	loc := postForm(t, ts, "/system/models", map[string][]string{"do": {"role_set"}, "role": {"chat"}, "choice": {"local/lms-qwen3-8b-q4_k_m"}})
	if !strings.Contains(loc, "Chat now uses Qwen3-8B-Q4_K_M") || alias("chat") != "local/lms-qwen3-8b-q4_k_m" {
		t.Errorf("pin an LM Studio file: %s, chat %q", loc, alias("chat"))
	}
}

// With a key, chat goes to the online service, and the local models are still offered in the picker; when the
// service runs out of credit, the jobs on Automatic move back to this computer and the page says why.
func TestModelsKeyGoesHostedLocalStillListed(t *testing.T) {
	s, pool, ts := startFixture(t)
	noProviderKeys(t)
	localMachine(t)
	ctx := context.Background()
	t.Setenv("ANTHROPIC_API_KEY", "good-anthropic")
	Roles.Forget()
	if err := modelroles.Allow(ctx, pool, "anthropic", modelroles.KeyHash("good-anthropic"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyRoles(ctx, []*Server{s}); err != nil {
		t.Fatal(err)
	}
	page := startGet(t, ts, "/system/models?t=tok")
	if row := roleRow(page, "chat"); !strings.Contains(row, `now: Claude Sonnet 5.5 · Anthropic`) {
		t.Errorf("chat row: %s", row)
	}
	// choosing Local for chat offers this computer's models; Anthropic's list has Claude
	d := s.chooserData(ctx, Roles.Snap(ctx))
	lp, _ := d.prov("local")
	ap, _ := d.prov("anthropic")
	if o := modelOptions(lp, "chat", "", ""); !strings.Contains(o, "qwen3:14b") || !strings.Contains(o, "Qwen3-8B-Q4_K_M") {
		t.Errorf("local for chat: %s", o)
	}
	if o := modelOptions(ap, "chat", "", ""); !strings.Contains(o, "Claude Sonnet 5.5") || !ap.Key {
		t.Errorf("anthropic for chat: %s", o)
	}
	// Anthropic out of credit (a call said so): the Automatic jobs move to this computer, with the reason
	llmFailure(t, "anthropic", "Anthropic credit balance is too low: top up at console.anthropic.com → Plans & Billing")
	page = startGet(t, ts, "/system/models?t=tok")
	row := roleRow(page, "chat")
	if !strings.Contains(row, `now: qwen3:14b`) ||
		!strings.Contains(row, "Switched from Claude Sonnet 5.5: Anthropic credit balance is too low<") {
		t.Errorf("chat row after the credit ran out: %s", row)
	}
	if !strings.Contains(page, `not working: Anthropic credit balance is too low`) {
		t.Error("the keys section does not say why Anthropic is not working")
	}
}

func llmFailure(t *testing.T, provider, hint string) {
	llm.Failures.Record(provider, hint)
	t.Cleanup(func() { llm.Failures.Clear("") })
}

// The setup wizard's step is the same component: its forms come back to /setup.
func TestRolesPanelForTheWizard(t *testing.T) {
	s, _, ts := startFixture(t)
	noProviderKeys(t)
	localMachine(t)
	ctx := context.Background()
	ApplyRoles(ctx, []*Server{s})
	h := s.RolesPanelHTML(ctx, "tok")
	for _, want := range []string{`<form class="mx-jrow mx-f"`, `data-role="chat"`, `<select name="provider"`, `<option value="local">Local (this computer)</option>`,
		`<input type="hidden" name="back" value="/setup">`, `<script type="application/json" class="mx-data">`, `window.__mx`} {
		if !strings.Contains(h, want) {
			t.Errorf("panel lacks %q", want)
		}
	}
	if strings.Contains(h, "<dialog") {
		t.Error("the wizard's panel has a dialog")
	}
	loc := postForm(t, ts, "/system/models", map[string][]string{"do": {"role_save"}, "role": {"small"}, "provider": {"auto"}, "back": {"/setup"}})
	if !strings.HasPrefix(loc, "/setup?t=tok&flash=Quick jobs: the app picks") {
		t.Errorf("back to the wizard: %s", loc)
	}
	// saved from the wizard in the background: the table comes back for the wizard (its forms go back to /setup)
	ok, msg, html := postMX(t, ts, map[string][]string{"do": {"role_save"}, "role": {"chat"}, "provider": {"local"}, "model": {"openai/qwen3:14b@" + ollamaBase(t)}, "back": {"/setup"}})
	if !ok || msg != "Chat now uses qwen3:14b" || !strings.Contains(html, `name="back" value="/setup"`) {
		t.Errorf("wizard save: %v %s", ok, msg)
	}
}

// ollamaBase is the api_base of the fake Ollama of localMachine.
func ollamaBase(t *testing.T) string {
	for _, m := range Roles.Snap(context.Background()).Models {
		if m.Provider == "server" && m.Source == "ollama" {
			return m.APIBase
		}
	}
	t.Fatal("no Ollama")
	return ""
}
