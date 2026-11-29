package localocr

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
	"testing"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

func TestToPGM(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	img.Set(0, 0, color.NRGBA{0, 0, 0, 255})
	img.Set(1, 0, color.NRGBA{0, 0, 0, 0}) // transparent: white
	var buf bytes.Buffer
	png.Encode(&buf, img)
	g0, err := decodeGray(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	out := pgm(g0)
	want := append([]byte("P5\n3 2\n255\n"), 0, 255, 255, 255, 255, 255)
	if !bytes.Equal(out, want) {
		t.Fatalf("%q", out)
	}
	g := image.NewGray(image.Rect(0, 0, 5, 1))
	g.Pix = []byte{255, 255, 0, 255, 255}
	b := gaussian(g, 1)
	if b.Pix[2] <= 0 || b.Pix[2] >= 255 || b.Pix[1] >= 255 || b.Pix[1] <= b.Pix[2] {
		t.Fatalf("blur %v", b.Pix)
	}
}

func TestFromTSV(t *testing.T) {
	tsv := "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		"5\t1\t1\t1\t1\t1\t0\t0\t1\t1\t96\tMEMO\n5\t1\t1\t1\t1\t2\t0\t0\t1\t1\t40\tfor\n" +
		"5\t1\t1\t1\t2\t1\t0\t0\t1\t1\t91\tthe\n4\t1\t2\t1\t1\t0\t0\t0\t1\t1\t-1\t\n" +
		"5\t1\t2\t1\t1\t1\t0\t0\t1\t1\t88\t.\n5\t1\t2\t1\t1\t2\t0\t0\t1\t1\t88\tRecord\n"
	text, score := fromTSV(tsv)
	if text != "MEMO for\nthe\n\n. Record" || score != 3 {
		t.Fatalf("%q %d", text, score)
	}
}

// TestTesseract reads a rendered line of text with the real binary, when it is installed.
func TestTesseract(t *testing.T) {
	if err := Check(); err != nil {
		t.Skip(err)
	}
	img := image.NewGray(image.Rect(0, 0, 900, 120))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	d := &font.Drawer{Dst: img, Src: image.NewUniform(color.Black), Face: basicfont.Face7x13,
		Dot: fixed.P(20, 60)}
	d.DrawString("UNIDENTIFIED FLYING OBJECTS OVER BUDAPEST")
	// scale up 3x so the 13px font is a readable size
	big := image.NewGray(image.Rect(0, 0, 2700, 360))
	for y := 0; y < 360; y++ {
		for x := 0; x < 2700; x++ {
			big.Pix[y*big.Stride+x] = img.Pix[(y/3)*img.Stride+x/3]
		}
	}
	var buf bytes.Buffer
	png.Encode(&buf, big)
	text, err := OCR(context.Background(), buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "FLYING OBJECTS") {
		t.Fatalf("read %q", text)
	}
	if os.Getenv("DIXIE_TESSERACT") == "" {
		t.Logf("tesseract %s: %q", Binary(), text)
	}
}
