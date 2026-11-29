// Package icon draws Invisible College's icon: a ring with a dot (an eye on the sky), at any size.
package icon

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
)

// PNG is the icon at n×n pixels.
func PNG(n int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, n, n))
	ink := color.RGBA{0xe0, 0xa8, 0x4a, 0xff}
	c := float64(n-1) / 2
	s := float64(n) / 64
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			d := math.Hypot(float64(x)-c, float64(y)-c) / s
			if (d > 22 && d < 29) || d < 9 {
				img.Set(x, y, ink)
			}
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}
