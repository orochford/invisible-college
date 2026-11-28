package web

// PDF pages and quote boxes rendered in Go (internal/pdf, PDFium in WebAssembly) instead of the worker's
// PyMuPDF. For one release a Go failure other than "page out of range" falls back to the worker's /render and
// /boxes, and says so in the log, so a PDF PDFium cannot open still shows.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"

	"dixie/internal/pdf"
)

// pdfPages is the PDF pool the server uses; tests may swap it.
var pdfPages = func() *pdf.Pool { return pdf.Default() }

var pdfPageOfRe = regexp.MustCompile(`page (\d+) of (\d+)`)

// pdfRangeMsg turns a pdf.ErrPageRange into the worker's 404 text ("page N of M").
func pdfRangeMsg(err error) string {
	if m := pdfPageOfRe.FindStringSubmatch(err.Error()); m != nil {
		return fmt.Sprintf("page %s of %s", m[1], m[2])
	}
	return "page out of range"
}

// pdfRenderLocal renders page idx at dpi in Go. ok=false means the caller should try the worker.
func pdfRenderLocal(ctx context.Context, path string, idx int64, dpi int) (jpg []byte, rangeErr error, ok bool) {
	jpg, err := pdfPages().Render(ctx, path, int(idx), dpi)
	if err == nil {
		return jpg, nil, true
	}
	if errors.Is(err, pdf.ErrPageRange) {
		return nil, err, true
	}
	if ctx.Err() == nil {
		log.Printf("pdf: Go render of %s page %d failed (%v); falling back to the worker", filepath.Base(path), idx, err)
	}
	return nil, nil, false
}

// pdfWriteCache stores a rendered page in the shared page cache (atomically: other readers may race).
func pdfWriteCache(cached string, jpg []byte) {
	if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(cached), ".render-*")
	if err != nil {
		return
	}
	if _, err = f.Write(jpg); err == nil {
		err = f.Close()
	} else {
		f.Close()
	}
	if err != nil || os.Rename(f.Name(), cached) != nil {
		os.Remove(f.Name())
	}
}

// pdfBoxesLocal finds the quote's boxes in Go, as JSON (always a list). ok=false: try the worker.
func pdfBoxesLocal(ctx context.Context, path string, idx int64, q string) ([]byte, bool) {
	boxes, err := pdfPages().Boxes(ctx, path, int(idx), q)
	if errors.Is(err, pdf.ErrPageRange) {
		return []byte("[]"), true
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("pdf: Go boxes for %s page %d failed (%v); falling back to the worker", filepath.Base(path), idx, err)
		}
		return nil, false
	}
	if boxes == nil {
		boxes = [][4]float64{}
	}
	raw, err := json.Marshal(boxes)
	return raw, err == nil
}
