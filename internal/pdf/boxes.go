package pdf

import (
	"context"
	"math"
	"strings"
	"unicode"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
)

// Word is one whitespace-delimited word on a page's text layer with its box as 0–1 fractions of the
// displayed page (x0, y0 top-left; x1, y1 bottom-right), like a PyMuPDF get_text("words") entry divided by
// the page size.
type Word struct {
	Text string
	Box  [4]float64
}

// affine maps PDF user space to the displayed page as fractions: (x, y) -> (a*x + c*y + e, b*x + d*y + f).
type affine struct{ a, b, c, d, e, f float64 }

func (m affine) apply(x, y float64) (float64, float64) {
	return m.a*x + m.c*y + m.e, m.b*x + m.d*y + m.f
}

// deviceAffine works out the page-to-display transform (crop box offset and /Rotate) from three points
// through FPDF_PageToDevice on a 10⁶-unit square, so the fractions are exact to about 10⁻⁶.
func deviceAffine(in pdfium.Pdfium, doc references.FPDF_DOCUMENT, idx int) (affine, error) {
	const size = 1_000_000
	const step = 1000.0
	pt := func(x, y float64) (float64, float64, error) {
		r, err := in.FPDF_PageToDevice(&requests.FPDF_PageToDevice{
			Page:  requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: idx}},
			SizeX: size, SizeY: size, PageX: x, PageY: y,
		})
		if err != nil {
			return 0, 0, err
		}
		return float64(r.DeviceX) / size, float64(r.DeviceY) / size, nil
	}
	ox, oy, err := pt(0, 0)
	if err != nil {
		return affine{}, err
	}
	xx, xy, err := pt(step, 0)
	if err != nil {
		return affine{}, err
	}
	yx, yy, err := pt(0, step)
	if err != nil {
		return affine{}, err
	}
	return affine{a: (xx - ox) / step, b: (xy - oy) / step, c: (yx - ox) / step, d: (yy - oy) / step, e: ox, f: oy}, nil
}

// words reads page idx's words with their boxes. Characters are split into words at whitespace (PDFium's
// generated spaces and line breaks included); a word's box is the union of its characters' loose boxes
// (font ascent to descent, as MuPDF's are).
func words(in pdfium.Pdfium, doc references.FPDF_DOCUMENT, idx int) ([]Word, error) {
	m, err := deviceAffine(in, doc, idx)
	if err != nil {
		return nil, err
	}
	tp, closeText, err := loadTextPage(in, doc, idx)
	if err != nil {
		return nil, err
	}
	defer closeText()
	n, err := in.FPDFText_CountChars(&requests.FPDFText_CountChars{TextPage: tp})
	if err != nil {
		return nil, err
	}
	var out []Word
	var sb strings.Builder
	var box [4]float64
	flush := func() {
		if sb.Len() > 0 {
			out = append(out, Word{sb.String(), box})
			sb.Reset()
		}
	}
	for i := range n.Count {
		u, err := in.FPDFText_GetUnicode(&requests.FPDFText_GetUnicode{TextPage: tp, Index: i})
		if err != nil {
			return nil, err
		}
		r := rune(u.Unicode)
		lineEnd := false
		switch {
		case r == 0:
			continue
		case r == 2 || r == 0xfffe: // a line-end hyphen, as PDFium marks it: the word ends with it (as MuPDF's does)
			r, lineEnd = '-', true
		case unicode.IsSpace(r):
			if r == ' ' && spuriousSpace(in, tp, i, n.Count) {
				continue
			}
			flush()
			continue
		}
		cb, err := in.FPDFText_GetLooseCharBox(&requests.FPDFText_GetLooseCharBox{TextPage: tp, Index: i})
		if err != nil {
			return nil, err
		}
		x0, y0 := m.apply(float64(cb.Rect.Left), float64(cb.Rect.Top))
		x1, y1 := m.apply(float64(cb.Rect.Right), float64(cb.Rect.Bottom))
		b := [4]float64{math.Min(x0, x1), math.Min(y0, y1), math.Max(x0, x1), math.Max(y0, y1)}
		if sb.Len() == 0 {
			box = b
		} else {
			box = [4]float64{math.Min(box[0], b[0]), math.Min(box[1], b[1]), math.Max(box[2], b[2]), math.Max(box[3], b[3])}
		}
		sb.WriteRune(r)
		if lineEnd {
			flush()
		}
	}
	flush()
	return out, nil
}

// spuriousSpace: PDFium generates spaces between characters set wider than their font says, which on the
// invisible OCR text layer of a scanned page splits words ("unide ntified"). MuPDF does not split there. A
// generated space whose gap is under 0.08 of the character height (real word gaps measure 0.09 and up;
// these 0.04) is not a word break. Vertical text is left as PDFium has it.
func spuriousSpace(in pdfium.Pdfium, tp references.FPDF_TEXTPAGE, i, n int) bool {
	if i == 0 || i+1 >= n {
		return false
	}
	g, err := in.FPDFText_IsGenerated(&requests.FPDFText_IsGenerated{TextPage: tp, Index: i})
	if err != nil || !g.IsGenerated {
		return false
	}
	for _, j := range []int{i - 1, i + 1} {
		u, err := in.FPDFText_GetUnicode(&requests.FPDFText_GetUnicode{TextPage: tp, Index: j})
		if err != nil || u.Unicode == 0 || unicode.IsSpace(rune(u.Unicode)) {
			return false
		}
	}
	a, err := in.FPDFText_GetLooseCharBox(&requests.FPDFText_GetLooseCharBox{TextPage: tp, Index: i - 1})
	if err != nil {
		return false
	}
	b, err := in.FPDFText_GetLooseCharBox(&requests.FPDFText_GetLooseCharBox{TextPage: tp, Index: i + 1})
	if err != nil {
		return false
	}
	h := float64(a.Rect.Top - a.Rect.Bottom)
	if h <= 0 || math.Abs(float64(b.Rect.Bottom-a.Rect.Bottom)) > h/2 { // not on the same horizontal line
		return false
	}
	gap := float64(b.Rect.Left-a.Rect.Right) / h
	return gap > -0.05 && gap < 0.08
}

// Words returns page idx's words and boxes (fractions of the page).
func (p *Pool) Words(ctx context.Context, path string, idx int) ([]Word, error) {
	var out []Word
	err := p.withDoc(ctx, path, func(in pdfium.Pdfium, doc references.FPDF_DOCUMENT) error {
		if _, err := checkPage(in, doc, idx); err != nil {
			return err
		}
		var err error
		out, err = words(in, doc, idx)
		return err
	})
	return out, err
}

// Norm is pageview._norm: lower case, every run of non-word characters a single space, trimmed.
func Norm(s string) string {
	s = strings.ToLower(s)
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_')
	}), " ")
}

// MatchWords is pdf_boxes' search over a page's words: with 3+ quote words, every word inside a run of 3
// consecutive quote words found in page order; with 1–2, every word equal to one of them. Words are compared
// after Norm, whole (a word Norm splits in two, like "U.S.", matches nothing). It returns at most limit*20
// boxes, rounded to 4 places.
func MatchWords(ws []Word, quote string, limit int) [][4]float64 {
	quote = strings.Join(strings.Fields(quote), " ")
	if quote == "" || len(ws) == 0 {
		return [][4]float64{}
	}
	toks := make([]string, len(ws))
	for i, w := range ws {
		toks[i] = Norm(w.Text)
	}
	want := strings.Fields(Norm(quote))
	var hits []int
	if len(want) >= 3 {
		pos := map[string][]int{}
		for i, t := range toks {
			pos[t] = append(pos[t], i)
		}
		hit := make([]bool, len(ws))
		for s := 0; s+3 <= len(want); s++ {
			for _, i := range pos[want[s]] {
				if i+2 < len(toks) && toks[i+1] == want[s+1] && toks[i+2] == want[s+2] {
					hit[i], hit[i+1], hit[i+2] = true, true, true
				}
			}
		}
		for i, on := range hit {
			if on {
				hits = append(hits, i)
			}
		}
	} else {
		set := map[string]bool{}
		for _, w := range want {
			set[w] = true
		}
		for i, t := range toks {
			if set[t] {
				hits = append(hits, i)
			}
		}
	}
	if len(hits) > limit*20 {
		hits = hits[:limit*20]
	}
	out := make([][4]float64, 0, len(hits))
	for _, i := range hits {
		b := ws[i].Box
		out = append(out, [4]float64{round4(b[0]), round4(b[1]), round4(b[2]), round4(b[3])})
	}
	return out
}

func round4(x float64) float64 { return math.Round(x*1e4) / 1e4 }

// Boxes is pdf_boxes: where quote (or search words) sits on page idx's text layer, as [x0, y0, x1, y1]
// fractions of the page. A page out of range or without a text layer gives none.
func (p *Pool) Boxes(ctx context.Context, path string, idx int, quote string) ([][4]float64, error) {
	if strings.TrimSpace(quote) == "" {
		return [][4]float64{}, nil
	}
	var ws []Word
	err := p.withDoc(ctx, path, func(in pdfium.Pdfium, doc references.FPDF_DOCUMENT) error {
		n, err := pageCount(in, doc)
		if err != nil || idx < 0 || idx >= n {
			return err
		}
		ws, err = words(in, doc, idx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return MatchWords(ws, quote, 60), nil
}
