package localmodels

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"dixie/internal/gpu"
	"dixie/internal/paths"
)

// chatGGUF writes a header-only GGUF of a chat model: llama-like, 32 layers, 8 KV heads of 128, Q4_K_M.
func chatGGUF(t *testing.T, path, arch, template string) {
	t.Helper()
	var b []byte
	kvs := [][2]any{{"general.architecture", arch}, {"general.name", "Fake " + arch}, {"general.file_type", uint32(15)},
		{arch + ".block_count", uint32(32)}, {arch + ".context_length", uint32(32768)},
		{arch + ".embedding_length", uint32(4096)}, {arch + ".attention.head_count", uint32(32)},
		{arch + ".attention.head_count_kv", uint32(8)}}
	if template != "" {
		kvs = append(kvs, [2]any{"tokenizer.chat_template", template})
	}
	b = binary.LittleEndian.AppendUint32(b, ggufMagic)
	b = binary.LittleEndian.AppendUint32(b, 3)
	b = binary.LittleEndian.AppendUint64(b, 0)
	b = binary.LittleEndian.AppendUint64(b, uint64(len(kvs)))
	for _, kv := range kvs {
		e, err := encodeKV(kv[0].(string), kv[1])
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, e...)
	}
	b = append(b, make([]byte, 4096)...) // "weights"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func appHome(t *testing.T) string {
	dir := t.TempDir()
	paths.SetRoot(dir)
	t.Cleanup(func() { paths.SetRoot("") })
	t.Setenv("DIXIE_GGUF_DIR", filepath.Join(dir, "cache", "gguf"))
	t.Setenv("DIXIE_RUN_DIR", filepath.Join(dir, "run"))
	return dir
}

func TestGGUFInfoAndAddFile(t *testing.T) {
	dir := appHome(t)
	p := filepath.Join(dir, "elsewhere", "My-Model.Q4_K_M.gguf")
	chatGGUF(t, p, "llama", "{% if tools %}{{ tools }}{% endif %}")
	in, err := ReadGGUFInfo(p)
	if err != nil {
		t.Fatal(err)
	}
	if in.Arch != "llama" || in.Layers != 32 || in.HeadsKV != 8 || in.Quant != "Q4_K_M" || !in.Tools() || in.CtxTrain != 32768 {
		t.Fatalf("%+v", in)
	}
	// 32 layers x 8 heads x (128+128) x 8192 tokens x 2 bytes = 1 GiB
	if kv := in.KVMB(8192); kv != 1024 {
		t.Errorf("kv %d MB", kv)
	}
	m, err := AddChatFile(p, "", "", "file")
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "my-model.q4_k_m" || m.Ref() != "local/my-model.q4_k_m" || m.ToolMode() != "native" || m.Ctx != 16384 || m.Path != p {
		t.Fatalf("%+v", m)
	}
	if lib := Library(); len(lib) != 1 || lib[0].ID != m.ID {
		t.Fatalf("library %+v", lib)
	}
	if _, err := AddChatFile(filepath.Join(dir, "nope.gguf"), "", "", "file"); err == nil {
		t.Error("a missing file was added")
	}
	os.WriteFile(filepath.Join(dir, "text.gguf"), []byte("hello"), 0o644)
	if _, err := AddChatFile(filepath.Join(dir, "text.gguf"), "", "", "file"); err == nil {
		t.Error("a non-GGUF file was added")
	}
	nt := filepath.Join(dir, "plain.gguf")
	chatGGUF(t, nt, "phi3", "{{ messages }}")
	if m2, _ := AddChatFile(nt, "phi", "Phi", "file"); m2.ToolMode() != "json" {
		t.Errorf("no tools in the template: %s", m2.ToolMode())
	}
	if err := RemoveChat(m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Error("removing a file model deleted the user's file")
	}
	if len(Library()) != 1 {
		t.Error("not removed")
	}
}

// The catalog download: from Hugging Face's resolve URL at the pinned revision, checked, resumed after an
// interruption, and added to the library.
func TestFetchChatResumes(t *testing.T) {
	appHome(t)
	payload := []byte(strings.Repeat("weights!", 5000))
	sum := sha256.Sum256(payload)
	e := &ChatEntry{ID: "tiny", Label: "Tiny", Repo: "org/Tiny-GGUF", Revision: "abc123", RepoFile: "Tiny-Q4_K_M.gguf",
		SHA256: hex.EncodeToString(sum[:]), Size: int64(len(payload)), Quant: "Q4_K_M", Ctx: 4096, Tools: true, Licence: "Apache-2.0"}
	var ranges []string
	cut := true
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/org/Tiny-GGUF/resolve/abc123/Tiny-Q4_K_M.gguf" {
			http.NotFound(w, r)
			return
		}
		ranges = append(ranges, r.Header.Get("Range"))
		if cut { // the first try breaks off half way
			cut = false
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.Write(payload[:len(payload)/2])
			if hj, ok := w.(http.Hijacker); ok {
				c, _, _ := hj.Hijack()
				c.Close()
			}
			return
		}
		from := 0
		if rg := r.Header.Get("Range"); rg != "" {
			fmt.Sscanf(rg, "bytes=%d-", &from)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(payload)-1, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
		}
		w.Write(payload[from:])
	}))
	defer ts.Close()
	old := HFBase
	HFBase = ts.URL
	defer func() { HFBase = old }()
	var last int64
	ctx := WithProgress(context.Background(), func(_ string, done, _ int64) { last = done })
	if _, err := FetchChat(ctx, e); err == nil {
		t.Fatal("the broken download succeeded")
	}
	part := filepath.Join(ModelDir(), e.RepoFile+".part")
	if st, err := os.Stat(part); err != nil || st.Size() == 0 {
		t.Fatalf("no partial file kept: %v", err)
	}
	m, err := FetchChat(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 2 || ranges[1] != fmt.Sprintf("bytes=%d-", len(payload)/2) {
		t.Errorf("requests %q: the second should resume", ranges)
	}
	if last != int64(len(payload)) {
		t.Errorf("progress ended at %d", last)
	}
	if b, _ := os.ReadFile(m.Path); string(b) != string(payload) || m.Source != "catalog" || m.Licence != "Apache-2.0" {
		t.Fatalf("%+v", m)
	}
	if err := RemoveChat("tiny"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.Path); !os.IsNotExist(err) {
		t.Error("a downloaded model's file stays after removal")
	}
}

func TestCatalogPinned(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range ChatCatalog {
		if seen[e.ID] || MakeID(e.ID) != e.ID {
			t.Errorf("id %q", e.ID)
		}
		seen[e.ID] = true
		if len(e.SHA256) != 64 || len(e.Revision) != 40 || e.Size < 100<<20 || e.Repo == "" || !strings.HasSuffix(e.RepoFile, ".gguf") {
			t.Errorf("%s is not pinned: %+v", e.ID, e)
		}
		if e.Licence != "Apache-2.0" && e.Licence != "MIT" {
			t.Errorf("%s: licence %s", e.ID, e.Licence)
		}
		if e.ParamsB > 9 {
			t.Errorf("%s: too big for the catalog", e.ID)
		}
	}
}

func TestPlanGPU(t *testing.T) {
	cases := []struct {
		name               string
		device             string
		free, weights, kv  int
		layers, wantLayers int
		wantEmbed          bool
		note               string
	}{
		{"cpu build", "", 6000, 2600, 600, 36, 0, false, "everything on the CPU"},
		{"4B and bge-m3 on 6 GB", "RTX", 5800, 2600, 576, 36, -1, true, "chat model and embeddings on RTX"},
		{"8B on 6 GB: embeddings to the CPU", "RTX", 5800, 4500, 300, 36, -1, false, "embeddings on the CPU"},
		{"9B on 6 GB: part on the GPU", "RTX", 5800, 5400, 1152, 36, 28, false, "28 of 36 layers"},
		{"nothing free", "RTX", 500, 2600, 600, 36, 0, false, "chat model on the CPU"},
	}
	for _, c := range cases {
		p := PlanGPU(c.device, c.free, c.weights, c.kv, c.layers, 1500)
		if p.ChatLayers != c.wantLayers || p.EmbedOnGPU != c.wantEmbed || !strings.Contains(p.Note, c.note) {
			t.Errorf("%s: %+v", c.name, p)
		}
	}
	if d := ParseDevices("ggml_vulkan: Found 1 Vulkan devices:\nAvailable devices:\n  Vulkan0: NVIDIA GeForce RTX 4050 Laptop GPU (6141 MiB, 5280 MiB free)\n"); len(d) != 1 ||
		d[0].ID != "Vulkan0" || d[0].Name != "NVIDIA GeForce RTX 4050 Laptop GPU" || d[0].TotalMB != 6141 || d[0].FreeMB != 5280 {
		t.Errorf("devices %+v", d)
	}
}

// A library model runs in its own llama-server (the fake one): --jinja, its context, -ngl from the plan, and
// answers chat requests; Test makes a one-line call.
func TestChatServerStartsWithPlan(t *testing.T) {
	dir := appHome(t)
	t.Setenv("FAKE_LLAMA_SERVER", "1")
	argsFile := filepath.Join(dir, "args.txt")
	t.Setenv("FAKE_LLAMA_ARGS", argsFile)
	// no GPU build installed: the normal llama-server's own devices (a CUDA build, say), no --device
	t.Setenv("FAKE_DEVICES", "  Vulkan0: Fake GPU (6144 MiB, 6000 MiB free)\n")
	self, _ := os.Executable()
	t.Setenv("DIXIE_LLAMA_SERVER", self)
	t.Setenv("DIXIE_LLAMA_SERVER_GPU", filepath.Join(dir, "no-gpu-build"))
	t.Setenv("DIXIE_GPU", "")
	gpu.Reset()
	resetDevices()
	t.Cleanup(gpu.Reset)
	t.Cleanup(resetDevices)
	old := Default
	Default = &Models{Configure: func(s *Server) { s.Binary = self; s.Threads = 1 }}
	defer func() { Default.Close(); Default = old }()
	p := filepath.Join(dir, "lm", "Qwen.gguf")
	chatGGUF(t, p, "qwen3", "{% if tools %}x{% endif %}")
	m, err := AddChatFile(p, "qwen", "Qwen", "lmstudio")
	if err != nil {
		t.Fatal(err)
	}
	reply, _, err := Test(context.Background(), m.ID, "hello")
	if err != nil || reply != "echo: hello" {
		t.Fatalf("test: %q %v", reply, err)
	}
	b, _ := os.ReadFile(argsFile)
	args := string(b)
	for _, want := range []string{"--jinja", "-c 16384", "-ngl 999", "--alias local/qwen", "-m " + p} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
	if strings.Contains(args, "--device") {
		t.Errorf("the normal build got --device: %q", args)
	}
	d := Decisions()["qwen"]
	if d.GPU != "Fake GPU (Vulkan0)" || d.ChatLayers != -1 || !d.EmbedOnGPU {
		t.Errorf("decision %+v", d)
	}
	if port := Default.Running()["local/qwen"]; port == 0 {
		t.Error("not listed as running")
	}
	base, err := ChatBase(context.Background(), "qwen")
	if err != nil || !strings.HasSuffix(base, "/v1") {
		t.Fatalf("%s %v", base, err)
	}
	if _, err := ChatBase(context.Background(), "nope"); err == nil {
		t.Error("an unknown model started")
	}
	_ = json.Marshal
}

func TestFindInstalled(t *testing.T) {
	home := t.TempDir()
	old := homeDir
	homeDir = func() (string, error) { return home, nil }
	defer func() { homeDir = old }()
	t.Setenv("OLLAMA_MODELS", "")
	t.Setenv("USERPROFILE", "")
	om := filepath.Join(home, ".ollama", "models")
	blob := filepath.Join(om, "blobs", "sha256-aa11")
	chatGGUF(t, blob, "qwen3", "")
	manifest := `{"layers":[{"mediaType":"application/vnd.ollama.image.template","digest":"sha256:bb22"},{"mediaType":"application/vnd.ollama.image.model","digest":"sha256:aa11","size":4200}]}`
	mp := filepath.Join(om, "manifests", "registry.ollama.ai", "library", "qwen3", "4b")
	os.MkdirAll(filepath.Dir(mp), 0o755)
	os.WriteFile(mp, []byte(manifest), 0o644)
	lm := filepath.Join(home, ".lmstudio", "models", "lmstudio-community", "Phi-4-mini-GGUF")
	chatGGUF(t, filepath.Join(lm, "Phi-4-mini-Q4_K_M.gguf"), "phi3", "")
	chatGGUF(t, filepath.Join(lm, "mmproj-model-f16.gguf"), "clip", "")
	got := FindInstalled()
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	if got[0].Source != "lmstudio" || got[0].Name != "lmstudio-community/Phi-4-mini-GGUF/Phi-4-mini-Q4_K_M.gguf" {
		t.Errorf("lm studio: %+v", got[0])
	}
	if got[1].Source != "ollama" || got[1].Name != "qwen3:4b" || got[1].Path != blob || got[1].ID != "ollama-qwen3-4b" {
		t.Errorf("ollama: %+v", got[1])
	}
}
