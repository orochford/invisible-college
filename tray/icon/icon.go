// Package icon draws Invisible College's mark, the vesica eye, at any size: the app-icon tile (dock, installer,
// taskbar, favicon), the macOS menu-bar template glyph and the Windows tray glyph, plus a multi-size .ico.
//
// The geometry is the master SVG's (docs/brand/logo-dark.svg, a 64×64 view box): the eye's outline is two
// quadratic curves, (4,32) Q (32,6) (60,32) and back by (32,58); an iris ring r 11 at the centre, a pupil r 4.5,
// and a small star r 2.2 at (40.5,24.5). Every shape is a signed distance in those units; a pixel's coverage is
// taken from the distance at its centre, and from a 4×4 supersample where an edge crosses it.
package icon

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
)

// The colours: the dark theme's tokens (webassets/style.css) and the tile's navy.
var (
	Navy  = color.NRGBA{0x0e, 0x15, 0x22, 0xff} // the tile (--surface, dark)
	Edge  = color.NRGBA{0x22, 0x30, 0x4a, 0xff} // the tile's hairline edge
	Cyan  = color.NRGBA{0x4f, 0xd1, 0xe0, 0xff} // the outline (--accent, dark)
	Amber = color.NRGBA{0xff, 0xb5, 0x47, 0xff} // the ring and star (--accent-2, dark)
	Light = color.NRGBA{0xe2, 0xeb, 0xf4, 0xff} // the pupil (--ink, dark)
	black = color.NRGBA{0, 0, 0, 0xff}
)

// style is the mark's stroke weights: the master's, or bolder for small sizes, where the star goes.
type style struct {
	outline, ring, ringR, pupil float64
	star                        bool
}

var (
	master = style{outline: 3.4, ring: 2.4, ringR: 11, pupil: 4.5, star: true}
	bold   = style{outline: 4.6, ring: 3.4, ringR: 11, pupil: 5.2, star: true}
	// ≤ 18 px of mark: no star, and the iris a solid band round the pupil (a one-colour mark leaves the pupil a hole)
	small = style{outline: 5.4, ring: 6.4, ringR: 7.8, pupil: 4.6}
)

type vec struct{ x, y float64 }

func (a vec) sub(b vec) vec              { return vec{a.x - b.x, a.y - b.y} }
func (a vec) add(b vec) vec              { return vec{a.x + b.x, a.y + b.y} }
func (a vec) mul(k float64) vec          { return vec{a.x * k, a.y * k} }
func (a vec) dot(b vec) float64          { return a.x*b.x + a.y*b.y }
func (a vec) length() float64            { return math.Hypot(a.x, a.y) }
func clamp01(t float64) float64          { return math.Max(0, math.Min(1, t)) }
func cbrt(x float64) float64             { return math.Cbrt(x) }
func circle(p, c vec, r float64) float64 { return p.sub(c).length() - r }

// bezier is the distance from p to the quadratic curve A Q B C (the closest point from the cubic's roots).
func bezier(p, A, B, C vec) float64 {
	a := B.sub(A)
	b := A.sub(B.mul(2)).add(C)
	c := a.mul(2)
	d := A.sub(p)
	kk := 1 / b.dot(b)
	kx := kk * a.dot(b)
	ky := kk * (2*a.dot(a) + d.dot(b)) / 3
	kz := kk * d.dot(a)
	pp := ky - kx*kx
	q := kx*(2*kx*kx-3*ky) + kz
	h := q*q + 4*pp*pp*pp
	at := func(t float64) float64 { v := d.add(c.add(b.mul(t)).mul(t)); return v.dot(v) }
	if h >= 0 {
		h = math.Sqrt(h)
		t := clamp01(cbrt((h-q)/2) + cbrt((-h-q)/2) - kx)
		return math.Sqrt(at(t))
	}
	z := math.Sqrt(-pp)
	v := math.Acos(q/(pp*z*2)) / 3
	m, n := math.Cos(v), math.Sin(v)*math.Sqrt(3)
	return math.Sqrt(math.Min(at(clamp01((m+m)*z-kx)), at(clamp01((-n-m)*z-kx))))
}

var (
	left, right, top, bottom = vec{4, 32}, vec{60, 32}, vec{32, 6}, vec{32, 58}
	centre, star             = vec{32, 32}, vec{40.5, 24.5}
)

// lids is the distance to the eye's outline (both curves).
func lids(p vec) float64 {
	return math.Min(bezier(p, left, top, right), bezier(p, right, bottom, left))
}

// eye is the signed distance to the eye's shape (negative inside the outline).
func eye(p vec) float64 {
	d := lids(p)
	if p.x > 4 && p.x < 60 {
		u := (p.x - 4) / 56
		if math.Abs(p.y-32) < 52*u*(1-u) {
			return -d
		}
	}
	return d
}

// shape is a signed distance in the mark's units (negative inside).
type shape func(p vec) float64

func outline(s style) shape {
	return func(p vec) float64 { return math.Abs(lids(p)) - s.outline/2 }
}
func ring(s style) shape {
	return func(p vec) float64 { return math.Abs(circle(p, centre, s.ringR)) - s.ring/2 }
}
func pupil(s style) shape   { return func(p vec) float64 { return circle(p, centre, s.pupil) } }
func starDot(p vec) float64 { return circle(p, star, 2.2) }

// roundRect is the signed distance to a square from (x0,y0) of side w with corner radius r (mark units).
func roundRect(x0, y0, w, r float64) shape {
	h := w / 2
	cx, cy := x0+h, y0+h
	return func(p vec) float64 {
		qx, qy := math.Abs(p.x-cx)-h+r, math.Abs(p.y-cy)-h+r
		out := math.Hypot(math.Max(qx, 0), math.Max(qy, 0))
		return out + math.Min(math.Max(qx, qy), 0) - r
	}
}

// layer is a shape and its colour, painted over the layers before it.
type layer struct {
	s shape
	c color.NRGBA
}

// canvas maps pixels to the mark's units: unit = (pixel - off) / scale.
type canvas struct {
	n          int
	scale, off float64
}

// coverage of pixel (x, y) by s: the centre's distance decides it unless an edge is within a pixel, then 4×4 samples.
func (cv canvas) coverage(s shape, x, y int) float64 {
	unit := func(px, py float64) vec { return vec{(px - cv.off) / cv.scale, (py - cv.off) / cv.scale} }
	d := s(unit(float64(x)+.5, float64(y)+.5)) * cv.scale // in pixels
	if d > .75 {
		return 0
	}
	if d < -.75 {
		return 1
	}
	in := 0
	for j := 0; j < 4; j++ {
		for i := 0; i < 4; i++ {
			if s(unit(float64(x)+(float64(i)+.5)/4, float64(y)+(float64(j)+.5)/4)) <= 0 {
				in++
			}
		}
	}
	return float64(in) / 16
}

// paint composites the layers (straight alpha, "over") into an n×n image.
func (cv canvas) paint(layers []layer) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, cv.n, cv.n))
	for y := 0; y < cv.n; y++ {
		for x := 0; x < cv.n; x++ {
			var r, g, b, a float64 // premultiplied
			for _, l := range layers {
				k := cv.coverage(l.s, x, y) * float64(l.c.A) / 255
				if k == 0 {
					continue
				}
				r = float64(l.c.R)*k + r*(1-k)
				g = float64(l.c.G)*k + g*(1-k)
				b = float64(l.c.B)*k + b*(1-k)
				a = k + a*(1-k)
			}
			if a > 0 {
				img.SetNRGBA(x, y, color.NRGBA{uint8(r/a + .5), uint8(g/a + .5), uint8(b/a + .5), uint8(a*255 + .5)})
			}
		}
	}
	return img
}

// markLayers is the eye in the given colours (fill: the eye's inside, transparent when A is 0).
func markLayers(s style, fill, ln, ringC, pupilC color.NRGBA) []layer {
	var ls []layer
	if fill.A > 0 {
		ls = append(ls, layer{eye, fill})
	}
	ls = append(ls, layer{outline(s), ln}, layer{ring(s), ringC})
	if pupilC != ringC || s != small {
		ls = append(ls, layer{pupil(s), pupilC})
	}
	if s.star {
		ls = append(ls, layer{starDot, ringC})
	}
	return ls
}

// styleFor picks the weights for a mark drawn px pixels wide.
func styleFor(px float64) style {
	switch {
	case px <= 18:
		return small
	case px <= 40:
		return bold
	}
	return master
}

// fit is a canvas that draws the mark's ink (x 2..62 at the boldest) across frac of n pixels, centred.
func fit(n int, frac float64) canvas {
	w := float64(n) * frac
	scale := w / 60
	return canvas{n: n, scale: scale, off: float64(n)/2 - 32*scale}
}

// Tile is the app icon at n×n: the navy rounded square, edge to edge, with the mark in the dark theme's colours.
func Tile(n int) *image.NRGBA { return tile(n, 1, true) }

// MacTile is the tile on Apple's icon grid: the square is 824/1024 of the canvas, the rest transparent.
func MacTile(n int) *image.NRGBA { return tile(n, 824.0/1024, true) }

// AppleTouch is the square, opaque tile iOS wants (it rounds the corners itself).
func AppleTouch(n int) *image.NRGBA { return tile(n, 1, false) }

func tile(n int, body float64, rounded bool) *image.NRGBA {
	side := float64(n) * body
	markFrac := .70
	if side <= 40 {
		markFrac = .84 // a small tile is mostly mark, or the mark is a smudge
	}
	cv := fit(n, body*markFrac)
	// the square, in mark units
	x0 := (float64(n)-side)/2 - cv.off
	sq := side / cv.scale
	r := 0.0
	if rounded {
		r = sq * .225
	}
	box := roundRect(x0/cv.scale, x0/cv.scale, sq, r)
	hair := math.Max(1/cv.scale, sq/512) // a hairline: one pixel, or 2/1024 of a large tile
	inner := roundRect(x0/cv.scale+hair, x0/cv.scale+hair, sq-2*hair, math.Max(r-hair, 0))
	ls := []layer{{box, Edge}, {inner, Navy}}
	if !rounded { // full bleed: no edge
		ls = ls[1:]
		ls[0].s = box
	}
	ls = append(ls, markLayers(styleFor(side*markFrac), color.NRGBA{}, Cyan, Amber, Light)...)
	return cv.paint(ls)
}

// TemplateGlyph is the macOS menu-bar glyph at n×n: black and alpha only, so the system tints it.
func TemplateGlyph(n int) *image.NRGBA {
	cv := fit(n, .98)
	return cv.paint(markLayers(styleFor(float64(n)), color.NRGBA{}, black, black, black))
}

// Glyph is the Windows tray glyph at n×n: the eye filled navy and drawn in the dark theme's colours, so it reads
// on a light taskbar (the dark eye) and a dark one (the cyan and amber).
func Glyph(n int) *image.NRGBA {
	cv := fit(n, .98)
	return cv.paint(markLayers(styleFor(float64(n)), Navy, Cyan, Amber, Light))
}

// PNG encodes an image.
func PNG(img image.Image) []byte {
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

// ICO packs PNG images (each square, at most 256 px) into one .ico; Windows picks the size it needs.
func ICO(imgs ...image.Image) []byte {
	var ico bytes.Buffer
	binary.Write(&ico, binary.LittleEndian, []uint16{0, 1, uint16(len(imgs))})
	off := 6 + 16*len(imgs)
	var data [][]byte
	for _, img := range imgs {
		p := PNG(img)
		n := img.Bounds().Dx()
		dim := byte(n)
		if n >= 256 {
			dim = 0 // 0 means 256
		}
		ico.Write([]byte{dim, dim, 0, 0})
		binary.Write(&ico, binary.LittleEndian, []uint16{1, 32})
		binary.Write(&ico, binary.LittleEndian, []uint32{uint32(len(p)), uint32(off)})
		off += len(p)
		data = append(data, p)
	}
	for _, p := range data {
		ico.Write(p)
	}
	return ico.Bytes()
}

// AppICO is the app icon for Windows (installer, shortcuts): the tile at 16, 24, 32, 48, 64 and 256 px.
func AppICO() []byte {
	var imgs []image.Image
	for _, n := range []int{16, 24, 32, 48, 64, 256} {
		imgs = append(imgs, Tile(n))
	}
	return ICO(imgs...)
}

// TrayICO is the Windows tray glyph at the notification area's sizes (16 at 100 % up to 32 at 200 %, and the
// 32-64 px the tray library loads by default).
func TrayICO() []byte {
	var imgs []image.Image
	for _, n := range []int{16, 20, 24, 32, 40, 48, 64} {
		imgs = append(imgs, Glyph(n))
	}
	return ICO(imgs...)
}
