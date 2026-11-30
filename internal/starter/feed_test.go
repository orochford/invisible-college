package starter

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
	"testing"
	"time"

	"dixie/internal/paths"
	"dixie/internal/update"
)

// SignedIndex signs ix with a fresh key; it returns starter.json and the key set that trusts it.
func signedIndex(t *testing.T, ix Index) ([]byte, map[string]update.PublicKey) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	payload, _ := json.Marshal(ix)
	b, _ := json.Marshal(update.Sign(payload, "k1", priv))
	return b, map[string]update.PublicKey{"k1": pub}
}

func TestFetchIndexAndDownload(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	pack := []byte(strings.Repeat("PK starter bytes ", 4000))
	sum := sha256.Sum256(pack)
	var feed []byte
	var cut = true
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/starter.json":
			w.Write(feed)
		case "/pack.zip":
			if cut { // the first download breaks off
				cut = false
				w.Header().Set("Content-Length", "68000")
				w.Write(pack[:1000])
				return
			}
			http.ServeContent(w, r, "pack.zip", time.Time{}, strings.NewReader(string(pack)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	ix := Index{Product: IndexProduct, Name: "Starter", URL: ts.URL + "/pack.zip", Size: int64(len(pack)),
		SHA256: hex.EncodeToString(sum[:]), Documents: 594, Collections: []string{"PURSUE releases", "AARO imagery"}}
	var keys map[string]update.PublicKey
	feed, keys = signedIndex(t, ix)
	ctx := context.Background()
	got, err := FetchIndex(ctx, ts.URL+"/starter.json", keys)
	if err != nil || got.SHA256 != ix.SHA256 || got.Summary() != "PURSUE releases, AARO imagery: 594 documents, about 0 MB" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := FetchIndex(ctx, ts.URL+"/starter.json", map[string]update.PublicKey{}); !errors.Is(err, update.ErrBadSignature) {
		t.Errorf("an unknown key: %v", err)
	}
	if _, err := FetchIndex(ctx, ts.URL+"/nope.json", keys); !errors.Is(err, ErrNotAvailable) {
		t.Errorf("no feed: %v", err)
	}
	if _, err := FetchIndex(ctx, "", keys); !errors.Is(err, ErrNotAvailable) {
		t.Errorf("feed off: %v", err)
	}
	wrong := ix
	wrong.Product = "invisible-college" // an update feed signed with the same key
	b, k2 := signedIndex(t, wrong)
	feed = b
	if _, err := FetchIndex(ctx, ts.URL+"/starter.json", k2); err == nil {
		t.Error("an index for another product was accepted")
	}
	if _, err := Download(ctx, got); err == nil {
		t.Fatal("the broken download succeeded")
	}
	p, err := Download(ctx, got) // resumes
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != string(pack) || filepath.Dir(p) != DownloadDir() {
		t.Fatalf("%s: wrong content", p)
	}
	bad := got
	bad.SHA256 = strings.Repeat("0", 64)
	bad.URL = ts.URL + "/pack.zip?again"
	os.Remove(p)
	if _, err := Download(ctx, bad); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Errorf("a wrong hash: %v", err)
	}
}

func TestFeedURL(t *testing.T) {
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	t.Setenv("DIXIE_STARTER_FEED", "")
	if FeedURL() != DefaultFeed {
		t.Error(FeedURL())
	}
	os.MkdirAll(paths.Config(), 0o755)
	os.WriteFile(filepath.Join(paths.Config(), "starter.json"), []byte(`{"feed":"off"}`), 0o644)
	if FeedURL() != "" {
		t.Error("off")
	}
	t.Setenv("DIXIE_STARTER_FEED", "http://127.0.0.1:9/s.json")
	if FeedURL() != "http://127.0.0.1:9/s.json" {
		t.Error("env")
	}
}

// The smoke test's index is signed with the release key: the compiled-in keys must accept it, so a build
// without the release key (or with the wrong one) fails here rather than in the packaged smoke test.
func TestSmokeIndexVerifiesWithShippedKeys(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "packaging", "smoke-starter.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env update.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	raw, err := update.VerifyRaw(env, update.TrustedKeys())
	if err != nil {
		t.Fatalf("packaging/smoke-starter.json (key %q): %v", env.KeyID, err)
	}
	var ix Index
	if err := json.Unmarshal(raw, &ix); err != nil || ix.Product != IndexProduct || ix.Size <= 0 {
		t.Fatalf("index: %v %+v", err, ix)
	}
}
