package pdf

import (
	"context"
	"errors"
	"math"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
)

// pageSize is a page's displayed size in points (crop box, after /Rotate), as PyMuPDF's page.rect.
func pageSize(in pdfium.Pdfium, doc references.FPDF_DOCUMENT, idx int) (float64, float64, error) {
	pg := requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: idx}}
	w, err := in.FPDF_GetPageWidthF(&requests.FPDF_GetPageWidthF{Page: pg})
	if err != nil {
		return 0, 0, err
	}
	h, err := in.FPDF_GetPageHeightF(&requests.FPDF_GetPageHeightF{Page: pg})
	if err != nil {
		return 0, 0, err
	}
	return float64(w.PageWidth), float64(h.PageHeight), nil
}

// pixelSize is MuPDF's pixmap size for a page at dpi: the page rect scaled by dpi/72 and rounded outwards
// with fz_round_rect's 0.001 tolerance (so 612 pt at 144 dpi is 1224 px, not 1225).
func pixelSize(wPt, hPt float64, dpi int) (int, int) {
	s := float32(dpi) / 72
	w := int(math.Ceil(float64(float32(wPt)*s) - 0.001))
	h := int(math.Ceil(float64(float32(hPt)*s) - 0.001))
	return max(w, 1), max(h, 1)
}

// Render returns page idx (0-based) of the PDF at path as a JPEG at exactly dpi (callers that fill the page
// cache snap it with SnapDPI first, as render_pdf_page does). Annotations are drawn, as PyMuPDF does by
// default; the size matches PyMuPDF's get_pixmap(dpi=dpi).
func (p *Pool) Render(ctx context.Context, path string, idx, dpi int) ([]byte, error) {
	return p.render(ctx, path, idx, dpi, requests.RenderToFileOutputFormatJPG)
}

// RenderPNG is Render as PNG (lossless), as PyMuPDF's get_pixmap(dpi=dpi).tobytes("png") gives the OCR of a
// scanned page at import.
func (p *Pool) RenderPNG(ctx context.Context, path string, idx, dpi int) ([]byte, error) {
	return p.render(ctx, path, idx, dpi, requests.RenderToFileOutputFormatPNG)
}

func (p *Pool) render(ctx context.Context, path string, idx, dpi int, format requests.RenderToFileOutputFormat) ([]byte, error) {
	if dpi <= 0 {
		return nil, errors.New("dpi must be positive")
	}
	var out []byte
	err := p.withDoc(ctx, path, func(in pdfium.Pdfium, doc references.FPDF_DOCUMENT) error {
		if _, err := checkPage(in, doc, idx); err != nil {
			return err
		}
		wPt, hPt, err := pageSize(in, doc, idx)
		if err != nil {
			return err
		}
		w, h := pixelSize(wPt, hPt, dpi)
		r, err := in.RenderToFile(&requests.RenderToFile{
			RenderPageInPixels: &requests.RenderPageInPixels{
				Page:        requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: idx}},
				Width:       w,
				Height:      h,
				RenderFlags: enums.FPDF_RENDER_FLAG_ANNOT,
			},
			OutputFormat:  format,
			OutputTarget:  requests.RenderToFileOutputTargetBytes,
			OutputQuality: JPEGQuality,
		})
		if err != nil {
			return err
		}
		if r.ImageBytes == nil {
			return errors.New("pdfium returned no image")
		}
		out = *r.ImageBytes
		return nil
	})
	return out, err
}
