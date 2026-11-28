// Package profile mirrors dixie/profile.py: a profile is a directory with profile.toml, looked up in
// ~/.config/dixie/profiles/NAME then <repo>/profiles/NAME, and each profile has its own database.
package profile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"dixie/internal/config"
)

type Profile struct {
	Name         string
	Dir          string
	Title        string
	Database     string // "" = the database in DATABASE_URL
	Workspace    string
	Conversation string
	DefaultModel string
	DefaultAgent string
}

type file struct {
	DefaultAgent string `toml:"default_agent"`
	App          struct {
		Title        string `toml:"title"`
		Conversation string `toml:"conversation"`
	} `toml:"app"`
	Storage struct {
		Database  *string `toml:"database"`
		Workspace string  `toml:"workspace"`
	} `toml:"storage"`
	Models struct {
		Default string `toml:"default"`
	} `toml:"models"`
}

func FindDir(repo, name string) string {
	home, _ := os.UserHomeDir()
	for _, root := range []string{filepath.Join(home, ".config", "dixie", "profiles"), filepath.Join(repo, "profiles")} {
		d := filepath.Join(root, name)
		if st, err := os.Stat(filepath.Join(d, "profile.toml")); err == nil && !st.IsDir() {
			return d
		}
	}
	return ""
}

// Load returns the named profile; "" or "flatline" without a profile dir is the stock profile.
func Load(cfg config.Config, name string) (Profile, error) {
	home, _ := os.UserHomeDir()
	if name == "" || (name == "flatline" && FindDir(cfg.Repo, name) == "") {
		return Profile{Name: "flatline", Title: "DIXIE FLATLINE", Workspace: cfg.WorkspacePath, Conversation: "console"}, nil
	}
	d := FindDir(cfg.Repo, name)
	if d == "" {
		return Profile{}, fmt.Errorf("profile %q not found in ~/.config/dixie/profiles or %s/profiles", name, cfg.Repo)
	}
	var f file
	if _, err := toml.DecodeFile(filepath.Join(d, "profile.toml"), &f); err != nil {
		return Profile{}, fmt.Errorf("profile %s: %w", name, err)
	}
	p := Profile{Name: name, Dir: d, Title: f.App.Title, Conversation: f.App.Conversation,
		DefaultModel: f.Models.Default, DefaultAgent: f.DefaultAgent}
	if p.Title == "" {
		p.Title = strings.ToUpper(name)
	}
	if p.Conversation == "" {
		p.Conversation = "console"
	}
	if f.Storage.Database != nil {
		p.Database = *f.Storage.Database
	} else {
		p.Database = "dixie_" + name
	}
	if f.Storage.Workspace != "" {
		p.Workspace = expand(f.Storage.Workspace, home)
	} else {
		p.Workspace = filepath.Join(cfg.WorkspacePath, name)
	}
	return p, nil
}

// DSN swaps the database name in DATABASE_URL, as Profile.dsn does.
func (p Profile) DSN(cfg config.Config) string {
	if p.Database == "" {
		return cfg.DatabaseURL
	}
	i := strings.LastIndex(cfg.DatabaseURL, "/")
	return cfg.DatabaseURL[:i] + "/" + p.Database
}

// WebTitle matches the Python web UI's title (profile.title.title(): each word capitalised).
func (p Profile) WebTitle() string {
	words := strings.Fields(strings.ToLower(p.Title))
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

func expand(p, home string) string {
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}
