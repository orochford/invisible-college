// Package config loads settings the way the Python app does (dixie/config.py): environment files
// <config>/.env (paths.EnvFile: ~/.config/dixie/.env on Linux), then <repo>/.env, then ./.env (later files win;
// not ./.env in the app layout), then <config>/secrets.env for
// keys not already set.
package config

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"dixie/internal/paths"
)

type Config struct {
	Repo           string // the checkout: profiles/, migrations/, the Python package
	DatabaseURL    string
	EmbeddingModel string
	EmbeddingDim   int
	WorkspacePath  string
	// EmbeddingDefaulted: DIXIE_EMBEDDING_MODEL was not set by the user (environment or settings file), so
	// EmbeddingModel is EmbeddingDefault() (cmd/dixie may still keep an install on the model its library uses).
	EmbeddingDefaulted bool
}

// The embedding models: bge-m3 through the Hugging Face API, or the same model run here by llama-server
// (internal/localmodels; the vectors agree to a cosine of 0.9998, so a library made with one searches with the
// other).
const (
	HostedEmbeddingModel = "huggingface/BAAI/bge-m3"
	LocalEmbeddingModel  = "fastembed/BAAI/bge-m3"
)

// EmbeddingDefault is the embedding model when DIXIE_EMBEDDING_MODEL is unset: the local one in the packaged
// app (it must work without an account), the hosted one elsewhere (as the Python app; the development box
// sets its own in .env).
func EmbeddingDefault() string {
	if paths.AppLayout() {
		return LocalEmbeddingModel
	}
	return HostedEmbeddingModel
}

// FindRepo returns DIXIE_REPO, or the first directory holding profiles/ and pyproject.toml going up from the
// executable and then the working directory, or ~/dixie.
func FindRepo() string {
	if r := os.Getenv("DIXIE_REPO"); r != "" {
		return r
	}
	if r := paths.Resources(); r != "" { // the packaged app: its profiles/ beside the executable
		return r
	}
	var starts []string
	if exe, err := os.Executable(); err == nil {
		starts = append(starts, filepath.Dir(exe))
	}
	if wd, err := os.Getwd(); err == nil {
		starts = append(starts, wd)
	}
	for _, s := range starts {
		for d := s; ; d = filepath.Dir(d) {
			if isRepo(d) {
				return d
			}
			if filepath.Dir(d) == d {
				break
			}
		}
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "dixie")
}

func isRepo(d string) bool {
	st, err := os.Stat(filepath.Join(d, "profiles"))
	_, err2 := os.Stat(filepath.Join(d, "pyproject.toml"))
	return err == nil && st.IsDir() && err2 == nil
}

// ParseEnvFile reads KEY=VALUE lines (optionally `export KEY=...`, quoted values, # comments).
func ParseEnvFile(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// Load exports the env files into the process environment (as the Python app does) and returns the settings.
func Load() Config {
	repo := FindRepo()
	files := []string{paths.EnvFile(), filepath.Join(repo, ".env")}
	if wd, err := os.Getwd(); err == nil && !paths.AppLayout() {
		files = append(files, filepath.Join(wd, ".env"))
	}
	seen := map[string]bool{}
	for _, f := range files {
		abs, _ := filepath.Abs(f)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		for k, v := range ParseEnvFile(abs) {
			os.Setenv(k, v) // later files win
		}
	}
	for k, v := range ParseEnvFile(filepath.Join(paths.Config(), "secrets.env")) {
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	c := Config{
		Repo:           repo,
		DatabaseURL:    env("DATABASE_URL", "postgresql://dixie:dixie@127.0.0.1:5433/dixie"),
		EmbeddingModel: os.Getenv("DIXIE_EMBEDDING_MODEL"),
		EmbeddingDim:   1024,
		WorkspacePath:  paths.Workspace(),
	}
	if c.EmbeddingModel == "" || os.Getenv("DIXIE_EMBEDDING_DEFAULTED") == "1" {
		// one default for every reader of DIXIE_EMBEDDING_MODEL in this process and its children (the marker
		// tells a child that the value is the default, not the user's choice)
		if c.EmbeddingModel == "" {
			c.EmbeddingModel = EmbeddingDefault()
		}
		c.EmbeddingDefaulted = true
		os.Setenv("DIXIE_EMBEDDING_MODEL", c.EmbeddingModel)
		os.Setenv("DIXIE_EMBEDDING_DEFAULTED", "1")
	}
	if n, err := strconv.Atoi(os.Getenv("DIXIE_EMBEDDING_DIM")); err == nil && n > 0 {
		c.EmbeddingDim = n
	}
	return c
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func expandHome(p, home string) string {
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}
