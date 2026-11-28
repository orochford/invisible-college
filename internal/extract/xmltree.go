package extract

import (
	"encoding/xml"
	"io"
	"strings"

	"golang.org/x/net/html/charset"
)

// xnode is a minimal XML element tree for OPF and OOXML parts, with lxml's notion of .text (the character data
// before the first child node).
type xnode struct {
	Space, Local string
	Attr         []xml.Attr // namespace declarations left out, as lxml's .items() does
	Kids         []*xnode
	Text         string
	textDone     bool
}

// parseXML reads an XML document leniently (HTML entities resolved, missing end tags invented), as
// lxml's recover=True parser does for OPF files.
func parseXML(r io.Reader) (*xnode, error) {
	d := xml.NewDecoder(r)
	d.Strict = false
	d.Entity = xml.HTMLEntity
	d.CharsetReader = charset.NewReaderLabel
	root := &xnode{}
	stack := []*xnode{root}
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if len(root.Kids) > 0 {
				break // keep what was read, as recover=True does
			}
			return nil, err
		}
		top := stack[len(stack)-1]
		switch t := tok.(type) {
		case xml.StartElement:
			n := &xnode{Space: t.Name.Space, Local: t.Name.Local}
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
					continue
				}
				n.Attr = append(n.Attr, a)
			}
			top.Kids = append(top.Kids, n)
			top.textDone = true
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if !top.textDone {
				top.Text += string(t)
			}
		case xml.Comment, xml.ProcInst:
			top.textDone = true
		}
	}
	return root, nil
}

func (n *xnode) attr(space, local string) (string, bool) {
	for _, a := range n.Attr {
		if a.Name.Local == local && a.Name.Space == space {
			return a.Value, true
		}
	}
	return "", false
}

func (n *xnode) get(space, local string) string {
	v, _ := n.attr(space, local)
	return v
}

// child is the first child element with this name; kids are all of them, in order.
func (n *xnode) child(space, local string) *xnode {
	if n == nil {
		return nil
	}
	for _, k := range n.Kids {
		if k.Local == local && k.Space == space {
			return k
		}
	}
	return nil
}

func (n *xnode) kids(space, local string) []*xnode {
	if n == nil {
		return nil
	}
	var out []*xnode
	for _, k := range n.Kids {
		if k.Local == local && k.Space == space {
			out = append(out, k)
		}
	}
	return out
}

// pyNormpath is posixpath.normpath.
func pyNormpath(p string) string {
	if p == "" {
		return "."
	}
	lead := ""
	if strings.HasPrefix(p, "/") {
		lead = "/"
		if strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///") {
			lead = "//"
		}
	}
	var out []string
	for _, c := range strings.Split(p, "/") {
		switch {
		case c == "" || c == ".":
		case c == ".." && (len(out) > 0 && out[len(out)-1] != ".."):
			out = out[:len(out)-1]
		case c == ".." && lead != "":
		default:
			out = append(out, c)
		}
	}
	s := lead + strings.Join(out, "/")
	if s == "" {
		return "."
	}
	return s
}

// pyJoin is posixpath.join(a, b).
func pyJoin(a, b string) string {
	switch {
	case strings.HasPrefix(b, "/"):
		return b
	case a == "" || strings.HasSuffix(a, "/"):
		return a + b
	}
	return a + "/" + b
}

func pyDirname(p string) string {
	i := strings.LastIndex(p, "/") + 1
	head := p[:i]
	if head != "" && strings.Trim(head, "/") != "" {
		head = strings.TrimRight(head, "/")
	}
	return head
}
