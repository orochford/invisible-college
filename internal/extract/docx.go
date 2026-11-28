package extract

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	nsW       = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	relStyles = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles"
)

// ReadDOCX reads a Word document as media.read_docx does with python-docx: the body's paragraphs (headings
// marked "## "), then its tables (cells joined by " | "), packed into parts of about 4000 characters.
func ReadDOCX(path string) (*Source, error) {
	pkg, err := openOOXML(path)
	if err != nil {
		return nil, err
	}
	defer pkg.Close()
	main, err := pkg.mainPart()
	if err != nil {
		return nil, err
	}
	docRoot, err := pkg.xml(main)
	if err != nil {
		return nil, err
	}
	body := docRoot.child(nsW, "body")
	styles := docxStyles(pkg, main)
	var blocks []string
	for _, p := range body.kids(nsW, "p") {
		t := pyStrip(docxParaText(p))
		if t == "" {
			continue
		}
		if styles.isHeading(p) {
			t = "## " + t
		}
		blocks = append(blocks, t)
	}
	for _, tbl := range body.kids(nsW, "tbl") {
		blocks = append(blocks, docxTableText(tbl))
	}
	var parts []string
	cur := ""
	for _, b := range blocks {
		if pyLen(cur)+pyLen(b) > 4000 && cur != "" {
			parts = append(parts, cur)
			cur = ""
		}
		cur += b + "\n\n"
	}
	if pyStrip(cur) != "" {
		parts = append(parts, cur)
	}
	pages := make([]Page, 0, len(parts))
	for i, t := range parts {
		pages = append(pages, Page{fmt.Sprintf("part %d", i+1), pyStrip(t)})
	}
	if len(pages) == 0 {
		pages = []Page{{"1", ""}}
	}
	cp := pkg.coreProps(pkg.corePart())
	title := cp.title
	if title == "" {
		title = pyStem(path)
	}
	modified := ""
	if cp.modified != nil {
		modified = cp.modified.Format("2006-01-02 15:04:05") + "+00:00" // python-docx: aware, in UTC
	}
	return &Source{Title: pyStrip(title), Kind: "docx", Pages: pages, Author: cp.creator, Published: isoDate(cp.created),
		Path: path, Meta: map[string]any{"office": map[string]any{"last_modified_by": cp.lastModifiedBy,
			"modified": modified}}}, nil
}

// docxParaText is CT_P.text: the w:r and w:hyperlink children (not runs inside w:ins, w:smartTag, fields...).
func docxParaText(p *xnode) string {
	var sb strings.Builder
	for _, k := range p.Kids {
		if k.Space != nsW {
			continue
		}
		switch k.Local {
		case "r":
			docxRunText(k, &sb)
		case "hyperlink":
			for _, r := range k.kids(nsW, "r") {
				docxRunText(r, &sb)
			}
		}
	}
	return sb.String()
}

func docxRunText(r *xnode, sb *strings.Builder) {
	for _, e := range r.Kids {
		if e.Space != nsW {
			continue
		}
		switch e.Local {
		case "t":
			sb.WriteString(e.Text)
		case "tab", "ptab":
			sb.WriteByte('\t')
		case "cr":
			sb.WriteByte('\n')
		case "br":
			if t, ok := e.attr(nsW, "type"); !ok || t == "textWrapping" {
				sb.WriteByte('\n')
			}
		case "noBreakHyphen":
			sb.WriteByte('-')
		}
	}
}

type docxStyleSet struct {
	byID          map[string]*xnode
	defaultPara   *xnode
	haveStylesXML bool
}

func docxStyles(pkg *ooxmlPkg, main string) docxStyleSet {
	s := docxStyleSet{byID: map[string]*xnode{}}
	r, ok := relOfType(pkg.rels(main), relStyles)
	if !ok {
		return s // python-docx falls back to its own default styles, where Normal is the default
	}
	root, err := pkg.xml(r.target)
	if err != nil {
		return s
	}
	s.haveStylesXML = true
	for _, st := range root.kids(nsW, "style") {
		id := st.get(nsW, "styleId")
		if _, dup := s.byID[id]; !dup {
			s.byID[id] = st
		}
		if st.get(nsW, "type") == "paragraph" && onOff(st.get(nsW, "default")) {
			s.defaultPara = st // the last default, as the spec says
		}
	}
	return s
}

func onOff(v string) bool { return v == "1" || v == "true" || v == "on" }

// isHeading is p.style.name.lower().startswith("heading"): the paragraph's style, or the default paragraph
// style when it has none or names a missing or non-paragraph style.
func (s docxStyleSet) isHeading(p *xnode) bool {
	var st *xnode
	if ppr := p.child(nsW, "pPr"); ppr != nil {
		if ps := ppr.child(nsW, "pStyle"); ps != nil {
			if id := ps.get(nsW, "val"); id != "" {
				if c := s.byID[id]; c != nil && c.get(nsW, "type") == "paragraph" {
					st = c
				}
			}
		}
	}
	if st == nil {
		st = s.defaultPara
	}
	if st == nil {
		return false
	}
	name := st.child(nsW, "name")
	if name == nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(name.get(nsW, "val")), "heading")
}

// docxTableText is the rows of a table, each " | "-joined cell texts (python-docx _Row.cells: a cell spanning
// columns repeats, a vertically merged continuation repeats the cell above).
func docxTableText(tbl *xnode) string {
	trs := tbl.kids(nsW, "tr")
	rows := make([]string, 0, len(trs))
	for ri, tr := range trs {
		var cells []string
		for _, tc := range tr.kids(nsW, "tc") {
			for _, c := range docxTcCells(trs, ri, tr, tc, 0) {
				cells = append(cells, pyStrip(c))
			}
		}
		rows = append(rows, strings.Join(cells, " | "))
	}
	return strings.Join(rows, "\n")
}

func docxTcCells(trs []*xnode, ri int, tr, tc *xnode, depth int) []string {
	if vMerge(tc) == "continue" && depth < 1000 {
		if ri > 0 {
			above := trs[ri-1]
			if a := tcAtGridOffset(above, gridOffset(tr, tc)); a != nil {
				return docxTcCells(trs, ri-1, above, a, depth+1)
			}
		}
		// python-docx raises ValueError here; treat the cell as holding its own content
	}
	text := docxCellText(tc)
	n := gridSpan(tc)
	out := make([]string, n)
	for i := range out {
		out[i] = text
	}
	return out
}

func docxCellText(tc *xnode) string {
	ps := tc.kids(nsW, "p")
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = docxParaText(p)
	}
	return strings.Join(parts, "\n")
}

func tcPr(tc *xnode) *xnode { return tc.child(nsW, "tcPr") }

func gridSpan(tc *xnode) int {
	if pr := tcPr(tc); pr != nil {
		if g := pr.child(nsW, "gridSpan"); g != nil {
			if v, err := strconv.Atoi(g.get(nsW, "val")); err == nil {
				return v
			}
		}
	}
	return 1
}

func vMerge(tc *xnode) string {
	if pr := tcPr(tc); pr != nil {
		if v := pr.child(nsW, "vMerge"); v != nil {
			if val, ok := v.attr(nsW, "val"); ok {
				return val
			}
			return "continue"
		}
	}
	return ""
}

func gridBefore(tr *xnode) int {
	if pr := tr.child(nsW, "trPr"); pr != nil {
		if g := pr.child(nsW, "gridBefore"); g != nil {
			if v, err := strconv.Atoi(g.get(nsW, "val")); err == nil {
				return v
			}
		}
	}
	return 0
}

func gridOffset(tr, tc *xnode) int {
	off := gridBefore(tr)
	for _, c := range tr.kids(nsW, "tc") {
		if c == tc {
			break
		}
		off += gridSpan(c)
	}
	return off
}

func tcAtGridOffset(tr *xnode, offset int) *xnode {
	remaining := offset - gridBefore(tr)
	for _, tc := range tr.kids(nsW, "tc") {
		if remaining < 0 {
			break
		}
		if remaining == 0 {
			return tc
		}
		remaining -= gridSpan(tc)
	}
	return nil
}
