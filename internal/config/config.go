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
		EmbeddingModel: env("DIXIE_EMBEDDING_MODEL", "huggingface/BAAI/bge-m3"),
		EmbeddingDim:   1024,
		WorkspacePath:  paths.Workspace(),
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
