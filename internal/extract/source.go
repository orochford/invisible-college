// Package extract turns documents into titled pages with metadata: the Go port of dixie/sources.py (EPUB, web
// pages, text and HTML files, pasted targets) and the non-model parts of dixie/media.py (DOCX, PPTX, XLSX, image
// metadata, ffmpeg probing, hashing and dispatch by extension).
//
// Every source becomes a list of pages (EPUB chapters, DOCX parts, slides, sheets, or a single page for
// articles and text files) so passages, highlights and citations can say where they came from. The rules
// (cleaning, page labels, year parsing, which elements count as text) follow the Python readers exactly; the
// comparison is scripts/extract_parity.py plus parity_test.go. PDFs, OCR, vision, speech and video frames are
// separate steps and plug in through Readers.
package extract

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
)

// Page is one citable unit: label "12" for a PDF page, a chapter title for EPUB, "1" for articles,
// "part 2", "slide 3", "sheet Data".
type Page struct {
	Label string `json:"label"`
	Text  string `json:"text"`
}

// Source is what a reader returns (sources.Source). Author, Published, URL and Path are "" where Python has
// None. Meta holds JSON-able values (string, int, float64, bool, nil, []any, []string, map[string]any).
type Source struct {
	Title     string         `json:"title"`
	Kind      string         `json:"kind"` // pdf | epub | web | text | docx | pptx | xlsx | image | video | audio
	Pages     []Page         `json:"pages"`
	Author    string         `json:"author"`
	Published string         `json:"published"` // free-form date or year as found
	URL       string         `json:"url"`
	Path      string         `json:"path"`
	Meta      map[string]any `json:"meta"`
}

// Text is all pages joined by blank lines (Source.text).
func (s *Source) Text() string {
	parts := make([]string, len(s.Pages))
	for i, p := range s.Pages {
		parts[i] = p.Text
	}
	return strings.Join(parts, "\n\n")
}

// Extensions by reader, as in sources.py and media.py.
var (
	Readable     = set(".pdf", ".epub", ".md", ".markdown", ".txt", ".rst", ".html", ".htm")
	Uploadable   = union(Readable, set(".csv", ".json", ".xml", ".log")) // also imported, as plain text
	Video        = set(".mp4", ".mov", ".m4v", ".avi", ".mkv", ".webm", ".wmv", ".mpg", ".mpeg", ".3gp", ".ts")
	Audio        = set(".mp3", ".wav", ".m4a", ".flac", ".ogg", ".oga", ".opus", ".aac", ".wma")
	Image        = set(".jpg", ".jpeg", ".png", ".tif", ".tiff", ".gif", ".webp", ".bmp")
	Office       = set(".docx", ".xlsx", ".pptx")
	LegacyOffice = set(".doc", ".xls", ".ppt")
	Media        = union(Video, Audio, Image, Office)
)

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func union(ms ...map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, m := range ms {
		for k := range m {
			out[k] = true
		}
	}
	return out
}

// Suffix is the lower-cased extension the dispatch uses (Path.suffix.lower()).
func Suffix(path string) string { return strings.ToLower(pySuffix(path)) }

// IsMedia reports whether a file goes to the media readers (media.is_media).
func IsMedia(path string) bool { return Media[Suffix(path)] }

// SHA256File is the hex SHA-256 of a file's bytes (media.sha256_file).
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var (
	hyphenRE   = regexp.MustCompile(`-\n([a-z])`)
	trailWSRE  = regexp.MustCompile(`[ \t]+\n`)
	blankRunRE = regexp.MustCompile(`\n{3,}`)
	yearRE     = pyRe(`(1[5-9]\d\d|20\d\d)`)
)

// Clean is sources._clean: drop \r, re-join words hyphenated across lines, trim spaces before line ends,
// collapse runs of blank lines, strip.
func Clean(text string) string {
	text = strings.ReplaceAll(text, "\r", "")
	text = hyphenRE.ReplaceAllString(text, "$1")
	text = trailWSRE.ReplaceAllString(text, "\n")
	text = blankRunRE.ReplaceAllString(text, "\n\n")
	return pyStrip(text)
}

// Year is sources._year: the first year 1500-2099 in value, else value itself; "" for "".
func Year(value string) string {
	if value == "" {
		return ""
	}
	if m := yearRE.FindString(value); m != "" {
		return m
	}
	return value
}

// ErrUnsupported is returned by ReadAny for a format whose reader is not plugged in (PDF, image, audio, video).
var ErrUnsupported = errors.New("no reader for this format")
