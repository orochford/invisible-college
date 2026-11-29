package localmodels

// GGUF files other programs on this computer already downloaded: LM Studio's models folder, and Ollama's
// blobs (named by digest; a manifest per model:tag says which blob holds the weights). They are added to the
// library by reference: nothing is copied, and removing them from the library leaves the files alone.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Found is a GGUF file another program installed.
type Found struct {
	Source string `json:"source"` // ollama | lmstudio
	Name   string `json:"name"`   // "qwen3:4b", "lmstudio-community/Qwen3-4B-GGUF/Qwen3-4B-Q4_K_M.gguf"
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	ID     string `json:"id"` // the library id it would get
}

// homeDir is the user's home (tests replace it).
var homeDir = os.UserHomeDir

// OllamaDirs are where Ollama keeps models: $OLLAMA_MODELS, ~/.ollama/models (also %USERPROFILE% on Windows),
// and the Linux service's /usr/share/ollama/.ollama/models.
func OllamaDirs() []string {
	var ds []string
	if d := os.Getenv("OLLAMA_MODELS"); d != "" {
		ds = append(ds, d)
	}
	if h, err := homeDir(); err == nil {
		ds = append(ds, filepath.Join(h, ".ollama", "models"))
	}
	if up := os.Getenv("USERPROFILE"); up != "" {
		ds = append(ds, filepath.Join(up, ".ollama", "models"))
	}
	return append(ds, "/usr/share/ollama/.ollama/models")
}

// LMStudioDirs are LM Studio's models folders: its settings' downloadsFolder, ~/.lmstudio/models and the older
// ~/.cache/lm-studio/models.
func LMStudioDirs() []string {
	var ds []string
	h, err := homeDir()
	if err != nil {
		return nil
	}
	var st struct {
		DownloadsFolder string `json:"downloadsFolder"`
	}
	if b, err := os.ReadFile(filepath.Join(h, ".lmstudio", "settings.json")); err == nil && json.Unmarshal(b, &st) == nil && st.DownloadsFolder != "" {
		ds = append(ds, st.DownloadsFolder)
	}
	return append(ds, filepath.Join(h, ".lmstudio", "models"), filepath.Join(h, ".cache", "lm-studio", "models"))
}

// FindInstalled lists the chat GGUFs of LM Studio and Ollama on this computer.
func FindInstalled() []Found {
	var out []Found
	seen := map[string]bool{}
	add := func(f Found) {
		if seen[f.Path] {
			return
		}
		seen[f.Path] = true
		out = append(out, f)
	}
	for _, d := range OllamaDirs() {
		for _, f := range ollamaModels(d) {
			add(f)
		}
	}
	for _, d := range LMStudioDirs() {
		for _, f := range lmstudioModels(d) {
			add(f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source+out[i].Name < out[j].Source+out[j].Name })
	return out
}

func ollamaModels(dir string) []Found {
	root := filepath.Join(dir, "manifests")
	var out []Found
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || len(b) > 1<<20 {
			return nil
		}
		var m struct {
			Layers []struct {
				MediaType string `json:"mediaType"`
				Digest    string `json:"digest"`
				Size      int64  `json:"size"`
			} `json:"layers"`
		}
		if json.Unmarshal(b, &m) != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		parts := strings.Split(filepath.ToSlash(rel), "/") // registry/namespace/model/tag
		if len(parts) < 3 {
			return nil
		}
		name := parts[len(parts)-2] + ":" + parts[len(parts)-1]
		if ns := parts[len(parts)-3]; ns != "library" {
			name = ns + "/" + name
		}
		for _, l := range m.Layers {
			if l.MediaType != "application/vnd.ollama.image.model" {
				continue
			}
			blob := filepath.Join(dir, "blobs", strings.Replace(l.Digest, ":", "-", 1))
			st, err := os.Stat(blob)
			if err != nil || !isGGUF(blob) {
				continue
			}
			if in, err := ReadGGUFInfo(blob); err == nil && (in.Arch == "bert" || in.Arch == "nomic-bert") {
				continue // an embedding model
			}
			out = append(out, Found{Source: "ollama", Name: name, Path: blob, Size: st.Size(), ID: MakeID("ollama-" + strings.ReplaceAll(name, ":", "-"))})
		}
		return nil
	})
	return out
}

func lmstudioModels(dir string) []Found {
	var out []Found
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if rel, _ := filepath.Rel(dir, p); d.IsDir() && strings.Count(filepath.ToSlash(rel), "/") >= 3 {
			return filepath.SkipDir
		}
		name := strings.ToLower(d.Name())
		if d.IsDir() || !strings.HasSuffix(name, ".gguf") || strings.HasPrefix(name, "mmproj") {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, Found{Source: "lmstudio", Name: filepath.ToSlash(rel), Path: p, Size: st.Size(), ID: MakeID("lms-" + d.Name())})
		return nil
	})
	return out
}
