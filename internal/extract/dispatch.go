package extract

import (
	"context"
	"fmt"
)

// Readers are the steps that are not text extraction (PDF text and OCR, image vision/OCR, transcription and
// keyframes): ReadAny hands those formats to them. A nil reader makes ReadAny return ErrUnsupported.
type Readers struct {
	PDF   func(ctx context.Context, path string) (*Source, error) // media.read_pdf_ocr
	Image func(ctx context.Context, path string) (*Source, error) // media.read_image (ImageMetadata helps)
	AV    func(ctx context.Context, path string) (*Source, error) // media.read_av (Probe helps)
}

// ReadAny reads any supported file by extension (media.read_any): old Office formats are refused, PDFs,
// images, video and audio go to rd, DOCX/PPTX/XLSX and EPUB/text are read here.
func ReadAny(ctx context.Context, path string, rd Readers) (*Source, error) {
	suffix := Suffix(path)
	hand := func(f func(context.Context, string) (*Source, error)) (*Source, error) {
		if f == nil {
			return nil, fmt.Errorf("%s: %w", suffix, ErrUnsupported)
		}
		return f(ctx, path)
	}
	switch {
	case LegacyOffice[suffix]:
		return nil, fmt.Errorf("%s (old Office format) is not supported: save it as %sx first", suffix, suffix)
	case suffix == ".pdf":
		return hand(rd.PDF)
	case Image[suffix]:
		return hand(rd.Image)
	case Video[suffix] || Audio[suffix]:
		return hand(rd.AV)
	case suffix == ".docx":
		return ReadDOCX(path)
	case suffix == ".pptx":
		return ReadPPTX(path)
	case suffix == ".xlsx":
		return ReadXLSX(path, DefaultMaxRows)
	}
	var pdf func(string) (*Source, error)
	if rd.PDF != nil {
		pdf = func(p string) (*Source, error) { return rd.PDF(ctx, p) }
	}
	return ReadPath(path, pdf)
}
