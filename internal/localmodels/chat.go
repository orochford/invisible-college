package localmodels

// Local chat models: a library of GGUF files (downloaded from ChatCatalog, added from disk, or referenced in
// place from LM Studio's and Ollama's folders), each run by its own llama-server on demand, OpenAI-compatible
// on a port of 127.0.0.1, with --jinja so tool calls work where the template allows. internal/llm reaches them
// as "local/<id>" (ChatBase); which layers go on the GPU is decided per start (PlanGPU).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/internal/gpu"
	"dixie/internal/paths"
)

// ChatModel is one model of the library (config/local_models.json).
type ChatModel struct {
	ID      string   `json:"id"` // local/<id>
	Label   string   `json:"label"`
	Path    string   `json:"path"`   // the GGUF file (Ollama's blob, LM Studio's file: used in place)
	Source  string   `json:"source"` // catalog | file | ollama | lmstudio
	Size    int64    `json:"size"`
	Quant   string   `json:"quant,omitempty"`
	ParamsB float64  `json:"params_b,omitempty"`
	Ctx     int      `json:"ctx"`
	Tools   bool     `json:"tools"`
	Licence string   `json:"licence,omitempty"`
	Arch    string   `json:"arch,omitempty"`
	Added   string   `json:"added"`
	Args    []string `json:"args,omitempty"`
}

// DefaultChatCtx is the context a chat model runs with: an agent turn (system prompt, tool definitions, the
// library's passages) needs about 9-12k tokens.
const DefaultChatCtx = 16384

// ToolMode is how internal/llm calls tools with it.
func (m ChatModel) ToolMode() string {
	if m.Tools {
		return "native"
	}
	return "json"
}

// Ref is the model string agents and aliases use.
func (m ChatModel) Ref() string { return "local/" + m.ID }

var libMu sync.Mutex

func libraryFile() string { return filepath.Join(paths.Config(), "local_models.json") }

// Library is the installed chat models, by id.
func Library() []ChatModel {
	libMu.Lock()
	defer libMu.Unlock()
	return readLibrary()
}

func readLibrary() []ChatModel {
	var out []ChatModel
	b, err := os.ReadFile(libraryFile())
	if err == nil {
		json.Unmarshal(b, &out)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func writeLibrary(ms []ChatModel) error {
	if _, err := paths.Ensure(paths.Config()); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(ms, "", "  ")
	tmp := libraryFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, libraryFile())
}

// LibraryModel finds an installed model by id ("local/" prefix allowed).
func LibraryModel(id string) (ChatModel, bool) {
	id = strings.TrimPrefix(id, "local/")
	for _, m := range Library() {
		if m.ID == id {
			return m, true
		}
	}
	return ChatModel{}, false
}

var idClean = regexp.MustCompile(`[^a-z0-9._-]+`)

// MakeID turns a name into a library id: lower case, [a-z0-9._-].
func MakeID(name string) string {
	s := strings.Trim(idClean.ReplaceAllString(strings.ToLower(strings.TrimSuffix(name, ".gguf")), "-"), "-.")
	if len(s) > 48 {
		s = s[:48]
	}
	if s == "" {
		s = "model"
	}
	return s
}

// AddChatFile adds a GGUF file from disk to the library, used where it is (nothing is copied). id "" = from
// the file name. The header gives its quantisation, context and whether it handles tools.
func AddChatFile(path, id, label, source string) (ChatModel, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return ChatModel{}, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return ChatModel{}, err
	}
	if st.IsDir() || !isGGUF(abs) {
		return ChatModel{}, fmt.Errorf("%s is not a GGUF file", abs)
	}
	in, err := ReadGGUFInfo(abs)
	if err != nil {
		return ChatModel{}, fmt.Errorf("%s: %w", abs, err)
	}
	if in.Arch == "bert" || in.Arch == "nomic-bert" || in.Arch == "xlm-roberta" {
		return ChatModel{}, fmt.Errorf("%s is an embedding model (%s), not a chat model", filepath.Base(abs), in.Arch)
	}
	if id == "" {
		id = MakeID(filepath.Base(abs))
	}
	if label == "" {
		label = in.Name
		if label == "" {
			label = strings.TrimSuffix(filepath.Base(abs), ".gguf")
		}
	}
	ctx := DefaultChatCtx
	if in.CtxTrain > 0 && in.CtxTrain < ctx {
		ctx = in.CtxTrain
	}
	m := ChatModel{ID: MakeID(id), Label: label, Path: abs, Source: source, Size: st.Size(), Quant: in.Quant, Ctx: ctx,
		Tools: in.Tools(), Arch: in.Arch, Added: time.Now().UTC().Format(time.RFC3339)}
	return m, PutChat(m)
}

// PutChat adds or replaces a library entry.
func PutChat(m ChatModel) error {
	if m.ID == "" || MakeID(m.ID) != m.ID {
		return fmt.Errorf("bad model id %q", m.ID)
	}
	libMu.Lock()
	defer libMu.Unlock()
	ms := readLibrary()
	out := ms[:0]
	for _, x := range ms {
		if x.ID != m.ID {
			out = append(out, x)
		}
	}
	return writeLibrary(append(out, m))
}

// RemoveChat drops a model from the library and stops its server. The file is deleted only when the app
// downloaded it (catalog models in ModelDir); files from disk, LM Studio and Ollama stay.
func RemoveChat(id string) error {
	libMu.Lock()
	defer libMu.Unlock()
	ms := readLibrary()
	var out []ChatModel
	var gone *ChatModel
	for i := range ms {
		if ms[i].ID == id {
			gone = &ms[i]
			continue
		}
		out = append(out, ms[i])
	}
	if gone == nil {
		return fmt.Errorf("no local model %q", id)
	}
	Default.stop("local/" + id)
	if gone.Source == "catalog" && filepath.Dir(gone.Path) == ModelDir() {
		os.Remove(gone.Path)
	}
	return writeLibrary(out)
}

// FetchChat downloads a catalog model into ModelDir (resumable; progress through WithProgress) and adds it.
func FetchChat(ctx context.Context, e *ChatEntry) (ChatModel, error) {
	dst := filepath.Join(ModelDir(), e.RepoFile)
	if ok, _ := fileHas(dst, e.SHA256); !ok {
		if err := DownloadFile(ctx, HFBase+"/"+e.Repo+"/resolve/"+e.Revision+"/"+e.RepoFile, dst, e.SHA256, e.Size); err != nil {
			return ChatModel{}, err
		}
	}
	m := ChatModel{ID: e.ID, Label: e.Label, Path: dst, Source: "catalog", Size: e.Size, Quant: e.Quant, ParamsB: e.ParamsB,
		Ctx: e.Ctx, Tools: e.Tools, Licence: e.Licence, Added: time.Now().UTC().Format(time.RFC3339), Args: e.Args}
	if in, err := ReadGGUFInfo(dst); err == nil {
		m.Arch = in.Arch
	}
	return m, PutChat(m)
}

// ── running them ────────────────────────────────────────────────────────────────────────────────────────

// chatModel is the Model a library entry runs as.
func chatModelOf(m ChatModel) *Model {
	return &Model{Name: m.Ref(), Kind: "chat", File: filepath.Base(m.Path), Abs: m.Path, Ctx: m.Ctx, Args: m.Args,
		Size: m.Size}
}

// Decision is what the last start of a chat model put where, for the Models page.
type Decision struct {
	Model string    `json:"model"`
	At    time.Time `json:"at"`
	Plan
}

var (
	decMu     sync.Mutex
	decisions = map[string]Decision{}
)

// Decisions are the GPU decisions of this process's chat model starts.
func Decisions() map[string]Decision {
	decMu.Lock()
	defer decMu.Unlock()
	out := map[string]Decision{}
	for k, v := range decisions {
		out[k] = v
	}
	return out
}

// ChatBase is the OpenAI-compatible base URL (…/v1) of a running server for library model id, started if
// needed where PlanFor puts it: the Vulkan build with --device and -ngl on the GPU the search models use, in
// the same budget, with the same fallback to the CPU when the GPU build fails to start or crashes. The search
// models leave the GPU when the plan says both do not fit.
func ChatBase(ctx context.Context, id string) (string, error) {
	m, ok := LibraryModel(id)
	if !ok {
		return "", fmt.Errorf("no local model %q: add it under System > Models", id)
	}
	if _, err := os.Stat(m.Path); err != nil {
		return "", fmt.Errorf("local model %s: its file is gone (%s)", m.ID, m.Path)
	}
	s := Default.Server(chatModelOf(m))
	s.mu.Lock()
	needPlan := s.base == ""
	s.mu.Unlock()
	var p Plan
	if needPlan {
		p = PlanFor(ctx, m)
		s.mu.Lock()
		s.chatLayers, s.chatVRAM = p.ChatLayers, p.VRAMMB
		s.chatExclusive = p.GPU != "" && p.ChatLayers != 0 && !p.EmbedOnGPU
		if p.GPU == "" {
			s.chatLayers = 0
		}
		s.mu.Unlock()
		Default.applyEmbedPlan(p)
	}
	u, err := s.URL(ctx)
	if needPlan {
		s.mu.Lock()
		owned, onGPU := s.cmd != nil, s.onGPU
		s.mu.Unlock()
		if owned && !onGPU && p.GPU != "" && p.ChatLayers != 0 {
			// the GPU build did not come up: start() fell back to the CPU
			p.ChatLayers, p.VRAMMB = 0, 0
			p.Note = "on the CPU: the GPU build failed to start (" + gpu.Failure("llama-server") + ")"
		}
		decMu.Lock()
		decisions[m.ID] = Decision{Model: m.ID, At: time.Now(), Plan: p}
		decMu.Unlock()
	}
	if err != nil {
		return "", err
	}
	return u + "/v1", nil
}

// Test sends a one-line prompt and returns the reply and how long it took.
func Test(ctx context.Context, id, prompt string) (string, time.Duration, error) {
	start := time.Now()
	m, ok := LibraryModel(id)
	if !ok {
		return "", 0, fmt.Errorf("no local model %q", id)
	}
	if _, err := ChatBase(ctx, id); err != nil {
		return "", 0, err
	}
	s := Default.Server(chatModelOf(m))
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := s.post(ctx, "/v1/chat/completions", map[string]any{"model": "local/" + id, "max_tokens": 64,
		"messages": []map[string]string{{"role": "user", "content": prompt}}}, &r, 3*time.Minute); err != nil {
		return "", 0, err
	}
	if len(r.Choices) == 0 {
		return "", 0, errors.New("no reply")
	}
	return strings.TrimSpace(r.Choices[0].Message.Content), time.Since(start), nil
}

// Running reports, per model name, whether this process (or another one on the machine) has its server up,
// and on which port.
func (m *Models) Running() map[string]int {
	m.mu.Lock()
	servers := make([]*Server, 0, len(m.servers))
	for _, s := range m.servers {
		servers = append(servers, s)
	}
	m.mu.Unlock()
	out := map[string]int{}
	for _, s := range servers {
		s.mu.Lock()
		base := s.base
		s.mu.Unlock()
		if base == "" {
			if st, ok := s.readState(); ok && pidAlive(st.ServerPID) {
				out[s.Model.Name] = st.Port
			}
			continue
		}
		if i := strings.LastIndex(base, ":"); i > 0 {
			p, _ := strconv.Atoi(base[i+1:])
			out[s.Model.Name] = p
		}
	}
	return out
}

func (m *Models) stop(name string) {
	m.mu.Lock()
	s := m.servers[name]
	m.mu.Unlock()
	if s != nil {
		s.Stop()
	}
}

// applyEmbedPlan makes room for a chat model planned with the search models on the CPU: those of ours on the
// GPU are stopped (restarted on their next request, on the CPU while the chat model's exclusive share holds).
func (m *Models) applyEmbedPlan(p Plan) {
	if p.GPU == "" || p.EmbedOnGPU || p.ChatLayers == 0 {
		return
	}
	for _, md := range All() {
		if md.Kind == "chat" {
			continue
		}
		m.mu.Lock()
		s := m.servers[md.Name]
		m.mu.Unlock()
		if s == nil {
			continue
		}
		s.mu.Lock()
		move := s.cmd != nil && s.onGPU
		s.mu.Unlock()
		if move {
			s.Stop()
		}
	}
}
