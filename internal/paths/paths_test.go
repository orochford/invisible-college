package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAppLayout(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DIXIE_WORKSPACE", "")
	SetRoot(root)
	defer SetRoot("")
	for got, want := range map[string]string{Config(): "config", Cache(): "cache", Workspace(): "workspace",
		PGData(): "postgres", Logs(): "logs", Run(): "run", Bin(): "bin", EnvFile(): filepath.Join("config", ".env"),
		Profiles(): filepath.Join("config", "profiles"), CacheSub("gguf"): filepath.Join("cache", "gguf")} {
		if got != filepath.Join(root, want) {
			t.Errorf("%s, want <root>/%s", got, want)
		}
	}
	if !AppLayout() || Library() != Workspace() {
		t.Error("layout")
	}
}

func TestXDGLayout(t *testing.T) {
	if goos != "linux" {
		t.Skip("XDG layout is Linux's")
	}
	t.Setenv("DIXIE_HOME", "")
	t.Setenv("DIXIE_WORKSPACE", "")
	t.Setenv("XDG_CONFIG_HOME", "/x/cfg")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	h, _ := os.UserHomeDir()
	if Config() != "/x/cfg/dixie" || Cache() != filepath.Join(h, ".cache", "dixie") ||
		Bin() != filepath.Join(h, ".local", "share", "dixie", "bin") || Workspace() != filepath.Join(h, "dixie-workspace") {
		t.Errorf("config %s cache %s bin %s workspace %s", Config(), Cache(), Bin(), Workspace())
	}
	if AppLayout() {
		t.Error("app layout on Linux without DIXIE_HOME")
	}
}

func TestWindowsAndMacRoots(t *testing.T) {
	t.Setenv("DIXIE_HOME", "")
	defer func() { goos = "linux" }()
	goos = "windows"
	t.Setenv("LOCALAPPDATA", `C:\Users\o\AppData\Local`)
	if r := Root(); r != filepath.Join(`C:\Users\o\AppData\Local`, AppName) {
		t.Errorf("windows root %s", r)
	}
	goos = "darwin"
	h, _ := os.UserHomeDir()
	if r := Root(); r != filepath.Join(h, "Library", "Application Support", AppName) {
		t.Errorf("mac root %s", r)
	}
}

func TestLibraryPaths(t *testing.T) {
	root := t.TempDir()
	SetRoot(root)
	defer SetRoot("")
	t.Setenv("DIXIE_WORKSPACE", "")
	f := filepath.Join(Library(), "collections", "gov", "memo.pdf")
	os.MkdirAll(filepath.Dir(f), 0o755)
	os.WriteFile(f, []byte("x"), 0o644)
	if rel := LibraryRel(f); rel != "collections/gov/memo.pdf" {
		t.Errorf("rel %q", rel)
	}
	if LibraryRel("/elsewhere/memo.pdf") != "" || LibraryRel("relative.pdf") != "" {
		t.Error("outside paths made relative")
	}
	for _, bad := range []string{"../x", "/etc/passwd", "a/../../x", `a\b`} {
		if LibraryAbs(bad) != "" {
			t.Errorf("unsafe %q accepted", bad)
		}
	}
	// a moved install: original_path is gone, library_path finds the file
	if got := ResolveDocFile("collections/gov/memo.pdf", "/old/home/dixie-workspace/collections/gov/memo.pdf"); got != f {
		t.Errorf("resolved %q", got)
	}
	if got := ResolveDocFile("", f); got != f {
		t.Errorf("fallback %q", got)
	}
	if ResolveDocFile("collections/missing.pdf", "/nope") != "" {
		t.Error("missing file resolved")
	}
}
