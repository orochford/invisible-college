package setup

import (
	"os"
	"runtime"
	"strings"
	"testing"

	"dixie/internal/config"
	"dixie/internal/paths"
)

func TestSaveKeys(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	os.MkdirAll(paths.Config(), 0o700)
	os.WriteFile(paths.EnvFile(), []byte("# mine\nOTHER=1\nHF_TOKEN=old\n"), 0o644)
	if err := SaveKeys(map[string]string{"HF_TOKEN": "hf_new", "ANTHROPIC_API_KEY": "sk-ant-x"}); err != nil {
		t.Fatal(err)
	}
	got := config.ParseEnvFile(paths.EnvFile())
	if got["HF_TOKEN"] != "hf_new" || got["ANTHROPIC_API_KEY"] != "sk-ant-x" || got["OTHER"] != "1" {
		t.Errorf("%v", got)
	}
	b, _ := os.ReadFile(paths.EnvFile())
	if !strings.HasPrefix(string(b), "# mine\n") {
		t.Errorf("comment lost: %q", b)
	}
	if st, _ := os.Stat(paths.EnvFile()); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
}
