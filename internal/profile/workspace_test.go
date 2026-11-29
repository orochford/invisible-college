package profile

import (
	"path/filepath"
	"testing"
)

func TestAppWorkspace(t *testing.T) {
	base := filepath.Join("data", "workspace")
	for _, c := range []struct{ raw, expanded, want string }{
		{"~/dixie-workspace", "/home/x/dixie-workspace", base},
		{"~/dixie-workspace/cryptozoology", "/home/x/dixie-workspace/cryptozoology", filepath.Join(base, "cryptozoology")},
		{"~/dixie-workspace-other", "/home/x/dixie-workspace-other", "/home/x/dixie-workspace-other"},
		{"/srv/library", "/srv/library", "/srv/library"},
	} {
		if got := appWorkspace(c.raw, c.expanded, base); got != c.want {
			t.Errorf("appWorkspace(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}
