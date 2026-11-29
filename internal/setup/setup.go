// Package setup is the first-run wizard of the packaged app (Invisible College), in the web UI at /setup:
//
//  1. the research areas to create (read from the install's profiles at run time, so an area added later, such
//     as Cryptozoology, appears without a new wizard);
//  2. API keys, written to the app's settings file (paths.EnvFile, mode 600) and into the running process;
//  3. the local models, with their sizes and a progress bar each (sha256-checked downloads);
//  4. "run models on this computer?": a chat model recommended for its GPU and memory, or one LM Studio,
//     Ollama or another local server already has (nothing is added without a click);
//  5. the starter collection (the disclosure records the app may redistribute): bundled, or downloaded from the
//     signed index at starter.FeedURL, resumable, checked against its size and sha256; skippable.
//
// Its state is paths.Config()/setup.json. Until it is done, the app's front page sends the browser here. Every
// request needs the web token, as every page does.
package setup

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"dixie/internal/asr"
	"dixie/internal/config"
	"dixie/internal/localmodels"
	"dixie/internal/paths"
)

// State is setup.json.
type State struct {
	Done    bool     `json:"done"`
	Areas   []string `json:"areas"`
	Starter string   `json:"starter_pack,omitempty"` // "installed into <area>" once done
	DoneAt  string   `json:"done_at,omitempty"`
}

func stateFile() string { return filepath.Join(paths.Config(), "setup.json") }

// Load reads setup.json (zero State when there is none).
func Load() State {
	var s State
	if b, err := os.ReadFile(stateFile()); err == nil {
		json.Unmarshal(b, &s)
	}
	return s
}

// Save writes setup.json.
func Save(s State) error {
	if _, err := paths.Ensure(paths.Config()); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	return writeAtomic(stateFile(), b, 0o600)
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil { // an existing file keeps its mode through WriteFile
		return err
	}
	return os.Rename(tmp, path)
}

// Area is a research area the install can create.
type Area struct {
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	Subtitle string   `json:"subtitle"`
	Features []string `json:"features"`
	Selected bool     `json:"selected"`
	Created  bool     `json:"created"`
}

// Deps is what the wizard needs from the running server.
type Deps struct {
	Authorized func(*http.Request) bool
	Areas      func() []Area                                   // the install's profiles
	Apply      func(ctx context.Context, names []string) error // create, migrate and serve these areas
	// StarterPack is the bundled pack's path ("" = none); InstallStarter loads it into an area.
	StarterPack    func() string
	InstallStarter func(ctx context.Context, path string, say func(string)) error
	// StarterFeed is the signed starter.json to download the pack from when none is bundled (starter.FeedURL).
	StarterFeed func() string
	// UseModel makes model (with alias, when not "") the default chat model of every area; apiBase "" = none.
	UseModel func(ctx context.Context, alias, model, apiBase, toolMode string) error
	// DefaultModel is the first area's default chat model.
	DefaultModel func() string
}

// Key is an API key the wizard asks for.
type Key struct {
	Env   string `json:"env"`
	Label string `json:"label"`
	Help  string `json:"help"`
	URL   string `json:"url"`
	Set   bool   `json:"set"`
}

// Keys: the ones chat, research and the extraction steps use. Others (OSINT services) stay in the settings
// file for people who need them.
var Keys = []Key{
	{Env: "ANTHROPIC_API_KEY", Label: "Anthropic (Claude)", Help: "chat, research and extraction with Claude models",
		URL: "https://console.anthropic.com/settings/keys"},
	{Env: "HF_TOKEN", Label: "Hugging Face", Help: "the default chat model (GLM through Hugging Face Inference Providers)",
		URL: "https://huggingface.co/settings/tokens"},
	{Env: "OPENAI_API_KEY", Label: "OpenAI (optional)", Help: "only if you choose OpenAI models", URL: "https://platform.openai.com/api-keys"},
}

// Model is a download the wizard offers.
type Model struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	Size    int64  `json:"size"`
	Present bool   `json:"present"`
	Needed  bool   `json:"needed"`
	fetch   func(ctx context.Context) error
}

// Models is the search, speech and OCR model downloads (System > Models offers the same).
func Models() []*Model { return models() }

// QueueModels queues the downloads of these models (by file name) that are missing, one at a time
// (localmodels.Downloads keeps the progress); it returns how many were queued.
func QueueModels(names []string) int {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	n := 0
	for _, m := range models() {
		if !want[m.Name] || m.Present {
			continue
		}
		if localmodels.Downloads.Start(m.Name, m.Label, m.Size, m.fetch) {
			n++
		}
	}
	return n
}

func models() []*Model {
	var out []*Model
	for _, m := range localmodels.All() {
		m := m
		label := "Search: embeddings (" + m.Name + ")"
		if m.Kind == "rerank" {
			label = "Search: re-ranking (" + m.Name + ")"
		}
		want := m.SHA256
		if m.Patch != nil {
			want = m.PatchedSHA256
		}
		out = append(out, &Model{Name: m.File, Label: label, Size: m.Size, Needed: true,
			Present: localmodels.FileLooksOK(m.Path(), want, map[bool]int64{true: 0, false: m.Size}[m.Patch != nil]),
			fetch:   func(ctx context.Context) error { return localmodels.Fetch(ctx, m, nil) }})
	}
	for _, w := range whisperFiles {
		w := w
		dst := filepath.Join(asr.ModelDir(), w.file)
		out = append(out, &Model{Name: w.file, Label: w.label, Size: w.size, Needed: w.needed,
			Present: localmodels.FileLooksOK(dst, w.sha, w.size),
			fetch: func(ctx context.Context) error {
				return localmodels.DownloadFile(ctx, "https://huggingface.co/"+w.repo+"/resolve/main/"+w.file, dst, w.sha, w.size)
			}})
	}
	return out
}

// whisperFiles: scripts/build_whisper.sh's models, pinned (the LFS oids of the files on Hugging Face).
var whisperFiles = []struct {
	repo, file, sha, label string
	size                   int64
	needed                 bool
}{
	{"ggerganov/whisper.cpp", "ggml-small.bin", "1be3a9b2063867b937e64e2ec7483364a79917e157fa98c5d94b5c1fffea987b",
		"Speech to text for audio and video (whisper small)", 487601967, false},
	{"ggml-org/whisper-vad", "ggml-silero-v5.1.2.bin", "29940d98d42b91fbd05ce489f3ecf7c72f0a42f027e4875919a28fb4c04ea2cf",
		"Voice activity detection for speech to text (Silero)", 885098, false},
}

type progress struct {
	Done   int64  `json:"done"`
	Total  int64  `json:"total"`
	Status string `json:"status"` // queued, downloading, done, failed: ...
}

type wizard struct {
	d        Deps
	mu       sync.Mutex
	starter  []string // the starter pack's install lines
	starting bool
}

// Handler serves /setup and /setup/api/....
func Handler(d Deps) http.Handler {
	w := &wizard{d: d}
	mux := http.NewServeMux()
	mux.HandleFunc("/setup", w.page)
	mux.HandleFunc("/setup/", w.page)
	mux.HandleFunc("/setup/api/state", w.state)
	mux.HandleFunc("/setup/api/areas", w.areas)
	mux.HandleFunc("/setup/api/keys", w.keys)
	mux.HandleFunc("/setup/api/models", w.fetchModels)
	mux.HandleFunc("/setup/api/starter", w.installStarter)
	mux.HandleFunc("/setup/api/starter/skip", w.skipStarter)
	mux.HandleFunc("/setup/api/chatmodel", w.chatModel)
	mux.HandleFunc("/setup/api/usemodel", w.useModel)
	mux.HandleFunc("/setup/api/finish", w.finish)
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !d.Authorized(r) {
			http.Error(rw, "forbidden: open Invisible College from its tray menu (the link carries the token)", http.StatusForbidden)
			return
		}
		rw.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodPost && r.Header.Get("X-Setup") != "1" { // same-origin fetches only (CSRF)
			http.Error(rw, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(rw, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (w *wizard) state(rw http.ResponseWriter, r *http.Request) {
	st := Load()
	areas := w.d.Areas()
	sel := map[string]bool{}
	for _, a := range st.Areas {
		sel[a] = true
	}
	for i := range areas {
		areas[i].Created = sel[areas[i].Name]
		areas[i].Selected = sel[areas[i].Name] || (len(st.Areas) == 0 && areas[i].Name == "invisible-college")
	}
	keys := make([]Key, len(Keys))
	copy(keys, Keys)
	for i := range keys {
		keys[i].Set = os.Getenv(keys[i].Env) != ""
	}
	ms := models()
	prog := map[string]progress{}
	for _, j := range localmodels.Downloads.List() {
		prog[j.Name] = progress{Done: j.Done, Total: j.Total, Status: j.Status}
	}
	starterSt := w.starterState(r.Context(), st)
	if p := w.d.StarterPack(); p != "" {
		if st2, err := os.Stat(p); err == nil {
			starterSt["size"] = st2.Size()
		}
		starterSt["file"] = filepath.Base(p)
	}
	free, _ := localmodels.FreeBytes(paths.Cache())
	writeJSON(rw, map[string]any{"done": st.Done, "areas": areas, "keys": keys, "models": ms, "progress": prog,
		"starter": starterSt, "machine": w.machine(r.Context()), "free": free, "data": paths.Root(), "env_file": paths.EnvFile()})
}

func (w *wizard) areas(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Areas []string `json:"areas"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Areas) == 0 {
		http.Error(rw, "choose at least one research area", http.StatusBadRequest)
		return
	}
	known := map[string]bool{}
	for _, a := range w.d.Areas() {
		known[a.Name] = true
	}
	for _, a := range req.Areas {
		if !known[a] {
			http.Error(rw, fmt.Sprintf("no research area %q", a), http.StatusBadRequest)
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)
	defer cancel()
	if err := w.d.Apply(ctx, req.Areas); err != nil {
		http.Error(rw, "could not create the research areas: "+err.Error(), http.StatusInternalServerError)
		return
	}
	st := Load()
	st.Areas = req.Areas
	if err := Save(st); err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(rw, map[string]any{"ok": true, "areas": req.Areas})
}

func (w *wizard) keys(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "POST", http.StatusMethodNotAllowed)
		return
	}
	var req map[string]string
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(rw, "bad request", http.StatusBadRequest)
		return
	}
	allowed := map[string]bool{}
	for _, k := range Keys {
		allowed[k.Env] = true
	}
	set := map[string]string{}
	for k, v := range req {
		v = strings.TrimSpace(v)
		if !allowed[k] || v == "" {
			continue
		}
		if strings.ContainsAny(v, "\r\n\"'") || len(v) > 4096 {
			http.Error(rw, k+": that doesn't look like a key", http.StatusBadRequest)
			return
		}
		set[k] = v
	}
	if err := SaveKeys(set); err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	for k, v := range set {
		os.Setenv(k, v)
	}
	var names []string
	for k := range set {
		names = append(names, k)
	}
	sort.Strings(names)
	writeJSON(rw, map[string]any{"ok": true, "saved": names}) // never the values
}

// SaveKeys merges KEY=VALUE lines into the settings file, keeping its other lines, with mode 600.
func SaveKeys(set map[string]string) error {
	if len(set) == 0 {
		return nil
	}
	if _, err := paths.Ensure(paths.Config()); err != nil {
		return err
	}
	f := paths.EnvFile()
	old, _ := os.ReadFile(f)
	var lines []string
	done := map[string]bool{}
	for _, l := range strings.Split(strings.TrimRight(string(old), "\n"), "\n") {
		if l == "" && len(lines) == 0 {
			continue
		}
		k, _, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(l), "export "), "=")
		k = strings.TrimSpace(k)
		if v, mine := set[k]; ok && mine {
			lines = append(lines, k+"="+v)
			done[k] = true
			continue
		}
		lines = append(lines, l)
	}
	var keys []string
	for k := range set {
		if !done[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		lines = append(lines, k+"="+set[k])
	}
	if err := writeAtomic(f, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	// the parser the app reads it with must see the same values
	got := config.ParseEnvFile(f)
	for k, v := range set {
		if got[k] != v {
			return fmt.Errorf("%s did not read back from %s", k, f)
		}
	}
	return nil
}

func (w *wizard) fetchModels(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Names []string `json:"names"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	writeJSON(rw, map[string]any{"ok": true, "queued": QueueModels(req.Names)})
}

func (w *wizard) installStarter(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "POST", http.StatusMethodNotAllowed)
		return
	}
	p := w.d.StarterPack()
	if p == "" {
		w.installFromFeed(rw, r)
		return
	}
	w.mu.Lock()
	if w.starting {
		w.mu.Unlock()
		writeJSON(rw, map[string]any{"ok": true, "running": true})
		return
	}
	w.starting, w.starter = true, nil
	w.mu.Unlock()
	go func() {
		say := func(s string) {
			w.mu.Lock()
			w.starter = append(w.starter, s)
			w.mu.Unlock()
		}
		err := w.d.InstallStarter(context.Background(), p, say)
		if err != nil {
			say("failed: " + err.Error())
		} else {
			st := Load()
			st.Starter = "installed " + time.Now().Format(time.RFC3339)
			Save(st)
			say("done")
		}
		w.mu.Lock()
		w.starting = false
		w.mu.Unlock()
	}()
	writeJSON(rw, map[string]any{"ok": true})
}

func (w *wizard) finish(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "POST", http.StatusMethodNotAllowed)
		return
	}
	st := Load()
	if len(st.Areas) == 0 {
		http.Error(rw, "create at least one research area first", http.StatusBadRequest)
		return
	}
	st.Done, st.DoneAt = true, time.Now().Format(time.RFC3339)
	if err := Save(st); err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(rw, map[string]any{"ok": true})
}

func (w *wizard) page(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
	rw.Write([]byte(pageHTML))
}
