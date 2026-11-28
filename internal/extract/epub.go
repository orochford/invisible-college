package extract

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
)

const (
	nsOPF       = "http://www.idpf.org/2007/opf"
	nsDC        = "http://purl.org/dc/elements/1.1/"
	nsContainer = "urn:oasis:names:tc:opendocument:xmlns:container"
)

// dcValue is one Dublin Core element of the OPF: its .text (nil when empty) and attribute values.
type dcValue struct {
	text  *string
	attrs []string
}

type epubItem struct {
	id, file, mediaType string
	props               []string
	cover               bool // an xhtml item with properties="cover": ebooklib renders its own cover page
}

// ReadEPUB reads an EPUB (or an unpacked EPUB directory) chapter by chapter in spine order, as read_epub does
// with ebooklib: every spine item that is an XHTML document becomes a page labelled by its first h1-h3 (or
// "ch. N"); pages under 40 characters (covers, separators) are skipped.
func ReadEPUB(path string) (*Source, error) {
	var fsys fs.FS
	if st, err := os.Stat(path); err == nil && st.IsDir() {
		fsys = os.DirFS(path)
	} else {
		zr, err := zip.OpenReader(path)
		if err != nil {
			return nil, fmt.Errorf("Bad Zip file: %w", err)
		}
		defer zr.Close()
		fsys = zr
	}
	read := func(name string) ([]byte, error) {
		name = pyNormpath(name)
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("EPUB has no %q: %w", name, err)
		}
		return b, nil
	}
	raw, err := read("META-INF/container.xml")
	if err != nil {
		return nil, err
	}
	ctr, err := parseXML(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	opfFile := ""
	var findRoot func(*xnode)
	findRoot = func(n *xnode) {
		for _, k := range n.Kids {
			if k.Space == nsContainer && k.Local == "rootfile" {
				if mt, ok := k.attr("", "media-type"); ok && mt == "application/oebps-package+xml" {
					opfFile = k.get("", "full-path")
				}
			}
			findRoot(k)
		}
	}
	findRoot(ctr)
	opfDir := pyDirname(opfFile)
	raw, err = read(opfFile)
	if err != nil {
		return nil, fmt.Errorf("Can not find container file: %w", err)
	}
	opfDoc, err := parseXML(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var pkg *xnode
	if len(opfDoc.Kids) > 0 {
		pkg = opfDoc.Kids[0]
	}
	metadata := pkg.child(nsOPF, "metadata")
	if metadata == nil {
		return nil, fmt.Errorf("EPUB package has no metadata")
	}
	dcs := map[string][]dcValue{}
	for _, t := range metadata.Kids {
		if t.Space != nsDC {
			continue
		}
		v := dcValue{}
		if t.Text != "" {
			s := t.Text
			v.text = &s
		}
		for _, a := range t.Attr {
			v.attrs = append(v.attrs, a.Value)
		}
		dcs[t.Local] = append(dcs[t.Local], v)
	}
	// manifest, in order; every file must exist, as ebooklib reads them all
	var items []epubItem
	for _, r := range pkg.child(nsOPF, "manifest").kids(nsOPF, "item") {
		mt := r.get("", "media-type")
		var props []string
		if p := r.get("", "properties"); p != "" {
			props = strings.Split(p, " ")
		}
		href := r.get("", "href")
		file := pyUnquote(href)
		it := epubItem{id: r.get("", "id"), file: file, mediaType: mt, props: props}
		readName := pyJoin(opfDir, file)
		if mt == "application/xhtml+xml" && contains(props, "nav") {
			readName = pyJoin(opfDir, href) // ebooklib reads the nav document by its raw href
		} else if mt == "application/xhtml+xml" && contains(props, "cover") {
			it.id, it.cover = "cover", true
		}
		if _, err := fs.Stat(fsys, pyNormpath(readName)); err != nil {
			return nil, fmt.Errorf("EPUB manifest names a missing file %q", readName)
		}
		it.file = readName
		items = append(items, it)
	}
	byID := func(id string) *epubItem {
		for i := range items {
			if items[i].id == id {
				return &items[i]
			}
		}
		return nil
	}
	spine := pkg.child(nsOPF, "spine")
	if spine == nil {
		return nil, fmt.Errorf("EPUB package has no spine")
	}
	var pages []Page
	for _, ref := range spine.Kids {
		idref, ok := ref.attr("", "idref")
		if !ok {
			continue
		}
		it := byID(idref)
		if it == nil || it.mediaType != "application/xhtml+xml" || it.cover {
			continue // not a document; ebooklib's own cover page holds only an image
		}
		content, err := read(it.file)
		if err != nil {
			return nil, err
		}
		heading, text := epubChapterText(content)
		if pyLen(text) < 40 { // skip covers, blank separators
			continue
		}
		label := heading
		if label == "" {
			label = fmt.Sprintf("ch. %d", len(pages)+1)
		}
		pages = append(pages, Page{label, text})
	}

	dc := func(name string) *string {
		if v := dcs[name]; len(v) > 0 {
			return v[0].text
		}
		return nil
	}
	texts := make([]string, len(pages))
	for i, p := range pages {
		texts[i] = p.Text
	}
	details := hintsFromPages(texts)
	for k, v := range epubMetadata(dcs) {
		details[k] = v
	}
	src := &Source{Kind: "epub", Pages: pages, Path: path, Title: pyStem(path)}
	if src.Pages == nil {
		src.Pages = []Page{}
	}
	if t := dc("title"); t != nil {
		src.Title = *t
	}
	if a := dc("creator"); a != nil {
		src.Author = *a
	}
	if d := dc("date"); d != nil {
		src.Published = Year(*d)
	}
	if src.Published == "" {
		if y, ok := details["copyright_year"].(string); ok {
			src.Published = y
		}
	}
	meta := map[string]any{"chapters": len(pages), "publisher": strOrNil(dc("publisher")),
		"language": strOrNil(dc("language"))}
	if len(details) > 0 {
		meta["book"] = details
	}
	src.Meta = meta
	return src, nil
}

func strOrNil(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

var tagRE = regexp.MustCompile(`<[^>]+>`)

// epubMetadata is books.epub_metadata: ISBN, publisher, language, description, subjects and authors from the OPF.
// (calibre:series is looked up there too, but ebooklib never files OPF <meta> where that lookup reads, so it
// is never set.)
func epubMetadata(dcs map[string][]dcValue) map[string]any {
	all := func(name string) []string {
		var out []string
		for _, v := range dcs[name] {
			if v.text != nil && pyStrip(*v.text) != "" {
				out = append(out, pyStrip(*v.text))
			}
		}
		return out
	}
	out := map[string]any{}
	for _, ident := range dcs["identifier"] {
		value := ""
		if ident.text != nil {
			value = *ident.text
		}
		scheme := strings.ToLower(strings.Join(ident.attrs, " "))
		v := isbnValid(strings.ReplaceAll(value, "urn:isbn:", ""))
		if v != "" && (strings.Contains(scheme, "isbn") || strings.Contains(strings.ToLower(value), "isbn") ||
			countDigits(value) == 10 || countDigits(value) == 13) {
			out["isbn"] = v
			break
		}
	}
	for _, kn := range [][2]string{{"publisher", "publisher"}, {"language", "language"}, {"description", "description"}} {
		if vals := all(kn[1]); len(vals) > 0 {
			out[kn[0]] = pySlice(pyStrip(tagRE.ReplaceAllString(vals[0], " ")), 1000)
		}
	}
	if subjects := all("subject"); len(subjects) > 0 {
		out["subjects"] = subjects[:min(12, len(subjects))]
	}
	if creators := all("creator"); len(creators) > 1 {
		out["authors"] = creators
	}
	return out
}
