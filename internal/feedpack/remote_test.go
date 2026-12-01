package feedpack

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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
	"time"

	"dixie/internal/paths"
	"dixie/internal/update"
)

// isolate gives the test its own app folder (no XDG_* from the environment) and no list address of its own.
func isolate(t *testing.T) {
	t.Helper()
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "DIXIE_HOME", "DIXIE_FEEDPACK_URL"} {
		t.Setenv(k, "")
	}
	paths.SetRoot(t.TempDir())
	t.Cleanup(func() { paths.SetRoot("") })
}

// testKey is a fresh signing key, trusted (Keys) for the test.
func testKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	old := Keys
	Keys = func() map[string]ed25519.PublicKey { return map[string]ed25519.PublicKey{"k1": pub} }
	t.Cleanup(func() { Keys = old })
	return priv
}

// listJSON is the UAP pack at version v, with extra feeds appended.
func listJSON(t *testing.T, v int, edit func(p *Pack)) []byte {
	t.Helper()
	p := *Builtin("invisible-college")
	p.Feeds = append([]Feed{}, p.Feeds...)
	p.Watches = append([]Watch{}, p.Watches...)
	p.Version, p.Updated = v, "2026-12-0"+string(rune('0'+v))
	if edit != nil {
		edit(&p)
	}
	b, _ := json.MarshalIndent(p, "", "  ")
	return b
}

func sigFor(list []byte, priv ed25519.PrivateKey) []byte {
	env := update.Sign(list, "k1", priv)
	b, _ := json.Marshal(Sig{KeyID: env.KeyID, Signature: env.Signature})
	return b
}

// listServer serves /feeds/invisible-college.json (with an ETag and 304s) and its .sig; set changes them.
type listServer struct {
	*httptest.Server
	list, sig    atomic.Value
	gets, notMod atomic.Int32
	badUA        atomic.Bool
}

func newListServer(t *testing.T) *listServer {
	s := &listServer{}
	s.list.Store([]byte(nil))
	s.sig.Store([]byte(nil))
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != UserAgent {
			s.badUA.Store(true)
		}
		list, sig := s.list.Load().([]byte), s.sig.Load().([]byte)
		switch r.URL.Path {
		case "/feeds/invisible-college.json":
			if list == nil {
				http.NotFound(w, r)
				return
			}
			s.gets.Add(1)
			sum := sha256.Sum256(list)
			etag := `"` + hex.EncodeToString(sum[:8]) + `"`
			if r.Header.Get("If-None-Match") == etag {
				s.notMod.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			w.Write(list)
		case "/feeds/invisible-college.json.sig":
			if sig == nil {
				http.NotFound(w, r)
				return
			}
			w.Write(sig)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *listServer) set(list, sig []byte) { s.list.Store(list); s.sig.Store(sig) }
func (s *listServer) base() string         { return s.URL + "/feeds/" }

// A signed list from the source is fetched (the app's User-Agent), cached and used; the next check is a 304
// (If-None-Match); a newer one replaces it; Line says where it is from.
func TestFetchGoodAnd304(t *testing.T) {
	isolate(t)
	priv := testKey(t)
	srv := newListServer(t)
	t.Setenv("DIXIE_FEEDPACK_URL", srv.base())
	ctx := context.Background()

	p, st := Current("invisible-college")
	if st.Remote || p == nil || p.Version != Builtin("invisible-college").Version || !strings.Contains(st.Line(), "built into the app (not checked yet)") {
		t.Fatalf("before any check: %+v %q", st, st.Line())
	}
	list := listJSON(t, 2, func(p *Pack) {
		p.Feeds = append(p.Feeds, Feed{Title: "New feed", URL: "https://example.org/new.xml", EveryMinutes: 60})
	})
	srv.set(list, sigFor(list, priv))
	st, changed, err := Fetch(ctx, "invisible-college", SourceURL(), nil)
	if err != nil || !changed || !st.Remote || st.Version != 2 {
		t.Fatalf("good list: %+v %v %v", st, changed, err)
	}
	if srv.badUA.Load() {
		t.Error("the User-Agent was not the app's")
	}
	p, st = Current("invisible-college")
	if len(p.Feeds) != 12 || !st.Remote {
		t.Fatalf("current: %d feeds, %+v", len(p.Feeds), st)
	}
	if l := st.Line(); !strings.HasPrefix(l, "Recommended list: version 2, updated 2026-12-02, from 127.0.0.1 (checked ") {
		t.Errorf("line %q", l)
	}
	for _, f := range []string{"invisible-college.json", "invisible-college.json.sig", "invisible-college.meta.json"} {
		if _, err := os.Stat(filepath.Join(CacheDir(), f)); err != nil {
			t.Errorf("cache: %v", err)
		}
	}
	// unchanged: a 304, nothing downloaded
	if _, changed, err := Fetch(ctx, "invisible-college", SourceURL(), nil); err != nil || changed || srv.notMod.Load() != 1 {
		t.Fatalf("304: changed=%v err=%v notMod=%d", changed, err, srv.notMod.Load())
	}
	// a tampered cache is not used
	os.WriteFile(filepath.Join(CacheDir(), "invisible-college.json"), append(list, ' '), 0o644)
	if _, st := Current("invisible-college"); st.Remote {
		t.Error("a cached list that no longer verifies was used")
	}
	// ... and the next check downloads it again (no If-None-Match without a good copy)
	if _, changed, err := Fetch(ctx, "invisible-college", SourceURL(), nil); err != nil || !changed {
		t.Fatalf("refetch: %v %v", changed, err)
	}
	if _, st := Current("invisible-college"); !st.Remote {
		t.Error("refetched list not used")
	}
}

// A list whose signature does not verify (another key, no .sig, a changed list) is never used, and the
// failure shows; a good copy from before stays in use; an older list than the one here is refused.
func TestFetchBadSignatureAndOlder(t *testing.T) {
	isolate(t)
	priv := testKey(t)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	srv := newListServer(t)
	t.Setenv("DIXIE_FEEDPACK_URL", srv.base())
	ctx := context.Background()

	list := listJSON(t, 2, nil)
	srv.set(list, sigFor(list, other))
	st, changed, err := Fetch(ctx, "invisible-college", SourceURL(), nil)
	if !errors.Is(err, update.ErrBadSignature) || changed || st.Remote || !st.BadSignature {
		t.Fatalf("bad signature: %+v %v %v", st, changed, err)
	}
	if l := st.Line(); !strings.Contains(l, "built into the app (the list from 127.0.0.1 failed its signature check and was not used") {
		t.Errorf("line %q", l)
	}
	srv.set(list, nil)
	if _, _, err := Fetch(ctx, "invisible-college", SourceURL(), nil); !errors.Is(err, update.ErrBadSignature) {
		t.Errorf("no .sig: %v", err)
	}
	// a good one, then a tampered one: the good one stays in use, the failure is shown
	srv.set(list, sigFor(list, priv))
	if _, _, err := Fetch(ctx, "invisible-college", SourceURL(), nil); err != nil {
		t.Fatal(err)
	}
	bad := listJSON(t, 3, func(p *Pack) { p.Feeds[0].URL = "https://evil.example.org/feed" })
	srv.set(bad, sigFor(list, priv))
	st, _, err = Fetch(ctx, "invisible-college", SourceURL(), nil)
	if !errors.Is(err, update.ErrBadSignature) || !st.Remote || st.Version != 2 || !st.BadSignature {
		t.Fatalf("tampered: %+v %v", st, err)
	}
	if l := st.Line(); !strings.Contains(l, "version 2") || !strings.Contains(l, "The last check failed: the update feed's signature does not verify") {
		t.Errorf("line %q", l)
	}
	if p, _ := Current("invisible-college"); p.Feeds[0].URL == "https://evil.example.org/feed" {
		t.Fatal("the tampered list was used")
	}
	// an older signed list served again is refused
	old := listJSON(t, 1, nil)
	srv.set(old, sigFor(old, priv))
	if _, _, err := Fetch(ctx, "invisible-college", SourceURL(), nil); err == nil || !strings.Contains(err.Error(), "older than version 2") {
		t.Errorf("an older list: %v", err)
	}
	// a list older than the compiled-in one: the compiled-in one is used
	oldBuiltin := Builtin
	t.Cleanup(func() { builtinFn = oldBuiltin })
	builtinFn = func(area string) *Pack {
		p := oldBuiltin(area)
		q := *p
		q.Version = 5
		return &q
	}
	p, st := Current("invisible-college")
	if st.Remote || p.Version != 5 || !strings.Contains(st.Line(), "version 2, older than this one") {
		t.Errorf("older than compiled in: %+v %q", st, st.Line())
	}
}

// No network: the compiled-in list, and why; a 404 (no list for the area) likewise; turned off (env or
// config/feedpack.json): no request at all.
func TestFetchOfflineMissingAndOff(t *testing.T) {
	isolate(t)
	testKey(t)
	ctx := context.Background()
	srv := newListServer(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL + "/feeds/"
	dead.Close()
	t.Setenv("DIXIE_FEEDPACK_URL", deadURL)
	old := Timeout
	Timeout = 3 * time.Second
	t.Cleanup(func() { Timeout = old })
	st, _, err := Fetch(ctx, "invisible-college", SourceURL(), nil)
	if err == nil || st.Remote || st.Version != Builtin("invisible-college").Version || !strings.Contains(st.Line(), "could not reach") {
		t.Fatalf("offline: %+v %v %q", st, err, st.Line())
	}
	if p, _ := Current("invisible-college"); len(p.Feeds) != 11 {
		t.Error("offline: not the compiled-in list")
	}

	t.Setenv("DIXIE_FEEDPACK_URL", srv.base())
	st, _, err = Fetch(ctx, "invisible-college", SourceURL(), nil)
	if err != nil || st.Remote || !strings.Contains(st.Line(), "127.0.0.1 has no list for this area") {
		t.Fatalf("404: %+v %v %q", st, err, st.Line())
	}

	t.Setenv("DIXIE_FEEDPACK_URL", "off")
	if SourceURL() != "" {
		t.Fatal("off")
	}
	st, _, err = Fetch(ctx, "invisible-college", SourceURL(), nil)
	if !errors.Is(err, ErrOff) || !st.Off || !strings.Contains(st.Line(), "built into the app (updates from GitHub are turned off)") {
		t.Errorf("off: %+v %v %q", st, err, st.Line())
	}
	t.Setenv("DIXIE_FEEDPACK_URL", "")
	if SourceURL() != DefaultSource {
		t.Error(SourceURL())
	}
	os.MkdirAll(paths.Config(), 0o755)
	os.WriteFile(filepath.Join(paths.Config(), "feedpack.json"), []byte(`{"url":"off"}`), 0o644)
	if SourceURL() != "" {
		t.Error("config off")
	}
	os.WriteFile(filepath.Join(paths.Config(), "feedpack.json"), []byte(`{"url":"https://example.org/lists"}`), 0o644)
	if SourceURL() != "https://example.org/lists/" {
		t.Error(SourceURL())
	}
}

// The line for the published list.
func TestStatusLine(t *testing.T) {
	at := time.Date(2026, 12, 5, 14, 2, 0, 0, time.UTC)
	s := Status{Remote: true, From: "GitHub", Version: 3, Updated: "2026-12-04", Checked: at}
	if got := s.Line(); got != "Recommended list: version 3, updated 2026-12-04, from GitHub (checked 2026-12-05 14:02 UTC)." {
		t.Error(got)
	}
	s = Status{Version: 1, Updated: "2026-11-30", Reason: "not checked yet"}
	if got := s.Line(); got != "Recommended list: version 1, updated 2026-11-30, built into the app (not checked yet)." {
		t.Error(got)
	}
	if sourceName(DefaultSource) != "GitHub" {
		t.Error(sourceName(DefaultSource))
	}
}

// SignFile signs a list the app then verifies; a list without a version is refused.
func TestSignFile(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "k.key")
	pub, err := update.GenerateKey(keyFile, "k1")
	if err != nil {
		t.Fatal(err)
	}
	list := listJSON(t, 1, nil)
	sig, p, err := SignFile(list, keyFile)
	if err != nil || p.Version != 1 {
		t.Fatal(err)
	}
	pk, _ := ed25519PublicFromB64(pub)
	if _, err := verifyList("invisible-college", list, sig, map[string]update.PublicKey{"k1": pk}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SignFile(listJSON(t, 0, nil), keyFile); err == nil {
		t.Error("a list without a version was signed")
	}
}

func ed25519PublicFromB64(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	return ed25519.PublicKey(b), err
}
