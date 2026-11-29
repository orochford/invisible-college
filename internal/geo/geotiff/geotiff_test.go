package geotiff

import (
	"bytes"
	"fmt"
	"math"
	"testing"

	"dixie/internal/geo/geotiff/geotifftest"
)

func ptr(v float64) *float64 { return &v }

func TestReadsEveryLayout(t *testing.T) {
	const W, H = 37, 23
	for _, c := range []struct {
		bits, format int
		vals         func(x, y int) float64
	}{
		{8, 1, func(x, y int) float64 { return float64((x*7 + y*3) % 251) }},
		{16, 2, func(x, y int) float64 { return float64(x*97 - y*131) }},
		{16, 1, func(x, y int) float64 { return float64(x*300 + y) }},
		{32, 2, func(x, y int) float64 { return float64(-x*70000 + y*13) }},
		{32, 3, func(x, y int) float64 { return float64(float32(math.Sin(float64(x))*1000 + float64(y)/7)) }},
		{64, 3, func(x, y int) float64 { return math.Cos(float64(x*y)) * 1e6 }},
	} {
		vals := make([]float64, W*H)
		for y := 0; y < H; y++ {
			for x := 0; x < W; x++ {
				vals[y*W+x] = c.vals(x, y)
			}
		}
		for _, comp := range []int{1, 5, 8, 32773} {
			preds := []int{1, 2}
			if c.format == 3 {
				preds = []int{1, 3}
			}
			for _, pred := range preds {
				if pred == 2 && c.bits == 64 {
					continue
				}
				for _, layout := range []string{"tiles", "strips"} {
					for _, be := range []bool{false, true} {
						for _, big := range []bool{false, true} {
							s := geotifftest.Spec{W: W, H: H, Values: vals, Bits: c.bits, Format: c.format, Compression: comp,
								Predictor: pred, BigEndian: be, BigTIFF: big, Origin: [2]float64{-123, 48},
								Scale: [2]float64{0.5, 0.25}, EPSG: 4326}
							if layout == "tiles" {
								s.TileW, s.TileH = 16, 16
							} else {
								s.RowsPerStrip = 5
							}
							name := fmt.Sprintf("%d/%d comp %d pred %d %s be %v big %v", c.bits, c.format, comp, pred, layout, be, big)
							im, err := Open(bytes.NewReader(geotifftest.Write(s)))
							if err != nil {
								t.Fatalf("%s: %v", name, err)
							}
							for _, p := range [][2]int{{0, 0}, {W - 1, H - 1}, {17, 9}, {15, 16}, {36, 0}, {0, 22}} {
								v, ok, err := im.At(p[0], p[1])
								if err != nil || !ok || v != vals[p[1]*W+p[0]] {
									t.Fatalf("%s: at %v = %v %v %v, want %v", name, p, v, ok, err, vals[p[1]*W+p[0]])
								}
							}
						}
					}
				}
			}
		}
	}
}

func TestGeoreferencing(t *testing.T) {
	vals := make([]float64, 40*20)
	for i := range vals {
		vals[i] = float64(i % 200)
	}
	vals[3*40+5] = 255
	s := geotifftest.Spec{W: 40, H: 20, Values: vals, TileW: 16, TileH: 16, Compression: 8, Origin: [2]float64{10, 50},
		Scale: [2]float64{0.1, 0.1}, EPSG: 4326, NoData: ptr(255)}
	im, err := Open(bytes.NewReader(geotifftest.Write(s)))
	if err != nil {
		t.Fatal(err)
	}
	if im.EPSG != 4326 || im.ModelType != 2 || !im.Georef {
		t.Fatalf("epsg %d model %d", im.EPSG, im.ModelType)
	}
	// lon 10.55, lat 49.65: column 5, row 3 (the nodata pixel)
	if v, ok, err := im.Sample(10.55, 49.65); err != nil || ok || v != 255 {
		t.Errorf("nodata pixel: %v %v %v", v, ok, err)
	}
	if v, ok, _ := im.Sample(10.05, 49.95); !ok || v != 0 {
		t.Errorf("first pixel: %v %v", v, ok)
	}
	if _, _, err := im.Sample(9.9, 49.95); err != ErrOutside {
		t.Errorf("outside: %v", err)
	}
	x, y := im.ToModel(5, 3)
	if math.Abs(x-10.55) > 1e-9 || math.Abs(y-49.65) > 1e-9 {
		t.Errorf("centre of (5,3): %v %v", x, y)
	}
	// pixel-is-point: the tie point is the first pixel's centre
	s.PixelIsPoint = true
	im, _ = Open(bytes.NewReader(geotifftest.Write(s)))
	if c, r, _ := im.ToPixel(10, 50); math.Abs(c-0.5) > 1e-9 || math.Abs(r-0.5) > 1e-9 {
		t.Errorf("pixel-is-point: %v %v", c, r)
	}
	// a projected raster names its projected code
	s.Projected, s.EPSG = true, 54009
	im, _ = Open(bytes.NewReader(geotifftest.Write(s)))
	if im.EPSG != 54009 || im.ModelType != 1 {
		t.Errorf("projected: %d %d", im.EPSG, im.ModelType)
	}
}

func TestSparseBlockAndErrors(t *testing.T) {
	vals := make([]float64, 32*32)
	for i := range vals {
		vals[i] = 7
	}
	s := geotifftest.Spec{W: 32, H: 32, Values: vals, TileW: 16, TileH: 16, Compression: 8, Origin: [2]float64{0, 0},
		Scale: [2]float64{1, 1}, EPSG: 4326, NoData: ptr(0)}.Sparse(3)
	im, err := Open(bytes.NewReader(geotifftest.Write(s)))
	if err != nil {
		t.Fatal(err)
	}
	if v, ok, err := im.At(20, 20); err != nil || ok || v != 0 {
		t.Errorf("sparse tile: %v %v %v", v, ok, err)
	}
	if v, ok, _ := im.At(1, 1); !ok || v != 7 {
		t.Errorf("written tile: %v %v", v, ok)
	}
	if _, err := Open(bytes.NewReader([]byte("GIF89a......"))); err == nil {
		t.Error("not a TIFF")
	}
	b := geotifftest.Write(geotifftest.Spec{W: 4, H: 4, Values: make([]float64, 16), Compression: 7, EPSG: 4326})
	if _, err := Open(bytes.NewReader(b)); err == nil || !bytes.Contains([]byte(err.Error()), []byte("compression 7")) {
		t.Errorf("JPEG compression: %v", err)
	}
}
