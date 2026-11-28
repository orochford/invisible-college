package extract

import (
	"fmt"
	"strings"
)

const (
	nsP      = "http://schemas.openxmlformats.org/presentationml/2006/main"
	nsA      = "http://schemas.openxmlformats.org/drawingml/2006/main"
	relNotes = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide"
)

var pptxShapeTags = set("sp", "grpSp", "graphicFrame", "cxnSp", "pic", "contentPart")

// ReadPPTX reads a presentation as media.read_pptx does with python-pptx: one page per slide with the text of
// its top-level text shapes (group members, tables and charts are not read) and its speaker notes.
func ReadPPTX(path string) (*Source, error) {
	pkg, err := openOOXML(path)
	if err != nil {
		return nil, err
	}
	defer pkg.Close()
	main, err := pkg.mainPart()
	if err != nil {
		return nil, err
	}
	prs, err := pkg.xml(main)
	if err != nil {
		return nil, err
	}
	rels := pkg.rels(main)
	var pages []Page
	for i, sid := range prs.child(nsP, "sldIdLst").kids(nsP, "sldId") {
		r, ok := relByID(rels, sid.get(nsR, "id"))
		if !ok {
			return nil, fmt.Errorf("slide %d: no relationship %s", i+1, sid.get(nsR, "id"))
		}
		slide, err := pkg.xml(r.target)
		if err != nil {
			return nil, err
		}
		var texts []string
		for _, sh := range spTreeShapes(slide) {
			if sh.Local != "sp" {
				continue
			}
			if t := pyStrip(txBodyText(sh.child(nsP, "txBody"))); t != "" {
				texts = append(texts, t)
			}
		}
		if nr, ok := relOfType(pkg.rels(r.target), relNotes); ok {
			if notes, err := pkg.xml(nr.target); err == nil {
				if ph := notesBody(notes); ph != nil {
					if t := pyStrip(txBodyText(ph.child(nsP, "txBody"))); t != "" {
						texts = append(texts, "NOTES: "+t)
					}
				}
			}
		}
		pages = append(pages, Page{fmt.Sprintf("slide %d", i+1), strings.Join(texts, "\n")})
	}
	if len(pages) == 0 {
		pages = []Page{{"1", ""}}
	}
	cp := pkg.coreProps(pkg.corePart())
	title := cp.title
	if title == "" {
		title = pyStem(path)
	}
	return &Source{Title: pyStrip(title), Kind: "pptx", Pages: pages, Author: cp.creator,
		Published: isoDate(cp.created), Path: path, Meta: map[string]any{}}, nil
}

func spTreeShapes(part *xnode) []*xnode {
	tree := part.child(nsP, "cSld").child(nsP, "spTree")
	var out []*xnode
	for _, k := range tree.Kids {
		if k.Space == nsP && pptxShapeTags[k.Local] {
			out = append(out, k)
		}
	}
	return out
}

// notesBody is the notes slide's first placeholder of type body (NotesSlide.notes_placeholder), when it is a
// text shape.
func notesBody(notes *xnode) *xnode {
	for _, sh := range spTreeShapes(notes) {
		var nv *xnode
		for _, k := range sh.Kids {
			if k.Space == nsP && strings.HasPrefix(k.Local, "nv") && strings.HasSuffix(k.Local, "Pr") {
				nv = k
				break
			}
		}
		ph := nv.child(nsP, "nvPr").child(nsP, "ph")
		if ph == nil {
			continue
		}
		typ, ok := ph.attr("", "type")
		if !ok {
			typ = "obj"
		}
		if typ == "body" {
			if sh.Local != "sp" {
				return nil
			}
			return sh
		}
	}
	return nil
}

// txBodyText is TextFrame.text: paragraphs joined by "\n"; in each, runs and fields give their text and a
// line break gives "\v".
func txBodyText(tx *xnode) string {
	if tx == nil {
		return ""
	}
	ps := tx.kids(nsA, "p")
	out := make([]string, len(ps))
	for i, p := range ps {
		var sb strings.Builder
		for _, k := range p.Kids {
			if k.Space != nsA {
				continue
			}
			switch k.Local {
			case "r", "fld":
				if t := k.child(nsA, "t"); t != nil {
					sb.WriteString(t.Text)
				}
			case "br":
				sb.WriteByte('\v')
			}
		}
		out[i] = sb.String()
	}
	return strings.Join(out, "\n")
}
