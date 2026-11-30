package update

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// trustedKeys are the public keys that may sign latest.json, by key id. Add the release key here when Oliver
// makes it (docs/update-and-backup.md, "Release key"); keep the old one until every install has a build that
// knows the new one, then remove it.
//
// test-2026-11 is a TEST key, made on the dev box for the httptest feeds and dry runs. Its private half is in
// ~/.config/dixie/release-keys/ on that box only (mode 600), never in the repo. Remove it before the first real
// release.
var trustedKeys = map[string]string{
	"test-2026-11": "oRNI0xaXRenCDVdU1y/xBDB3RlpN1VvqvwIT4RwgUGU=",
	"release-2026-12": "j6Ypye1S2DUZgXtVRY1nzAoQUn3Ykbzb+jHV74Pysj4=",
}

// TrustedKeys decodes trustedKeys.
func TrustedKeys() map[string]ed25519.PublicKey {
	out := map[string]ed25519.PublicKey{}
	for id, s := range trustedKeys {
		if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
			out[id] = ed25519.PublicKey(b)
		}
	}
	return out
}

// KeyFile is a signing key as `dixie update keygen` writes it (mode 600).
type KeyFile struct {
	KeyID  string `json:"key_id"`
	Seed   string `json:"seed"`   // base64 of the 32-byte Ed25519 seed: the secret
	Public string `json:"public"` // base64 of the public key: goes into trustedKeys
}

// GenerateKey writes a new key to path (which must not exist; its folder is made with mode 700) and returns the
// public half, base64. The private half is only ever in the file.
func GenerateKey(path, keyID string) (string, error) {
	if keyID == "" {
		return "", errors.New("a key id is needed (e.g. release-2027-01)")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	kf := KeyFile{KeyID: keyID, Seed: base64.StdEncoding.EncodeToString(priv.Seed()),
		Public: base64.StdEncoding.EncodeToString(pub)}
	b, _ := json.MarshalIndent(kf, "", "  ")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return "", err
	}
	return kf.Public, f.Close()
}

// LoadKey reads a key file; it refuses one that others can read.
func LoadKey(path string) (string, ed25519.PrivateKey, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}
	if st.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		return "", nil, fmt.Errorf("%s is readable by others (mode %o): chmod 600 it", path, st.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	var kf KeyFile
	if err := json.Unmarshal(b, &kf); err != nil {
		return "", nil, fmt.Errorf("%s: %w", path, err)
	}
	seed, err := base64.StdEncoding.DecodeString(kf.Seed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return "", nil, fmt.Errorf("%s: not an Ed25519 key file", path)
	}
	return kf.KeyID, ed25519.NewKeyFromSeed(seed), nil
}

// PublicKey is an Ed25519 public key.
type PublicKey = ed25519.PublicKey

// PublicOf is priv's public half.
func PublicOf(priv ed25519.PrivateKey) PublicKey { return priv.Public().(ed25519.PublicKey) }
