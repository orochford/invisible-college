package extract

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"  // register decoders for DecodeConfig
	_ "image/jpeg" //
	_ "image/png"  //
	"io"
	"math"
	"os"
	"strings"

	"github.com/rwcarlsen/goexif/exif"
	"github.com/rwcarlsen/goexif/tiff"
	_ "golang.org/x/image/bmp"  //
	_ "golang.org/x/image/tiff" //
	_ "golang.org/x/image/webp" //
)

// exifKeys are the tags media.image_metadata keeps, in its order.
var exifKeys = []exif.FieldName{exif.DateTimeOriginal, exif.DateTime, exif.Make, exif.Model, exif.Software,
	exif.Artist, exif.ImageDescription}

var pilFormat = map[string]string{"jpeg": "JPEG", "png": "PNG", "gif": "GIF", "tiff": "TIFF", "bmp": "BMP", "webp": "WEBP"}

// ImageMetadata is media.image_metadata: width, height and format as PIL names it (JPEG, MPO, PNG, TIFF...),
// the EXIF date, camera, software, artist and description tags, and "lat,lon" from GPS.
func ImageMetadata(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot identify image file %q: %w", path, err)
	}
	name := pilFormat[format]
	if name == "" {
		name = strings.ToUpper(format)
	}
	if name == "JPEG" && isMPO(data) {
		name = "MPO"
	}
	meta := map[string]any{"width": cfg.Width, "height": cfg.Height, "format": name}
	x := decodeExif(data, format)
	if x == nil {
		return meta, nil
	}
	for _, k := range exifKeys {
		tag, err := x.Get(k)
		if err != nil {
			continue
		}
		if v := strings.Trim(pilTagString(tag), "\x00 "); v != "" {
			meta[string(k)] = v
		}
	}
	lat, errLat := x.Get(exif.GPSLatitude)
	lon, errLon := x.Get(exif.GPSLongitude)
	if errLat == nil && errLon == nil {
		dl, ok1 := degrees(lat)
		dn, ok2 := degrees(lon)
		if ok1 && ok2 {
			if ref, err := x.Get(exif.GPSLatitudeRef); err == nil && pilTagString(ref) == "S" {
				dl = -dl
			}
			if ref, err := x.Get(exif.GPSLongitudeRef); err == nil && pilTagString(ref) == "W" {
				dn = -dn
			}
			meta["gps"] = pyF6(dl) + "," + pyF6(dn)
		}
	}
	return meta, nil
}

// decodeExif finds the EXIF block: JPEG APP1, TIFF itself, PNG eXIf chunk, WebP EXIF chunk.
func decodeExif(data []byte, format string) *exif.Exif {
	var src []byte
	switch format {
	case "jpeg", "tiff":
		src = data
	case "png":
		src = pngChunk(data, "eXIf")
	case "webp":
		src = riffChunk(data, "EXIF")
		src = bytes.TrimPrefix(src, []byte("Exif\x00\x00"))
	}
	if len(src) < 8 {
		return nil
	}
	x, err := exif.Decode(bytes.NewReader(src))
	if x == nil || (err != nil && exif.IsCriticalError(err)) {
		return nil
	}
	return x
}

// pilTagString is str() of the value PIL gives a tag: ASCII decoded as Latin-1 with one trailing NUL dropped;
// a BYTE/UNDEFINED value is bytes, so its repr.
func pilTagString(t *tiff.Tag) string {
	switch t.Type {
	case tiff.DTAscii:
		v := t.Val
		if bytes.HasSuffix(v, []byte{0}) {
			v = v[:len(v)-1]
		}
		r := make([]rune, len(v))
		for i, b := range v {
			r[i] = rune(b)
		}
		return string(r)
	case tiff.DTByte, tiff.DTUndefined:
		return pyBytesRepr(t.Val)
	}
	return t.String()
}

func pyBytesRepr(b []byte) string {
	q := byte('\'')
	if bytes.IndexByte(b, '\'') >= 0 && bytes.IndexByte(b, '"') < 0 {
		q = '"'
	}
	var sb strings.Builder
	sb.WriteString("b")
	sb.WriteByte(q)
	for _, c := range b {
		switch {
		case c == q || c == '\\':
			sb.WriteByte('\\')
			sb.WriteByte(c)
		case c == '\t':
			sb.WriteString(`\t`)
		case c == '\n':
			sb.WriteString(`\n`)
		case c == '\r':
			sb.WriteString(`\r`)
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&sb, `\x%02x`, c)
		default:
			sb.WriteByte(c)
		}
	}
	sb.WriteByte(q)
	return sb.String()
}

func degrees(t *tiff.Tag) (float64, bool) {
	if t.Count < 3 {
		return 0, false
	}
	var v [3]float64
	for i := 0; i < 3; i++ {
		n, d, err := t.Rat2(i)
		if err != nil {
			return 0, false
		}
		if d == 0 {
			v[i] = math.NaN() // PIL's IFDRational with a zero denominator
		} else {
			v[i] = float64(n) / float64(d)
		}
	}
	return v[0] + v[1]/60 + v[2]/3600, true
}

// pyF6 is f"{x:.6f}".
func pyF6(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return fmt.Sprintf("%.6f", f)
}

func pngChunk(data []byte, typ string) []byte {
	if len(data) < 8 {
		return nil
	}
	for p := 8; p+8 <= len(data); {
		n := int(binary.BigEndian.Uint32(data[p:]))
		t := string(data[p+4 : p+8])
		if n < 0 || p+8+n > len(data) {
			return nil
		}
		if t == typ {
			return data[p+8 : p+8+n]
		}
		p += 12 + n
	}
	return nil
}

func riffChunk(data []byte, typ string) []byte {
	if len(data) < 12 || string(data[:4]) != "RIFF" {
		return nil
	}
	for p := 12; p+8 <= len(data); {
		n := int(binary.LittleEndian.Uint32(data[p+4:]))
		if p+8+n > len(data) {
			return nil
		}
		if string(data[p:p+4]) == typ {
			return data[p+8 : p+8+n]
		}
		p += 8 + n + n%2
	}
	return nil
}

// isMPO is PIL's jpeg_factory test: an MPF APP2 segment announcing more than one image, unless an APP1 marks
// an Ultra HDR image.
func isMPO(data []byte) bool {
	r := bufio.NewReader(bytes.NewReader(data))
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil || hdr != [2]byte{0xff, 0xd8} {
		return false
	}
	mpf, hdr10 := false, false
	for {
		b, err := r.ReadByte()
		if err != nil {
			break
		}
		if b != 0xff {
			continue
		}
		m, err := r.ReadByte()
		if err != nil || m == 0xda || m == 0xd9 { // start of scan: no more markers to read
			break
		}
		if m == 0xff || m == 0x01 || (m >= 0xd0 && m <= 0xd7) {
			continue
		}
		var l [2]byte
		if _, err := io.ReadFull(r, l[:]); err != nil {
			break
		}
		n := int(binary.BigEndian.Uint16(l[:])) - 2
		if n < 0 {
			break
		}
		seg := make([]byte, n)
		if _, err := io.ReadFull(r, seg); err != nil {
			break
		}
		switch {
		case m == 0xe2 && bytes.HasPrefix(seg, []byte("MPF\x00")):
			mpf = mpfImages(seg[4:]) > 1
		case m == 0xe1 && bytes.Contains(seg, []byte(` hdrgm:Version="`)):
			hdr10 = true
		}
	}
	return mpf && !hdr10
}

// mpfImages reads NumberOfImages (tag 0xB001) from an MP index IFD.
func mpfImages(t []byte) int {
	if len(t) < 8 {
		return 0
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 0
	}
	off := int(bo.Uint32(t[4:]))
	if off+2 > len(t) {
		return 0
	}
	n := int(bo.Uint16(t[off:]))
	for i := 0; i < n; i++ {
		e := off + 2 + 12*i
		if e+12 > len(t) {
			return 0
		}
		if bo.Uint16(t[e:]) == 0xb001 {
			return int(bo.Uint32(t[e+8:]))
		}
	}
	return 0
}
