// Command icon writes the macOS iconset (icon_16x16.png ... icon_512x512@2x.png) into the folder given.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"dixie/tray/icon"
)

func main() {
	dir := os.Args[1]
	for _, s := range []int{16, 32, 128, 256, 512} {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("icon_%dx%d.png", s, s)), icon.PNG(s), 0o644)
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("icon_%dx%d@2x.png", s, s)), icon.PNG(2*s), 0o644)
	}
}
