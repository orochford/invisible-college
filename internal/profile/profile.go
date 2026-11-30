// Package profile mirrors dixie/profile.py: a profile is a directory with profile.toml, looked up in
// ~/.config/dixie/profiles/NAME then <repo>/profiles/NAME, and each profile has its own database.
package profile

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"dixie/internal/config"
	"dixie/internal/paths"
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
	Subtitle     string
	Accent       string   // CSS colour for the profile switcher: [app] accent, else the theme's accent
	Features     Features // the feature modules this research area has (modules.go)
	// OfferInSetup: the setup wizard offers this area to create ([app] offer_in_setup, default true). An area
	// not offered keeps working where it exists already (the wizard lists it as created, the switcher shows it).
	OfferInSetup bool
	// Agents and Aliases are the profile's [[agents]] and [[aliases]] tables, as TOML decodes them (seeded into
	// the area's database, agent.SeedDefaults); no agents = the stock set.
	Agents  []map[string]any
	Aliases []map[string]any
}

type file struct {
	DefaultAgent string    `toml:"default_agent"`
	Features     *[]string `toml:"features"`
	App          struct {
		Title        string `toml:"title"`
		Subtitle     string `toml:"subtitle"`
		Conversation string `toml:"conversation"`
		Theme        string `toml:"theme"`
		Accent       string `toml:"accent"`
		OfferInSetup *bool  `toml:"offer_in_setup"`
	} `toml:"app"`
	Storage struct {
		Database  *string `toml:"database"`
		Workspace string  `toml:"workspace"`
	} `toml:"storage"`
	Models struct {
		Default string `toml:"default"`
	} `toml:"models"`
	Agents  []map[string]any `toml:"agents"`
	Aliases []map[string]any `toml:"aliases"`
}

func FindDir(repo, name string) string {
	for _, root := range []string{paths.Profiles(), filepath.Join(repo, "profiles")} {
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
		// the stock profile has core alone, unless DIXIE_FEATURES lists more (e.g. "sightings,sky")
		var names []string
		if v := os.Getenv("DIXIE_FEATURES"); v != "" {
			names = strings.Split(v, ",")
		}
		f, err := ParseFeatures(names)
		if err != nil {
			return Profile{}, fmt.Errorf("DIXIE_FEATURES: %w", err)
		}
		return Profile{Name: "flatline", Title: "DIXIE FLATLINE", Workspace: cfg.WorkspacePath, Conversation: "console",
			Features: f, OfferInSetup: true}, nil
	}
	d := FindDir(cfg.Repo, name)
	if d == "" {
		return Profile{}, fmt.Errorf("profile %q not found in ~/.config/dixie/profiles or %s/profiles", name, cfg.Repo)
	}
	var f file
	var err error
	if _, err = toml.DecodeFile(filepath.Join(d, "profile.toml"), &f); err != nil {
		return Profile{}, fmt.Errorf("profile %s: %w", name, err)
	}
	p := Profile{Name: name, Dir: d, Title: f.App.Title, Conversation: f.App.Conversation,
		DefaultModel: f.Models.Default, DefaultAgent: f.DefaultAgent, Subtitle: f.App.Subtitle,
		Accent: f.App.Accent, Agents: f.Agents, Aliases: f.Aliases, OfferInSetup: f.App.OfferInSetup == nil || *f.App.OfferInSetup}
	var names []string
	if f.Features != nil {
		names = *f.Features
	}
	if p.Features, err = ParseFeatures(names); err != nil {
		return Profile{}, fmt.Errorf("profile %s: %w", name, err)
	}
	if !cssColour.MatchString(p.Accent) {
		p.Accent = themeAccents[f.App.Theme]
	}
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
		if paths.AppLayout() {
			p.Workspace = appWorkspace(f.Storage.Workspace, p.Workspace, cfg.WorkspacePath)
		}
	} else {
		p.Workspace = filepath.Join(cfg.WorkspacePath, name)
	}
	return p, nil
}

// devWorkspace is the dev box's workspace, which the bundled profiles name.
const devWorkspace = "~/dixie-workspace"

// appWorkspace: in the packaged app the bundled profiles' "~/dixie-workspace[/sub]" is the app's own workspace
// (<data folder>/workspace[/sub]), not a folder in the person's home; any other folder is kept as given.
func appWorkspace(raw, expanded, base string) string {
	raw = filepath.ToSlash(raw)
	if raw == devWorkspace {
		return base
	}
	if rest, ok := strings.CutPrefix(raw, devWorkspace+"/"); ok {
		return filepath.Join(base, filepath.FromSlash(rest))
	}
	return expanded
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

// Names lists every profile an install has: the stock "flatline" (unless a profile directory of that name
// replaces it), then the directories in ~/.config/dixie/profiles and <repo>/profiles (a user profile hides a
// shipped one of the same name), sorted by name.
func Names(cfg config.Config) []string {
	seen := map[string]bool{"flatline": true}
	out := []string{}
	for _, root := range []string{paths.Profiles(), filepath.Join(cfg.Repo, "profiles")} {
		ents, _ := os.ReadDir(root)
		for _, e := range ents {
			if st, err := os.Stat(filepath.Join(root, e.Name(), "profile.toml")); err == nil && !st.IsDir() && !seen[e.Name()] {
				seen[e.Name()] = true
				out = append(out, e.Name())
			}
		}
	}
	sort.Strings(out)
	return append([]string{"flatline"}, out...)
}

var cssColour = regexp.MustCompile(`^#[0-9a-fA-F]{3,8}$`)

// themeAccents: the accent colour of the Textual themes the profiles name (the terminal app's [app] theme).
var themeAccents = map[string]string{
	"tokyo-night": "#ff9e64", "gruvbox": "#fabd2f", "nord": "#b48ead", "dracula": "#ff79c6",
	"catppuccin-mocha": "#fab387", "rose-pine": "#ebbcba", "monokai": "#a6e22e", "solarized-light": "#cb4b16",
	"textual-dark": "#ffa62b", "flexoki": "#da702c",
}
