// Package paths is the one place that says where Dixie (Invisible College) keeps its files: settings and keys,
// the research areas' workspaces and library, caches, helper binaries, the bundled Postgres's data and logs.
//
// There are two layouts.
//
// The app layout (Windows, macOS, and anywhere DIXIE_HOME is set) keeps everything under one folder:
//
//	Windows  %LOCALAPPDATA%\Invisible College   (not roaming: a database does not belong in a roaming profile)
//	macOS    ~/Library/Application Support/Invisible College
//	any      $DIXIE_HOME
//
//	  config/      .env (API keys, mode 600), setup.json, profiles/, mcp.json, mcp_auth/, plugins, integrations
//	  workspace/   the research areas' workspaces; it is also the library root (collections/<slug>/...)
//	  cache/       gguf/, whisper/ggml/, tessdata/, sky/, pages/, run/ (model server locks), families/
//	  bin/         helper binaries the app downloads later (the bundled ones sit next to the executable)
//	  postgres/    the bundled Postgres cluster (initdb's data directory)
//	  logs/        postgres.log, dixie.log
//	  run/         serve.json (port, pid, control token: mode 600)
//
// The XDG layout (Linux, the development box) is the one Dixie has always used, with the XDG variables
// honoured: $XDG_CONFIG_HOME/dixie (~/.config/dixie), $XDG_CACHE_HOME/dixie (~/.cache/dixie),
// $XDG_DATA_HOME/dixie (~/.local/share/dixie: bin/, postgres/, logs/) and the workspace ~/dixie-workspace.
//
// DIXIE_WORKSPACE overrides the workspace in both layouts. Every directory is created on first use by the code
// that writes into it (Ensure), never by this package's getters.
package paths

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// AppName is the user-facing name: installer, app bundle, tray, window titles and the data folder.
const AppName = "Invisible College"

// BundleMarker is the file a packaged install puts beside its resources (profiles/, pgsql/, tessdata/).
const BundleMarker = ".dixie-bundle"

var (
	mu       sync.Mutex
	override string // tests: SetRoot
	goos     = runtime.GOOS
)

// SetRoot forces the app layout under dir ("" undoes it). For tests; DIXIE_HOME does the same from outside.
func SetRoot(dir string) {
	mu.Lock()
	override = dir
	mu.Unlock()
}

// Root is the app layout's folder, or "" for the XDG layout.
func Root() string {
	mu.Lock()
	o := override
	mu.Unlock()
	if o != "" {
		return o
	}
	if h := os.Getenv("DIXIE_HOME"); h != "" {
		return expandHome(h)
	}
	switch goos {
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = os.Getenv("APPDATA")
		}
		if base == "" {
			base = filepath.Join(home(), "AppData", "Local")
		}
		return filepath.Join(base, AppName)
	case "darwin":
		return filepath.Join(home(), "Library", "Application Support", AppName)
	}
	return ""
}

// AppLayout reports whether the single-folder layout is in use.
func AppLayout() bool { return Root() != "" }

func home() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return os.TempDir()
	}
	return h
}

func xdg(env, def string) string {
	if v := os.Getenv(env); v != "" && filepath.IsAbs(v) {
		return filepath.Join(v, "dixie")
	}
	return filepath.Join(home(), def, "dixie")
}

// Config holds .env, setup.json, profiles/, mcp.json, mcp_auth/, plugins/ and integrations/.
func Config() string {
	if r := Root(); r != "" {
		return filepath.Join(r, "config")
	}
	return xdg("XDG_CONFIG_HOME", ".config")
}

// Cache holds re-creatable files: models, page images, sky data, model-server locks.
func Cache() string {
	if r := Root(); r != "" {
		return filepath.Join(r, "cache")
	}
	return xdg("XDG_CACHE_HOME", ".cache")
}

// Data is the data folder: bin/, postgres/, logs/, run/.
func Data() string {
	if r := Root(); r != "" {
		return r
	}
	return filepath.Join(xdgData(), "dixie")
}

func xdgData() string {
	if v := os.Getenv("XDG_DATA_HOME"); v != "" && filepath.IsAbs(v) {
		return v
	}
	return filepath.Join(home(), ".local", "share")
}

// Bin is where helper binaries are installed by the build scripts or downloaded later.
func Bin() string { return filepath.Join(Data(), "bin") }

// PGData is the bundled Postgres's data directory.
func PGData() string { return filepath.Join(Data(), "postgres") }

// Logs holds postgres.log and the app's log.
func Logs() string { return filepath.Join(Data(), "logs") }

// Run holds serve.json (the running server's port, pid and control token).
func Run() string { return filepath.Join(Data(), "run") }

// Workspace is the base workspace: $DIXIE_WORKSPACE, else <root>/workspace, else ~/dixie-workspace. Each
// research area works in <Workspace>/<area> unless its profile names another folder.
func Workspace() string {
	if w := os.Getenv("DIXIE_WORKSPACE"); w != "" {
		return expandHome(w)
	}
	if r := Root(); r != "" {
		return filepath.Join(r, "workspace")
	}
	return filepath.Join(home(), "dixie-workspace")
}

// Library is the library root: stored documents name their files relative to it (meta.library_path), so an
// install can move or be restored elsewhere. It is $DIXIE_LIBRARY, else the base workspace, where
// collections/<slug>/ live (on the dev box the research areas' workspace is ~/dixie-workspace while
// DIXIE_WORKSPACE names another folder: set DIXIE_LIBRARY=~/dixie-workspace there).
func Library() string {
	if l := os.Getenv("DIXIE_LIBRARY"); l != "" {
		return expandHome(l)
	}
	return Workspace()
}

// Profiles is the user's research-area folder (config/profiles).
func Profiles() string { return filepath.Join(Config(), "profiles") }

// EnvFile is the user's settings file with API keys (written with mode 600).
func EnvFile() string { return filepath.Join(Config(), ".env") }

// Sub is a cache subfolder: Sub("gguf"), Sub("whisper", "ggml"), ...
func CacheSub(parts ...string) string { return filepath.Join(append([]string{Cache()}, parts...)...) }

// Ensure creates dir (and parents) with user-only permissions and returns it.
func Ensure(dir string) (string, error) { return dir, os.MkdirAll(dir, 0o700) }

// ExeDir is the folder of the running executable ("" when unknown).
func ExeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Dir(exe)
}

// Resources is the packaged app's read-only folder (profiles/, pgsql/, tessdata/, licenses/): the executable's
// folder or, in a macOS bundle, Contents/Resources, whichever holds BundleMarker; "" when not packaged.
func Resources() string {
	d := ExeDir()
	if d == "" {
		return ""
	}
	for _, c := range []string{d, filepath.Join(d, "..", "Resources")} {
		if _, err := os.Stat(filepath.Join(c, BundleMarker)); err == nil {
			return filepath.Clean(c)
		}
	}
	return ""
}

// Exe adds ".exe" on Windows.
func Exe(name string) string {
	if goos == "windows" && !strings.HasSuffix(name, ".exe") {
		return name + ".exe"
	}
	return name
}

// Helper finds a helper binary (llama-server, whisper-cli, tesseract, ffmpeg): $envVar (a file, or a folder
// holding it), else next to the executable, else in Resources, else in Bin, else on PATH; the bare name when
// it is nowhere (so the error names it).
func Helper(name, envVar string) string {
	exe := Exe(name)
	if envVar != "" {
		if p := os.Getenv(envVar); p != "" {
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				return filepath.Join(p, exe)
			}
			return p
		}
	}
	if p, ok := FindHelper(name); ok {
		return p
	}
	return exe
}

// FindHelper is Helper without the environment variable, reporting whether a file was found.
func FindHelper(name string) (string, bool) {
	exe := Exe(name)
	for _, d := range []string{ExeDir(), Resources(), Bin()} {
		if d == "" {
			continue
		}
		p := filepath.Join(d, exe)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, true
		}
	}
	if p, err := exec.LookPath(exe); err == nil {
		return p, true
	}
	return "", false
}

func expandHome(p string) string {
	if p == "~" {
		return home()
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(home(), p[2:])
	}
	return p
}

// ExpandHome expands a leading "~" (exported for config and profiles).
func ExpandHome(p string) string { return expandHome(p) }
