package localmodels

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dixie/internal/gpu"
)

// The test binary doubles as a fake llama-server (FAKE_LLAMA_SERVER=1): /health, /metrics, /v1/embeddings
// (a vector from the text's length, unnormalised, so normalisation is checked) and /v1/rerank (score =
// passage length - 10, a logit). FAKE_LLAMA_CRASH_AFTER=N exits after N requests.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_LLAMA_SERVER") == "1" {
		for _, a := range os.Args {
			switch {
			case a == "--list-devices": // as llama.cpp prints it; FAKE_DEVICES holds the device lines
				fmt.Print("Available devices:\n" + os.Getenv("FAKE_DEVICES"))
				os.Exit(0)
			case a == "--device" && os.Getenv("FAKE_GPU_FAIL") == "1": // the GPU build cannot start
				fmt.Fprintln(os.Stderr, "ggml_vulkan: vk::Device::createBuffer: ErrorOutOfDeviceMemory")
				os.Exit(1)
			}
		}
		fakeServer()
		return
	}
	os.Exit(m.Run())
}

func fakeServer() {
	port := ""
	for i, a := range os.Args {
		switch a {
		case "--port":
			port = os.Args[i+1]
		case "--version":
			fmt.Fprintln(os.Stderr, "version: 9999 (fake)\nbuilt with go")
			return
		}
	}
	if f := os.Getenv("FAKE_LLAMA_ARGS"); f != "" { // the command line, for the tests to check
		os.WriteFile(f, []byte(strings.Join(os.Args[1:], " ")), 0o644)
	}
	crashAfter, _ := strconv.Atoi(os.Getenv("FAKE_LLAMA_CRASH_AFTER"))
	var n, tokens atomic.Int64
	count := func() {
		if v := n.Add(1); crashAfter > 0 && v >= int64(crashAfter) {
			go func() { time.Sleep(50 * time.Millisecond); os.Exit(3) }()
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"ok"}`)) })
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "# HELP x\nllamacpp:prompt_tokens_total %d\n", tokens.Load())
	})
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		count()
		var req struct {
			Input []string `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		var data []item
		for i, t := range req.Input {
			tokens.Add(int64(len(t)))
			v := make([]float32, 4)
			v[0], v[1] = float32(len(t)), 3
			data = append(data, item{i, v})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	mux.HandleFunc("/v1/rerank", func(w http.ResponseWriter, r *http.Request) {
		count()
		var req struct {
			Documents []string `json:"documents"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		type res struct {
			Index int     `json:"index"`
			Score float64 `json:"relevance_score"`
		}
		var out []res
		for i := len(req.Documents) - 1; i >= 0; i-- { // not in input order, as llama-server sorts by score
			out = append(out, res{i, float64(len(req.Documents[i]) - 10)})
		}
		json.NewEncoder(w).Encode(map[string]any{"results": out})
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		count()
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		last := ""
		if len(req.Messages) > 0 {
			last = req.Messages[len(req.Messages)-1].Content
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{
			"role": "assistant", "content": "echo: " + last}, "finish_reason": "stop"}},
			"usage": map[string]int{"prompt_tokens": 3, "completion_tokens": 2}})
	})
	mux.HandleFunc("/tokenize", func(w http.ResponseWriter, r *http.Request) { // one token per rune
		var req struct {
			Content string `json:"content"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		toks := []int{}
		for _, c := range req.Content {
			toks = append(toks, int(c))
		}
		json.NewEncoder(w).Encode(map[string]any{"tokens": toks})
	})
	mux.HandleFunc("/detokenize", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tokens []int `json:"tokens"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		var b strings.Builder
		for _, t := range req.Tokens {
			b.WriteRune(rune(t))
		}
		json.NewEncoder(w).Encode(map[string]any{"content": b.String()})
	})
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		os.Exit(2)
	}
	http.Serve(l, mux)
}

func fakeModel(t *testing.T, kind string) *Model {
	if os.Getenv("FAKE_LLAMA_SERVER") != "1" {
		dir := t.TempDir()
		t.Setenv("DIXIE_GGUF_DIR", dir)
		t.Setenv("DIXIE_RUN_DIR", filepath.Join(dir, "run"))
		t.Setenv("FAKE_LLAMA_SERVER", "1")
	}
	m := &Model{Name: "test/" + kind, Kind: kind, File: "fake-" + kind + ".gguf", Ctx: 512, Dim: 4}
	os.WriteFile(m.Path(), []byte("gguf"), 0o644)
	return m
}

func fakeModels(t *testing.T, models ...*Model) *Models {
	self, _ := os.Executable()
	for _, m := range models {
		Catalog[m.Name] = m
		t.Cleanup(func() { delete(Catalog, m.Name) })
	}
	t.Setenv("DIXIE_GPU", "off") // the GPU tests (gpu_test.go) turn it back on
	gpu.Reset()
	t.Cleanup(gpu.Reset)
	ms := &Models{Configure: func(s *Server) { s.Binary = self; s.Threads = 1 }}
	t.Cleanup(ms.Close)
	return ms
}

func TestEmbedAndRerankThroughServer(t *testing.T) {
	em, rm := fakeModel(t, "embed"), fakeModel(t, "rerank")
	ms := fakeModels(t, em, rm)
	ctx := context.Background()
	vecs, err := ms.Embed(ctx, "fastembed/test/embed", []string{"abcd", ""})
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 2 || math.Abs(float64(vecs[0][0])-0.8) > 1e-6 || math.Abs(float64(vecs[0][1])-0.6) > 1e-6 {
		t.Fatalf("vectors %v (want normalised [0.8 0.6 0 0])", vecs)
	}
	if math.Abs(float64(vecs[1][0])-1/math.Sqrt(10)) > 1e-6 { // "" sent as " "
		t.Fatalf("empty text: %v", vecs[1])
	}
	scores, err := ms.Rerank(ctx, "test/rerank", "q", []string{"a  b\n\nc", strings.Repeat("x", 3000)})
	if err != nil {
		t.Fatal(err)
	}
	// "a b c" (5) -> sigmoid(-5); 3000 x cut to 1600 runes, then to 512-3-1 tokens -> sigmoid(498) = 1
	if math.Abs(scores[0]-1/(1+math.Exp(5))) > 1e-9 || scores[1] != 1/(1+math.Exp(-30)) {
		t.Fatalf("scores %v", scores)
	}
	// texts longer than the context are cut to it (fastembed truncates)
	em.Ctx = 10
	vecs, err = ms.Embed(ctx, "test/embed", []string{strings.Repeat("y", 50)})
	if err != nil || math.Abs(float64(vecs[0][0])-8/math.Sqrt(73)) > 1e-6 {
		t.Fatalf("truncated: %v %v", vecs, err)
	}
	if _, err := ms.Embed(ctx, "fastembed/BAAI/unknown", []string{"x"}); err == nil ||
		!strings.Contains(err.Error(), "DIXIE_MODELS_BACKEND=worker") {
		t.Fatalf("unknown model: %v", err)
	}
}

func TestServerSharedTakenOverAndIdle(t *testing.T) {
	em := fakeModel(t, "embed")
	a := fakeModels(t, em)
	ctx := context.Background()
	sa := a.Server(em)
	url, err := sa.URL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := sa.readState()
	if !ok || st.OwnerPID != os.Getpid() || "http://127.0.0.1:"+strconv.Itoa(st.Port) != url {
		t.Fatalf("state %+v for %s", st, url)
	}
	// a second process (here: a second Models) finds the running server instead of starting one
	b := fakeModels(t, em)
	sb := b.Server(em)
	if u, err := sb.URL(ctx); err != nil || u != url || sb.owned {
		t.Fatalf("second user got %s owned=%v err=%v; want the shared %s", u, sb.owned, err, url)
	}
	// its owner goes away without stopping it: the state file names a dead owner; the next user adopts it
	st.OwnerPID = deadPID(t)
	sa.writeState(st)
	os.WriteFile(sa.lockPath(), []byte(strconv.Itoa(st.OwnerPID)+"\n"), 0o644)
	sa.mu.Lock()
	sa.owned, sa.base, sa.cmd = false, "", nil // forget it here, as a dead process would
	sa.mu.Unlock()
	t.Cleanup(func() {
		if p, err := os.FindProcess(st.ServerPID); err == nil {
			p.Kill()
		}
	})
	if u, err := sb.URL(ctx); err != nil || u != url || !sb.owned || sb.adopted != st.ServerPID {
		t.Fatalf("takeover: %s owned=%v adopted=%d err=%v", u, sb.owned, sb.adopted, err)
	}
	// idle: the adopter stops it
	sb.mu.Lock()
	sb.Idle = 2 * time.Second
	sb.used = time.Now().Add(-time.Hour)
	sb.reaper = false
	sb.startReaper()
	sb.mu.Unlock()
	deadline := time.Now().Add(10 * time.Second)
	for pidAlive(st.ServerPID) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		reapZombie(st.ServerPID)
	}
	if pidAlive(st.ServerPID) {
		t.Fatal("idle server not stopped")
	}
	// the reaper removes the lock just after the process exits: give it a moment
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sb.lockPath()); os.IsNotExist(err) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(sb.lockPath()); !os.IsNotExist(err) {
		t.Fatalf("lock left behind: %v", err)
	}
}

func TestServerRestartsAfterCrash(t *testing.T) {
	em := fakeModel(t, "embed")
	t.Setenv("FAKE_LLAMA_CRASH_AFTER", "1")
	ms := fakeModels(t, em)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := ms.Embed(ctx, "test/embed", []string{"abc"}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		time.Sleep(300 * time.Millisecond) // the fake exits after answering
	}
	s := ms.Server(em)
	s.mu.Lock()
	crashes := len(s.crashes)
	s.mu.Unlock()
	if crashes < 1 {
		t.Fatalf("crashes %d", crashes)
	}
}

func TestMissingBinaryAndModel(t *testing.T) {
	em := fakeModel(t, "embed")
	ms := fakeModels(t, em)
	ms.Configure = func(s *Server) { s.Binary = filepath.Join(t.TempDir(), "no-llama-server") }
	if _, err := ms.Embed(context.Background(), "test/embed", []string{"x"}); err == nil ||
		!strings.Contains(err.Error(), "scripts/build_llama.sh") {
		t.Fatalf("missing binary: %v", err)
	}
	ms2 := fakeModels(t, em)
	os.Remove(em.Path())
	if _, err := ms2.Embed(context.Background(), "test/embed", []string{"x"}); err == nil ||
		!strings.Contains(err.Error(), "dixie models fetch") {
		t.Fatalf("missing model: %v", err)
	}
}

func TestArgs(t *testing.T) {
	s := &Server{Model: Catalog["BAAI/bge-m3"], Threads: 3}
	got := strings.Join(s.Args(4242), " ")
	for _, want := range []string{"--port 4242", "--host 127.0.0.1", "-t 3", "--embedding", "--pooling cls",
		"-c 8192", "-ub 8192"} {
		if !strings.Contains(got, want) {
			t.Errorf("args %q lack %q", got, want)
		}
	}
	s = &Server{Model: Catalog[DefaultRerankModel], Threads: 1}
	if got := strings.Join(s.Args(1), " "); !strings.Contains(got, "--reranking") || !strings.Contains(got, "-c 512") {
		t.Errorf("rerank args %q", got)
	}
}

func TestCleanPassage(t *testing.T) {
	if got := cleanPassage(" a\n\n b\t c "); got != "a b c" {
		t.Fatalf("%q", got)
	}
	if got := cleanPassage(strings.Repeat("é", 2000)); len([]rune(got)) != 1600 {
		t.Fatalf("len %d", len([]rune(got)))
	}
}

// ── GGUF patch ──────────────────────────────────────────────────────────────────────────────────────────────

func ggufStr(b []byte, s string) []byte {
	b = binary.LittleEndian.AppendUint64(b, uint64(len(s)))
	return append(b, s...)
}

// tinyGGUF writes a GGUF with two KVs and one F32 tensor [2, 3] of 0..5.
func tinyGGUF(t *testing.T, path string) {
	var b []byte
	b = binary.LittleEndian.AppendUint32(b, ggufMagic)
	b = binary.LittleEndian.AppendUint32(b, 3)
	b = binary.LittleEndian.AppendUint64(b, 1)
	b = binary.LittleEndian.AppendUint64(b, 3)
	b = ggufStr(b, "general.architecture")
	b = binary.LittleEndian.AppendUint32(b, ggufTypeString)
	b = ggufStr(b, "bert")
	b = ggufStr(b, "tokenizer.ggml.add_eos_token")
	b = binary.LittleEndian.AppendUint32(b, ggufTypeBool)
	b = append(b, 0)
	b = ggufStr(b, "tokenizer.ggml.tokens")
	b = binary.LittleEndian.AppendUint32(b, ggufTypeArray)
	b = binary.LittleEndian.AppendUint32(b, ggufTypeString)
	b = binary.LittleEndian.AppendUint64(b, 2)
	b = ggufStr(ggufStr(b, "[CLS]"), "hello")
	b = putTensorInfo(b, ggufTensor{name: "w", dims: []uint64{3, 2}, typ: ggmlTypeF32, offset: 0})
	for len(b)%32 != 0 {
		b = append(b, 0)
	}
	for i := 0; i < 6; i++ {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(float32(i)))
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readTensor(t *testing.T, path string, g *ggufFile, name string) []float32 {
	raw, _ := os.ReadFile(path)
	for _, tn := range g.tensors {
		if tn.name == name {
			n := uint64(1)
			for _, d := range tn.dims {
				n *= d
			}
			off := uint64(g.dataOff) + tn.offset
			out := make([]float32, n)
			for i := range out {
				out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[off+4*uint64(i):]))
			}
			return out
		}
	}
	t.Fatalf("no tensor %s", name)
	return nil
}

func TestPatchGGUF(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a.gguf"), filepath.Join(dir, "b.gguf")
	tinyGGUF(t, src)
	g, err := readGGUF(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.kvs) != 3 || len(g.tensors) != 1 || g.dataOff%32 != 0 {
		t.Fatalf("parsed %+v", g)
	}
	extra := []patchedTensor{{name: "cls.weight", dims: []uint64{2, 2}, data: []float32{9, 8, 7, 6}},
		{name: "cls.bias", dims: []uint64{3}, data: []float32{1, 2, 3}}}
	kv := map[string]any{"tokenizer.ggml.add_eos_token": true, "tokenizer.ggml.eos_token_id": uint32(102)}
	if err := writePatched(src, dst, g, kv, extra); err != nil {
		t.Fatal(err)
	}
	h, err := readGGUF(dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.tensors) != 3 || len(h.kvs) != 4 {
		t.Fatalf("patched: %d tensors, %d kvs", len(h.tensors), len(h.kvs))
	}
	if got := readTensor(t, dst, h, "w"); fmt.Sprint(got) != "[0 1 2 3 4 5]" {
		t.Fatalf("w = %v", got)
	}
	if got := readTensor(t, dst, h, "cls.bias"); fmt.Sprint(got) != "[1 2 3]" {
		t.Fatalf("cls.bias = %v", got)
	}
	if got := readTensor(t, dst, h, "cls.weight"); fmt.Sprint(got) != "[9 8 7 6]" {
		t.Fatalf("cls.weight = %v", got)
	}
	for _, tn := range h.tensors {
		if tn.offset%32 != 0 {
			t.Fatalf("%s at %d: not aligned", tn.name, tn.offset)
		}
	}
	var eos []byte
	for _, k := range h.kvs {
		if k.key == "tokenizer.ggml.add_eos_token" {
			eos = k.raw
		}
	}
	if eos == nil || eos[len(eos)-1] != 1 {
		t.Fatalf("add_eos_token not set: %v", eos)
	}
}

func TestSafetensorsRange(t *testing.T) {
	hdr := `{"__metadata__":{"format":"pt"},"a":{"dtype":"F32","shape":[2],"data_offsets":[0,8]},` +
		`"p":{"dtype":"F32","shape":[2,3],"data_offsets":[8,32]}}`
	var file []byte
	file = binary.LittleEndian.AppendUint64(file, uint64(len(hdr)))
	file = append(file, hdr...)
	for i := 0; i < 8; i++ {
		file = binary.LittleEndian.AppendUint32(file, math.Float32bits(float32(i)))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "m.safetensors", time.Time{}, strings.NewReader(string(file)))
	}))
	defer srv.Close()
	got, err := safetensorsTensors(context.Background(), srv.Client(), srv.URL, []PatchTensor{{From: "p", To: "cls.weight"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].name != "cls.weight" || fmt.Sprint(got[0].dims) != "[3 2]" ||
		fmt.Sprint(got[0].data) != "[2 3 4 5 6 7]" {
		t.Fatalf("%+v", got)
	}
}
