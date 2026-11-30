package news

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	xhtml "golang.org/x/net/html"

	"dixie/internal/paths"
)

// Source tiles: the picture a news card shows when its article has none we can use (no picture, the publisher
// refused us, a format we can't read, or not looked for yet). Drawn here in pure Go at the card's 16:9: the
// site's logo (fetched once per site and kept in cache/news-tiles) in a white rounded square, or a big initial
// when the site has no usable logo, on a colour derived from the site's name, with the source's name below. So
// every card has a picture, served from this machine.

const (
	TileW, TileH = 640, 360
	// IconMin is the smallest logo used: a 16-pixel favicon blown up is a smudge, the initial reads better.
	IconMin      = 32
	iconKeep     = 128 // logos are kept at most this big
	iconMaxBytes = 1 << 20
	tileVersion  = "t1" // part of every tile's file name: bump when the drawing changes
)

// TileCacheDir is where logos and tiles are kept (a variable so tests point it at a temporary folder).
var TileCacheDir = func() string { return paths.CacheSub("news-tiles") }

// ItemSource is the site whose logo stands for an item and the name its card shows (news.html's source()):
// Google News items name their publisher at the end of the title ("... - Variety") and use the publisher's
// resolved link for the logo, never Google's.
func ItemSource(title, link, resolved, feedTitle, feedSite string) (host, name string) {
	gnews := isGNewsHost(HostOf(feedSite)) || isGNewsHost(HostOf(link))
	pub := ""
	if gnews {
		if m := pubSuffixRE.FindStringSubmatch(strings.TrimSpace(title)); m != nil {
			pub = strings.TrimSpace(m[2])
		}
	}
	host = HostOf(resolved)
	if host == "" && !gnews {
		host = HostOf(link)
		if host == "" {
			host = HostOf(feedSite)
		}
	}
	name = pub
	if name == "" {
		name = strings.TrimSpace(feedTitle)
	}
	if name == "" {
		name = host
	}
	return host, name
}

var pubSuffixRE = regexp.MustCompile(`^(.*\S)\s+[-–—]\s+([^-–—]{2,80})$`)

func isGNewsHost(h string) bool {
	return h == "news.google.com" || strings.HasSuffix(h, ".news.google.com")
}

// HostOf is a web address's host name, lower case, without "www.".
func HostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

var hostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}\.)+[a-z][a-z0-9-]{0,62}$`)

// validHost: a public-looking DNS name (no IP addresses, ports or single labels).
func validHost(h string) bool { return len(h) <= 253 && hostRE.MatchString(h) }

// TileColor is a source's background: a hue from its name (FNV), dark enough for white writing.
func TileColor(key string) color.RGBA {
	h := fnv.New32a()
	h.Write([]byte(strings.ToLower(key)))
	v := h.Sum32()
	return hsl(float64(v%360), 0.42+float64(v>>9%16)/100, 0.36+float64(v>>13%8)/100)
}

func hsl(h, s, l float64) color.RGBA {
	c := (1 - math.Abs(2*l-1)) * s
	x := c * (1 - math.Abs(math.Mod(h/60, 2)-1))
	m := l - c/2
	var r, g, b float64
	switch {
	case h < 60:
		r, g = c, x
	case h < 120:
		r, g = x, c
	case h < 180:
		g, b = c, x
	case h < 240:
		g, b = x, c
	case h < 300:
		r, b = x, c
	default:
		r, b = c, x
	}
	f := func(v float64) uint8 { return uint8(math.Round((v + m) * 255)) }
	return color.RGBA{f(r), f(g), f(b), 255}
}

// TileLetter is the initial drawn when a source has no logo ("The Debrief" -> "D").
func TileLetter(name string) string {
	n := strings.TrimSpace(name)
	for _, p := range []string{"the ", "a "} {
		if len(n) > len(p) && strings.EqualFold(n[:len(p)], p) {
			n = strings.TrimSpace(n[len(p):])
		}
	}
	for _, r := range n {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			r = unicode.ToUpper(r)
			if _, ok := boldFace(10).GlyphAdvance(r); ok {
				return string(r)
			}
			break
		}
	}
	return "?"
}

var (
	fontOnce sync.Once
	boldFont *opentype.Font
	facesMu  sync.Mutex
	faces    = map[float64]font.Face{}
)

func boldFace(size float64) font.Face {
	fontOnce.Do(func() {
		f, err := opentype.Parse(gobold.TTF)
		if err != nil {
			panic(err) // the embedded Go font always parses
		}
		boldFont = f
	})
	facesMu.Lock()
	defer facesMu.Unlock()
	if fc, ok := faces[size]; ok {
		return fc
	}
	fc, err := opentype.NewFace(boldFont, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingNone})
	if err != nil {
		panic(err)
	}
	faces[size] = fc
	return fc
}

// RenderTile draws a source tile (PNG, TileW x TileH): the logo (nil: the initial) in a white rounded square on
// the source's colour, the name below. key picks the colour (the host, or the name when there is none).
func RenderTile(name, key string, icon image.Image) []byte {
	bg := TileColor(key)
	img := image.NewRGBA(image.Rect(0, 0, TileW, TileH))
	top, bot := shade(bg, 0.10), shade(bg, -0.10)
	for y := 0; y < TileH; y++ {
		t := float64(y) / float64(TileH-1)
		c := color.RGBA{mix(top.R, bot.R, t), mix(top.G, bot.G, t), mix(top.B, bot.B, t), 255}
		draw.Draw(img, image.Rect(0, y, TileW, y+1), image.NewUniform(c), image.Point{}, draw.Src)
	}
	const box = 150
	bx, by := (TileW-box)/2, 69
	boxR := image.Rect(bx, by, bx+box, by+box)
	fillRounded(img, boxR.Add(image.Pt(0, 3)), 30, color.RGBA{0, 0, 0, 40}) // a soft shadow
	fillRounded(img, boxR, 30, color.RGBA{255, 255, 255, 255})
	if icon != nil {
		drawIcon(img, boxR.Inset(22), icon)
	} else {
		drawCentered(img, boxR, TileLetter(name), boldFace(96), bg)
	}
	label := fitText(strings.TrimSpace(name), boldFace(30), TileW-60)
	if label != "" {
		drawCentered(img, image.Rect(0, by+box+28, TileW, by+box+28+44), label, boldFace(30), color.RGBA{255, 255, 255, 255})
	}
	var out bytes.Buffer
	(&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&out, img)
	return out.Bytes()
}

// RenderBadge draws a small square logo (the source line's icon): the logo on white, or the initial on the
// source's colour.
func RenderBadge(name, key string, icon image.Image, size int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	if icon != nil {
		fillRounded(img, img.Bounds(), float64(size)/5, color.RGBA{255, 255, 255, 255})
		drawIcon(img, img.Bounds().Inset(size/10), icon)
	} else {
		fillRounded(img, img.Bounds(), float64(size)/5, TileColor(key))
		drawCentered(img, img.Bounds(), TileLetter(name), boldFace(float64(size)*0.62), color.RGBA{255, 255, 255, 255})
	}
	var out bytes.Buffer
	png.Encode(&out, img)
	return out.Bytes()
}

func mix(a, b uint8, t float64) uint8 { return uint8(math.Round(float64(a)*(1-t) + float64(b)*t)) }

func shade(c color.RGBA, by float64) color.RGBA {
	f := func(v uint8) uint8 {
		x := float64(v)
		if by > 0 {
			x += (255 - x) * by
		} else {
			x *= 1 + by
		}
		return uint8(math.Round(x))
	}
	return color.RGBA{f(c.R), f(c.G), f(c.B), 255}
}

// fillRounded paints a rounded rectangle, its corners anti-aliased.
func fillRounded(dst *image.RGBA, r image.Rectangle, radius float64, c color.RGBA) {
	mask := image.NewAlpha(r)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			cx := math.Max(float64(r.Min.X)+radius, math.Min(px, float64(r.Max.X)-radius))
			cy := math.Max(float64(r.Min.Y)+radius, math.Min(py, float64(r.Max.Y)-radius))
			d := math.Hypot(px-cx, py-cy) - radius
			a := math.Max(0, math.Min(1, 0.5-d))
			mask.SetAlpha(x, y, color.Alpha{uint8(a * 255)})
		}
	}
	draw.DrawMask(dst, r, image.NewUniform(c), image.Point{}, mask, r.Min, draw.Over)
}

// drawIcon scales a logo to fit the area (enlarging at most 3 times), centred.
func drawIcon(dst *image.RGBA, area image.Rectangle, icon image.Image) {
	b := icon.Bounds()
	scale := math.Min(float64(area.Dx())/float64(b.Dx()), float64(area.Dy())/float64(b.Dy()))
	scale = math.Min(scale, 3)
	w, h := int(float64(b.Dx())*scale+0.5), int(float64(b.Dy())*scale+0.5)
	x, y := area.Min.X+(area.Dx()-w)/2, area.Min.Y+(area.Dy()-h)/2
	xdraw.CatmullRom.Scale(dst, image.Rect(x, y, x+w, y+h), icon, b, xdraw.Over, nil)
}

// drawCentered writes text centred in r (by its ink, so a capital letter sits in the middle).
func drawCentered(dst *image.RGBA, r image.Rectangle, text string, face font.Face, c color.Color) {
	d := &font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: face}
	bounds, _ := d.BoundString(text)
	w := (bounds.Max.X - bounds.Min.X).Round()
	h := (bounds.Max.Y - bounds.Min.Y).Round()
	x := r.Min.X + (r.Dx()-w)/2 - bounds.Min.X.Round()
	y := r.Min.Y + (r.Dy()-h)/2 - bounds.Min.Y.Round()
	d.Dot = fixed.P(x, y)
	d.DrawString(text)
}

// fitText cuts text to fit maxW pixels, with an ellipsis.
func fitText(text string, face font.Face, maxW int) string {
	if font.MeasureString(face, text).Round() <= maxW {
		return text
	}
	r := []rune(text)
	for len(r) > 0 {
		r = r[:len(r)-1]
		s := strings.TrimRight(string(r), " ") + "…"
		if font.MeasureString(face, s).Round() <= maxW {
			return s
		}
	}
	return ""
}

// UsableIcon says why a logo can't stand for its site, or nil: too small, or blank on white (all transparent,
// all white, a white logo meant for a dark page, or one plain colour with nothing on it).
func UsableIcon(img image.Image) error {
	b := img.Bounds()
	if b.Dx() < IconMin || b.Dy() < IconMin {
		return fmt.Errorf("too small (%dx%d)", b.Dx(), b.Dy())
	}
	stepX, stepY := max(1, b.Dx()/64), max(1, b.Dy()/64)
	var n, marked float64
	var sum, sum2 float64
	for y := b.Min.Y; y < b.Max.Y; y += stepY {
		for x := b.Min.X; x < b.Max.X; x += stepX {
			r, g, bl, a := img.At(x, y).RGBA() // premultiplied, 16 bits
			// over white
			rr := float64(r>>8) + 255*(1-float64(a)/0xffff)
			gg := float64(g>>8) + 255*(1-float64(a)/0xffff)
			bb := float64(bl>>8) + 255*(1-float64(a)/0xffff)
			l := 0.299*rr + 0.587*gg + 0.114*bb
			sum += l
			sum2 += l * l
			n++
			if 255-rr > 24 || 255-gg > 24 || 255-bb > 24 {
				marked++
			}
		}
	}
	mean := sum / n
	sd := math.Sqrt(math.Max(0, sum2/n-mean*mean))
	switch {
	case marked/n < 0.03:
		return errors.New("blank on a white background")
	case sd < 6:
		return errors.New("one plain colour")
	}
	return nil
}

// decodeIcon reads a logo: an .ico, or any picture Go reads (PNG, GIF, JPEG, WebP). SVG and AVIF are not used.
func decodeIcon(data []byte) (image.Image, error) {
	if isICO(data) {
		return decodeICO(data)
	}
	if what := sniffUnsupported(data); what != "" {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedImage, what)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupportedImage, err)
	}
	if cfg.Width*cfg.Height > 4<<20 {
		return nil, errors.New("logo too large")
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

// IconCache fetches and keeps each site's logo: once per site, then from disk (icon-<sha>.png; or icon-<sha>.none
// saying why there is none, asked again after RetryNone, or after RetryErr when the site couldn't be reached).
// It also keeps the drawn tiles and badges. A site that refuses us (403) is not asked again until RetryNone.
type IconCache struct {
	Dir       string
	Fetch     *ImageFetcher // pace, public-addresses-only and the honest User-Agent, shared with the picture job
	RetryNone time.Duration
	RetryErr  time.Duration
	// HomeURL is a site's home page (tests point it at an httptest server); nil: https://<host>/.
	HomeURL func(host string) string

	mu       sync.Mutex
	inflight map[string]chan struct{}
}

// NewIconCache is a cache in dir with the default pace and retry times.
func NewIconCache(dir string) *IconCache {
	return &IconCache{Dir: dir, Fetch: &ImageFetcher{HostGap: DefaultHostGap}, RetryNone: 30 * 24 * time.Hour,
		RetryErr: 24 * time.Hour}
}

var (
	defaultIconsMu sync.Mutex
	defaultIcons   = map[string]*IconCache{}
)

// DefaultIconCache is the app's logo cache (one per folder in this process, so the web server and the picture
// job share their fetches).
func DefaultIconCache() *IconCache {
	dir := TileCacheDir()
	defaultIconsMu.Lock()
	defer defaultIconsMu.Unlock()
	if c := defaultIcons[dir]; c != nil {
		return c
	}
	c := NewIconCache(dir)
	defaultIcons[dir] = c
	return c
}

func tileKey(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:20])
}

func (c *IconCache) file(kind, key, ext string) string {
	return filepath.Join(c.Dir, kind+"-"+key+"."+ext)
}

// Peek is the logo on disk: (logo, true), (nil, true) when the site has none for now, (nil, false) when it
// hasn't been asked (or it is time to ask again).
func (c *IconCache) Peek(host string) (image.Image, bool) {
	if c == nil || c.Dir == "" || !validHost(host) {
		return nil, true
	}
	key := tileKey(host)
	if b, err := os.ReadFile(c.file("icon", key, "png")); err == nil {
		if img, err := png.Decode(bytes.NewReader(b)); err == nil {
			return img, true
		}
	}
	p := c.file("icon", key, "none")
	st, err := os.Stat(p)
	if err != nil {
		return nil, false
	}
	why, _ := os.ReadFile(p)
	retry := c.RetryNone
	if strings.HasPrefix(string(why), "error:") {
		retry = c.RetryErr
	}
	if time.Since(st.ModTime()) > retry {
		return nil, false
	}
	return nil, true
}

// Why is what the cache knows about a site's logo ("" when it has one or hasn't asked).
func (c *IconCache) Why(host string) string {
	b, _ := os.ReadFile(c.file("icon", tileKey(host), "none"))
	return string(b)
}

// Get is a site's logo, fetched now if it hasn't been (nil: none, use the initial). ctx bounds the wait, not
// the fetch: a fetch cut short by a page request goes on and is kept for the next one.
func (c *IconCache) Get(ctx context.Context, host string) image.Image {
	img, _ := c.get(ctx, host)
	return img
}

func (c *IconCache) get(ctx context.Context, host string) (image.Image, bool) {
	if img, known := c.Peek(host); known {
		return img, true
	}
	c.mu.Lock()
	if c.inflight == nil {
		c.inflight = map[string]chan struct{}{}
	}
	done, running := c.inflight[host]
	if !running {
		done = make(chan struct{})
		c.inflight[host] = done
		go func() {
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
			defer cancel()
			c.fetchAndStore(fctx, host)
			c.mu.Lock()
			delete(c.inflight, host)
			c.mu.Unlock()
			close(done)
		}()
	}
	c.mu.Unlock()
	select {
	case <-done:
		return c.Peek(host)
	case <-ctx.Done():
		return nil, false
	}
}

func (c *IconCache) fetchAndStore(ctx context.Context, host string) {
	img, why := c.fetch(ctx, host)
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return
	}
	key := tileKey(host)
	if img != nil {
		b := img.Bounds()
		if b.Dx() > iconKeep || b.Dy() > iconKeep {
			s := math.Min(float64(iconKeep)/float64(b.Dx()), float64(iconKeep)/float64(b.Dy()))
			small := image.NewNRGBA(image.Rect(0, 0, max(1, int(float64(b.Dx())*s+0.5)), max(1, int(float64(b.Dy())*s+0.5))))
			xdraw.CatmullRom.Scale(small, small.Bounds(), img, b, xdraw.Over, nil)
			img = small
		}
		var out bytes.Buffer
		if png.Encode(&out, img) == nil && writeAtomic(c.Dir, c.file("icon", key, "png"), out.Bytes()) == nil {
			os.Remove(c.file("icon", key, "none"))
			return
		}
		why = "error: could not store the logo"
	}
	writeAtomic(c.Dir, c.file("icon", key, "none"), []byte(clip(why, 300)))
}

func writeAtomic(dir, path string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// fetch looks for a site's logo: the icons its home page declares (largest first; apple-touch-icon is usually
// 180 pixels), then /apple-touch-icon.png and /favicon.ico. At most five requests; a refusal ends it.
// why is "none: ..." (looked, nothing usable), "blocked: ..." or "error: ..." (couldn't reach the site).
func (c *IconCache) fetch(ctx context.Context, host string) (image.Image, string) {
	f := c.Fetch
	if f == nil {
		f = &ImageFetcher{HostGap: DefaultHostGap}
		c.Fetch = f
	}
	home := "https://" + host + "/"
	if c.HomeURL != nil {
		home = c.HomeURL(host)
	}
	var cands []iconCand
	base := home
	resp, err := f.get(ctx, home, "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")
	switch {
	case IsBlocked(err):
		return nil, NoteBlocked + strings.TrimPrefix(err.Error(), "blocked: ")
	case err != nil:
		var he *PictureHTTPError
		if !errors.As(err, &he) { // DNS, connection, timeout: the site may be back tomorrow
			return nil, "error: " + err.Error()
		}
	default:
		head, _ := io.ReadAll(io.LimitReader(resp.Body, PageHeadBytes))
		resp.Body.Close()
		base = resp.Request.URL.String()
		cands = PageIcons(head, base)
	}
	seen := map[string]bool{}
	var tried []string
	for _, p := range []string{"apple-touch-icon.png", "favicon.ico"} { // the conventional places, on the site itself
		cands = append(cands, iconCand{home + p, 0})
	}
	n := 0
	for _, cd := range cands {
		if seen[cd.url] || n >= 5 {
			continue
		}
		seen[cd.url] = true
		n++
		img, err := c.fetchIcon(ctx, f, cd.url)
		if err == nil {
			return img, ""
		}
		if IsBlocked(err) {
			return nil, NoteBlocked + strings.TrimPrefix(err.Error(), "blocked: ")
		}
		if ctx.Err() != nil {
			return nil, "error: " + ctx.Err().Error()
		}
		tried = append(tried, err.Error())
	}
	return nil, "none: no usable logo (" + strings.Join(tried, "; ") + ")"
}

func (c *IconCache) fetchIcon(ctx context.Context, f *ImageFetcher, u string) (image.Image, error) {
	resp, err := f.get(ctx, u, "image/png,image/x-icon,image/vnd.microsoft.icon,"+PictureAccept)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); strings.Contains(ct, "html") {
		return nil, errors.New("a web page, not a logo")
	}
	if resp.ContentLength > iconMaxBytes {
		return nil, errors.New("logo too large")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, iconMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > iconMaxBytes {
		return nil, errors.New("logo too large")
	}
	img, err := decodeIcon(data)
	if err != nil {
		return nil, err
	}
	if err := UsableIcon(img); err != nil {
		return nil, err
	}
	return img, nil
}

type iconCand struct {
	url  string
	size int
}

// PageIcons lists the icons a page's head declares, largest first: <link rel="icon" | "shortcut icon" |
// "apple-touch-icon"> (not SVG or mask icons). A link without sizes counts as 180 pixels for apple-touch-icon,
// 32 for the others.
func PageIcons(page []byte, pageURL string) []iconCand {
	base, _ := url.Parse(pageURL)
	var out []iconCand
	z := xhtml.NewTokenizer(bytes.NewReader(page))
	for {
		tt := z.Next()
		if tt == xhtml.ErrorToken {
			break
		}
		if tt != xhtml.StartTagToken && tt != xhtml.SelfClosingTagToken {
			continue
		}
		name, hasAttr := z.TagName()
		if string(name) == "body" {
			break
		}
		if string(name) != "link" {
			continue
		}
		a := map[string]string{}
		for hasAttr {
			var k, v []byte
			k, v, hasAttr = z.TagAttr()
			a[strings.ToLower(string(k))] = strings.TrimSpace(string(v))
		}
		rel := " " + strings.ToLower(a["rel"]) + " "
		apple := strings.Contains(rel, " apple-touch-icon")
		if !apple && !strings.Contains(rel, " icon ") {
			continue
		}
		href := a["href"]
		lh := strings.ToLower(href)
		if href == "" || strings.HasPrefix(lh, "data:") || strings.Contains(lh, ".svg") || strings.Contains(strings.ToLower(a["type"]), "svg") {
			continue
		}
		size := 32
		if apple {
			size = 180
		}
		if s := strings.ToLower(a["sizes"]); s != "" {
			best := 0
			for _, part := range strings.Fields(s) {
				w, _, _ := strings.Cut(part, "x")
				if n, err := strconv.Atoi(w); err == nil && n > best {
					best = n
				}
			}
			if best > 0 {
				size = best
			}
		}
		if base == nil {
			continue
		}
		u, err := base.Parse(href)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		out = append(out, iconCand{u.String(), size})
	}
	// largest first, but a huge one (512+) after the 128-256 ones: it costs more to download for nothing
	rank := func(s int) int {
		if s > 300 {
			return 100 - s/100
		}
		return s
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i].size) > rank(out[j].size) })
	return out
}

// Tile is a source's tile (PNG). final is false when its logo is still being fetched (the initial is drawn
// meanwhile, not kept): the caller should not let it be cached long.
func (c *IconCache) Tile(ctx context.Context, host, name string) (data []byte, final bool) {
	return c.drawn(ctx, "tile", host, name, func(icon image.Image, key string) []byte { return RenderTile(name, key, icon) })
}

// Badge is a source's small square logo (PNG, 64 pixels) for the source line and the feeds list.
func (c *IconCache) Badge(ctx context.Context, host, name string) (data []byte, final bool) {
	return c.drawn(ctx, "badge", host, name, func(icon image.Image, key string) []byte { return RenderBadge(name, key, icon, 64) })
}

func (c *IconCache) drawn(ctx context.Context, kind, host, name string, render func(image.Image, string) []byte) ([]byte, bool) {
	host = strings.ToLower(strings.TrimSpace(host))
	name = strings.TrimSpace(name)
	if name == "" {
		name = host
	}
	colorKey := host
	if colorKey == "" {
		colorKey = name
	}
	var icon image.Image
	final := true
	if validHost(host) {
		icon, final = c.get(ctx, host)
	}
	state := "letter"
	if icon != nil {
		state = "icon"
	}
	key := tileKey(tileVersion, kind, host, name, state)
	p := c.file(kind, key, "png")
	if final {
		if b, err := os.ReadFile(p); err == nil {
			return b, true
		}
	}
	data := render(icon, colorKey)
	if final && c.Dir != "" && os.MkdirAll(c.Dir, 0o700) == nil {
		writeAtomic(c.Dir, p, data)
		// the other state's drawing (a logo arrived, or went) is no longer wanted
		other := "icon"
		if state == "icon" {
			other = "letter"
		}
		os.Remove(c.file(kind, tileKey(tileVersion, kind, host, name, other), "png"))
	}
	return data, final
}
