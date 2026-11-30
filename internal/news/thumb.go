package news

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // decoders for image.Decode
	"image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"dixie/internal/paths"
)

// Card thumbnails: the picture is shrunk to fit ThumbW x ThumbH (never enlarged) and kept as a JPEG.
const (
	ThumbW       = 640
	ThumbH       = 480
	thumbQuality = 78
	// MaxThumbBytes caps one cached file; MaxSourcePixels refuses pictures that would take too much memory to
	// decode (a 12000 x 12000 PNG is half a gigabyte of pixels).
	MaxThumbBytes   = 400 << 10
	MaxSourcePixels = 40_000_000
	// pictures smaller than this are icons or tracking pixels, not a card picture
	minSourceW, minSourceH = 120, 80
)

// ErrSmallImage is a picture too small to be worth a card.
var ErrSmallImage = errors.New("picture too small for a card")

// ErrUnsupportedImage is a picture in a format we don't decode (AVIF, HEIC, SVG) or not a picture at all (a web
// page sent in its place). The card shows its source's tile instead.
var ErrUnsupportedImage = errors.New("not a picture we can read")

// sniffUnsupported names what data is when it is something Thumbnail can't read, or "".
func sniffUnsupported(data []byte) string {
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		switch brand := string(data[8:12]); brand {
		case "avif", "avis":
			return "an AVIF picture"
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1":
			return "a HEIC/HEIF picture"
		default:
			return "an ISO media file (" + strings.TrimSpace(brand) + ")"
		}
	}
	head := strings.ToLower(strings.TrimLeft(string(data[:min(len(data), 512)]), " \t\r\n\ufeff"))
	switch {
	case strings.HasPrefix(head, "<svg") || (strings.HasPrefix(head, "<?xml") && strings.Contains(head, "<svg")):
		return "an SVG drawing"
	case strings.HasPrefix(head, "<!doctype html") || strings.HasPrefix(head, "<html") || strings.HasPrefix(head, "<head") ||
		(strings.HasPrefix(head, "<") && strings.Contains(head, "<body")):
		return "a web page"
	case len(data) == 0:
		return "an empty answer"
	}
	return ""
}

// Thumbnail decodes a JPEG, PNG, GIF (first frame) or WebP picture and returns it as a card-sized JPEG.
// Transparent parts go white. AVIF is not decoded (the fetcher asks for JPEG, PNG or WebP first, and CDNs
// that negotiate send one of those); it, HEIC, SVG and web pages give ErrUnsupportedImage.
func Thumbnail(data []byte) ([]byte, error) {
	if what := sniffUnsupported(data); what != "" {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedImage, what)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: unknown format (starts %q)", ErrUnsupportedImage, data[:min(len(data), 8)])
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxSourcePixels {
		return nil, fmt.Errorf("picture too large (%dx%d %s)", cfg.Width, cfg.Height, format)
	}
	if cfg.Width < minSourceW || cfg.Height < minSourceH {
		return nil, ErrSmallImage
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("could not decode the %s picture: %w", format, err)
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w > ThumbW || h > ThumbH {
		scale := min(float64(ThumbW)/float64(w), float64(ThumbH)/float64(h))
		w, h = max(1, int(float64(w)*scale+0.5)), max(1, int(float64(h)*scale+0.5))
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Over, nil)
	var out bytes.Buffer
	for q := thumbQuality; ; q -= 15 {
		out.Reset()
		if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: q}); err != nil {
			return nil, err
		}
		if out.Len() <= MaxThumbBytes || q < 40 {
			break
		}
	}
	if out.Len() > MaxThumbBytes {
		return nil, fmt.Errorf("thumbnail still %d bytes", out.Len())
	}
	return out.Bytes(), nil
}

// ImageCache keeps the card thumbnails on disk (cache/news-images/<sha>.jpg), named by the picture's address so
// every research area shares one copy. Past MaxTotal bytes the oldest files go.
type ImageCache struct {
	Dir      string
	MaxTotal int64
}

// DefaultImageCacheBytes is the cache's size cap: some thousands of card pictures.
const DefaultImageCacheBytes = 200 << 20

// ImageCacheDir is where the app keeps them (a variable so tests point it at a temporary folder).
var ImageCacheDir = func() string { return paths.CacheSub("news-images") }

// DefaultImageCache is the app's cache.
func DefaultImageCache() ImageCache {
	return ImageCache{Dir: ImageCacheDir(), MaxTotal: DefaultImageCacheBytes}
}

var thumbNameRE = regexp.MustCompile(`^[0-9a-f]{40}\.jpg$`)

// ThumbName is the file name a picture address is cached under.
func ThumbName(imageURL string) string {
	sum := sha256.Sum256([]byte(imageURL))
	return hex.EncodeToString(sum[:20]) + ".jpg"
}

// Path is the file of a cached thumbnail, or "" for a name that isn't one of ours.
func (c ImageCache) Path(name string) string {
	if !thumbNameRE.MatchString(name) || c.Dir == "" {
		return ""
	}
	return filepath.Join(c.Dir, name)
}

// Has says whether a thumbnail is on disk.
func (c ImageCache) Has(name string) bool {
	p := c.Path(name)
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// Put stores a thumbnail for a picture address and returns its name; then trims the cache to its cap.
func (c ImageCache) Put(imageURL string, thumb []byte) (string, error) {
	if len(thumb) > MaxThumbBytes {
		return "", fmt.Errorf("thumbnail too large (%d bytes)", len(thumb))
	}
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return "", err
	}
	name := ThumbName(imageURL)
	tmp, err := os.CreateTemp(c.Dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	_, werr := tmp.Write(thumb)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return "", errors.Join(werr, cerr)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(c.Dir, name)); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	c.Evict(name)
	return name, nil
}

// Evict removes the oldest thumbnails (by modification time) until the cache is under 90% of its cap, keeping
// `keep` (the one just written).
func (c ImageCache) Evict(keep string) (removed int) {
	if c.MaxTotal <= 0 {
		return 0
	}
	ents, err := os.ReadDir(c.Dir)
	if err != nil {
		return 0
	}
	type f struct {
		name string
		size int64
		mod  int64
	}
	var files []f
	var total int64
	for _, e := range ents {
		if !thumbNameRE.MatchString(e.Name()) { // never a file another process is still writing
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, f{e.Name(), info.Size(), info.ModTime().UnixNano()})
		total += info.Size()
	}
	if total <= c.MaxTotal {
		return 0
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod < files[j].mod })
	for _, x := range files {
		if total <= c.MaxTotal*9/10 {
			break
		}
		if x.name == keep {
			continue
		}
		if os.Remove(filepath.Join(c.Dir, x.name)) == nil {
			total -= x.size
			removed++
		}
	}
	return removed
}
