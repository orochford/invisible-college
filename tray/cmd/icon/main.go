// Command icon writes Invisible College's icons, drawn by package icon.
//
//	icon DIR              the macOS iconset (icon_16x16.png ... icon_512x512@2x.png) into DIR
//	icon -ico FILE        the Windows app icon (.ico: the tile at 16-256 px)
//	icon -web DIR         the web app's PNG favicons (favicon-32.png, apple-touch-icon.png) into DIR
//	icon -brand DIR       docs/brand's icon-tile-512.png into DIR
//	icon -preview DIR     previews: the tray glyphs at 16/22/32 and the tile at 32/128/512
package main

import (
	"flag"
	"fmt"
	"image"
	"log"
	"os"
	"path/filepath"

	"dixie/tray/icon"
)

func main() {
	ico := flag.String("ico", "", "write the Windows app icon (.ico) to this file")
	web := flag.String("web", "", "write the web favicons into this folder")
	brand := flag.String("brand", "", "write the 512 px tile into this folder")
	preview := flag.String("preview", "", "write previews into this folder")
	flag.Parse()
	put := func(path string, b []byte) {
		if err := os.WriteFile(path, b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	png := func(dir, name string, img image.Image) { put(filepath.Join(dir, name), icon.PNG(img)) }
	if *ico != "" {
		put(*ico, icon.AppICO())
	}
	if *web != "" {
		png(*web, "favicon-32.png", icon.Tile(32))
		png(*web, "apple-touch-icon.png", icon.AppleTouch(180))
	}
	if *brand != "" {
		png(*brand, "icon-tile-512.png", icon.Tile(512))
	}
	if *preview != "" {
		for _, n := range []int{16, 22, 32} {
			png(*preview, fmt.Sprintf("template-%d.png", n), icon.TemplateGlyph(n))
			png(*preview, fmt.Sprintf("glyph-%d.png", n), icon.Glyph(n))
		}
		for _, n := range []int{16, 32, 128, 512} {
			png(*preview, fmt.Sprintf("tile-%d.png", n), icon.Tile(n))
			png(*preview, fmt.Sprintf("mactile-%d.png", n), icon.MacTile(n))
		}
	}
	if dir := flag.Arg(0); dir != "" {
		for _, s := range []int{16, 32, 128, 256, 512} {
			png(dir, fmt.Sprintf("icon_%dx%d.png", s, s), icon.MacTile(s))
			png(dir, fmt.Sprintf("icon_%dx%d@2x.png", s, s), icon.MacTile(2*s))
		}
	}
}
