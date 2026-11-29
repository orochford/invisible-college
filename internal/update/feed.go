// Package update is the packaged app's update check and hand-over (docs/update-and-backup.md).
//
// The feed, latest.json, is a signed envelope: {"payload": "<the JSON text>", "key_id": "...", "signature":
// "<base64 Ed25519 signature of the payload's bytes>"}. The payload names the version and, per platform, the
// installer's URL, size and sha256. The public keys that may sign it are compiled in (keys.go), so the feed is
// trusted even while the installers themselves are unsigned. Nothing updates on its own: the tray asks
// `dixie update check`, shows "Update to X", and only a click runs `dixie update download` and `install`.
package update

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
)

// Envelope is latest.json as published.
type Envelope struct {
	Payload   string `json:"payload"`
	KeyID     string `json:"key_id"`
	Signature string `json:"signature"`
}

// Asset is one platform's installer.
type Asset struct {
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Payload is the signed content.
type Payload struct {
	Product  string           `json:"product"` // "invisible-college": a feed for another product is refused
	Version  string           `json:"version"`
	Released string           `json:"released,omitempty"`
	NotesURL string           `json:"notes_url,omitempty"`
	PageURL  string           `json:"page_url,omitempty"` // where a person can download it by hand
	Assets   map[string]Asset `json:"assets"`             // "windows-amd64", "darwin-arm64", "darwin-amd64"
}

// Product is the feed's product name.
const Product = "invisible-college"

// Platform is this build's asset key.
func Platform() string { return runtime.GOOS + "-" + runtime.GOARCH }

// ErrBadSignature is returned for a feed no trusted key signed.
var ErrBadSignature = errors.New("the update feed's signature does not verify against a trusted key")

// Sign makes the envelope for payload with priv.
func Sign(payload []byte, keyID string, priv ed25519.PrivateKey) Envelope {
	return Envelope{Payload: string(payload), KeyID: keyID,
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, payload))}
}

// Verify checks the envelope against keys (key id -> public key) and decodes its payload.
func Verify(e Envelope, keys map[string]ed25519.PublicKey) (Payload, error) {
	var p Payload
	raw, err := VerifyRaw(e, keys)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("update feed: %w", err)
	}
	if p.Product != Product {
		return p, fmt.Errorf("update feed is for %q, not %q", p.Product, Product)
	}
	if _, err := parseVersion(p.Version); err != nil {
		return p, err
	}
	return p, nil
}

// VerifyRaw checks the envelope's signature against keys and returns the signed payload's bytes (any signed
// index of the app: latest.json, the starter pack's starter.json).
func VerifyRaw(e Envelope, keys map[string]ed25519.PublicKey) ([]byte, error) {
	pub, ok := keys[e.KeyID]
	if !ok {
		return nil, fmt.Errorf("%w (unknown key %q)", ErrBadSignature, e.KeyID)
	}
	sig, err := base64.StdEncoding.DecodeString(e.Signature)
	if err != nil || !ed25519.Verify(pub, []byte(e.Payload), sig) {
		return nil, ErrBadSignature
	}
	return []byte(e.Payload), nil
}

// AllowedURL accepts https, and http only to this machine (tests, local feeds).
func AllowedURL(raw string) error { return allowedURL(raw) }

// version is a semantic version: major.minor.patch, then the pre-release identifiers (build metadata after "+"
// is ignored, as semver says).
type version struct {
	core [3]int
	pre  []string
}

func parseVersion(s string) (version, error) {
	var v version
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	core := s
	if i := strings.IndexByte(s, '-'); i >= 0 {
		core, v.pre = s[:i], strings.Split(s[i+1:], ".")
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return v, fmt.Errorf("not a version: %q", s)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, fmt.Errorf("not a version: %q", s)
		}
		v.core[i] = n
	}
	return v, nil
}

// Compare is -1, 0 or 1 as a is older than, the same as, or newer than b. A version that doesn't parse
// ("dev") is older than any that does.
func Compare(a, b string) int {
	va, ea := parseVersion(a)
	vb, eb := parseVersion(b)
	switch {
	case ea != nil && eb != nil:
		return 0
	case ea != nil:
		return -1
	case eb != nil:
		return 1
	}
	for i := 0; i < 3; i++ {
		if va.core[i] != vb.core[i] {
			return sign(va.core[i] - vb.core[i])
		}
	}
	// a release is newer than its pre-releases
	switch {
	case len(va.pre) == 0 && len(vb.pre) == 0:
		return 0
	case len(va.pre) == 0:
		return 1
	case len(vb.pre) == 0:
		return -1
	}
	for i := 0; i < len(va.pre) && i < len(vb.pre); i++ {
		x, y := va.pre[i], vb.pre[i]
		nx, ex := strconv.Atoi(x)
		ny, ey := strconv.Atoi(y)
		switch {
		case ex == nil && ey == nil:
			if nx != ny {
				return sign(nx - ny)
			}
		case ex == nil:
			return -1 // numeric identifiers sort before alphanumeric ones
		case ey == nil:
			return 1
		default:
			if c := strings.Compare(x, y); c != 0 {
				return c
			}
		}
	}
	return sign(len(va.pre) - len(vb.pre))
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}
