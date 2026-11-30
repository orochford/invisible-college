package news

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// pictures in formats we don't decode are named, not "unknown format": AVIF, HEIC, SVG, a web page in place of
// the picture (a bot check), garbage.
func TestThumbnailUnsupportedFormats(t *testing.T) {
	cases := map[string]string{
		"header.avif":   "an AVIF picture",
		"header.heic":   "a HEIC/HEIF picture",
		"drawing.svg":   "an SVG drawing",
		"botcheck.html": "a web page",
	}
	for file, want := range cases {
		data, err := os.ReadFile(filepath.Join("testdata", "pictures", file))
		if err != nil {
			t.Fatal(err)
		}
		_, err = Thumbnail(data)
		if !errors.Is(err, ErrUnsupportedImage) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", file, err, want)
		}
	}
	if _, err := Thumbnail([]byte("\x01\x02garbage")); !errors.Is(err, ErrUnsupportedImage) || !strings.Contains(err.Error(), "unknown format") {
		t.Errorf("garbage: %v", err)
	}
	// WebP (what CDNs send for our Accept header) still reads
	webp, err := os.ReadFile(filepath.Join("testdata", "card.webp"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Thumbnail(webp); err != nil && !errors.Is(err, ErrSmallImage) {
		t.Errorf("webp: %v", err)
	}
}

// a picture request asks for JPEG, PNG or WebP first; a CDN that negotiates then never sends AVIF. A server
// that sends AVIF anyway (or a web page) gets a note, and the card a tile.
func TestPictureAcceptHeader(t *testing.T) {
	ImageFetchPublicOnly = false
	t.Cleanup(func() { ImageFetchPublicOnly = true })
	avif, _ := os.ReadFile(filepath.Join("testdata", "pictures", "header.avif"))
	var mu sync.Mutex
	accepts := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		accepts[r.URL.Path] = r.Header.Get("Accept")
		mu.Unlock()
		switch r.URL.Path {
		case "/negotiated.jpg": // like imgix: AVIF to whoever lists it first, else what was asked for
			if strings.HasPrefix(r.Header.Get("Accept"), "image/avif") {
				w.Header().Set("Content-Type", "image/avif")
				w.Write(avif)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Write(testPNG(800, 450))
		case "/stubborn.jpg":
			w.Header().Set("Content-Type", "image/avif")
			w.Write(avif)
		case "/walled.jpg":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<!DOCTYPE html><html><body>Checking your browser</body></html>")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	pool := imgDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO rss_items(id, feed_id, guid, title, link, image, published) VALUES
		(1, 1, 'a', 'negotiated', NULL, $1 || '/negotiated.jpg', '2026-11-20'),
		(2, 1, 'b', 'stubborn', NULL, $1 || '/stubborn.jpg', '2026-11-19'),
		(3, 1, 'c', 'walled', NULL, $1 || '/walled.jpg', '2026-11-18')`, srv.URL); err != nil {
		t.Fatal(err)
	}
	f := &ImageFetcher{Cache: ImageCache{Dir: t.TempDir()}, HostGap: time.Millisecond}
	run, err := f.Run(ctx, pool, ImageOpts{Limit: 10})
	if err != nil || run.Cached != 1 || run.Failed != 2 {
		t.Fatalf("run %+v %v", run, err)
	}
	if got := accepts["/negotiated.jpg"]; got != "image/jpeg,image/png,image/webp;q=0.9,image/*;q=0.5" {
		t.Errorf("Accept %q", got)
	}
	if r := readImgRow(t, pool, 2); !strings.Contains(str(r.Note), "an AVIF picture") {
		t.Errorf("stubborn AVIF note %s", str(r.Note))
	}
	if r := readImgRow(t, pool, 3); !strings.HasPrefix(str(r.Note), NoteBlocked) || !strings.Contains(str(r.Note), "web page") {
		t.Errorf("walled note %s", str(r.Note))
	}
}

// a publisher that answers 403 is not asked again: not later in the same run (another item on the same site),
// not the next day (blocked items wait RetryDays like pages without a picture), never with another User-Agent.
func TestImageFetcher403NotRetried(t *testing.T) {
	ImageFetchPublicOnly = false
	t.Cleanup(func() { ImageFetchPublicOnly = true })
	var hits atomic.Int64
	var uas sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		uas.Store(r.Header.Get("User-Agent"), true)
		http.Error(w, "Access Denied", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	pool := imgDB(t)
	ctx := context.Background()
	pool.Exec(ctx, `INSERT INTO rss_items(id, feed_id, guid, title, link, published) VALUES
		(1, 1, 'a', 'one', $1 || '/story/1', '2026-11-20'), (2, 1, 'b', 'two', $1 || '/story/2', '2026-11-19')`, srv.URL)
	f := &ImageFetcher{Cache: ImageCache{Dir: t.TempDir()}, HostGap: time.Millisecond}
	run, err := f.Run(ctx, pool, ImageOpts{Limit: 10})
	if err != nil || run.Failed != 2 || hits.Load() != 1 {
		t.Fatalf("run %+v %v, %d requests (want 1: the site refused the first)", run, err, hits.Load())
	}
	for _, id := range []int64{1, 2} {
		if r := readImgRow(t, pool, id); !strings.HasPrefix(str(r.Note), NoteBlocked) {
			t.Errorf("item %d note %s", id, str(r.Note))
		}
	}
	pool.Exec(ctx, "UPDATE rss_items SET image_checked = now() - interval '2 days'")
	f2 := &ImageFetcher{Cache: f.Cache, HostGap: time.Millisecond}
	if run, _ := f2.Run(ctx, pool, ImageOpts{Limit: 10}); run.Checked != 0 || hits.Load() != 1 {
		t.Fatalf("asked again after 2 days: %+v, %d requests", run, hits.Load())
	}
	n := 0
	uas.Range(func(k, _ any) bool { n++; return k.(string) == UA })
	if n != 1 {
		t.Errorf("User-Agents used: %d", n)
	}
}

func TestItemSource(t *testing.T) {
	cases := []struct{ title, link, resolved, feedTitle, feedSite, host, name string }{
		{"Lights - The Outlet", "https://news.google.com/rss/articles/CBMi", "https://www.outlet.example/2026/x", "Google News: UAP", "https://news.google.com",
			"outlet.example", "The Outlet"}, // the publisher's logo, never Google's
		{"Lights - The Outlet", "https://news.google.com/rss/articles/CBMi", "", "Google News: UAP", "https://news.google.com",
			"", "The Outlet"},
		{"Story", "https://www.blog.example/post", "", "The Blog", "https://blog.example", "blog.example", "The Blog"},
		{"Story", "", "", "", "https://site.example/", "site.example", "site.example"},
	}
	for _, c := range cases {
		h, n := ItemSource(c.title, c.link, c.resolved, c.feedTitle, c.feedSite)
		if h != c.host || n != c.name {
			t.Errorf("%q %q: got %q %q, want %q %q", c.title, c.link, h, n, c.host, c.name)
		}
	}
}

func TestTileColorAndLetter(t *testing.T) {
	if TileColor("euronews.com") != TileColor("EURONEWS.com") || TileColor("euronews.com") == TileColor("earthsky.org") {
		t.Error("colour not deterministic per host")
	}
	for i, h := range []string{"a.example", "b.example", "c.example", "newsnationnow.com", "aaro.mil"} {
		c := TileColor(h)
		if l := 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B); l > 170 || l < 30 {
			t.Errorf("%d %s: luminance %.0f, white writing wouldn't read", i, h, l)
		}
	}
	for name, want := range map[string]string{"The Debrief": "D", "a UFO blog": "U", "  ": "?", "40 Below": "4", "Ъ News": "Ъ", "日本": "?"} {
		if got := TileLetter(name); got != want {
			t.Errorf("TileLetter(%q) = %q, want %q", name, got, want)
		}
	}
	a, b := RenderTile("EarthSky", "earthsky.org", nil), RenderTile("EarthSky", "earthsky.org", nil)
	if !bytes.Equal(a, b) {
		t.Error("tile not deterministic")
	}
	img, err := png.Decode(bytes.NewReader(a))
	if err != nil || img.Bounds().Dx() != TileW || img.Bounds().Dy() != TileH {
		t.Fatalf("tile: %v %v", err, img)
	}
	// the corner is the source's colour (lightened at the top), the centre of the box white or the letter
	bg := TileColor("earthsky.org")
	if c := color.RGBAModel.Convert(img.At(TileW/2, TileH-2)).(color.RGBA); absd(c.R, shade(bg, -0.10).R) > 3 {
		t.Errorf("bottom colour %v, want about %v", c, shade(bg, -0.10))
	}
	if len(a) > 64<<10 {
		t.Errorf("tile is %d bytes", len(a))
	}
}

func absd(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

func logoPNG(w, h int, blank bool) []byte {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	if !blank {
		for x := 0; x < w; x++ {
			for y := 0; y < h; y++ {
				if (x/(w/4)+y/(h/4))%2 == 0 {
					m.Set(x, y, color.NRGBA{200, 30, 30, 255})
				}
			}
		}
	}
	var b bytes.Buffer
	png.Encode(&b, m)
	return b.Bytes()
}

func TestUsableIcon(t *testing.T) {
	dec := func(b []byte) image.Image { m, _ := png.Decode(bytes.NewReader(b)); return m }
	white := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for i := range white.Pix {
		white.Pix[i] = 255
	}
	plain := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for i := 0; i < len(plain.Pix); i += 4 {
		copy(plain.Pix[i:], []byte{20, 90, 160, 255})
	}
	cases := []struct {
		name string
		img  image.Image
		ok   bool
	}{
		{"logo", dec(logoPNG(64, 64, false)), true},
		{"transparent", dec(logoPNG(64, 64, true)), false},
		{"white", white, false},
		{"one colour", plain, false},
		{"16px", dec(logoPNG(16, 16, false)), false},
	}
	for _, c := range cases {
		if err := UsableIcon(c.img); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// icoFile builds an .ico holding a 32-bit BMP and a 4-bit paletted BMP.
func icoFile() []byte {
	dib := func(w, h, bpp int) []byte {
		var b bytes.Buffer
		hdr := make([]byte, 40)
		binary.LittleEndian.PutUint32(hdr, 40)
		binary.LittleEndian.PutUint32(hdr[4:], uint32(w))
		binary.LittleEndian.PutUint32(hdr[8:], uint32(2*h))
		binary.LittleEndian.PutUint16(hdr[12:], 1)
		binary.LittleEndian.PutUint16(hdr[14:], uint16(bpp))
		b.Write(hdr)
		if bpp == 4 {
			for i := 0; i < 16; i++ {
				b.Write([]byte{byte(i * 16), 0, byte(255 - i*16), 0})
			}
		}
		stride := (w*bpp + 31) / 32 * 4
		for y := 0; y < h; y++ {
			row := make([]byte, stride)
			for x := 0; x < w; x++ {
				on := (x/8+y/8)%2 == 0
				if bpp == 32 {
					if on {
						copy(row[4*x:], []byte{30, 30, 200, 255}) // BGRA: red
					}
				} else if on {
					row[x/2] |= byte(5) << uint(4*(1-x%2))
				}
			}
			b.Write(row)
		}
		b.Write(make([]byte, (w+31)/32*4*h)) // mask: all opaque
		return b.Bytes()
	}
	big, small := dib(48, 48, 32), dib(16, 16, 4)
	var out bytes.Buffer
	out.Write([]byte{0, 0, 1, 0, 2, 0})
	entry := func(w int, bpp int, size, off int) {
		e := make([]byte, 16)
		e[0], e[1] = byte(w), byte(w)
		binary.LittleEndian.PutUint16(e[4:], 1)
		binary.LittleEndian.PutUint16(e[6:], uint16(bpp))
		binary.LittleEndian.PutUint32(e[8:], uint32(size))
		binary.LittleEndian.PutUint32(e[12:], uint32(off))
		out.Write(e)
	}
	entry(16, 4, len(small), 6+32)
	entry(48, 32, len(big), 6+32+len(small))
	out.Write(small)
	out.Write(big)
	return out.Bytes()
}

func TestDecodeICO(t *testing.T) {
	img, err := decodeIcon(icoFile())
	if err != nil || img.Bounds().Dx() != 48 {
		t.Fatalf("ico: %v %v", err, img)
	}
	if c := color.NRGBAModel.Convert(img.At(1, 47)).(color.NRGBA); c != (color.NRGBA{200, 30, 30, 255}) {
		t.Errorf("pixel %v", c)
	}
	if err := UsableIcon(img); err != nil {
		t.Errorf("usable: %v", err)
	}
	// PNG inside an .ico
	p := logoPNG(64, 64, false)
	var b bytes.Buffer
	b.Write([]byte{0, 0, 1, 0, 1, 0, 64, 64, 0, 0, 1, 0, 32, 0})
	binary.Write(&b, binary.LittleEndian, uint32(len(p)))
	binary.Write(&b, binary.LittleEndian, uint32(22))
	b.Write(p)
	if img, err := decodeIcon(b.Bytes()); err != nil || img.Bounds().Dx() != 64 {
		t.Errorf("png ico: %v", err)
	}
	for _, bad := range [][]byte{{0, 0, 1, 0, 1, 0}, {0, 0, 1, 0, 1, 0, 1, 1, 0, 0, 1, 0, 32, 0, 255, 255, 255, 255, 255, 255, 255, 255}} {
		if _, err := decodeIcon(bad); err == nil {
			t.Errorf("bad ico %v decoded", bad)
		}
	}
}

type logoSite struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func (s *logoSite) count(host string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[host]
}

// newLogoSite serves several sites under /<host>/...
func newLogoSite(t *testing.T) *logoSite {
	s := &logoSite{hits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		s.mu.Lock()
		s.hits[host]++
		s.mu.Unlock()
		page := func(body string) { w.Header().Set("Content-Type", "text/html"); fmt.Fprint(w, body) }
		pic := func(b []byte) { w.Header().Set("Content-Type", "image/png"); w.Write(b) }
		switch host + "/" + rest {
		case "good.example/":
			page(`<html><head><link rel="icon" href="/good.example/i16.png" sizes="16x16"><link rel="mask-icon" href="/m.svg">
				<link rel="apple-touch-icon" href="touch.png"></head><body>home</body></html>`)
		case "good.example/touch.png":
			pic(logoPNG(180, 180, false))
		case "blank.example/":
			page(`<html><head><link rel="icon" href="/blank.example/blank.png" sizes="64x64"></head></html>`)
		case "blank.example/blank.png":
			pic(logoPNG(64, 64, true)) // the empty white square
		case "blank.example/favicon.ico":
			pic(logoPNG(16, 16, false)) // too small
		case "ico.example/favicon.ico":
			w.Header().Set("Content-Type", "image/x-icon")
			w.Write(icoFile())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func testIcons(t *testing.T, s *logoSite) *IconCache {
	ImageFetchPublicOnly = false
	t.Cleanup(func() { ImageFetchPublicOnly = true })
	c := NewIconCache(t.TempDir())
	c.Fetch.HostGap = time.Millisecond
	// blocked.example is a server of its own (a refusal is remembered per server)
	var blockedHits atomic.Int64
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blockedHits.Add(1)
		s.mu.Lock()
		s.hits["blocked.example"]++
		s.mu.Unlock()
		http.Error(w, "Access Denied", http.StatusForbidden)
	}))
	t.Cleanup(blocked.Close)
	c.HomeURL = func(host string) string {
		if host == "blocked.example" {
			return blocked.URL + "/"
		}
		return s.URL + "/" + host + "/"
	}
	return c
}

// a site's logo is fetched once and kept; a blank or tiny one gives the initial; a site that refuses us is not
// asked again; everything is on this machine afterwards.
func TestIconCache(t *testing.T) {
	site := newLogoSite(t)
	c := testIcons(t, site)
	ctx := context.Background()

	if img := c.Get(ctx, "good.example"); img == nil || img.Bounds().Dx() != iconKeep {
		t.Fatalf("good: %v (%s)", img, c.Why("good.example"))
	}
	if n := site.count("good.example"); n != 2 { // the home page, then the apple-touch-icon
		t.Errorf("good: %d requests", n)
	}
	if img := c.Get(ctx, "blank.example"); img != nil || !strings.HasPrefix(c.Why("blank.example"), "none: ") {
		t.Errorf("blank: %v %q", img, c.Why("blank.example"))
	}
	if img := c.Get(ctx, "ico.example"); img == nil {
		t.Errorf("ico: none (%s)", c.Why("ico.example"))
	}
	if img := c.Get(ctx, "blocked.example"); img != nil || !strings.HasPrefix(c.Why("blocked.example"), NoteBlocked) ||
		site.count("blocked.example") != 1 {
		t.Errorf("blocked: %v %q, %d requests", img, c.Why("blocked.example"), site.count("blocked.example"))
	}
	if c.Get(ctx, "127.0.0.1") != nil || c.Get(ctx, "localhost") != nil {
		t.Error("an address that isn't a site name was fetched")
	}

	// again, and from a new cache on the same folder (a restart): nothing fetched
	before := map[string]int{}
	for _, h := range []string{"good.example", "blank.example", "ico.example", "blocked.example"} {
		before[h] = site.count(h)
	}
	c2 := NewIconCache(c.Dir)
	c2.HomeURL = c.HomeURL
	for h := range before {
		c.Get(ctx, h)
		c2.Get(ctx, h)
		if site.count(h) != before[h] {
			t.Errorf("%s fetched again", h)
		}
	}

	// tiles: the logo for good.example, the initial for the others; a tile is drawn once and kept
	good, final := c.Tile(ctx, "good.example", "Good News")
	letter := RenderTile("Good News", "good.example", nil)
	if !final || bytes.Equal(good, letter) {
		t.Error("good.example's tile has no logo")
	}
	if b, _ := c.Tile(ctx, "blank.example", "Blank Daily"); !bytes.Equal(b, RenderTile("Blank Daily", "blank.example", nil)) {
		t.Error("blank.example's tile isn't the initial")
	}
	if b, final := c.Tile(ctx, "", "Somewhere"); !final || !bytes.Equal(b, RenderTile("Somewhere", "Somewhere", nil)) {
		t.Error("no host: not the initial on the name's colour")
	}
	tiles, _ := filepath.Glob(filepath.Join(c.Dir, "tile-*.png"))
	if len(tiles) != 3 {
		t.Errorf("%d tiles kept", len(tiles))
	}
	if b, _ := c.Badge(ctx, "good.example", "Good News"); len(b) == 0 {
		t.Error("no badge")
	}

	// a site without a logo is asked again after RetryNone
	old := time.Now().Add(-31 * 24 * time.Hour)
	os.Chtimes(c.file("icon", tileKey("blank.example"), "none"), old, old)
	n := site.count("blank.example")
	c.Get(ctx, "blank.example")
	if site.count("blank.example") == n {
		_, known := c.Peek("blank.example")
		t.Errorf("blank.example not asked again after 31 days (%q, known %v)", c.Why("blank.example"), known)
	}
}

// a logo still being fetched when a page asks: the initial now (not kept), the logo for the next request.
func TestIconCacheSlowSite(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow.example/":
			<-release
			fmt.Fprint(w, `<link rel="icon" href="/slow.example/i.png" sizes="96x96">`)
		case "/slow.example/i.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(logoPNG(96, 96, false))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	c := testIcons(t, &logoSite{Server: srv, hits: map[string]int{}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	b, final := c.Tile(ctx, "slow.example", "Slow")
	if final || !bytes.Equal(b, RenderTile("Slow", "slow.example", nil)) {
		t.Fatalf("slow: final %v", final)
	}
	close(release)
	if img := c.Get(context.Background(), "slow.example"); img == nil {
		t.Fatalf("slow: no logo after waiting (%s)", c.Why("slow.example"))
	}
	if b2, final := c.Tile(context.Background(), "slow.example", "Slow"); !final || bytes.Equal(b2, b) {
		t.Error("slow: the logo didn't reach the tile")
	}
}

func TestPageIcons(t *testing.T) {
	page := `<head><link rel="shortcut icon" href="/favicon.ico"><link rel="icon" type="image/svg+xml" href="/i.svg">
		<link rel="icon" href="/i-192.png" sizes="192x192"><link rel="apple-touch-icon-precomposed" href="/t.png">
		<link rel="icon" href="/i-1024.png" sizes="1024x1024"><link rel="stylesheet" href="/s.css"></head><body><link rel="icon" href="/late.png">`
	got := PageIcons([]byte(page), "https://pub.example/")
	var urls []string
	for _, c := range got {
		urls = append(urls, strings.TrimPrefix(c.url, "https://pub.example"))
	}
	if strings.Join(urls, " ") != "/i-192.png /t.png /i-1024.png /favicon.ico" {
		t.Errorf("icons %v", urls)
	}
}
