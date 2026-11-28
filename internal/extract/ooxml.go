package extract

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Office Open XML packages read with archive/zip and encoding/xml (no Office library), following what
// python-docx, python-pptx and openpyxl read.

const (
	nsRels    = "http://schemas.openxmlformats.org/package/2006/relationships"
	nsR       = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	nsCP      = "http://schemas.openxmlformats.org/package/2006/metadata/core-properties"
	nsDCTerms = "http://purl.org/dc/terms/"
	relOffice = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument"
	relCore   = "http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties"
)

type ooxmlPkg struct {
	zr    *zip.ReadCloser
	files map[string]*zip.File
}

func openOOXML(path string) (*ooxmlPkg, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("not an Office Open XML package: %w", err)
	}
	p := &ooxmlPkg{zr: zr, files: map[string]*zip.File{}}
	for _, f := range zr.File {
		p.files[f.Name] = f
	}
	return p, nil
}

func (p *ooxmlPkg) Close() error { return p.zr.Close() }

func (p *ooxmlPkg) has(name string) bool { _, ok := p.files[name]; return ok }

func (p *ooxmlPkg) open(name string) (io.ReadCloser, error) {
	f, ok := p.files[name]
	if !ok {
		return nil, fmt.Errorf("package has no part %s", name)
	}
	return f.Open()
}

func (p *ooxmlPkg) read(name string) ([]byte, error) {
	rc, err := p.open(name)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func (p *ooxmlPkg) xml(name string) (*xnode, error) {
	b, err := p.read(name)
	if err != nil {
		return nil, err
	}
	doc, err := parseXML(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if len(doc.Kids) == 0 {
		return nil, fmt.Errorf("%s: empty part", name)
	}
	return doc.Kids[0], nil
}

type rel struct{ id, typ, target string }

// rels are the relationships of a part ("" for the package), targets resolved to part names.
func (p *ooxmlPkg) rels(part string) []rel {
	dir, base := "", part
	if i := strings.LastIndex(part, "/"); i >= 0 {
		dir, base = part[:i], part[i+1:]
	}
	relsName := pyJoin(dir, "_rels/"+base+".rels")
	root, err := p.xml(relsName)
	if err != nil {
		return nil
	}
	var out []rel
	for _, r := range root.kids(nsRels, "Relationship") {
		if r.get("", "TargetMode") == "External" {
			continue
		}
		t := r.get("", "Target")
		if strings.HasPrefix(t, "/") {
			t = t[1:]
		} else {
			t = pyNormpath(pyJoin(dir, t))
		}
		out = append(out, rel{r.get("", "Id"), r.get("", "Type"), t})
	}
	return out
}

func relOfType(rs []rel, typ string) (rel, bool) {
	for _, r := range rs {
		if r.typ == typ {
			return r, true
		}
	}
	return rel{}, false
}

func relByID(rs []rel, id string) (rel, bool) {
	for _, r := range rs {
		if r.id == id {
			return r, true
		}
	}
	return rel{}, false
}

// mainPart is the package's officeDocument part (word/document.xml, ppt/presentation.xml, xl/workbook.xml).
func (p *ooxmlPkg) mainPart() (string, error) {
	r, ok := relOfType(p.rels(""), relOffice)
	if !ok || !p.has(r.target) {
		return "", fmt.Errorf("package has no main document part")
	}
	return r.target, nil
}

// coreProps are docProps/core.xml as python-docx/python-pptx/openpyxl read them; present is false without one.
type coreProps struct {
	present                        bool
	title, creator, lastModifiedBy string
	created, modified              *time.Time
	createdOffset, modifiedOffset  bool // the value carried a numeric offset (python-pptx: aware datetime)
}

func (p *ooxmlPkg) coreProps(name string) coreProps {
	root, err := p.xml(name)
	if err != nil || root.Local != "coreProperties" {
		return coreProps{}
	}
	text := func(space, local string) string {
		if n := root.child(space, local); n != nil {
			return n.Text
		}
		return ""
	}
	cp := coreProps{present: true, title: text(nsDC, "title"), creator: text(nsDC, "creator"),
		lastModifiedBy: text(nsCP, "lastModifiedBy")}
	if n := root.child(nsDCTerms, "created"); n != nil {
		cp.created, cp.createdOffset = parseW3CDTF(n.Text)
	}
	if n := root.child(nsDCTerms, "modified"); n != nil {
		cp.modified, cp.modifiedOffset = parseW3CDTF(n.Text)
	}
	return cp
}

// corePart is the core-properties part named by the package relationships (python-docx/-pptx).
func (p *ooxmlPkg) corePart() string {
	if r, ok := relOfType(p.rels(""), relCore); ok {
		return r.target
	}
	return ""
}

var (
	w3cTemplates = []*regexp.Regexp{
		regexp.MustCompile(`^(\d{4})-(1[0-2]|0[1-9]|[1-9])-(3[01]|[12]\d|0[1-9]|[1-9]| [1-9])T(2[0-3]|[0-1]\d|\d):([0-5]\d|\d):(6[0-1]|[0-5]\d|\d)$`),
		regexp.MustCompile(`^(\d{4})-(1[0-2]|0[1-9]|[1-9])-(3[01]|[12]\d|0[1-9]|[1-9]| [1-9])$`),
		regexp.MustCompile(`^(\d{4})-(1[0-2]|0[1-9]|[1-9])$`),
		regexp.MustCompile(`^(\d{4})$`),
	}
	offsetRE = regexp.MustCompile(`^([+-])(\d\d):(\d\d)`)
)

// parseW3CDTF is the core-properties date parser of python-docx/python-pptx: strptime on the first 19
// characters with the last matching template, then a "+hh:mm" offset (exactly 6 characters) folded into UTC.
// nil when it does not parse.
func parseW3CDTF(s string) (*time.Time, bool) {
	part, off := s, ""
	if len(s) > 19 {
		part, off = s[:19], s[19:]
	}
	var t *time.Time
	for _, re := range w3cTemplates {
		m := re.FindStringSubmatch(part)
		if m == nil {
			continue
		}
		f := make([]int, 6)
		f[1], f[2] = 1, 1
		for i := 1; i < len(m); i++ {
			f[i-1], _ = strconv.Atoi(strings.TrimSpace(m[i]))
		}
		if f[5] > 59 { // strptime accepts :60/:61, datetime does not
			continue
		}
		v := time.Date(f[0], time.Month(f[1]), f[2], f[3], f[4], f[5], 0, time.UTC)
		if v.Day() != f[2] || f[0] < 1 { // 31 February and year 0 are ValueErrors
			continue
		}
		t = &v
	}
	if t == nil {
		return nil, false
	}
	if len(off) == 6 {
		m := offsetRE.FindStringSubmatch(off)
		if m == nil {
			return nil, false
		}
		h, _ := strconv.Atoi(m[2])
		mi, _ := strconv.Atoi(m[3])
		d := time.Duration(h)*time.Hour + time.Duration(mi)*time.Minute
		if m[1] == "+" {
			d = -d
		}
		v := t.Add(d)
		return &v, true
	}
	return t, false
}

// isoDate is datetime.date().isoformat().
func isoDate(t *time.Time) string {
	if t == nil {
		return ""
	}
	return fmt.Sprintf("%04d-%02d-%02d", t.Year(), int(t.Month()), t.Day())
}
