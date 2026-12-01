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

	"github.com/jackc/pgx/v5"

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
	for at := 0; ; {
		i := strings.Index(page[at:], `<form class="mx-jrow`)
		if i < 0 {
			return ""
		}
		i += at
		end := i + strings.Index(page[i:], "</form>")
		tag := page[i : i+strings.Index(page[i:], ">")]
		if strings.Contains(tag, `data-role="`+role+`"`) {
			return page[i:end]
		}
		at = end
	}
}

// selectedOpt is the selected option's value in a row's dropdown name.
func selectedOpt(row, name string) string {
	i := strings.Index(row, `<select name="`+name+`"`)
	if i < 0 {
		return ""
	}
	sel := row[i : i+strings.Index(row[i:], "</select>")]
	j := strings.Index(sel, " selected>")
	if j < 0 {
		return ""
	}
	k := strings.LastIndex(sel[:j], `value="`)
	return sel[k+7 : j-1]
}

// postMX posts a chooser form as its script does (X-MX: 1) and returns the JSON answer.
func postMX(t *testing.T, ts *httptest.Server, form url.Values) (bool, string, string) {
	t.Helper()
	form.Set("t", "tok")
	req, _ := http.NewRequest("POST", ts.URL+"/system/models?t=tok", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", ts.URL)
	req.Header.Set("X-MX", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		OK   bool   `json:"ok"`
		Msg  string `json:"msg"`
		HTML string `json:"html"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("not JSON (%d): %v", resp.StatusCode, err)
	}
	return out.OK, out.Msg, out.HTML
}

func aliasModel(t *testing.T, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, a string) (string, string) {
	var m, base string
	pool.QueryRow(context.Background(), "SELECT model, coalesce(api_base,'') FROM model_aliases WHERE alias=$1", a).Scan(&m, &base)
	return m, base
}

// System > Models: the table (a Provider and a Model dropdown per job), adding a key and the line under the
// table, saving rows, and no picker dialog, badges or jargon.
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
	// no jargon, no dialog, no badges outside Advanced
	main := page[:strings.Index(page, `id="advanced"`)]
	for _, w := range []string{"alias", "role:", "Pinned", "tool mode", "logprobs", "<dialog", "chosen by the app", "your choice", "Use its models?"} {
		if strings.Contains(main, w) {
			t.Errorf("the main page says %q", w)
		}
	}
	// the start: the roles are filled from what there is (the local model)
	if _, err := ApplyRoles(ctx, []*Server{s}); err != nil {
		t.Fatal(err)
	}
	page = startGet(t, ts, "/system/models?t=tok")
	// every row: the four providers (keyless ones say so), Automatic first, Save and Test
	for _, r := range modelroles.Roles {
		row := roleRow(page, r.ID)
		if row == "" {
			t.Fatalf("no row for %s", r.ID)
		}
		for _, want := range []string{`<option value="auto" selected>Automatic (the app picks)</option>`, `<option value="huggingface">Hugging Face (needs a key)</option>`,
			`<option value="openai">OpenAI (needs a key)</option>`, `<option value="anthropic">Anthropic (needs a key)</option>`,
			`<option value="local">Local (this computer)</option>`, `value="role_save" title="Use this choice for the job">Save</button>`, `value="role_test"`, "<b>" + r.Label + "</b>"} {
			if !strings.Contains(row, want) {
				t.Errorf("%s row lacks %q", r.ID, want)
			}
		}
		if strings.Contains(row, "OpenRouter") || strings.Contains(row, "Gemini") {
			t.Errorf("%s row offers a service without a key that no job uses", r.ID)
		}
	}
	if row := roleRow(page, "chat"); !strings.Contains(row, "now: Qwen Test 4B · on this computer") || !strings.Contains(row, "not tested") {
		t.Errorf("chat row: %s", row)
	}
	if row := roleRow(page, "decision"); !strings.Contains(row, "not used: no OpenJEV model yet") {
		t.Errorf("decision row: %s", row)
	}
	// a key added: only suggested; vision, which had nothing, is filled from it, with Undo under the table
	loc := postForm(t, ts, "/system/models", url.Values{"do": {"key_add"}, "provider": {"anthropic"}, "key": {"good-anthropic-test"}})
	if !strings.Contains(loc, "Anthropic key saved; Reading images had nothing that worked and now use it") {
		t.Fatalf("key_add: %s", loc)
	}
	b, _ := os.ReadFile(paths.EnvFile())
	if !strings.Contains(string(b), "ANTHROPIC_API_KEY=good-anthropic-test") {
		t.Errorf("the key is not in the settings file")
	}
	page = startGet(t, ts, "/system/models?t=tok")
	for role, want := range map[string]string{"chat": "Qwen Test 4B", "small": "Qwen Test 4B", "offline": "Qwen Test 4B", "vision": "Claude Sonnet 5.5 · Anthropic"} {
		if row := roleRow(page, role); !strings.Contains(row, "now: "+want) || selectedOpt(row, "provider") != "auto" {
			t.Errorf("%s row: %s", role, row)
		}
	}
	if !strings.Contains(roleRow(page, "chat"), `<option value="anthropic">Anthropic</option>`) {
		t.Error("Anthropic still needs a key in the dropdown")
	}
	for _, want := range []string{"Reading images had nothing that worked, so it now uses Claude Sonnet 5.5.", `value="offer_undo" title="Take this model off the job again">Undo</button>`,
		"<span>Your Anthropic key works.</span>", `value="offer_all" title="Give every job a suggested model from this service">Use Anthropic for all jobs</button>`, `value="offer_dismiss" title="Hide this suggestion and keep your models as they are">Not now</button>`} {
		if !strings.Contains(page, want) {
			t.Errorf("the line under the table lacks %q", want)
		}
	}
	// Undo (in the background): vision back to nothing, and not filled again
	if ok, msg, html := postMX(t, ts, url.Values{"do": {"offer_undo"}, "role": {"vision"}}); !ok || !strings.Contains(msg, "undone") ||
		!strings.Contains(html, `<div class="mx-jobs" id="jobs">`) {
		t.Errorf("undo: %v %s", ok, msg)
	}
	ApplyRoles(ctx, []*Server{s})
	if vision, _ := aliasModel(t, pool, "vision"); vision != "" {
		t.Errorf("vision after Undo: %q", vision)
	}
	// a row saved in the background: Quick jobs on Anthropic's Haiku; the table comes back with it chosen
	ok, msg, html := postMX(t, ts, url.Values{"do": {"role_save"}, "role": {"small"}, "provider": {"anthropic"}, "model": {"anthropic/claude-haiku-5-5"}})
	if !ok || msg != "Quick jobs now uses Claude Haiku 5.5" {
		t.Errorf("save: %v %s", ok, msg)
	}
	if m, _ := aliasModel(t, pool, "small"); m != "anthropic/claude-haiku-5-5" {
		t.Errorf("small alias %q", m)
	}
	row := roleRow(html, "small")
	if selectedOpt(row, "provider") != "anthropic" || selectedOpt(row, "model") != "anthropic/claude-haiku-5-5" || !strings.Contains(row, `class="mx-now" hidden`) {
		t.Errorf("small row after saving: %s", row)
	}
	// a model that cannot do the job is refused, with the reason
	if ok, msg, _ := postMX(t, ts, url.Values{"do": {"role_save"}, "role": {"decision"}, "provider": {"anthropic"}, "model": {"anthropic/claude-sonnet-5-5"}}); ok ||
		!strings.Contains(msg, "cannot do this job") {
		t.Errorf("decision on Claude: %v %s", ok, msg)
	}
	// "Not now": the line goes; nothing else changes
	hash := modelroles.KeyHash("good-anthropic-test")
	postMX(t, ts, url.Values{"do": {"offer_dismiss"}, "provider": {"anthropic"}, "hash": {hash}})
	page = startGet(t, ts, "/system/models?t=tok")
	if strings.Contains(page, "Your Anthropic key works.") {
		t.Error("the line is still there after Not now")
	}
	// a rejected key is refused with a clear message
	if loc := postForm(t, ts, "/system/models", url.Values{"do": {"key_add"}, "provider": {"openai"}, "key": {"bad-key"}}); !strings.Contains(loc, "OpenAI rejected the key") {
		t.Errorf("bad key: %s", loc)
	}
	// back to Automatic (a plain form post, without the script): the app keeps what the job uses while it works
	loc = postForm(t, ts, "/system/models", url.Values{"do": {"role_save"}, "role": {"small"}, "provider": {"auto"}})
	if !strings.Contains(loc, "Quick jobs: the app picks (now Claude Haiku 5.5)") {
		t.Errorf("auto: %s", loc)
	}
	if st := modelroles.Load(ctx, pool); st.Mode("small").Pinned() {
		t.Error("small is still the person's choice")
	}
	// Reading images on this computer's model is refused (it does not read images); on Automatic it stays
	if ok, msg, _ := postMX(t, ts, url.Values{"do": {"role_save"}, "role": {"vision"}, "provider": {"local"}, "model": {"local/qwen-test"}}); ok ||
		!strings.Contains(msg, "does not read images") {
		t.Errorf("vision on a text model: %v %s", ok, msg)
	}
	// "Use Anthropic for all jobs" for a changed key: the jobs it suits take its models
	loc = postForm(t, ts, "/system/models", url.Values{"do": {"key_add"}, "provider": {"anthropic"}, "key": {"good-anthropic-2"}})
	if !strings.Contains(loc, "Anthropic key saved") {
		t.Errorf("a changed key: %s", loc)
	}
	if ok, msg, _ := postMX(t, ts, url.Values{"do": {"offer_all"}, "provider": {"anthropic"}, "hash": {modelroles.KeyHash("good-anthropic-2")}}); !ok ||
		!strings.Contains(msg, "job(s) now use Anthropic") {
		t.Errorf("offer_all: %v %s", ok, msg)
	}
	for a, want := range map[string]string{"small": "anthropic/claude-haiku-5-5", "chat": "anthropic/claude-sonnet-5-5"} {
		if m, _ := aliasModel(t, pool, a); m != want {
			t.Errorf("%s after Use for all jobs: %q", a, m)
		}
	}
}

// The agent editor's model field: the same two dropdowns, the jobs' models first, then the providers; an agent
// on role:chat runs on the chat job's model.
func TestAgentEditorModelMenu(t *testing.T) {
	s, pool, ts := startFixture(t)
	noProviderKeys(t)
	installLocal(t, localmodels.ChatModel{ID: "qwen-test", Label: "Qwen Test 4B", ParamsB: 4, Size: 2700 << 20, Tools: true, Source: "catalog"})
	t.Setenv("HF_TOKEN", "good-hf")
	ctx := context.Background()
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
	if strings.Contains(page, "<dialog") {
		t.Error("the agent editor still has a dialog")
	}
	i := strings.Index(page, `<div class="mx-field"`)
	if i < 0 {
		t.Fatal("no model field")
	}
	field := page[i : i+strings.Index(page[i:], `<script type="application/json"`)]
	order := []string{`<input type="hidden" name="model" id="f-model" value="role:chat">`, `<select name="mx_provider"`,
		`<option value="role:chat" selected>Chat model (now GLM-5.3 · Hugging Face)</option>`,
		`<option value="role:small">Quick jobs model (now GLM-5.3 Flash (Baseten) · Hugging Face)</option>`,
		`<option value="role:extraction">`, `<option value="role:offline">`,
		`<option value="huggingface">Hugging Face</option>`, `<option value="openai">OpenAI (needs a key)</option>`,
		`<option value="anthropic">Anthropic (needs a key)</option>`, `<option value="local">Local (this computer)</option>`,
		`<option value="saved">A saved model name</option>`, `<select name="mx_model" title="The model that does this job">`}
	at := 0
	for _, w := range order {
		j := strings.Index(field[at:], w)
		if j < 0 {
			t.Errorf("field lacks %q (in order)", w)
			continue
		}
		at += j
	}
	if !strings.Contains(page, "mxSetField") {
		t.Error("the restore button does not set the dropdowns")
	}
	if t.Failed() {
		t.Logf("field: %s", field)
	}
	// an agent set to a Hugging Face model shows it chosen under Hugging Face
	pool.Exec(ctx, "UPDATE agents SET model='huggingface/zai-org/GLM-5.3' WHERE id=$1", id)
	page = startGet(t, ts, "/system/agents/"+strconv.FormatInt(id, 10)+"?t=tok&tab=model")
	i = strings.Index(page, `<div class="mx-field"`)
	field = page[i : i+strings.Index(page[i:], `<script type="application/json"`)]
	if selectedOpt(field, "mx_provider") != "huggingface" || selectedOpt(field, "mx_model") != "huggingface/zai-org/GLM-5.3" {
		t.Errorf("an agent on GLM-5.3: %s", field)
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
	if row := roleRow(page, "chat"); !strings.Contains(row, "now: Qwen Test 4B") || strings.Contains(row, "not working") {
		t.Errorf("Models page chat row: %s", row)
	}
}
