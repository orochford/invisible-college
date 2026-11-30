package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"dixie/internal/llm"
	"dixie/internal/localdetect"
	"dixie/internal/localmodels"
	"dixie/internal/modelroles"
	"dixie/internal/paths"
)

// TestMain points the model discovery at fake providers for every test of the package: no call reaches a real
// provider or the model servers of this computer.
func TestMain(m *testing.M) {
	fake := httptest.NewServer(http.HandlerFunc(fakeProvider))
	b := map[string]string{"hfhub": fake.URL + "/hfhub"}
	for _, p := range modelroles.Providers {
		b[p.ID] = fake.URL + "/" + p.ID
	}
	Roles = &modelroles.Discoverer{Bases: b, Servers: func(context.Context) []localdetect.Server { return nil },
		GPUFreeMB: func(context.Context) int { return 6144 }}
	code := m.Run()
	fake.Close()
	os.Exit(code)
}

// fakeProvider: keys starting "good-" work, others are rejected; the model lists are the catalog's.
func fakeProvider(w http.ResponseWriter, r *http.Request) {
	prov := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")[0]
	key := r.Header.Get("x-api-key")
	if key == "" {
		key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if !strings.HasPrefix(key, "good-") && !(strings.HasSuffix(r.URL.Path, "/models") && (prov == "huggingface" || prov == "openrouter")) {
		w.WriteHeader(401)
		return
	}
	if !strings.Contains(r.URL.Path, "models") {
		w.Write([]byte(`{}`))
		return
	}
	p, _ := modelroles.ProviderByID(prov)
	var data []map[string]string
	for _, e := range p.Models {
		id := e.ListID
		if id == "" {
			id = e.Model[strings.Index(e.Model, "/")+1:]
		}
		data = append(data, map[string]string{"id": id})
	}
	json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func noProviderKeys(t *testing.T) {
	for _, p := range modelroles.Providers {
		t.Setenv(p.KeyVar, "")
	}
	t.Setenv("DIXIE_DEFAULT_MODEL", "")
	Roles.Forget()
	t.Cleanup(Roles.Forget)
}

func installLocal(t *testing.T, ms ...localmodels.ChatModel) {
	dir := t.TempDir()
	for i := range ms {
		ms[i].Path = filepath.Join(dir, ms[i].ID+".gguf")
		os.WriteFile(ms[i].Path, []byte("GGUF"), 0o644)
		ms[i].Ctx = 16384
	}
	os.MkdirAll(paths.Config(), 0o700)
	b, _ := json.Marshal(ms)
	os.WriteFile(filepath.Join(paths.Config(), "local_models.json"), b, 0o600)
}

func postForm(t *testing.T, ts *httptest.Server, path string, form url.Values) string {
	t.Helper()
	form.Set("t", "tok")
	req, _ := http.NewRequest("POST", ts.URL+path+"?t=tok", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", ts.URL)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.QueryUnescape(resp.Header.Get("Location"))
	return loc
}

// roleRow is a job's row of "Which model does what".
func roleRow(page, role string) string {
	i := strings.Index(page, `<div class="mx-row" data-role="`+role+`">`)
	if i < 0 {
		return ""
	}
	rest := page[i+10:]
	j := len(rest)
	for _, end := range []string{`<div class="mx-row"`, `<dialog`} {
		if k := strings.Index(rest, end); k >= 0 && k < j {
			j = k
		}
	}
	return page[i : i+10+j]
}

// picker is a job's picker dialog.
func picker(page, id string) string {
	i := strings.Index(page, `<dialog class="mx-pick" id="pick-`+id+`"`)
	if i < 0 {
		return ""
	}
	return page[i : i+strings.Index(page[i:], "</dialog>")]
}

// System > Models: the Roles card, the available models with the reasons, pinning a role, adding a key and
// answering its suggestions.
func TestModelsPageRoles(t *testing.T) {
	s, pool, ts := startFixture(t)
	noProviderKeys(t)
	installLocal(t, localmodels.ChatModel{ID: "qwen-test", Label: "Qwen Test 4B", ParamsB: 4, Size: 2700 << 20, Tools: true, Source: "catalog"})
	ctx := context.Background()
	page := startGet(t, ts, "/system/models?t=tok")
	if !strings.Contains(page, `<h2>Which model does what</h2>`) || !strings.Contains(page, `<h2>Models on this computer</h2>`) ||
		!strings.Contains(page, `<h2>Online services</h2>`) || !strings.Contains(page, `<details class="card mx-adv" id="advanced">`) {
		t.Fatal("not the page's sections")
	}
	// no jargon outside Advanced
	main := page[:strings.Index(page, `id="advanced"`)]
	for _, w := range []string{"alias", "role:", "Pinned", "tool mode", "logprobs"} {
		if strings.Contains(main, w) {
			t.Errorf("the main page says %q", w)
		}
	}
	// the start: the roles are filled from what there is (the local model)
	if _, err := ApplyRoles(ctx, []*Server{s}); err != nil {
		t.Fatal(err)
	}
	// a key added on the page is only suggested: the roles that work keep their models; vision, which had
	// nothing, is filled from it and the card says so (with Undo)
	loc := postForm(t, ts, "/system/models", url.Values{"do": {"key_add"}, "provider": {"anthropic"}, "key": {"good-anthropic-test"}})
	if !strings.Contains(loc, "Anthropic key saved; Reading images had nothing that worked and now use it") {
		t.Fatalf("key_add: %s", loc)
	}
	b, _ := os.ReadFile(paths.EnvFile())
	if !strings.Contains(string(b), "ANTHROPIC_API_KEY=good-anthropic-test") {
		t.Errorf("the key is not in the settings file")
	}
	page = startGet(t, ts, "/system/models?t=tok")
	for role, want := range map[string]string{"chat": "Qwen Test 4B", "small": "Qwen Test 4B", "offline": "Qwen Test 4B", "vision": "Claude Sonnet 5.5"} {
		if row := roleRow(page, role); !strings.Contains(row, `<span class="mx-name">`+want+`</span>`) || !strings.Contains(row, "chosen by the app") {
			t.Errorf("%s row: %s", role, row)
		}
	}
	if !strings.Contains(page, "<b>Reading images</b> had nothing that worked, so it now uses <b>Claude Sonnet 5.5</b>.") {
		t.Error("the card does not say what was filled")
	}
	// Undo: vision back to nothing, and not filled again
	postForm(t, ts, "/system/models", url.Values{"do": {"offer_undo"}, "role": {"vision"}})
	ApplyRoles(ctx, []*Server{s})
	var vision string
	pool.QueryRow(ctx, "SELECT coalesce(max(model),'') FROM model_aliases WHERE alias='vision'").Scan(&vision)
	if vision != "" {
		t.Errorf("vision after Undo: %q", vision)
	}
	// "Let Automatic decide" for chat: now it moves to the key's model
	hash := modelroles.KeyHash("good-anthropic-test")
	loc = postForm(t, ts, "/system/models", url.Values{"do": {"offer_auto"}, "role": {"chat"}, "provider": {"anthropic"}, "hash": {hash}})
	if !strings.Contains(loc, "Chat: the app chooses (now Claude Sonnet 5.5)") {
		t.Errorf("offer_auto: %s", loc)
	}
	if !strings.Contains(roleRow(page, "decision"), "Not set") {
		t.Errorf("decision row: %s", roleRow(page, "decision"))
	}
	// the pickers: the local model (greyed out for images, with the reason), only the services with a key
	vp := picker(page, "vision")
	for _, want := range []string{`value="auto"`, `<h4>On this computer</h4>`, `<label class="mx-opt off"><input type="radio" name="choice" value="local/qwen-test"`,
		`<small class="mx-why">does not read images</small>`, `fits your graphics card`, `<h4>Online services</h4>`, `<h5>Anthropic</h5>`, `Add a key</a>`} {
		if !strings.Contains(vp, want) {
			t.Errorf("vision picker lacks %q", want)
		}
	}
	if strings.Contains(vp, "GPT-6.2 Sol") || strings.Contains(vp, "<h5>OpenAI</h5>") {
		t.Error("a service without a key is in the picker")
	}
	// the suggestions for the new key; nothing pinned until a click
	if !strings.Contains(page, "Your Anthropic key works. Use its models?") {
		t.Fatal("no suggestions after the key")
	}
	// pin small to the local model; then "Not now" for the suggestions changes nothing more
	loc = postForm(t, ts, "/system/models", url.Values{"do": {"role_set"}, "role": {"small"}, "choice": {"local/qwen-test"}})
	if !strings.Contains(loc, "Quick jobs now uses Qwen Test 4B") {
		t.Errorf("pin: %s", loc)
	}
	var small string
	pool.QueryRow(ctx, "SELECT model FROM model_aliases WHERE alias='small'").Scan(&small)
	if small != "local/qwen-test" {
		t.Errorf("small alias %q", small)
	}
	postForm(t, ts, "/system/models", url.Values{"do": {"offer_dismiss"}, "provider": {"anthropic"}, "hash": {hash}})
	page = startGet(t, ts, "/system/models?t=tok")
	if strings.Contains(page, "Use its models?") {
		t.Error("the suggestions are still there after Not now")
	}
	if row := roleRow(page, "small"); !strings.Contains(row, "your choice") || !strings.Contains(row, "Qwen Test 4B") {
		t.Errorf("small after pin and dismiss: %s", row)
	}
	// a rejected key is refused with a clear message
	if loc := postForm(t, ts, "/system/models", url.Values{"do": {"key_add"}, "provider": {"openai"}, "key": {"bad-key"}}); !strings.Contains(loc, "OpenAI rejected the key") {
		t.Errorf("bad key: %s", loc)
	}
	// back to Automatic: the key was not allowed for small ("Not now"), so it takes the local model again
	postForm(t, ts, "/system/models", url.Values{"do": {"role_set"}, "role": {"small"}, "choice": {"auto"}})
	pool.QueryRow(ctx, "SELECT model FROM model_aliases WHERE alias='small'").Scan(&small)
	if small != "local/qwen-test" {
		t.Errorf("small back on Automatic: %q", small)
	}
	// "Apply all suggestions" for a key: the suggested roles take its models
	loc = postForm(t, ts, "/system/models", url.Values{"do": {"key_add"}, "provider": {"anthropic"}, "key": {"good-anthropic-2"}})
	if !strings.Contains(loc, "Anthropic key saved") {
		t.Errorf("a changed key: %s", loc)
	}
	postForm(t, ts, "/system/models", url.Values{"do": {"offer_all"}, "provider": {"anthropic"}, "hash": {modelroles.KeyHash("good-anthropic-2")}})
	pool.QueryRow(ctx, "SELECT model FROM model_aliases WHERE alias='small'").Scan(&small)
	if small != "anthropic/claude-haiku-5-5" {
		t.Errorf("small after Apply all: %q", small)
	}
}

// The agent editor's model menu: the roles first with what they use now, then every model by provider, those an
// agent cannot use disabled with the reason; and an agent on role:chat runs on the chat role's model.
func TestAgentEditorModelMenu(t *testing.T) {
	s, pool, ts := startFixture(t)
	noProviderKeys(t)
	installLocal(t, localmodels.ChatModel{ID: "qwen-test", Label: "Qwen Test 4B", ParamsB: 4, Size: 2700 << 20, Tools: true, Source: "catalog"})
	t.Setenv("HF_TOKEN", "good-hf")
	ctx := context.Background()
	// the person answered the key's suggestions with "Let Automatic decide"
	if err := modelroles.Allow(ctx, pool, "huggingface", modelroles.KeyHash("good-hf"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyRoles(ctx, []*Server{s}); err != nil {
		t.Fatal(err)
	}
	var id int64
	var model string
	pool.QueryRow(ctx, "SELECT id, coalesce(model,'') FROM agents ORDER BY id LIMIT 1").Scan(&id, &model)
	if model != "role:chat" {
		t.Errorf("a seeded agent's model %q", model)
	}
	page := startGet(t, ts, "/system/agents/"+strconv.FormatInt(id, 10)+"?t=tok&tab=model")
	if !strings.Contains(page, `<input type="hidden" name="model" id="f-model" value="role:chat">`) ||
		!strings.Contains(page, `<span id="f-model-label" class="mx-name">Use the Chat model (GLM-5.3, Hugging Face)</span>`) {
		t.Error("the model field does not show the choice")
	}
	menu := picker(page, "agent")
	order := []string{`<h4>Use a job's model</h4>`, `value="role:chat" data-label="Use the Chat model (GLM-5.3, Hugging Face)" checked`,
		`value="role:small" data-label="Use the Quick jobs model (GLM-5.3 Flash (Baseten), Hugging Face)"`, `<h4>On this computer</h4>`,
		`value="local/qwen-test"`, `<h4>Online services</h4>`, `<h5>Hugging Face</h5>`, `value="huggingface/zai-org/GLM-5.3"`,
		`<label class="mx-opt off"><input type="radio" name="pick_f-model" value="huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct"`,
		`cannot use the app&#x27;s tools`, `Advanced: a model alias`}
	at := 0
	for _, w := range order {
		j := strings.Index(menu[at:], w)
		if j < 0 {
			t.Errorf("menu lacks %q (in order)", w)
			continue
		}
		at += j
	}
	if strings.Contains(menu, "<h5>Anthropic</h5>") {
		t.Error("a service without a key is in the agent picker")
	}
	if t.Failed() {
		t.Logf("menu: %s", menu)
	}
	ms := s.modelState(ctx, "role:chat")
	if !ms.OK() || ms.Label != "the Chat role (huggingface/zai-org/GLM-5.3)" {
		t.Errorf("role:chat state %+v", ms)
	}
}

// A downloaded local model is available: Automatic roles take it where it is the best choice (the offline
// fallback beside a working key; everything without one), never over a pinned role.
func TestAdoptLocalModel(t *testing.T) {
	s, pool, ts := startFixture(t)
	noProviderKeys(t)
	ctx := context.Background()
	if p := ModelProblem(llm.Ref("local/qwen-test")); !strings.Contains(p, "not installed") {
		t.Errorf("problem of a missing local model %q", p)
	}
	installLocal(t, localmodels.ChatModel{ID: "qwen-test", Label: "Qwen Test 4B", ParamsB: 4, Size: 2700 << 20, Tools: true, Source: "catalog"})
	m, _ := localmodels.LibraryModel("qwen-test")
	t.Setenv("HF_TOKEN", "good-hf")
	// the key's suggestions were answered: Automatic may use it
	if err := modelroles.Allow(ctx, pool, "huggingface", modelroles.KeyHash("good-hf"), ""); err != nil {
		t.Fatal(err)
	}
	note, err := AdoptLocalModel(ctx, []*Server{s}, m)
	if err != nil || note != "Qwen Test 4B is installed and now used for: Backup" {
		t.Fatalf("with a key: %q %v", note, err)
	}
	var chat, off string
	pool.QueryRow(ctx, "SELECT model FROM model_aliases WHERE alias='chat'").Scan(&chat)
	pool.QueryRow(ctx, "SELECT model FROM model_aliases WHERE alias='offline'").Scan(&off)
	if chat != "huggingface/zai-org/GLM-5.3" || off != "local/qwen-test" || !s.fallbackState(ctx).OK() {
		t.Errorf("chat %q offline %q", chat, off)
	}
	// without a key: everything that can runs on it, and the chat says so
	t.Setenv("HF_TOKEN", "")
	ApplyRoles(ctx, []*Server{s})
	if st := s.DefaultModelState(ctx); !st.OK() || st.Label != "the Chat role (local/qwen-test)" {
		t.Errorf("default %+v", st)
	}
	page := startGet(t, ts, "/system/models?t=tok")
	if row := roleRow(page, "chat"); !strings.Contains(row, `<span class="mx-name">Qwen Test 4B</span>`) || !strings.Contains(row, "works") {
		t.Errorf("Models page chat row: %s", row)
	}
}
