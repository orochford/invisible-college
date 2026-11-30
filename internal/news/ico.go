package news

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
)

// Windows icons (favicon.ico): Go's standard library has no decoder, and most sites still serve one. An .ico holds
// several pictures; decodeICO takes the largest (then the deepest). Each is a PNG or a headerless BMP ("DIB") of
// twice its height: the colours, then a 1-bit transparency mask.

var errICO = errors.New("not an icon we can read")

func isICO(b []byte) bool {
	return len(b) >= 6 && b[0] == 0 && b[1] == 0 && (b[2] == 1 || b[2] == 2) && b[3] == 0 && b[4]|b[5] != 0
}

func decodeICO(b []byte) (image.Image, error) {
	if !isICO(b) {
		return nil, errICO
	}
	n := int(binary.LittleEndian.Uint16(b[4:]))
	best, bestArea, bestBPP := -1, 0, 0
	for i := 0; i < n && 6+16*(i+1) <= len(b); i++ {
		e := b[6+16*i:]
		w, h := int(e[0]), int(e[1])
		if w == 0 {
			w = 256
		}
		if h == 0 {
			h = 256
		}
		bpp := int(binary.LittleEndian.Uint16(e[6:]))
		if a := w * h; a > bestArea || (a == bestArea && bpp > bestBPP) {
			best, bestArea, bestBPP = i, a, bpp
		}
	}
	if best < 0 {
		return nil, errICO
	}
	e := b[6+16*best:]
	size, off := int(binary.LittleEndian.Uint32(e[8:])), int(binary.LittleEndian.Uint32(e[12:]))
	if off < 0 || size <= 0 || off > len(b) || size > len(b)-off {
		return nil, errICO
	}
	data := b[off : off+size]
	if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return png.Decode(bytes.NewReader(data))
	}
	return decodeDIB(data)
}

// decodeDIB reads an icon's BMP: BITMAPINFOHEADER, palette (8 bits or fewer), colour rows, mask rows; rows run
// bottom to top, each padded to 4 bytes.
func decodeDIB(d []byte) (image.Image, error) {
	if len(d) < 40 {
		return nil, errICO
	}
	hdr := int(binary.LittleEndian.Uint32(d))
	w := int(int32(binary.LittleEndian.Uint32(d[4:])))
	h := int(int32(binary.LittleEndian.Uint32(d[8:]))) / 2
	bpp := int(binary.LittleEndian.Uint16(d[14:]))
	comp := binary.LittleEndian.Uint32(d[16:])
	used := int(binary.LittleEndian.Uint32(d[32:]))
	if hdr < 40 || hdr > len(d) || w <= 0 || h <= 0 || w > 256 || h > 256 || (comp != 0 && comp != 3) {
		return nil, errICO
	}
	var pal []color.NRGBA
	p := hdr
	if bpp <= 8 {
		if bpp != 1 && bpp != 4 && bpp != 8 {
			return nil, errICO
		}
		if used <= 0 || used > 1<<bpp {
			used = 1 << bpp
		}
		if p+4*used > len(d) {
			return nil, errICO
		}
		for i := 0; i < used; i++ {
			c := d[p+4*i:]
			pal = append(pal, color.NRGBA{c[2], c[1], c[0], 255})
		}
		p += 4 * used
	} else if bpp != 24 && bpp != 32 {
		return nil, errICO
	}
	stride := (w*bpp + 31) / 32 * 4
	maskStride := (w + 31) / 32 * 4
	if p+stride*h > len(d) {
		return nil, errICO
	}
	mask := d[p+stride*h:]
	hasMask := len(mask) >= maskStride*h
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	anyAlpha := false
	for y := 0; y < h; y++ {
		row := d[p+stride*(h-1-y):]
		for x := 0; x < w; x++ {
			var c color.NRGBA
			switch bpp {
			case 32:
				c = color.NRGBA{row[4*x+2], row[4*x+1], row[4*x], row[4*x+3]}
				if c.A != 0 {
					anyAlpha = true
				}
			case 24:
				c = color.NRGBA{row[3*x+2], row[3*x+1], row[3*x], 255}
			default:
				per := 8 / bpp
				v := int(row[x/per]>>(uint(8-bpp)-uint(x%per*bpp))) & (1<<bpp - 1)
				if v < len(pal) {
					c = pal[v]
				}
			}
			img.SetNRGBA(x, y, c)
		}
	}
	// the mask says which pixels are transparent (a 32-bit icon with real alpha needs none)
	if hasMask && (bpp != 32 || !anyAlpha) {
		for y := 0; y < h; y++ {
			row := mask[maskStride*(h-1-y):]
			for x := 0; x < w; x++ {
				c := img.NRGBAAt(x, y)
				if row[x/8]&(0x80>>uint(x%8)) != 0 {
					c.A = 0
				} else {
					c.A = 255
				}
				img.SetNRGBA(x, y, c)
			}
		}
	}
	return img, nil
}
