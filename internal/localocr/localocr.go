// Package localocr is local OCR without Python: Tesseract (scripts/build_tesseract.sh) run as a subprocess on a
// greyscale PGM piped to its stdin, as `import --ocr local` used RapidOCR in the worker. One process per page:
// Tesseract starts in ~0.1 s and holds ~100 MB only while it reads, so nothing stays resident.
package localocr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg" // pages and photos arrive as PNG or JPEG
	_ "image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	_ "golang.org/x/image/webp"
)

// Binary is the tesseract to run: $DIXIE_TESSERACT (a file, or a directory holding tesseract), else tesseract
// next to the dixie executable (the packaged app), else ~/.local/share/dixie/bin/tesseract, else tesseract on
// PATH.
func Binary() string {
	exe := "tesseract"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if p := os.Getenv("DIXIE_TESSERACT"); p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return filepath.Join(p, exe)
		}
		return p
	}
	var dirs []string
	if self, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(self))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "dixie", "bin"))
	}
	for _, d := range dirs {
		p := filepath.Join(d, exe)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath(exe); err == nil {
		return p
	}
	return exe
}

// TessData is the directory holding eng.traineddata: $DIXIE_TESSDATA, else tessdata next to the dixie
// executable, else ~/.cache/dixie/tessdata.
func TessData() string {
	if d := os.Getenv("DIXIE_TESSDATA"); d != "" {
		return d
	}
	if self, err := os.Executable(); err == nil {
		d := filepath.Join(filepath.Dir(self), "tessdata")
		if _, err := os.Stat(filepath.Join(d, "eng.traineddata")); err == nil {
			return d
		}
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "dixie", "tessdata")
}

// Lang is $DIXIE_OCR_LANG (Tesseract's "eng+fra" form), else "eng".
func Lang() string {
	if l := strings.TrimSpace(os.Getenv("DIXIE_OCR_LANG")); l != "" {
		return l
	}
	return "eng"
}

// Check reports what is missing: the binary or a language's traineddata.
func Check() error {
	var missing []string
	if _, err := exec.LookPath(Binary()); err != nil {
		missing = append(missing, "tesseract ("+Binary()+"; set DIXIE_TESSERACT)")
	}
	for _, l := range strings.Split(Lang(), "+") {
		if _, err := os.Stat(filepath.Join(TessData(), l+".traineddata")); err != nil {
			missing = append(missing, l+".traineddata in "+TessData()+" (set DIXIE_TESSDATA)")
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("local OCR needs %s: run scripts/build_tesseract.sh, or import with --ocr hosted",
			strings.Join(missing, " and "))
	}
	return nil
}

// Blur is the Gaussian sigma (pixels) applied before Tesseract binarises the page: typewritten government scans
// (NARA, FBI) have hollow, grainy strokes that Otsu thresholding turns into outlines, which Tesseract reads as
// noise; a slight blur fills them (66_6 in the comparison: WER 1.00 -> ~0.1). 0 turns it off.
var Blur = 1.0

// Timeout bounds one page.
var Timeout = 3 * time.Minute

// OCR reads the text of an image (PNG, JPEG or WebP bytes): lines in reading order, blank lines between
// blocks, as Tesseract's automatic page segmentation finds them. The page is read twice, as it is and slightly
// blurred (Blur), and the reading with more confidently recognised words is kept: the blur rescues hollow,
// grainy typewriter strokes and spoils clean or small print, and which a scan has can't be told beforehand.
func OCR(ctx context.Context, img []byte) (string, error) {
	if err := Check(); err != nil {
		return "", err
	}
	src, err := decodeGray(img)
	if err != nil {
		return "", fmt.Errorf("local OCR: %w", err)
	}
	best, bestScore := "", -1
	for _, sigma := range []float64{0, Blur} {
		if sigma < 0 || (sigma == 0 && bestScore >= 0) {
			continue
		}
		g := src
		if sigma > 0 {
			g = gaussian(src, sigma)
		}
		tsv, err := run(ctx, pgm(g))
		if err != nil {
			return "", err
		}
		text, score := fromTSV(tsv)
		if score > bestScore {
			best, bestScore = text, score
		}
	}
	return best, nil
}

func run(ctx context.Context, pgm []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	devnull := "/dev/null"
	if runtime.GOOS == "windows" {
		devnull = "NUL"
	}
	cmd := exec.CommandContext(ctx, Binary(), "stdin", "stdout", "-l", Lang(), "--oem", "1", "--psm", "3",
		"--tessdata-dir", TessData(), "-c", "debug_file="+devnull,
		"-c", "tessedit_create_tsv=1", "-c", "tessedit_create_txt=0") // no configs/ directory to ship
	cmd.Env = append(os.Environ(), "OMP_THREAD_LIMIT=1")
	cmd.Stdin = bytes.NewReader(pgm)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("local OCR: tesseract timed out after %v", Timeout)
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("local OCR: tesseract failed (%v): %s", err, tail(stderr.String(), 400))
		}
		return "", fmt.Errorf("local OCR: %w", err)
	}
	return out.String(), nil
}

// fromTSV rebuilds the text from Tesseract's TSV (words with their block, paragraph and line) and scores it:
// the number of words of two or more letters or digits read with confidence 70 or more.
func fromTSV(tsv string) (string, int) {
	var b strings.Builder
	score := 0
	prevBlock, prevLine := "", ""
	for i, row := range strings.Split(tsv, "\n") {
		f := strings.Split(row, "\t")
		if i == 0 || len(f) < 12 || f[0] != "5" {
			continue
		}
		word := strings.TrimSpace(f[11])
		if word == "" {
			continue
		}
		block, line := f[2]+"."+f[3], f[2]+"."+f[3]+"."+f[4]
		switch {
		case b.Len() == 0:
		case block != prevBlock:
			b.WriteString("\n\n")
		case line != prevLine:
			b.WriteString("\n")
		default:
			b.WriteString(" ")
		}
		b.WriteString(word)
		prevBlock, prevLine = block, line
		if conf, err := strconv.ParseFloat(f[10], 64); err == nil && conf >= 70 && alnum(word) >= 2 {
			score++
		}
	}
	return b.String(), score
}

func alnum(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// decodeGray decodes an image to greyscale; transparent areas become white, as on paper.
func decodeGray(data []byte) (*image.Gray, error) {
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	g := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	if sg, ok := src.(*image.Gray); ok {
		draw.Draw(g, g.Bounds(), sg, b.Min, draw.Src)
		return g, nil
	}
	rgba := image.NewRGBA(g.Bounds())
	draw.Draw(rgba, rgba.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Over)
	draw.Draw(g, g.Bounds(), rgba, image.Point{}, draw.Src)
	return g, nil
}

// pgm is binary 8-bit PGM (P5), which Leptonica reads without image libraries.
func pgm(g *image.Gray) []byte {
	w, h := g.Bounds().Dx(), g.Bounds().Dy()
	var buf bytes.Buffer
	buf.Grow(w*h + 32)
	buf.WriteString("P5\n" + strconv.Itoa(w) + " " + strconv.Itoa(h) + "\n255\n")
	for y := 0; y < h; y++ {
		buf.Write(g.Pix[y*g.Stride : y*g.Stride+w])
	}
	return buf.Bytes()
}

// gaussian blurs a greyscale image (separable kernel of radius 3 sigma, edges clamped).
func gaussian(g *image.Gray, sigma float64) *image.Gray {
	r := int(math.Ceil(3 * sigma))
	k := make([]float64, 2*r+1)
	var sum float64
	for i := -r; i <= r; i++ {
		k[i+r] = math.Exp(-float64(i*i) / (2 * sigma * sigma))
		sum += k[i+r]
	}
	for i := range k {
		k[i] /= sum
	}
	w, h := g.Bounds().Dx(), g.Bounds().Dy()
	tmp := make([]float32, w*h)
	for y := 0; y < h; y++ {
		row := g.Pix[y*g.Stride : y*g.Stride+w]
		for x := 0; x < w; x++ {
			var v float64
			for i := -r; i <= r; i++ {
				xx := min(max(x+i, 0), w-1)
				v += k[i+r] * float64(row[xx])
			}
			tmp[y*w+x] = float32(v)
		}
	}
	out := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var v float64
			for i := -r; i <= r; i++ {
				yy := min(max(y+i, 0), h-1)
				v += k[i+r] * float64(tmp[yy*w+x])
			}
			out.Pix[y*out.Stride+x] = uint8(min(255, max(0, math.Round(v))))
		}
	}
	return out
}
