package feedpack

// The recommended list from GitHub: feeds/<area>.json in the public data repository (invisible-college-data) and
// its detached signature feeds/<area>.json.sig, {"key_id": ..., "signature": <base64 Ed25519 signature of the
// .json file's bytes>}, made with the update feed's keys (internal/update; `dixie feedpack sign`). The .json is
// the pack itself, readable and reviewable in a pull request; a maintainer re-signs it after merging.
//
// Fetch downloads it (the app's User-Agent, If-None-Match with the last ETag, a timeout), verifies the signature
// against the trusted keys and keeps the verified copy in cache/feedpack/. Current is the pack an area uses: that
// copy, re-verified, unless updates are off, or it is older than the compiled-in pack, or there is none, in which
// case the compiled-in pack (Builtin). A list that fails its signature check is never used, and the failure is
// shown (Status.Problem) until a later check succeeds. The address is DIXIE_FEEDPACK_URL, else
// config/feedpack.json's "url", else DefaultSource; "off" turns updates off.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"dixie/internal/paths"
	"dixie/internal/update"
)

// DefaultSource is the folder the lists are published in: DefaultSource + "<area>.json" (and ".json.sig").
const DefaultSource = "https://raw.githubusercontent.com/orochford/invisible-college-data/main/feeds/"

// UserAgent says what is asking.
const UserAgent = "InvisibleCollege/1 (recommended feed list; https://github.com/orochford/invisible-college)"

// Timeout bounds one check (both files).
var Timeout = 20 * time.Second

// builtinFn is Builtin (tests replace it).
var builtinFn = Builtin

// Keys are the keys a list may be signed with (the update feed's; tests replace it).
var Keys = update.TrustedKeys

// Settings is config/feedpack.json.
type Settings struct {
	URL string `json:"url,omitempty"` // the folder the lists are in; "" = DefaultSource; "off" = no updates
}

// SourceURL is the folder the lists are fetched from (ending in "/"); "" when updates are turned off.
func SourceURL() string {
	u := os.Getenv("DIXIE_FEEDPACK_URL")
	if u == "" {
		var s Settings
		if b, err := os.ReadFile(filepath.Join(paths.Config(), "feedpack.json")); err == nil {
			json.Unmarshal(b, &s)
		}
		u = s.URL
	}
	u = strings.TrimSpace(u)
	if u == "" {
		u = DefaultSource
	}
	if u == "off" {
		return ""
	}
	if !strings.HasSuffix(u, "/") {
		u += "/"
	}
	return u
}

// Sig is the .json.sig file.
type Sig struct {
	KeyID     string `json:"key_id"`
	Signature string `json:"signature"`
}

// SignFile signs a list's bytes with the key file (`dixie update keygen`) and returns the .sig file's content.
// The list must parse as a pack with a version; the signature is checked before it is returned.
func SignFile(list []byte, keyFile string) ([]byte, *Pack, error) {
	p, err := Parse(list)
	if err != nil {
		return nil, nil, err
	}
	if p.Version < 1 || p.Updated == "" {
		return nil, nil, errors.New("feed pack: a published list needs a version (1 or more) and an updated date")
	}
	keyID, priv, err := update.LoadKey(keyFile)
	if err != nil {
		return nil, nil, err
	}
	env := update.Sign(list, keyID, priv)
	if _, err := update.VerifyRaw(env, map[string]update.PublicKey{keyID: update.PublicOf(priv)}); err != nil {
		return nil, nil, err
	}
	b, _ := json.MarshalIndent(Sig{KeyID: env.KeyID, Signature: env.Signature}, "", "  ")
	return append(b, '\n'), p, nil
}

// verifyList checks the list's signature against keys, then the pack it holds (for this area, with a version).
func verifyList(area string, list, sig []byte, keys map[string]update.PublicKey) (*Pack, error) {
	var s Sig
	if err := json.Unmarshal(sig, &s); err != nil {
		return nil, fmt.Errorf("%w (the signature file is not readable)", update.ErrBadSignature)
	}
	if _, err := update.VerifyRaw(update.Envelope{Payload: string(list), KeyID: s.KeyID, Signature: s.Signature}, keys); err != nil {
		return nil, err
	}
	p, err := Parse(list)
	if err != nil {
		return nil, err
	}
	if p.Area != area {
		return nil, fmt.Errorf("the list is for %q, not %q", p.Area, area)
	}
	if p.Version < 1 {
		return nil, errors.New("the list has no version")
	}
	return p, nil
}

// meta is cache/feedpack/<area>.meta.json: what the last checks found.
type meta struct {
	URL          string    `json:"url,omitempty"`
	ETag         string    `json:"etag,omitempty"`    // of the cached list
	Checked      time.Time `json:"checked,omitempty"` // the last check, whatever it found
	Fetched      time.Time `json:"fetched,omitempty"` // the last time a new list was downloaded and verified
	Problem      string    `json:"problem,omitempty"` // what went wrong in the last check ("" = nothing)
	BadSignature bool      `json:"bad_signature,omitempty"`
	Missing      bool      `json:"missing,omitempty"` // the source has no list for the area (HTTP 404)
}

// CacheDir is cache/feedpack.
func CacheDir() string { return paths.CacheSub("feedpack") }

func cacheFile(area, suffix string) string { return filepath.Join(CacheDir(), area+suffix) }

var fetchMu sync.Mutex

func loadMeta(area string) meta {
	var m meta
	if b, err := os.ReadFile(cacheFile(area, ".meta.json")); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

func writeAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func saveMeta(area string, m meta) error {
	b, _ := json.MarshalIndent(m, "", "  ")
	return writeAtomic(cacheFile(area, ".meta.json"), b)
}

// cached is the verified cached list (nil when there is none, or it no longer verifies).
func cached(area string, keys map[string]update.PublicKey) *Pack {
	list, err1 := os.ReadFile(cacheFile(area, ".json"))
	sig, err2 := os.ReadFile(cacheFile(area, ".json.sig"))
	if err1 != nil || err2 != nil {
		return nil
	}
	p, err := verifyList(area, list, sig, keys)
	if err != nil {
		return nil
	}
	return p
}

// Status is where an area's recommended list comes from, for the log and the News page's Sources tab.
type Status struct {
	Area         string
	Remote       bool   // the list from the source (else the compiled-in one)
	From         string // "GitHub", or the source's host
	Version      int
	Updated      string
	Checked      time.Time // zero: not checked yet
	Fetched      time.Time
	Off          bool   // updates turned off
	Reason       string // why the compiled-in list is in use ("" when Remote)
	Problem      string // the last check's problem, if any (shown even while an older verified list is in use)
	BadSignature bool
	None         bool // no list at all for this area
}

func sourceName(u string) string {
	pu, err := url.Parse(u)
	if err != nil || pu.Host == "" {
		return "the configured address"
	}
	h := strings.ToLower(pu.Hostname())
	if h == "raw.githubusercontent.com" || h == "github.com" || strings.HasSuffix(h, ".github.io") {
		return "GitHub"
	}
	return h
}

// Line is the Sources tab's sentence: "Recommended list: version 3, updated 2026-12-04, from GitHub (checked
// 2026-12-05 14:02 UTC)." or the compiled-in list and why.
func (s Status) Line() string {
	if s.None {
		return ""
	}
	when := func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
	var b strings.Builder
	fmt.Fprintf(&b, "Recommended list: version %d", s.Version)
	if s.Updated != "" {
		fmt.Fprintf(&b, ", updated %s", s.Updated)
	}
	if s.Remote {
		fmt.Fprintf(&b, ", from %s", s.From)
		if !s.Checked.IsZero() {
			fmt.Fprintf(&b, " (checked %s)", when(s.Checked))
		}
		b.WriteString(".")
		if s.Problem != "" {
			fmt.Fprintf(&b, " The last check failed: %s.", s.Problem)
		}
		return b.String()
	}
	fmt.Fprintf(&b, ", built into the app (%s", s.Reason)
	if !s.Checked.IsZero() && !s.Off {
		fmt.Fprintf(&b, "; checked %s", when(s.Checked))
	}
	b.WriteString(").")
	return b.String()
}

// Current is the area's recommended list and where it comes from: the verified list from the source when it
// is there and not older than the compiled-in one, else the compiled-in one (nil when the area has neither).
func Current(area string) (*Pack, Status) {
	b := builtinFn(area)
	st := Status{Area: area}
	base := SourceURL()
	m := loadMeta(area)
	st.Checked, st.Fetched, st.Problem, st.BadSignature = m.Checked, m.Fetched, m.Problem, m.BadSignature
	builtin := func(reason string) (*Pack, Status) {
		st.Remote, st.Reason = false, reason
		if b == nil {
			st.None = true
			return nil, st
		}
		st.Version, st.Updated = b.Version, b.Updated
		if st.Updated == "" {
			st.Updated = b.Revision
		}
		return b, st
	}
	if base == "" {
		st.Off, st.Problem, st.BadSignature = true, "", false
		return builtin("updates from GitHub are turned off")
	}
	st.From = sourceName(base)
	c := cached(area, Keys())
	switch {
	case c != nil && b != nil && c.Version < b.Version:
		return builtin(fmt.Sprintf("the list from %s is version %d, older than this one", st.From, c.Version))
	case c != nil:
		st.Remote, st.Version, st.Updated = true, c.Version, c.Updated
		return c, st
	case m.BadSignature:
		return builtin(fmt.Sprintf("the list from %s failed its signature check and was not used: %s", st.From, m.Problem))
	case m.Missing:
		return builtin(fmt.Sprintf("%s has no list for this area", st.From))
	case m.Problem != "":
		return builtin(fmt.Sprintf("the list from %s could not be used: %s", st.From, m.Problem))
	case m.Checked.IsZero():
		return builtin("not checked yet")
	}
	return builtin("no list from " + st.From)
}

// For is the area's recommended list (Current without the status).
func For(area string) *Pack {
	p, _ := Current(area)
	return p
}

// ErrOff: updates are turned off.
var ErrOff = errors.New("recommended list updates are turned off")

// Fetch checks the source for the area's list (base: SourceURL(); keys: nil = Keys()). A new list that
// verifies is cached; one that does not is reported (and remembered for the status) but never used. It returns
// the status Current gives afterwards and whether a new list was downloaded.
func Fetch(ctx context.Context, area, base string, keys map[string]update.PublicKey) (Status, bool, error) {
	if base == "" {
		_, st := Current(area)
		return st, false, ErrOff
	}
	if keys == nil {
		keys = Keys()
	}
	fetchMu.Lock()
	changed, err := fetch(ctx, area, base, keys)
	fetchMu.Unlock()
	_, st := Current(area)
	return st, changed, err
}

func fetch(ctx context.Context, area, base string, keys map[string]update.PublicKey) (bool, error) {
	listURL := base + area + ".json"
	m := loadMeta(area)
	if m.URL != listURL { // another source: its ETag says nothing about this one
		m = meta{URL: listURL}
	}
	m.Checked = time.Now().UTC()
	fail := func(err error, badSig bool) (bool, error) {
		m.Problem, m.BadSignature, m.Missing = err.Error(), badSig, false
		saveMeta(area, m)
		return false, err
	}
	if err := update.AllowedURL(listURL); err != nil {
		return fail(err, false)
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	etag := m.ETag
	if cached(area, keys) == nil {
		etag = ""
	}
	list, newTag, code, err := get(ctx, listURL, etag)
	if err != nil {
		return fail(fmt.Errorf("could not reach %s: %w", sourceName(listURL), err), false)
	}
	switch code {
	case http.StatusNotModified:
		m.Problem, m.BadSignature, m.Missing = "", false, false
		return false, saveMeta(area, m)
	case http.StatusNotFound:
		m.Problem, m.BadSignature, m.Missing, m.ETag = "", false, true, ""
		os.Remove(cacheFile(area, ".json"))
		os.Remove(cacheFile(area, ".json.sig"))
		return false, saveMeta(area, m)
	case http.StatusOK:
	default:
		return fail(fmt.Errorf("%s answered HTTP %d", sourceName(listURL), code), false)
	}
	sig, _, code, err := get(ctx, listURL+".sig", "")
	if err != nil {
		return fail(fmt.Errorf("could not reach %s: %w", sourceName(listURL), err), false)
	}
	if code != http.StatusOK {
		return fail(fmt.Errorf("%w (no signature file: HTTP %d)", update.ErrBadSignature, code), true)
	}
	p, err := verifyList(area, list, sig, keys)
	if err != nil {
		return fail(err, errors.Is(err, update.ErrBadSignature))
	}
	if c := cached(area, keys); c != nil && p.Version < c.Version { // an old list served again: keep the newer one
		return fail(fmt.Errorf("%s served version %d, older than version %d already here", sourceName(listURL), p.Version, c.Version), false)
	}
	if err := writeAtomic(cacheFile(area, ".json.sig"), sig); err != nil {
		return fail(err, false)
	}
	if err := writeAtomic(cacheFile(area, ".json"), list); err != nil {
		return fail(err, false)
	}
	m.ETag, m.Fetched, m.Problem, m.BadSignature, m.Missing = newTag, m.Checked, "", false, false
	return true, saveMeta(area, m)
}

// get is one GET with the app's User-Agent (and If-None-Match): the body (at most 1 MB), the ETag, the status.
func get(ctx context.Context, u, etag string) ([]byte, string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", 0, err
	}
	req.Header.Set("User-Agent", UserAgent)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, "", 0, err
	}
	return b, resp.Header.Get("ETag"), resp.StatusCode, nil
}
