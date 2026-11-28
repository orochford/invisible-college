package extract

import (
	"strings"

	"golang.org/x/net/html"
)

// articleText writes go-trafilatura's extracted tree as Python trafilatura's xmltotxt does without formatting
// (go-trafilatura's own ContentText is one line): a line per paragraph, heading, quote, code block and line
// break, "- " list items indented two spaces per nesting level, table rows as "| a | b |" with "|---|" under a
// header row.
func articleText(root *html.Node) string {
	w := &textWriter{}
	w.node(root, 0)
	return w.sb.String()
}

type textWriter struct {
	sb strings.Builder
}

var blockElems = set("p", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "pre", "ul", "ol", "dl", "table",
	"div", "section", "article", "main", "figure", "figcaption", "header", "footer", "aside", "dd", "dt", "hr",
	"address", "details", "summary")

func (w *textWriter) last() byte {
	s := w.sb.String()
	if s == "" {
		return '\n'
	}
	return s[len(s)-1]
}

func (w *textWriter) newline() {
	if w.last() != '\n' {
		// drop trailing spaces of the line
		s := strings.TrimRight(w.sb.String(), " ")
		w.sb.Reset()
		w.sb.WriteString(s)
		if s != "" {
			w.sb.WriteByte('\n')
		}
	}
}

func (w *textWriter) text(s string) {
	if s == "" {
		return
	}
	collapsed := strings.Join(pyFields(s), " ")
	if collapsed == "" {
		if w.last() != '\n' && w.last() != ' ' {
			w.sb.WriteByte(' ')
		}
		return
	}
	if pyIsSpace(rune(s[0])) && w.last() != '\n' && w.last() != ' ' {
		w.sb.WriteByte(' ')
	}
	w.sb.WriteString(collapsed)
	if r := []rune(s); pyIsSpace(r[len(r)-1]) {
		w.sb.WriteByte(' ')
	}
}

func (w *textWriter) node(n *html.Node, listDepth int) {
	switch n.Type {
	case html.TextNode:
		w.text(n.Data)
		return
	case html.ElementNode:
	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			w.node(c, listDepth)
		}
		return
	}
	tag := n.Data
	switch tag {
	case "script", "style", "noscript", "template":
		return
	case "br", "hr":
		w.newline()
		return
	case "pre", "code":
		if tag == "pre" {
			w.newline()
			w.sb.WriteString(strings.Trim(textContent(n), "\n"))
			w.newline()
			return
		}
	case "ul", "ol":
		w.newline()
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			w.node(c, listDepth+1)
		}
		w.newline()
		return
	case "li":
		w.newline()
		w.sb.WriteString(strings.Repeat("  ", max(listDepth-1, 0)) + "- ")
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			w.node(c, listDepth)
		}
		w.newline()
		return
	case "table":
		w.newline()
		w.table(n)
		w.newline()
		return
	}
	if blockElems[tag] {
		w.newline()
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.node(c, listDepth)
	}
	if blockElems[tag] {
		w.newline()
	}
}

func (w *textWriter) table(t *html.Node) {
	var rows []*html.Node
	var find func(*html.Node)
	find = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			switch c.Data {
			case "tr":
				rows = append(rows, c)
			case "table":
			default:
				find(c)
			}
		}
	}
	find(t)
	for _, r := range rows {
		var cells []string
		head := false
		for c := r.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && (c.Data == "td" || c.Data == "th") {
				if c.Data == "th" {
					head = true
				}
				cw := &textWriter{}
				cw.node(c, 0)
				cells = append(cells, strings.Join(pyFields(cw.sb.String()), " "))
			}
		}
		if len(cells) == 0 {
			continue
		}
		w.newline()
		w.sb.WriteString("| " + strings.Join(cells, " | ") + " |")
		if head {
			w.sb.WriteString("\n|" + strings.Repeat("---|", len(cells)))
		}
		w.newline()
	}
}
