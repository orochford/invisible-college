// Package localmodels runs the local embedding and reranking models without Python: llama.cpp's llama-server
// (scripts/build_llama.sh) serving GGUF files, one process per model, started on demand on a free port of
// 127.0.0.1 and stopped after a while idle. Models implements rag.Models over it and is what the Go server
// uses for "fastembed/..." embedding models and the local rerankers (DIXIE_MODELS_BACKEND=local, the default);
// DIXIE_MODELS_BACKEND=worker keeps the Python worker's /embed and /rerank for one release.
package localmodels

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Model is one GGUF file and how llama-server must run it to give the same numbers as the worker did.
type Model struct {
	Name string // the worker's model name: "BAAI/bge-m3", "Xenova/ms-marco-MiniLM-L-12-v2"
	Kind string // "embed" or "rerank"
	File string // file name in ModelDir

	// Where it comes from: a GGUF on Hugging Face, pinned by the sha256 of its LFS object.
	Repo, RepoFile, SHA256 string
	Size                   int64

	// Patch, when set, is applied to the downloaded file to give File (PatchedSHA256 pins the result).
	Patch         *Patch
	PatchedSHA256 string

	Args []string // llama-server flags beyond --embedding/--reranking
	Ctx  int      // context per sequence (tokens); inputs longer than this are cut (as fastembed truncates)
	Dim  int      // embedding size (embed models)
}

// Catalog is the models the local backend can run, by worker name.
var Catalog = map[string]*Model{
	// bge-m3 dense: CLS pooling, L2-normalised, as fastembed's custom model (dixie/local_embed.py) and the HF
	// API. F16 conversion by gpustack (the same file as lm-kit/bge-m3-gguf). Against the stored vectors: cosine
	// mean 0.999985, min 0.99979 (agreement_test.go), so a library embedded by the worker stays valid. Q8_0 was not
	// tried: half the size, but quantisation noise would eat into that margin.
	"BAAI/bge-m3": {
		Name: "BAAI/bge-m3", Kind: "embed", File: "bge-m3-F16.gguf",
		Repo: "gpustack/bge-m3-GGUF", RepoFile: "bge-m3-FP16.gguf",
		SHA256: "daec91ffb5dd0c27411bd71f29932917c49cf529a641d0168496c3a501e3062c", Size: 1157671200,
		Args: []string{"--pooling", "cls"}, Ctx: 8192, Dim: 1024,
	},
	// ms-marco MiniLM-L-12 cross-encoder (the worker's default reranker: Xenova's ONNX export of the same
	// weights). mradermacher's F16 conversion of cross-encoder/ms-marco-MiniLM-L12-v2, plus what llama.cpp's
	// converter leaves out: the BERT pooler (tanh dense before the classifier) as cls.weight/cls.bias, and the
	// special tokens that make llama-server frame a pair as [CLS] query [SEP] passage [SEP]. The segment ids
	// (0 for the query, 1 for the passage) need llama.cpp built with scripts/llama-bert-pair-types.patch.
	DefaultRerankModel: {
		Name: DefaultRerankModel, Kind: "rerank", File: "ms-marco-MiniLM-L12-v2-dixie.gguf",
		Repo: "mradermacher/ms-marco-MiniLM-L12-v2-GGUF", RepoFile: "ms-marco-MiniLM-L12-v2.f16.gguf",
		SHA256: "8b79babd262efe3e88d0f72140e783e69efdadb29404fa7e44567e1e05975b5a", Size: 67581504,
		Patch: &Patch{
			Repo: "cross-encoder/ms-marco-MiniLM-L12-v2", Revision: "7b0235231ca2674cb8ca8f022859a6eba2b1c968",
			File: "model.safetensors",
			Tensors: []PatchTensor{{From: "bert.pooler.dense.weight", To: "cls.weight"},
				{From: "bert.pooler.dense.bias", To: "cls.bias"}},
			KV: map[string]any{"tokenizer.ggml.bos_token_id": uint32(101), "tokenizer.ggml.eos_token_id": uint32(102),
				"tokenizer.ggml.add_bos_token": true, "tokenizer.ggml.add_eos_token": true,
				"tokenizer.ggml.add_sep_token": false},
		},
		PatchedSHA256: "76c13b7b4a98a0f97244421f4cc78621b71a6d9c8c93916038185af57c0e4c76",
		Ctx:           512,
	},
}

// Lookup finds a model by worker name; "fastembed/" and "local/" prefixes are ignored.
func Lookup(name string) *Model {
	name = strings.TrimPrefix(strings.TrimPrefix(name, "fastembed/"), "local/")
	return Catalog[name]
}

// ModelDir is where the GGUF files live: $DIXIE_GGUF_DIR, else ~/.cache/dixie/gguf.
func ModelDir() string {
	if d := os.Getenv("DIXIE_GGUF_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "dixie", "gguf")
}

// Path is the model's file in ModelDir.
func (m *Model) Path() string { return filepath.Join(ModelDir(), m.File) }

// Binary is the llama-server to run: $DIXIE_LLAMA_SERVER (a file, or a directory holding llama-server), else
// llama-server next to the dixie executable (the packaged app), else ~/.local/share/dixie/bin/llama-server,
// else llama-server on PATH.
func Binary() string {
	exe := "llama-server"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if p := os.Getenv("DIXIE_LLAMA_SERVER"); p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return filepath.Join(p, exe)
		}
		return p
	}
	var dirs []string
	if self, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(self))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "dixie", "bin"))
	}
	for _, d := range dirs {
		p := filepath.Join(d, exe)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return exe
}

func sortedNames() []string {
	names := make([]string, 0, len(Catalog))
	for n := range Catalog {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// DefaultRerankModel is the worker's default reranker (rag.DefaultRerankModel).
const DefaultRerankModel = "Xenova/ms-marco-MiniLM-L-12-v2"

// All is the catalog, sorted by name.
func All() []*Model {
	var out []*Model
	for _, n := range sortedNames() {
		out = append(out, Catalog[n])
	}
	return out
}
