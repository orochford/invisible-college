package update

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func testKey(t *testing.T) (ed25519.PrivateKey, map[string]ed25519.PublicKey) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv, map[string]ed25519.PublicKey{"k1": pub}
}

func payload(t *testing.T, ver string, assets map[string]Asset) []byte {
	b, err := json.Marshal(Payload{Product: Product, Version: ver, Assets: assets})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSignVerify(t *testing.T) {
	priv, keys := testKey(t)
	env := Sign(payload(t, "0.2.0", nil), "k1", priv)
	if p, err := Verify(env, keys); err != nil || p.Version != "0.2.0" {
		t.Fatalf("verify: %v %+v", err, p)
	}
	bad := env
	bad.Payload = strings.Replace(bad.Payload, "0.2.0", "9.9.9", 1)
	if _, err := Verify(bad, keys); !errors.Is(err, ErrBadSignature) {
		t.Errorf("tampered payload accepted: %v", err)
	}
	other := env
	other.KeyID = "k2"
	if _, err := Verify(other, keys); !errors.Is(err, ErrBadSignature) {
		t.Errorf("unknown key accepted: %v", err)
	}
	_, priv2, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := Verify(Sign(payload(t, "0.2.0", nil), "k1", priv2), keys); !errors.Is(err, ErrBadSignature) {
		t.Errorf("another key's signature accepted: %v", err)
	}
	wrong, _ := json.Marshal(Payload{Product: "something-else", Version: "1.0.0"})
	if _, err := Verify(Sign(wrong, "k1", priv), keys); err == nil {
		t.Error("another product's feed accepted")
	}
}

func TestTrustedKeys(t *testing.T) {
	k := TrustedKeys()
	if len(k) != 1 || len(k["release-2026-12"]) != ed25519.PublicKeySize {
		t.Fatalf("compiled-in keys: %v", k)
	}
	if _, ok := k["test-2026-11"]; ok {
		t.Fatal("the test key must not ship")
	}
}

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"0.1.0", "0.1.0", 0}, {"0.2.0", "0.1.9", 1}, {"1.0.0", "0.9.9", 1}, {"0.1.0", "0.1.0-dev.5", 1},
		{"0.1.0-dev.10+abc", "0.1.0-dev.9+def", 1}, {"0.1.0-dev.3", "0.1.0-dev.3+x", 0}, {"dev", "0.0.1", -1},
		{"0.1.0-alpha", "0.1.0-1", 1}, {"v0.3.0", "0.2.0", 1}, {"0.1.0-dev.1.1", "0.1.0-dev.1", 1},
	} {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestCheckAndDownload(t *testing.T) {
	priv, keys := testKey(t)
	installer := []byte(strings.Repeat("installer bytes ", 5000))
	sum := sha256.Sum256(installer)
	var feedHits, notModified atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest.json":
			feedHits.Add(1)
			if r.Header.Get("If-None-Match") == `"v2"` {
				notModified.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			env := Sign(payload(t, "0.2.0", map[string]Asset{"windows-amd64": {URL: srv.URL + "/dl/Setup-0.2.0.exe",
				Size: int64(len(installer)), SHA256: hex.EncodeToString(sum[:])}}), "k1", priv)
			w.Header().Set("ETag", `"v2"`)
			json.NewEncoder(w).Encode(env)
		case "/dl/Setup-0.2.0.exe":
			w.Write(installer)
		case "/bad.json":
			env := Sign(payload(t, "0.2.0", nil), "k1", priv)
			env.Payload += " "
			json.NewEncoder(w).Encode(env)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cache := t.TempDir()
	c := Checker{Feed: srv.URL + "/latest.json", Current: "0.1.0-dev.7+abc", Platform: "windows-amd64", Keys: keys, Cache: cache}
	ctx := context.Background()
	r, err := c.Check(ctx)
	if err != nil || !r.Available || r.Latest != "0.2.0" || r.Asset == nil || r.Cached {
		t.Fatalf("check: %v %+v", err, r)
	}
	// the second check sends the ETag and uses the stored feed
	r2, err := c.Check(ctx)
	if err != nil || !r2.Cached || !r2.Available || notModified.Load() != 1 {
		t.Fatalf("second check: %v %+v (304s %d)", err, r2, notModified.Load())
	}
	// up to date, and a platform the feed doesn't carry
	if r, _ := (Checker{Feed: c.Feed, Current: "0.2.0", Platform: "windows-amd64", Keys: keys, Cache: t.TempDir()}).Check(ctx); r.Available {
		t.Error("an update offered to the same version")
	}
	if r, _ := (Checker{Feed: c.Feed, Current: "0.1.0", Platform: "darwin-arm64", Keys: keys, Cache: t.TempDir()}).Check(ctx); r.Available {
		t.Error("an update offered for a platform without an asset")
	}
	// a feed no trusted key signed
	if _, err := (Checker{Feed: srv.URL + "/bad.json", Current: "0.1.0", Keys: keys, Cache: t.TempDir()}).Check(ctx); !errors.Is(err, ErrBadSignature) {
		t.Errorf("bad feed: %v", err)
	}
	// plain http off this machine is refused
	if _, err := (Checker{Feed: "http://example.com/latest.json", Keys: keys, Cache: t.TempDir()}).Check(ctx); err == nil {
		t.Error("plain http feed accepted")
	}

	dir := t.TempDir()
	p, err := Download(ctx, nil, *r.Asset, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != string(installer) || filepath.Base(p) != "Setup-0.2.0.exe" {
		t.Fatalf("downloaded %s (%d bytes)", p, len(b))
	}
	if _, err := os.Stat(p + ".part"); err == nil {
		t.Error(".part left behind")
	}
	bad := *r.Asset
	bad.SHA256 = strings.Repeat("0", 64)
	if _, err := Download(ctx, nil, bad, t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Errorf("wrong hash accepted: %v", err)
	}
	short := *r.Asset
	short.Size--
	if _, err := Download(ctx, nil, short, t.TempDir(), nil); err == nil {
		t.Error("a file longer than the feed says accepted")
	}
}

func TestSwapApp(t *testing.T) {
	dir := t.TempDir()
	mk := func(root, ver string) {
		os.MkdirAll(filepath.Join(root, "Contents", "MacOS"), 0o755)
		os.WriteFile(filepath.Join(root, "Contents", "Info.plist"), []byte(ver), 0o644)
		os.WriteFile(filepath.Join(root, "Contents", "MacOS", "dixie"), []byte("bin "+ver), 0o755)
		os.Symlink("MacOS/dixie", filepath.Join(root, "Contents", "link"))
	}
	app := filepath.Join(dir, "Invisible College.app")
	src := filepath.Join(dir, "mnt", "Invisible College.app")
	mk(app, "old")
	mk(src, "new")
	if err := CanReplace(app); err != nil {
		t.Fatal(err)
	}
	if err := SwapApp(src, app, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(app, "Contents", "Info.plist")); string(b) != "new" {
		t.Errorf("Info.plist %q", b)
	}
	if st, err := os.Stat(filepath.Join(app, "Contents", "MacOS", "dixie")); err != nil || st.Mode().Perm()&0o100 == 0 {
		t.Errorf("executable: %v %v", st, err)
	}
	if l, err := os.Readlink(filepath.Join(app, "Contents", "link")); err != nil || l != "MacOS/dixie" {
		t.Errorf("symlink: %q %v", l, err)
	}
	for _, p := range []string{app + ".new", app + ".old"} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s left behind", p)
		}
	}
	// a broken new bundle leaves the old one in place
	broken := filepath.Join(dir, "broken.app")
	os.MkdirAll(broken, 0o755)
	if err := SwapApp(broken, app, nil); err == nil {
		t.Error("a bundle without Info.plist swapped in")
	}
	if b, _ := os.ReadFile(filepath.Join(app, "Contents", "Info.plist")); string(b) != "new" {
		t.Errorf("after a failed swap: %q", b)
	}
	if err := CanReplace("/Volumes/Invisible College/Invisible College.app"); !errors.Is(err, ErrManual) {
		t.Errorf("an app on the dmg: %v", err)
	}
}

func TestKeyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "keys", "k.key")
	pub, err := GenerateKey(p, "k-test")
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %o", st.Mode().Perm())
	}
	if _, err := GenerateKey(p, "k-test"); err == nil {
		t.Error("an existing key file overwritten")
	}
	id, priv, err := LoadKey(p)
	if err != nil || id != "k-test" {
		t.Fatal(id, err)
	}
	env := Sign(payload(t, "1.0.0", nil), id, priv)
	pk, _ := (func() (ed25519.PublicKey, error) { return PublicOf(priv), nil })()
	if _, err := Verify(env, map[string]ed25519.PublicKey{id: pk}); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(p); strings.Contains(string(b), pub) == false {
		t.Error("public key not in the file")
	}
	os.Chmod(p, 0o644)
	if _, _, err := LoadKey(p); err == nil {
		t.Error("a world-readable key file accepted")
	}
}
