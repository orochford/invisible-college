package extract

import (
	"os"
	"path/filepath"
	"strings"
)

var mdTitleRE = pyRe(`^\s*#\s+(.+)`)

// ReadText reads a text, Markdown or HTML file (sources.read_text). The file is decoded as UTF-8 with
// replacement and universal newlines; an .html/.htm file goes through HTMLToText, a file starting with a
// Markdown "# " heading is titled by it.
func ReadText(path string) (*Source, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw := strings.ReplaceAll(strings.ReplaceAll(decodeUTF8(b), "\r\n", "\n"), "\r", "\n")
	if s := Suffix(path); s == ".html" || s == ".htm" {
		heading, text := HTMLToText(raw)
		if heading == "" {
			heading = pyStem(path)
		}
		return &Source{Title: heading, Kind: "text", Pages: []Page{{"1", text}}, Path: path, Meta: map[string]any{}}, nil
	}
	title := baseName(path)
	if m := mdTitleRE.FindStringSubmatch(raw); m != nil {
		title = pyStrip(m[1])
	}
	return &Source{Title: title, Kind: "text", Pages: []Page{{"1", Clean(raw)}}, Path: path, Meta: map[string]any{}}, nil
}

// ReadPath reads a local file by extension (sources.read_path): EPUB, else text. PDFs go to pdf, the PDF
// reader plugged in by the caller; ErrUnsupported without one.
func ReadPath(path string, pdf func(string) (*Source, error)) (*Source, error) {
	p := resolvePath(path)
	switch Suffix(p) {
	case ".pdf":
		if pdf == nil {
			return nil, ErrUnsupported
		}
		return pdf(p)
	case ".epub":
		return ReadEPUB(p)
	}
	return ReadText(p)
}

// resolvePath is Path(path).expanduser().resolve().
func resolvePath(path string) string {
	p := expandUser(pyPath(path))
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return p
}
