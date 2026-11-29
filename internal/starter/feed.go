package starter

// The starter collection is not in the installers: the setup wizard downloads it. A small signed index,
// starter.json (the update feed's Ed25519 envelope and keys, internal/update), names the pack's URL, size and
// sha256, what it holds and its licences. The download resumes after an interruption, is checked against the
// size and hash, and then installed with Install. The feed URL is configurable like the update feed's.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"dixie/internal/localmodels"
	"dixie/internal/paths"
	"dixie/internal/update"
)

// DefaultFeed is where the published index lives.
const DefaultFeed = "https://github.com/orochford/invisible-college-data/releases/latest/download/starter.json"

// IndexProduct is the signed index's product: an update feed (or anything else) signed with the same key is refused.
const IndexProduct = "invisible-college-starter"

// Index is starter.json's signed payload.
type Index struct {
	Product     string   `json:"product"`
	Name        string   `json:"name"`        // "Invisible College starter collection"
	Date        string   `json:"date"`        // 2026-11-29
	Area        string   `json:"area"`        // the research area it installs into
	URL         string   `json:"url"`         // the zip
	Size        int64    `json:"size"`
	SHA256      string   `json:"sha256"`
	Documents   int64    `json:"documents"`
	Collections []string `json:"collections"` // what it holds (the shippable ones only)
	Licence     string   `json:"licence"`     // a summary; the pack's manifest has each collection's
	ManifestURL string   `json:"manifest_url,omitempty"`
}

// Summary is the wizard's line: "PURSUE, AARO, Project Blue Book: 594 documents, about 164 MB".
func (ix Index) Summary() string {
	return fmt.Sprintf("%s: %d documents, about %d MB", strings.Join(ix.Collections, ", "), ix.Documents, ix.Size/1_000_000)
}

// FeedSettings is config/starter.json.
type FeedSettings struct {
	Feed string `json:"feed,omitempty"` // "" = DefaultFeed; "off" = no starter collection offered
}

// FeedURL is DIXIE_STARTER_FEED, else config/starter.json's "feed", else DefaultFeed; "" when turned off.
func FeedURL() string {
	u := os.Getenv("DIXIE_STARTER_FEED")
	if u == "" {
		var s FeedSettings
		if b, err := os.ReadFile(filepath.Join(paths.Config(), "starter.json")); err == nil {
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

// ErrNotAvailable: the feed is not published (yet), or this install has it off.
var ErrNotAvailable = errors.New("the starter collection is not available yet")

// Keys are the keys an index may be signed with (the update feed's; tests replace it).
var Keys = update.TrustedKeys

// FetchIndex reads and verifies the index at feedURL (keys: nil = Keys()).
func FetchIndex(ctx context.Context, feedURL string, keys map[string]update.PublicKey) (Index, error) {
	var ix Index
	if feedURL == "" {
		return ix, ErrNotAvailable
	}
	if err := update.AllowedURL(feedURL); err != nil {
		return ix, err
	}
	if keys == nil {
		keys = Keys()
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return ix, err
	}
	req.Header.Set("User-Agent", "invisible-college-starter")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ix, fmt.Errorf("starter index: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ix, ErrNotAvailable
	}
	if resp.StatusCode != http.StatusOK {
		return ix, fmt.Errorf("starter index: HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	var env update.Envelope
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env); err != nil {
		return ix, fmt.Errorf("starter index: %w", err)
	}
	raw, err := update.VerifyRaw(env, keys)
	if err != nil {
		return ix, fmt.Errorf("starter index: %w", err)
	}
	if err := json.Unmarshal(raw, &ix); err != nil {
		return ix, fmt.Errorf("starter index: %w", err)
	}
	if ix.Product != IndexProduct {
		return ix, fmt.Errorf("starter index is for %q, not %q", ix.Product, IndexProduct)
	}
	if err := update.AllowedURL(ix.URL); err != nil {
		return ix, err
	}
	if ix.Size <= 0 || len(ix.SHA256) != 64 {
		return ix, errors.New("starter index: no size or sha256 for the pack")
	}
	return ix, nil
}

// DownloadDir is cache/starter.
func DownloadDir() string { return paths.CacheSub("starter") }

// Download fetches the pack into DownloadDir: resumed from a partial file, checked against the index's size and
// sha256 (a file already there with that hash is reused). Progress goes through localmodels.WithProgress.
func Download(ctx context.Context, ix Index) (string, error) {
	u, err := url.Parse(ix.URL)
	if err != nil {
		return "", err
	}
	name := path.Base(u.Path)
	if !strings.HasSuffix(name, ".zip") || strings.ContainsAny(name, `\:`) {
		return "", fmt.Errorf("starter index: no zip file name in %s", ix.URL)
	}
	dst := filepath.Join(DownloadDir(), name)
	if err := localmodels.DownloadFile(ctx, ix.URL, dst, strings.ToLower(ix.SHA256), ix.Size); err != nil {
		return "", err
	}
	if st, err := os.Stat(dst); err != nil || st.Size() != ix.Size {
		os.Remove(dst)
		return "", fmt.Errorf("starter pack: the file is not %d bytes", ix.Size)
	}
	return dst, nil
}

// SignIndex makes starter.json for a pack file published at url: its size and sha256, what its manifest says
// it holds, signed with the key file (dixie update keygen).
func SignIndex(zipPath, packURL, keyFile, licence string) ([]byte, error) {
	m, err := ReadManifest(zipPath)
	if err != nil {
		return nil, err
	}
	as, err := update.FileAsset(zipPath, packURL)
	if err != nil {
		return nil, err
	}
	ix := Index{Product: IndexProduct, Name: "Invisible College starter collection", Area: m.Area, URL: packURL,
		Size: as.Size, SHA256: as.SHA256, Licence: licence}
	if t, err := time.Parse(time.RFC3339, m.Created); err == nil {
		ix.Date = t.Format("2006-01-02")
	}
	for _, c := range m.Included {
		ix.Collections = append(ix.Collections, c.Name)
		ix.Documents += c.Documents
	}
	if strings.HasSuffix(packURL, ".zip") {
		ix.ManifestURL = strings.TrimSuffix(packURL, ".zip") + ".manifest.json"
	}
	if ix.Licence == "" {
		var ls []string
		for _, a := range m.Attribution {
			ls = append(ls, a["collection"]+": "+a["licence"])
		}
		ix.Licence = strings.Join(ls, "; ")
	}
	keyID, priv, err := update.LoadKey(keyFile)
	if err != nil {
		return nil, err
	}
	payload, _ := json.MarshalIndent(ix, "", "  ")
	env := update.Sign(payload, keyID, priv)
	if _, err := update.VerifyRaw(env, map[string]update.PublicKey{keyID: update.PublicOf(priv)}); err != nil {
		return nil, err
	}
	b, _ := json.MarshalIndent(env, "", "  ")
	return append(b, '\n'), nil
}
