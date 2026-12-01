package migrations

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// A migration that has shipped in a release must never change: installed apps recorded its checksum and refuse
// to start migrating when it differs. Add a new numbered migration instead. When cutting a release, append the
// new files' checksums to released.sha256 (sha256sum NNNN_*.sql >> released.sha256).
func TestReleasedMigrationsUnchanged(t *testing.T) {
	raw, err := os.ReadFile("released.sha256")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			t.Fatalf("bad line %q", line)
		}
		b, err := FS.ReadFile(f[1])
		if err != nil {
			t.Errorf("released migration %s is missing: %v", f[1], err)
			continue
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != f[0] {
			t.Errorf("released migration %s was edited; installed apps will refuse to migrate. Restore it and add a new migration instead.", f[1])
		}
		n++
	}
	if n == 0 {
		t.Fatal("no released migrations listed")
	}
}
