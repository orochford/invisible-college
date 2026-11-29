// Package geo is the habitat context of the creatures module (cryptozoology, phase 2): land cover, distance to
// open water, tree cover, elevation, population density and protected-area membership at a report's point,
// sampled from GeoTIFF rasters (internal/geo/geotiff, pure Go) and shapefiles that are either on disk (files the
// user put in the area's geo folder) or read from the providers' servers a block at a time, for the report
// points only, through a bounded disk cache.
//
// Fetcher is also what the GBIF client (internal/gbif) uses: one HTTP client with the honest User-Agent, a pause
// between requests to each host, a disk cache with a size bound (oldest files evicted first), and a free-space
// check before anything is written. This box has filled its disk before: every write checks first.
package geo

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/internal/localmodels"
)

// UserAgent is sent on every request: who we are, no contact details.
const UserAgent = "dixie-flatline/0.1 (personal research tool)"

// ErrNotFound is a 404: a tile that does not exist (open ocean, for instance).
var ErrNotFound = errors.New("not found on the server")

// Fetcher gets files and byte ranges over HTTP through a disk cache.
type Fetcher struct {
	HTTP *http.Client
	// Dir is the cache folder; "" caches nothing (every call goes to the server)
	Dir string
	// MaxBytes bounds the cache: after a write, the oldest files go until it is under the bound (default 300 MB)
	MaxBytes int64
	// MinFree is the free disk space a write must leave (default 1 GB): below it the fetch fails
	MinFree int64
	// Interval is the pause between two requests to the same host (default 1 s)
	Interval time.Duration
	// Offline: never go to the network (cache and local files only)
	Offline bool

	mu       sync.Mutex
	last     map[string]time.Time
	requests int
	bytes    int64
	free     func(dir string) (int64, error) // tests
}

// NewFetcher is a fetcher caching in dir.
func NewFetcher(dir string) *Fetcher {
	return &Fetcher{HTTP: &http.Client{Timeout: 60 * time.Second}, Dir: dir}
}

// Requests and Bytes are what this fetcher has taken from the network so far.
func (f *Fetcher) Requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *Fetcher) Bytes() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bytes
}

func (f *Fetcher) maxBytes() int64 {
	if f.MaxBytes > 0 {
		return f.MaxBytes
	}
	return 300 << 20
}

func (f *Fetcher) minFree() int64 {
	if f.MinFree > 0 {
		return f.MinFree
	}
	return 1 << 30
}

// wait keeps the pause per host.
func (f *Fetcher) wait(ctx context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	iv := f.Interval
	if iv == 0 {
		iv = time.Second
	}
	f.mu.Lock()
	if f.last == nil {
		f.last = map[string]time.Time{}
	}
	next := f.last[u.Host].Add(iv)
	now := time.Now()
	if next.Before(now) {
		next = now
	}
	f.last[u.Host] = next
	f.requests++
	f.mu.Unlock()
	if d := time.Until(next); d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// CheckFree fails when writing need bytes into dir would leave less than MinFree.
func (f *Fetcher) CheckFree(dir string, need int64) error {
	free := f.free
	if free == nil {
		free = localmodels.FreeBytes
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	have, err := free(dir)
	if err != nil {
		return nil // no way to tell (an odd file system): go on, the cache bound still holds
	}
	if have-need < f.minFree() {
		return fmt.Errorf("not enough free disk space in %s: %d MB free, %d MB needed plus %d MB to keep free", dir,
			have>>20, need>>20, f.minFree()>>20)
	}
	return nil
}

func key(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// cached is a cache file's bytes when it exists and is younger than maxAge (0: any age).
func (f *Fetcher) cached(name string, maxAge time.Duration) ([]byte, bool) {
	if f.Dir == "" {
		return nil, false
	}
	p := filepath.Join(f.Dir, name)
	st, err := os.Stat(p)
	if err != nil || (maxAge > 0 && time.Since(st.ModTime()) > maxAge) {
		return nil, false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	now := time.Now()
	os.Chtimes(p, now, now) // recently used: evicted last
	return b, true
}

func (f *Fetcher) store(name string, b []byte) error {
	if f.Dir == "" {
		return nil
	}
	if err := f.CheckFree(f.Dir, int64(len(b))); err != nil {
		return err
	}
	tmp := filepath.Join(f.Dir, name+".part")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(f.Dir, name)); err != nil {
		return err
	}
	return f.Evict()
}

// Evict removes the least recently used cache files until the cache is under MaxBytes (to 80% of it).
func (f *Fetcher) Evict() error {
	if f.Dir == "" {
		return nil
	}
	ents, err := os.ReadDir(f.Dir)
	if err != nil {
		return err
	}
	type fi struct {
		path string
		size int64
		mod  time.Time
	}
	var files []fi
	var total int64
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fi{filepath.Join(f.Dir, e.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= f.maxBytes() {
		return nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, x := range files {
		if total <= f.maxBytes()*8/10 {
			break
		}
		if os.Remove(x.path) == nil {
			total -= x.size
		}
	}
	return nil
}

// CacheSize is the cache's size on disk.
func (f *Fetcher) CacheSize() int64 {
	var total int64
	ents, _ := os.ReadDir(f.Dir)
	for _, e := range ents {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			total += info.Size()
		}
	}
	return total
}

func (f *Fetcher) do(ctx context.Context, rawURL string, hdr map[string]string, limit int64) (*http.Response, []byte, error) {
	if f.Offline {
		return nil, nil, fmt.Errorf("offline: %s is not in the cache", rawURL)
	}
	if err := f.wait(ctx, rawURL); err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	hc := f.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return resp, nil, ErrNotFound
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return resp, nil, fmt.Errorf("%s: HTTP %d %s", rawURL, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp, nil, err
	}
	if int64(len(b)) > limit {
		return resp, nil, fmt.Errorf("%s: larger than %d MB", rawURL, limit>>20)
	}
	f.mu.Lock()
	f.bytes += int64(len(b))
	f.mu.Unlock()
	return resp, b, nil
}

// Get is a whole response body (at most limit bytes), from the cache when it is younger than maxAge. A 404 is
// remembered too (as an empty marker), so a missing tile is asked for once.
func (f *Fetcher) Get(ctx context.Context, rawURL string, maxAge time.Duration, limit int64) ([]byte, error) {
	name := key(rawURL)
	if b, ok := f.cached(name, maxAge); ok {
		return b, nil
	}
	if _, ok := f.cached(name+".404", maxAge); ok {
		return nil, ErrNotFound
	}
	_, b, err := f.do(ctx, rawURL, nil, limit)
	if errors.Is(err, ErrNotFound) {
		f.store(name+".404", nil)
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if err := f.store(name, b); err != nil {
		return nil, err
	}
	return b, nil
}

// chunk is the unit of range reads (and of their cache files).
const chunk = 64 << 10

// Remote is a file on a server read by HTTP range requests, chunk by chunk through the cache: an io.ReaderAt
// for the GeoTIFF reader.
type Remote struct {
	f    *Fetcher
	url  string
	size int64 // -1 until a response said
	mu   sync.Mutex
}

// Remote opens a file on a server for range reads.
func (f *Fetcher) Remote(rawURL string) *Remote { return &Remote{f: f, url: rawURL, size: -1} }

func (r *Remote) chunkAt(ctx context.Context, i int64) ([]byte, error) {
	name := key(r.url) + "." + strconv.FormatInt(i, 10)
	if b, ok := r.f.cached(name, 0); ok {
		return b, nil
	}
	if _, ok := r.f.cached(key(r.url)+".404", 0); ok {
		return nil, ErrNotFound
	}
	resp, b, err := r.f.do(ctx, r.url, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", i*chunk, (i+1)*chunk-1)}, chunk*2)
	if errors.Is(err, ErrNotFound) {
		r.f.store(key(r.url)+".404", nil)
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("%s: the server does not answer range requests (HTTP %d)", r.url, resp.StatusCode)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if j := strings.LastIndexByte(cr, '/'); j >= 0 {
			if n, err := strconv.ParseInt(cr[j+1:], 10, 64); err == nil {
				r.mu.Lock()
				r.size = n
				r.mu.Unlock()
			}
		}
	}
	if err := r.f.store(name, b); err != nil {
		return nil, err
	}
	return b, nil
}

// ReadAt reads len(p) bytes at off (io.EOF when the file ends first).
func (r *Remote) ReadAt(p []byte, off int64) (int, error) {
	ctx := context.Background()
	n := 0
	for n < len(p) {
		pos := off + int64(n)
		i := pos / chunk
		b, err := r.chunkAt(ctx, i)
		if err != nil {
			return n, err
		}
		in := pos - i*chunk
		if in >= int64(len(b)) {
			return n, io.EOF
		}
		c := copy(p[n:], b[in:])
		n += c
		if int64(len(b)) < chunk && n < len(p) {
			return n, io.EOF
		}
	}
	return n, nil
}
