package pdf

import (
	"context"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/responses"
)

// DocInfo is what sources.read_pdf takes from a PDF besides the page text.
type DocInfo struct {
	PageCount    int
	Labels       []string // printed page labels ("xii", "45"), or positions ("1", "2", ...) as read_pdf falls back
	Printed      bool     // the labels are the book's own, not positions (meta["printed_page_numbers"])
	Title        string   // metadata title, or the file name without extension, "_" as spaces
	Author       string
	Subject      string
	Keywords     string
	Creator      string
	Producer     string
	CreationDate string // raw, e.g. "D:20190314120000Z"
	Year         string // _year(CreationDate): the first 15xx–20xx in it, else the raw value
	TOC          []TOCEntry
}

// TOCEntry is one outline item, as PyMuPDF's get_toc(simple=True): [level, title, page], page 1-based
// (-1 when the item has no destination in the document).
type TOCEntry struct {
	Level int
	Title string
	Page  int
}

// loadTextPage loads page idx's text layer. A page with visible annotations (stamps, free text, form
// fields: anything but links and popups) is flattened first, in memory only, because MuPDF's text includes
// the text drawn by annotations ("CLEARED For Open Publication" stamps) and PDFium's text page does not.
func loadTextPage(in pdfium.Pdfium, doc references.FPDF_DOCUMENT, idx int) (references.FPDF_TEXTPAGE, func(), error) {
	pg := requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: idx}}
	if hasVisibleAnnots(in, pg) {
		if _, err := in.FPDFPage_Flatten(&requests.FPDFPage_Flatten{Page: pg, Usage: requests.FPDFPage_FlattenUsageNormalDisplay}); err == nil {
			// the flattened content is only seen by a page loaded afresh
			if fresh, err := in.FPDF_LoadPage(&requests.FPDF_LoadPage{Document: doc, Index: idx}); err == nil {
				tp, err := in.FPDFText_LoadPage(&requests.FPDFText_LoadPage{Page: requests.Page{ByReference: &fresh.Page}})
				if err == nil {
					return tp.TextPage, func() {
						in.FPDFText_ClosePage(&requests.FPDFText_ClosePage{TextPage: tp.TextPage})
						in.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: fresh.Page})
					}, nil
				}
				in.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: fresh.Page})
			}
		}
	}
	tp, err := in.FPDFText_LoadPage(&requests.FPDFText_LoadPage{Page: pg})
	if err != nil {
		return "", nil, err
	}
	return tp.TextPage, func() { in.FPDFText_ClosePage(&requests.FPDFText_ClosePage{TextPage: tp.TextPage}) }, nil
}

func hasVisibleAnnots(in pdfium.Pdfium, pg requests.Page) bool {
	n, err := in.FPDFPage_GetAnnotCount(&requests.FPDFPage_GetAnnotCount{Page: pg})
	if err != nil {
		return false
	}
	for i := range n.Count {
		a, err := in.FPDFPage_GetAnnot(&requests.FPDFPage_GetAnnot{Page: pg, Index: i})
		if err != nil {
			continue
		}
		st, err := in.FPDFAnnot_GetSubtype(&requests.FPDFAnnot_GetSubtype{Annotation: a.Annotation})
		in.FPDFPage_CloseAnnot(&requests.FPDFPage_CloseAnnot{Annotation: a.Annotation})
		if err == nil && st.Subtype != enums.FPDF_ANNOT_SUBTYPE_LINK && st.Subtype != enums.FPDF_ANNOT_SUBTYPE_POPUP {
			return true
		}
	}
	return false
}

// textOf reads the raw text layer of an open page: PDFium's chars, with its generated line breaks.
func textOf(in pdfium.Pdfium, doc references.FPDF_DOCUMENT, idx int) (string, error) {
	tp, closeText, err := loadTextPage(in, doc, idx)
	if err != nil {
		return "", err
	}
	defer closeText()
	n, err := in.FPDFText_CountChars(&requests.FPDFText_CountChars{TextPage: tp})
	if err != nil || n.Count <= 0 {
		return "", err
	}
	t, err := in.FPDFText_GetText(&requests.FPDFText_GetText{TextPage: tp, StartIndex: 0, Count: n.Count})
	if err != nil {
		return "", err
	}
	// Drop the spurious generated spaces inside words (see spuriousSpace). GetText gives one code point per
	// character index; if it does not (characters outside the BMP), leave the text as it is.
	rs := []rune(t.Text)
	if len(rs) != n.Count {
		return t.Text, nil
	}
	var sb strings.Builder
	for i, r := range rs {
		if r == ' ' && spuriousSpace(in, tp, i, n.Count) {
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String(), nil
}

// pdfiumChars maps PDFium's special code points to what MuPDF gives. U+FFFE (U+0002 per character) is a
// hyphen PDFium found at a line end, where it leaves out the line break; MuPDF gives "-\n", which Clean then
// re-joins before a lower-case letter. NUL is dropped.
var pdfiumChars = strings.NewReplacer("\ufffe\r\n", "-\n", "\ufffe", "-\n", "\x02\r\n", "-\n", "\x02", "-\n",
	"\x00", "")

var (
	reHyphen   = regexp.MustCompile(`-\n([a-z])`)
	reTrailing = regexp.MustCompile(`[ \t]+\n`)
	reBlank    = regexp.MustCompile(`\n{3,}`)
)

// Clean is sources._clean: drop \r, re-join words hyphenated across lines, trim line ends, squeeze blank
// lines, strip.
func Clean(text string) string {
	text = strings.ReplaceAll(text, "\r", "")
	text = reHyphen.ReplaceAllString(text, "$1")
	text = reTrailing.ReplaceAllString(text, "\n")
	text = reBlank.ReplaceAllString(text, "\n\n")
	return strings.TrimSpace(text)
}

func cleanPage(raw string) string { return Clean(pdfiumChars.Replace(raw)) }

// PageText is page idx's text as read_pdf stores it (Clean applied).
func (p *Pool) PageText(ctx context.Context, path string, idx int) (string, error) {
	var out string
	err := p.withDoc(ctx, path, func(in pdfium.Pdfium, doc references.FPDF_DOCUMENT) error {
		if _, err := checkPage(in, doc, idx); err != nil {
			return err
		}
		raw, err := textOf(in, doc, idx)
		out = cleanPage(raw)
		return err
	})
	return out, err
}

// reopenEvery: whole-document passes close and reopen the file this often, because PDFium keeps every
// page's fonts and images cached until the document is closed (about 4 MB a page on an illustrated book).
const reopenEvery = 25

// Text is every page's text (Clean applied): what import reads.
func (p *Pool) Text(ctx context.Context, path string) ([]string, error) {
	var out []string
	err := p.withInstance(ctx, func(in pdfium.Pdfium) error {
		var doc references.FPDF_DOCUMENT
		closeDoc := func() {}
		defer func() { closeDoc() }()
		for i := 0; out == nil || i < len(out); i++ {
			if i%reopenEvery == 0 {
				closeDoc()
				var err error
				if doc, closeDoc, err = openDoc(in, path); err != nil {
					closeDoc = func() {}
					return err
				}
				if out == nil {
					n, err := pageCount(in, doc)
					if err != nil {
						return err
					}
					out = make([]string, n)
					if n == 0 {
						return nil
					}
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			raw, err := textOf(in, doc, i)
			if err != nil {
				return err
			}
			out[i] = cleanPage(raw)
		}
		return nil
	})
	return out, err
}

// scanned is read_pdf_ocr's test: fewer than OCRMinChars characters of (cleaned) text.
func scanned(text string) bool { return utf8.RuneCountInString(strings.TrimSpace(text)) < OCRMinChars }

// IsScanned reports whether page idx has no usable text layer (read_pdf_ocr would OCR it).
func (p *Pool) IsScanned(ctx context.Context, path string, idx int) (bool, error) {
	t, err := p.PageText(ctx, path, idx)
	return scanned(t), err
}

// ScannedPages lists the 0-based pages read_pdf_ocr would OCR.
func (p *Pool) ScannedPages(ctx context.Context, path string) ([]int, error) {
	pages, err := p.Text(ctx, path)
	if err != nil {
		return nil, err
	}
	var out []int
	for i, t := range pages {
		if scanned(t) {
			out = append(out, i)
		}
	}
	return out, nil
}

var reYear = regexp.MustCompile(`(1[5-9]\d\d|20\d\d)`)

// Year is sources._year.
func Year(v string) string {
	if v == "" {
		return ""
	}
	if m := reYear.FindString(v); m != "" {
		return m
	}
	return v
}

// Info reads page count, page labels, metadata and outline.
func (p *Pool) Info(ctx context.Context, path string) (*DocInfo, error) {
	info := &DocInfo{}
	err := p.withDoc(ctx, path, func(in pdfium.Pdfium, doc references.FPDF_DOCUMENT) error {
		n, err := pageCount(in, doc)
		if err != nil {
			return err
		}
		info.PageCount = n
		labels := make([]string, n)
		seen := map[string]bool{}
		dup := false
		for i := range n {
			lab := ""
			if r, err := in.FPDF_GetPageLabel(&requests.FPDF_GetPageLabel{Document: doc, Page: i}); err == nil {
				lab = strings.TrimSpace(r.Label)
			}
			if lab == "" {
				lab = strconv.Itoa(i + 1)
			}
			labels[i] = lab
			dup = dup || seen[lab]
			seen[lab] = true
		}
		if dup { // duplicate printed labels: fall back to positions
			for i := range labels {
				labels[i] = strconv.Itoa(i + 1)
			}
		}
		info.Labels = labels
		for i, lab := range labels {
			if lab != strconv.Itoa(i+1) {
				info.Printed = true
				break
			}
		}
		if md, err := in.GetMetaData(&requests.GetMetaData{Document: doc}); err == nil {
			for _, t := range md.Tags {
				switch t.Tag {
				case "Title":
					info.Title = strings.TrimSpace(t.Value)
				case "Author":
					info.Author = strings.TrimSpace(t.Value)
				case "Subject":
					info.Subject = t.Value
				case "Keywords":
					info.Keywords = t.Value
				case "Creator":
					info.Creator = t.Value
				case "Producer":
					info.Producer = t.Value
				case "CreationDate":
					info.CreationDate = t.Value
				}
			}
		}
		if bm, err := in.GetBookmarks(&requests.GetBookmarks{Document: doc}); err == nil {
			var walk func([]responses.GetBookmarksBookmark, int)
			walk = func(items []responses.GetBookmarksBookmark, level int) {
				for _, b := range items {
					if len(info.TOC) >= 200 { // read_pdf keeps toc[:200]
						return
					}
					page := -1
					if b.DestInfo != nil {
						page = b.DestInfo.PageIndex + 1
					} else if b.ActionInfo != nil && b.ActionInfo.DestInfo != nil {
						page = b.ActionInfo.DestInfo.PageIndex + 1
					}
					info.TOC = append(info.TOC, TOCEntry{level, b.Title, page})
					walk(b.Children, level+1)
				}
			}
			walk(bm.Bookmarks, 1)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if info.Title == "" {
		info.Title = strings.ReplaceAll(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), "_", " ")
	}
	info.Year = Year(info.CreationDate)
	return info, nil
}

// HasImage reports whether page idx draws an image (or a form object, which can hold one). A page with a
// little text and no image is a short page (a chapter title, a watermark line), not a scan: OCR and a picture
// description would add nothing.
func (p *Pool) HasImage(ctx context.Context, path string, idx int) (bool, error) {
	var found bool
	err := p.withDoc(ctx, path, func(in pdfium.Pdfium, doc references.FPDF_DOCUMENT) error {
		if _, err := checkPage(in, doc, idx); err != nil {
			return err
		}
		pg := requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: idx}}
		n, err := in.FPDFPage_CountObjects(&requests.FPDFPage_CountObjects{Page: pg})
		if err != nil {
			return err
		}
		for i := 0; i < n.Count; i++ {
			o, err := in.FPDFPage_GetObject(&requests.FPDFPage_GetObject{Page: pg, Index: i})
			if err != nil {
				return err
			}
			t, err := in.FPDFPageObj_GetType(&requests.FPDFPageObj_GetType{PageObject: o.PageObject})
			if err != nil {
				return err
			}
			if t.Type == enums.FPDF_PAGEOBJ_IMAGE || t.Type == enums.FPDF_PAGEOBJ_FORM {
				found = true
				return nil
			}
		}
		return nil
	})
	return found, err
}
