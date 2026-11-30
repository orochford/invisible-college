package update

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"dixie/internal/paths"
)

// DefaultFeed is where the feed is looked for unless DIXIE_UPDATE_FEED or config/update.json say otherwise.
// Nothing is published there yet: until a release carries a latest.json, the check finds nothing (HTTP 404).
const DefaultFeed = "https://github.com/orochford/invisible-college/releases/latest/download/latest.json"

// Settings is config/update.json.
type Settings struct {
	Feed string `json:"feed,omitempty"` // "" = DefaultFeed; "off" turns the check off
}

func settingsFile() string { return filepath.Join(paths.Config(), "update.json") }

// FeedURL is the feed to check: DIXIE_UPDATE_FEED, else config/update.json's "feed", else DefaultFeed. "" means
// the check is off.
func FeedURL() string {
	u := os.Getenv("DIXIE_UPDATE_FEED")
	if u == "" {
		var s Settings
		if b, err := os.ReadFile(settingsFile()); err == nil {
			json.Unmarshal(b, &s)
		}
		u = s.Feed
	}
	if u == "" {
		u = DefaultFeed
	}
	if u == "off" {
		return ""
	}
	return u
}

// CacheDir is cache/updates: the feed's ETag and the downloaded installers.
func CacheDir() string { return paths.CacheSub("updates") }

// Result is what a check found.
type Result struct {
	Current   string `json:"current"`
	Latest    string `json:"latest,omitempty"`
	Available bool   `json:"available"`
	Platform  string `json:"platform"`
	Asset     *Asset `json:"asset,omitempty"`
	NotesURL  string `json:"notes_url,omitempty"`
	PageURL   string `json:"page_url,omitempty"`
	Feed      string `json:"feed"`
	Cached    bool   `json:"cached,omitempty"` // the server said 304: the stored feed was used
}

type cachedFeed struct {
	URL      string   `json:"url"`
	ETag     string   `json:"etag"`
	Envelope Envelope `json:"envelope"`
}

// allowedURL: https anywhere, plain http only on this machine (the tests' httptest feeds).
func allowedURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" {
		h := u.Hostname()
		if h == "localhost" {
			return nil
		}
		if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("refusing %s: updates come over https", raw)
}

// Checker checks a feed. The zero value uses the compiled-in keys, cache/updates and a 30 s client.
type Checker struct {
	Feed     string
	Current  string
	Platform string
	Keys     map[string]ed25519.PublicKey
	Client   *http.Client
	Cache    string
}

func (c Checker) defaults() Checker {
	if c.Keys == nil {
		c.Keys = TrustedKeys()
	}
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 30 * time.Second}
	}
	if c.Cache == "" {
		c.Cache = CacheDir()
	}
	if c.Platform == "" {
		c.Platform = Platform()
	}
	return c
}

// Check fetches the feed (If-None-Match with the stored ETag), verifies its signature and compares versions. The
// request carries nothing but the URL and the ETag.
func (c Checker) Check(ctx context.Context) (Result, error) {
	c = c.defaults()
	r := Result{Current: c.Current, Platform: c.Platform, Feed: c.Feed}
	if c.Feed == "" {
		return r, errors.New("the update check is off (config/update.json: \"feed\": \"off\")")
	}
	if err := allowedURL(c.Feed); err != nil {
		return r, err
	}
	cacheFile := filepath.Join(c.Cache, "feed.json")
	var cached cachedFeed
	if b, err := os.ReadFile(cacheFile); err == nil {
		json.Unmarshal(b, &cached)
		if cached.URL != c.Feed {
			cached = cachedFeed{}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Feed, nil)
	if err != nil {
		return r, err
	}
	req.Header.Set("User-Agent", "invisible-college-update")
	if cached.ETag != "" {
		req.Header.Set("If-None-Match", cached.ETag)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	var env Envelope
	switch {
	case resp.StatusCode == http.StatusNotModified && cached.ETag != "":
		env, r.Cached = cached.Envelope, true
	case resp.StatusCode == http.StatusOK:
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return r, err
		}
		if err := json.Unmarshal(b, &env); err != nil {
			return r, fmt.Errorf("update feed: %w", err)
		}
		if _, err := Verify(env, c.Keys); err != nil {
			return r, err // a bad feed is never cached
		}
		if et := resp.Header.Get("ETag"); et != "" {
			if os.MkdirAll(c.Cache, 0o700) == nil {
				nb, _ := json.Marshal(cachedFeed{URL: c.Feed, ETag: et, Envelope: env})
				os.WriteFile(cacheFile, nb, 0o600)
			}
		}
	default:
		return r, fmt.Errorf("update feed: HTTP %d", resp.StatusCode)
	}
	p, err := Verify(env, c.Keys)
	if err != nil {
		return r, err
	}
	r.Latest, r.NotesURL, r.PageURL = p.Version, p.NotesURL, p.PageURL
	if a, ok := p.Assets[c.Platform]; ok && Compare(p.Version, c.Current) > 0 {
		if err := allowedURL(a.URL); err != nil {
			return r, err
		}
		if a.Size <= 0 || len(a.SHA256) != 64 {
			return r, fmt.Errorf("update feed: the %s asset has no size or sha256", c.Platform)
		}
		r.Available, r.Asset = true, &a
	}
	return r, nil
}

// Download fetches the asset into dir (cache/updates by default), checking its size and sha256; a file already
// there with the right hash is reused. It returns the installer's path.
func Download(ctx context.Context, client *http.Client, a Asset, dir string, progress func(done, total int64)) (string, error) {
	if err := allowedURL(a.URL); err != nil {
		return "", err
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Minute}
	}
	if dir == "" {
		dir = CacheDir()
	}
	u, err := url.Parse(a.URL)
	if err != nil {
		return "", err
	}
	name := path.Base(u.Path)
	if name == "" || name == "/" || name == "." || strings.ContainsAny(name, `\:`) {
		return "", fmt.Errorf("update: no file name in %s", a.URL)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, name)
	if sum, err := fileSHA256(dst); err == nil && strings.EqualFold(sum, a.SHA256) {
		return dst, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "invisible-college-update")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("update download: HTTP %d", resp.StatusCode)
	}
	tmp := dst + ".part"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp)
	h := sha256.New()
	var n int64
	buf := make([]byte, 1<<16)
	body := io.LimitReader(resp.Body, a.Size+1) // never more than the feed promised
	for {
		k, rerr := body.Read(buf)
		if k > 0 {
			if _, err := f.Write(buf[:k]); err != nil {
				f.Close()
				return "", err
			}
			h.Write(buf[:k])
			n += int64(k)
			if progress != nil {
				progress(n, a.Size)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			return "", rerr
		}
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if n != a.Size {
		return "", fmt.Errorf("update download: %d bytes, the feed says %d", n, a.Size)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(sum, a.SHA256) {
		return "", fmt.Errorf("update download: sha256 %s, the feed says %s", sum, a.SHA256)
	}
	return dst, os.Rename(tmp, dst)
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FileAsset describes a local installer file for a feed: its size and sha256, at url.
func FileAsset(file, url string) (Asset, error) {
	st, err := os.Stat(file)
	if err != nil {
		return Asset{}, err
	}
	sum, err := fileSHA256(file)
	if err != nil {
		return Asset{}, err
	}
	return Asset{URL: url, Size: st.Size(), SHA256: sum}, nil
}
