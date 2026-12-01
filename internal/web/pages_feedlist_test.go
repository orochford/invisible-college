package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"dixie/internal/feedpack"
	"dixie/internal/paths"
	"dixie/internal/update"
)

// The Sources tab says where the recommended list comes from; Check now fetches a newer signed list and adds
// its new entries to an area that took the pack; a list with a bad signature is reported, not used.
func TestRecommendedListLineAndCheck(t *testing.T) {
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "DIXIE_HOME"} {
		t.Setenv(k, "")
	}
	paths.SetRoot(t.TempDir())
	defer paths.SetRoot("")
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	oldKeys := feedpack.Keys
	feedpack.Keys = func() map[string]ed25519.PublicKey { return map[string]ed25519.PublicKey{"k1": pub} }
	defer func() { feedpack.Keys = oldKeys }()

	var list, sig atomic.Value
	list.Store([]byte(nil))
	sig.Store([]byte(nil))
	ls := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b []byte
		switch r.URL.Path {
		case "/feeds/invisible-college.json":
			b = list.Load().([]byte)
		case "/feeds/invisible-college.json.sig":
			b = sig.Load().([]byte)
		}
		if b == nil {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	defer ls.Close()
	t.Setenv("DIXIE_FEEDPACK_URL", ls.URL+"/feeds/")
	publish := func(v int, key ed25519.PrivateKey) {
		p := *feedpack.Builtin("invisible-college")
		p.Version, p.Updated = v, "2026-12-04"
		p.Feeds = append(append([]feedpack.Feed{}, p.Feeds...), feedpack.Feed{Title: "New researcher",
			URL: "https://example.org/new.xml", EveryMinutes: 60, Folder: "Researchers"})
		b, _ := json.MarshalIndent(p, "", "  ")
		env := update.Sign(b, "k1", key)
		s, _ := json.Marshal(feedpack.Sig{KeyID: "k1", Signature: env.Signature})
		list.Store(b)
		sig.Store(s)
	}

	f := newSrcFix(t)
	ctx := context.Background()
	if _, err := feedpack.Apply(ctx, f.pool, feedpack.Builtin("invisible-college")); err != nil {
		t.Fatal(err)
	}
	l := f.ok("GET", "/news/sources", nil)
	line := l["pack"].(map[string]any)["list"].(map[string]any)["line"].(string)
	if line != "Recommended list: version 2, updated 2026-12-01, built into the app (not checked yet)." {
		t.Errorf("line %q", line)
	}
	_, page := f.do("GET", "/news", nil, false)
	if !strings.Contains(page, "data-listcheck") || !strings.Contains(page, "No longer in the recommended list") {
		t.Error("the page has no Check now button or dropped-entries note")
	}

	// a list signed with another key: reported, not used
	publish(3, other)
	m := f.ok("POST", "/news/pack", map[string]any{"part": "check"})
	if m["ok"] != false || !strings.Contains(m["error"].(string), "signature") || m["list"].(map[string]any)["bad_signature"] != true {
		t.Fatalf("bad signature: %v", m)
	}
	if n := count1(t, f, "SELECT count(*) FROM rss_feeds WHERE url='https://example.org/new.xml'"); n != 0 {
		t.Fatal("a list with a bad signature was applied")
	}
	// a good one: applied
	publish(3, priv)
	m = f.ok("POST", "/news/pack", map[string]any{"part": "check"})
	if m["ok"] != true || !strings.HasPrefix(m["text"].(string), "Recommended list: version 3, updated 2026-12-04, from 127.0.0.1 (checked ") ||
		!strings.Contains(m["text"].(string), "Applied: feed New researcher added.") {
		t.Fatalf("good list: %v", m)
	}
	if n := count1(t, f, "SELECT count(*) FROM rss_feeds WHERE url='https://example.org/new.xml'"); n != 1 {
		t.Fatal("the new feed was not added")
	}
	l = f.ok("GET", "/news/sources", nil)
	pk := l["pack"].(map[string]any)
	if len(pk["feeds"].([]any)) != 12 || pk["list"].(map[string]any)["remote"] != true {
		t.Errorf("pack after the check: %v", pk["list"])
	}

	// turned off: the compiled-in list, and the line says so
	t.Setenv("DIXIE_FEEDPACK_URL", "off")
	m = f.ok("POST", "/news/pack", map[string]any{"part": "check"})
	if !strings.Contains(m["text"].(string), "updates from GitHub are turned off") {
		t.Errorf("off: %v", m)
	}
}

func count1(t *testing.T, f *srcFix, q string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
