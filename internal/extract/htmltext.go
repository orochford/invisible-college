package extract

import (
	"bytes"
	"io"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// HTML to text as sources._html_to_text does it with lxml.html: drop script/style/nav, take the first
// h1/h2/h3 as the heading, and keep the text of every p, h1-h4, li, blockquote and pre (nested ones too) with
// whitespace collapsed, one block per paragraph; with no such elements, the whole text.
//
// The tree comes from golang.org/x/net/html (HTML5) instead of libxml2. Two libxml2 habits that change the text
// are reproduced: XML-style empty elements (<p/>, <title/>) are empty, and the element lxml.html.fromstring
// returns (the document, the body, or the body's only child) decides what the no-blocks fallback covers.

// HTMLToText returns the heading ("" for none) and the cleaned text of an HTML string (sources._html_to_text
// on str input, as read_text passes it).
func HTMLToText(src string) (heading, text string) {
	doc, hasHead := parseLikeLibxml(src, false)
	return blocksText(doc, fragmentRoot(doc, looksFullHTML(src), hasHead))
}

var fullHTMLRE = regexp.MustCompile(`(?i)^` + pyWS + `*<(?:html|!doctype)`)

// looksFullHTML is lxml.html's _looks_like_full_html_unicode.
func looksFullHTML(s string) bool { return fullHTMLRE.MatchString(s) }

var voidElements = set("area", "base", "br", "col", "embed", "hr", "img", "input", "keygen", "link", "meta",
	"param", "source", "track", "wbr")

// headOnly are the elements that make libxml2 open a <head> when they come before any body content.
var headOnly = set("head", "title", "meta", "style", "script", "link", "base")

// parseLikeLibxml parses src with noscript content as markup (lxml has no scripting) after rewriting
// <tag/> on non-void elements to <tag></tag>. hasHead reports whether libxml2 would have created a head
// element: an explicit <head> or a head-only element before any body content.
func parseLikeLibxml(src string, stopAtBodyEnd bool) (doc *html.Node, hasHead bool) {
	var buf bytes.Buffer
	buf.Grow(len(src) + 64)
	buf.WriteString("<!DOCTYPE html>") // libxml2 closes a <p> at <table> as no-quirks HTML5 does
	r := strings.NewReader(src)
	z := html.NewTokenizer(r)
	deciding := true
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			if z.Err() != io.EOF {
				buf.Write(z.Raw())
			}
			break
		}
		raw := z.Raw()
		switch tt {
		case html.SelfClosingTagToken:
			name, _ := z.TagName()
			if deciding {
				hasHead, deciding = decideHead(string(name), hasHead)
			}
			if !voidElements[string(name)] && bytes.HasSuffix(raw, []byte("/>")) {
				buf.Write(raw[:len(raw)-2])
				buf.WriteString("></")
				buf.Write(name)
				buf.WriteByte('>')
				if rawTextElements[string(name)] {
					// the tokenizer now expects <title>'s text; <title/> has none, so start a new one
					rest := append([]byte(nil), z.Buffered()...)
					z = html.NewTokenizer(io.MultiReader(bytes.NewReader(rest), r))
				}
				continue
			}
		case html.StartTagToken:
			if deciding {
				name, _ := z.TagName()
				hasHead, deciding = decideHead(string(name), hasHead)
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if string(name) == "html" || (stopAtBodyEnd && string(name) == "body") {
				buf.Write(raw)
				goto parse // libxml2 drops what follows </html>
			}
		case html.TextToken:
			if deciding && strings.TrimLeft(string(raw), " \t\n\r\f") != "" {
				deciding = false
			}
		}
		buf.Write(raw)
	}
parse:
	doc, err := html.ParseWithOptions(&buf, html.ParseOptionEnableScripting(false))
	if err != nil {
		doc, _ = html.Parse(strings.NewReader(""))
	}
	return doc, hasHead
}

var rawTextElements = set("iframe", "noembed", "noframes", "noscript", "plaintext", "script", "style", "textarea",
	"title", "xmp")

func decideHead(name string, cur bool) (hasHead, deciding bool) {
	switch {
	case name == "html":
		return cur, true
	case headOnly[name]:
		return true, false
	}
	return cur, false
}

func findElem(n *html.Node, a atom.Atom) *html.Node {
	if n.Type == html.ElementNode && n.DataAtom == a && n.Namespace == "" {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if f := findElem(c, a); f != nil {
			return f
		}
	}
	return nil
}

func htmlElem(doc *html.Node) *html.Node {
	if h := findElem(doc, atom.Html); h != nil {
		return h
	}
	return doc
}

// fragmentRoot is the element lxml.html.fromstring returns: the document for full HTML or when there is a
// head; else the body's only child when the body holds just that; else the body.
func fragmentRoot(doc *html.Node, full, hasHead bool) *html.Node {
	if full || hasHead {
		return htmlElem(doc)
	}
	body := findElem(doc, atom.Body)
	if body == nil {
		return htmlElem(doc)
	}
	var kids []*html.Node
	var before, after strings.Builder
	for c := body.FirstChild; c != nil; c = c.NextSibling {
		switch c.Type {
		case html.ElementNode, html.CommentNode:
			kids = append(kids, c)
			after.Reset()
		case html.TextNode:
			if len(kids) == 0 {
				before.WriteString(c.Data)
			} else {
				after.WriteString(c.Data)
			}
		}
	}
	if len(kids) == 1 && kids[0].Type == html.ElementNode && pyStrip(before.String()) == "" &&
		pyStrip(after.String()) == "" {
		return kids[0]
	}
	return body
}

var blockTags = map[atom.Atom]bool{atom.P: true, atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true,
	atom.Li: true, atom.Blockquote: true, atom.Pre: true}

// blocksText runs the extraction on a parsed document; root is where blocks and the fallback text come from.
func blocksText(doc, root *html.Node) (heading, text string) {
	dropElems(doc, func(n *html.Node) bool {
		return n.Namespace == "" && (n.DataAtom == atom.Script || n.DataAtom == atom.Style || n.DataAtom == atom.Nav)
	})
	if h := firstElem(doc, func(n *html.Node) bool {
		return n.Namespace == "" && (n.DataAtom == atom.H1 || n.DataAtom == atom.H2 || n.DataAtom == atom.H3)
	}); h != nil {
		heading = pyStrip(textContent(h))
	}
	var blocks []string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Namespace == "" && blockTags[n.DataAtom] {
			if t := strings.Join(pyFields(textContent(n)), " "); t != "" {
				blocks = append(blocks, t)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	if len(blocks) > 0 {
		return heading, Clean(strings.Join(blocks, "\n\n"))
	}
	return heading, Clean(textContent(root))
}

func dropElems(n *html.Node, bad func(*html.Node) bool) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		if c.Type == html.ElementNode && bad(c) {
			n.RemoveChild(c)
		} else {
			dropElems(c, bad)
		}
		c = next
	}
}

func firstElem(n *html.Node, ok func(*html.Node) bool) *html.Node {
	if n.Type == html.ElementNode && ok(n) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if f := firstElem(c, ok); f != nil {
			return f
		}
	}
	return nil
}

// textContent is lxml's text_content(): every text node below n, comments excluded.
func textContent(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return sb.String()
}

// epubChapterText is _html_to_text on what ebooklib's EpubHtml.get_content() returns: the chapter re-rendered
// into an empty template, which keeps only the body's children (with their tails) under an empty <head>. So the
// head's text and any text standing directly in <body> before its first element are gone, and the whole
// document is the root.
func epubChapterText(content []byte) (heading, text string) {
	// ebooklib parses with HTMLParser(encoding="utf-8") and keeps only the body's children, so text after
	// </body> (which libxml2 leaves outside the body) is not read
	doc, _ := parseLikeLibxml(decodeUTF8(content), true)
	root := htmlElem(doc)
	if head := findElem(doc, atom.Head); head != nil {
		head.Parent.RemoveChild(head)
	}
	for c := root.FirstChild; c != nil; {
		next := c.NextSibling
		if c.Type == html.TextNode {
			root.RemoveChild(c)
		}
		c = next
	}
	if body := findElem(doc, atom.Body); body != nil {
		for c := body.FirstChild; c != nil && c.Type == html.TextNode; c = body.FirstChild {
			body.RemoveChild(c)
		}
		xmlPrettyPrint(body, 1)
	}
	return blocksText(doc, root)
}

// xmlPrettyPrint adds the whitespace libxml2's formatted output (etree.tostring(pretty_print=True), which
// ebooklib uses) puts around the children of an element that has no text children: a newline and two spaces
// per level before each child and before the end tag. An element with any text child, and everything inside
// it, is written as is.
func xmlPrettyPrint(n *html.Node, level int) {
	if n.FirstChild == nil {
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.TextNode {
			return
		}
	}
	indent := func(l int) *html.Node {
		return &html.Node{Type: html.TextNode, Data: "\n" + strings.Repeat("  ", min(l, 30))}
	}
	var kids []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		kids = append(kids, c)
	}
	for _, c := range kids {
		n.InsertBefore(indent(level+1), c)
	}
	n.AppendChild(indent(level))
	for _, c := range kids {
		if c.Type == html.ElementNode {
			xmlPrettyPrint(c, level+1)
		}
	}
}
