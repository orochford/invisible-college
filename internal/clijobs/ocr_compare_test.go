package clijobs

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/config"
	"dixie/internal/localocr"
)

// TestOCRCompare renders library pages and reads them with the OCR engines, for comparing local OCR options.
// It runs only with OCR_COMPARE_DIR=DIR holding pages.tsv (document id, 1-based page, stored length, PDF path)
// and OCR_COMPARE_PHASE: render (page_ID_PG.png at 200 dpi, as the importer renders), tesseract
// (localocr.OCR -> tess_ID_PG.txt), vision (the 'vision' alias with the importer's prompt -> vision_ID_PG.txt;
// OCR_COMPARE_DSN, opened read-only: the usage rows are not written). Nothing else is touched.
func TestOCRCompare(t *testing.T) {
	dir, phase := os.Getenv("OCR_COMPARE_DIR"), os.Getenv("OCR_COMPARE_PHASE")
	if dir == "" || phase == "" {
		t.Skip("set OCR_COMPARE_DIR and OCR_COMPARE_PHASE")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "pages.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var e *Env
	if phase == "vision" {
		config.Load()
		pc, err := pgxpool.ParseConfig(os.Getenv("OCR_COMPARE_DSN"))
		if err != nil {
			t.Fatal(err)
		}
		pc.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
		pool, err := pgxpool.NewWithConfig(ctx, pc)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		e = &Env{Pool: pool}
	}
	var total time.Duration
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Split(line, "\t")
		id, pg, path := f[0], f[1], f[3]
		n, _ := strconv.Atoi(pg)
		png := filepath.Join(dir, "page_"+id+"_"+pg+".png")
		started := time.Now()
		switch phase {
		case "render":
			b, err := pdfPool().RenderPNG(ctx, path, n-1, 200)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(png, b, 0o644); err != nil {
				t.Fatal(err)
			}
		case "tesseract":
			b, err := os.ReadFile(png)
			if err != nil {
				t.Fatal(err)
			}
			text, err := localocr.OCR(ctx, b)
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(dir, "tess_"+id+"_"+pg+".txt"), []byte(text), 0o644)
		case "vision":
			b, err := os.ReadFile(png)
			if err != nil {
				t.Fatal(err)
			}
			small, err := shrinkImage(b, 2000)
			if err != nil {
				t.Fatal(err)
			}
			text, err := e.vision(ctx, ocrPrompt, [][]byte{small}, 3000)
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(dir, "vision_"+id+"_"+pg+".txt"), []byte(text), 0o644)
		}
		d := time.Since(started)
		total += d
		t.Logf("%s page %s/%s: %v", phase, id, pg, d.Round(time.Millisecond))
	}
	t.Logf("%s: %v in all", phase, total.Round(time.Millisecond))
}
