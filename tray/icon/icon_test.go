package icon

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/png"
	"testing"
)

func alpha(img *image.NRGBA, x, y int) uint8 { return img.NRGBAAt(x, y).A }

// at maps a point of the mark (64-unit view box) to a pixel of an n-px glyph (fit(n, .98)).
func at(n int, ux, uy float64) (int, int) {
	cv := fit(n, .98)
	return int(ux*cv.scale + cv.off), int(uy*cv.scale + cv.off)
}

func TestGlyphsAtEverySize(t *testing.T) {
	for _, n := range []int{16, 20, 22, 24, 32, 44, 64, 128} {
		for name, img := range map[string]*image.NRGBA{"template": TemplateGlyph(n), "glyph": Glyph(n)} {
			if img.Bounds().Dx() != n || img.Bounds().Dy() != n {
				t.Fatalf("%s %d: %v", name, n, img.Bounds())
			}
			// the eye's corners (the outline) are drawn, the canvas's corners are not
			for _, p := range [][2]float64{{6, 32}, {58, 32}} {
				if x, y := at(n, p[0], p[1]); alpha(img, x, y) < 128 {
					t.Errorf("%s %d: outline at %v is clear (%d)", name, n, p, alpha(img, x, y))
				}
			}
			if alpha(img, 0, 0) != 0 || alpha(img, n-1, n-1) != 0 {
				t.Errorf("%s %d: the corners are painted", name, n)
			}
			// the ring, left of the centre
			if x, y := at(n, 32-11, 32); alpha(img, x, y) < 128 {
				t.Errorf("%s %d: no ring", name, n)
			}
		}
		// the coloured glyph: a light pupil; the template: black only
		g := Glyph(n)
		if x, y := at(n, 32, 32); g.NRGBAAt(x, y) != Light && n >= 32 {
			t.Errorf("glyph %d: pupil %v", n, g.NRGBAAt(x, y))
		}
		tp := TemplateGlyph(n)
		for i := 0; i < len(tp.Pix); i += 4 {
			if tp.Pix[i]|tp.Pix[i+1]|tp.Pix[i+2] != 0 {
				t.Fatalf("template %d has colour", n)
			}
		}
	}
}

func TestTiles(t *testing.T) {
	for _, n := range []int{16, 32, 64, 128, 256, 512, 1024} {
		img := Tile(n)
		c := n / 2
		if p := img.NRGBAAt(c, c); p.R < 150 || p.G < 150 || p.B < 150 { // the pupil (a pixel or two at 16)
			t.Errorf("tile %d: centre %v", n, p)
		}
		if a := alpha(img, 0, 0); a > 64 { // a rounded corner
			t.Errorf("tile %d: corner alpha %d", n, a)
		}
		if got := img.NRGBAAt(n/2, n/8); got != Navy { // the square, above the eye
			t.Errorf("tile %d: body %v", n, got)
		}
		m := MacTile(n)
		if p := m.NRGBAAt(c, c); alpha(m, n/2, 0) != 0 || p.R < 150 || p.G < 140 { // the pupil, blended with the iris at 16
			t.Errorf("mac tile %d: margin %d, centre %v", n, alpha(m, n/2, 0), m.NRGBAAt(c, c))
		}
		if n >= 64 { // the outline's left corner: cyan, at 15 % of the tile (the mark is 70 % wide)
			x := int(float64(n) * .165)
			if got := img.NRGBAAt(x, c); got.R > 110 || got.G < 170 || got.B < 180 {
				t.Errorf("tile %d: outline at x=%d is %v", n, x, got)
			}
		}
	}
	a := AppleTouch(180)
	if alpha(a, 0, 0) != 255 {
		t.Error("the apple-touch-icon is not opaque")
	}
}

func TestICO(t *testing.T) {
	for name, b := range map[string][]byte{"app": AppICO(), "tray": TrayICO()} {
		var hdr [3]uint16
		binary.Read(bytes.NewReader(b), binary.LittleEndian, &hdr)
		if hdr[0] != 0 || hdr[1] != 1 || hdr[2] < 6 {
			t.Fatalf("%s: header %v", name, hdr)
		}
		for i := 0; i < int(hdr[2]); i++ {
			e := b[6+16*i:]
			size := binary.LittleEndian.Uint32(e[8:])
			off := binary.LittleEndian.Uint32(e[12:])
			img, err := png.Decode(bytes.NewReader(b[off : off+size]))
			if err != nil {
				t.Fatalf("%s entry %d: %v", name, i, err)
			}
			want := int(e[0])
			if want == 0 {
				want = 256
			}
			if img.Bounds().Dx() != want {
				t.Errorf("%s entry %d: %d px, the directory says %d", name, i, img.Bounds().Dx(), want)
			}
		}
	}
}
