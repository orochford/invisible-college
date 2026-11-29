package localmodels

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// HFBase is where models are downloaded from.
var HFBase = "https://huggingface.co"

// Fetch makes sure the model's file is in ModelDir with the pinned hash: downloaded from its repo (checked
// against SHA256), then patched when the model has a Patch (checked against PatchedSHA256). say gets progress
// lines (nil = quiet).
func Fetch(ctx context.Context, m *Model, say func(string)) error {
	if say == nil {
		say = func(string) {}
	}
	want := m.SHA256
	if m.Patch != nil {
		want = m.PatchedSHA256
	}
	if ok, _ := fileHas(m.Path(), want); ok {
		say(fmt.Sprintf("%s ok (%s)", m.File, want))
		return nil
	}
	if err := os.MkdirAll(ModelDir(), 0o755); err != nil {
		return err
	}
	if err := checkFree(ModelDir(), m.Size*2+64<<20); err != nil {
		return err
	}
	c := &http.Client{Timeout: 2 * time.Hour}
	dl := m.Path()
	if m.Patch != nil {
		dl = filepath.Join(ModelDir(), "."+m.RepoFile+".src")
	}
	if ok, _ := fileHas(dl, m.SHA256); !ok {
		url := HFBase + "/" + m.Repo + "/resolve/main/" + m.RepoFile
		say(fmt.Sprintf("downloading %s (%d MB)", url, m.Size>>20))
		if err := download(ctx, c, url, dl, m.SHA256); err != nil {
			return err
		}
	}
	if m.Patch == nil {
		say(fmt.Sprintf("%s ok (%s)", m.File, want))
		return nil
	}
	p := m.Patch
	g, err := readGGUF(dl)
	if err != nil {
		return fmt.Errorf("%s: %w", dl, err)
	}
	url := HFBase + "/" + p.Repo + "/resolve/" + p.Revision + "/" + p.File
	say(fmt.Sprintf("adding %d tensors from %s", len(p.Tensors), url))
	extra, err := safetensorsTensors(ctx, c, url, p.Tensors)
	if err != nil {
		return err
	}
	if err := writePatched(dl, m.Path(), g, p.KV, extra); err != nil {
		return err
	}
	if ok, got := fileHas(m.Path(), want); !ok {
		os.Remove(m.Path())
		return fmt.Errorf("%s: patched file has sha256 %s, expected %s", m.File, got, want)
	}
	os.Remove(dl)
	say(fmt.Sprintf("%s ok (%s)", m.File, want))
	return nil
}

func download(ctx context.Context, c *http.Client, url, dst, want string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	tmp := dst + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(tmp)
		return fmt.Errorf("%s: sha256 %s, expected %s", url, got, want)
	}
	return os.Rename(tmp, dst)
}

// fileHas reports whether path exists with this sha256 (and the hash it has).
func fileHas(path, want string) (bool, string) {
	f, err := os.Open(path)
	if err != nil {
		return false, ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, ""
	}
	got := hex.EncodeToString(h.Sum(nil))
	return got == want, got
}

// Status is one line per catalog model: present (hash checked) or missing.
func Status() []string {
	var out []string
	for _, name := range sortedNames() {
		m := Catalog[name]
		want := m.SHA256
		if m.Patch != nil {
			want = m.PatchedSHA256
		}
		st := "missing"
		if ok, got := fileHas(m.Path(), want); ok {
			st = "ok"
		} else if got != "" {
			st = "WRONG HASH " + got
		}
		out = append(out, fmt.Sprintf("%-32s %-6s %s  %s", m.Name, m.Kind, m.Path(), st))
	}
	return out
}
