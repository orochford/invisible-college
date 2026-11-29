package clijobs

// dossier.markdown_to_html, a copy of internal/web's port (pages_dossier.go).

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// dosSplitlines is str.splitlines() on text read in universal-newline mode.
func dosSplitlines(s string) []string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	var out []string
	start := 0
	for i, r := range s {
		switch r {
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', ' ', ' ':
			out = append(out, s[start:i])
			start = i + len(string(r))
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// dosWS is Python's \s inside a character class.
const dosWS = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

var (
	dosMdAnchor = regexp.MustCompile(`&lt;a id=&quot;(r\d+)&quot;&gt;&lt;/a&gt;|&lt;a id="(r\d+)"&gt;&lt;/a&gt;`)
	dosMdURL    = regexp.MustCompile(`&lt;(https?://[^&` + dosWS + `]+)&gt;`)
	dosMdCite   = regexp.MustCompile(`\[\[(\d+)\]\]\((#r\d+)\)`)
	dosMdLink   = regexp.MustCompile(`\[([^\]]+)\]\(((?:/|#|https?://)[^)` + dosWS + `]*)\)`)
	dosMdDel    = regexp.MustCompile(`~~(.+?)~~`)
	dosMdBold   = regexp.MustCompile(`\*\*(.+?)\*\*`)
	dosMdRule   = regexp.MustCompile(`^:?-+:?$`)
	dosMdHead   = regexp.MustCompile(`^(#{1,3}) (.*)`)
)

func dosIsWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// dosItalic is re.sub(r"(?<![\w*])_(.+?)_(?![\w*])", r"<i>\1</i>", s).
func dosItalic(s string) string {
	rs := []rune(s)
	var b strings.Builder
	i := 0
	for i < len(rs) {
		if rs[i] == '_' && (i == 0 || !(dosIsWord(rs[i-1]) || rs[i-1] == '*')) {
			end := -1
			for j := i + 2; j < len(rs); j++ {
				if rs[j-1] == '\n' {
					break
				}
				if rs[j] == '_' && (j+1 == len(rs) || !(dosIsWord(rs[j+1]) || rs[j+1] == '*')) {
					end = j
					break
				}
			}
			if end > 0 && rs[i+1] != '\n' {
				b.WriteString("<i>" + string(rs[i+1:end]) + "</i>")
				i = end + 1
				continue
			}
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String()
}

// dosInline is dixie.dossier._inline.
func dosInline(s string) string {
	s = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
	s = dosMdAnchor.ReplaceAllStringFunc(s, func(m string) string {
		g := dosMdAnchor.FindStringSubmatch(m)
		id := g[1]
		if id == "" {
			id = g[2]
		}
		return `<a id="` + id + `"></a>`
	})
	s = dosMdURL.ReplaceAllString(s, `<a href="$1" rel="noreferrer">$1</a>`)
	s = dosMdCite.ReplaceAllString(s, `<a class="cite" href="$2">[$1]</a>`)
	s = dosMdLink.ReplaceAllStringFunc(s, func(m string) string {
		g := dosMdLink.FindStringSubmatch(m)
		return `<a href="` + strings.ReplaceAll(g[2], `"`, "%22") + `">` + g[1] + `</a>`
	})
	s = dosMdDel.ReplaceAllString(s, "<del>$1</del>")
	s = dosMdBold.ReplaceAllString(s, "<b>$1</b>")
	return dosItalic(s)
}

// dosCells is [c.strip().replace("\\|", "|") for c in re.split(r"(?<!\\)\|", line.strip())[1:-1]].
func dosCells(line string) []string {
	line = strings.TrimSpace(line)
	var parts []string
	start := 0
	for i := 0; i < len(line); i++ {
		if line[i] == '|' && (i == 0 || line[i-1] != '\\') {
			parts = append(parts, line[start:i])
			start = i + 1
		}
	}
	parts = append(parts, line[start:])
	if len(parts) < 2 {
		return nil
	}
	parts = parts[1 : len(parts)-1]
	for i, c := range parts {
		parts[i] = strings.ReplaceAll(strings.TrimSpace(c), `\|`, "|")
	}
	return parts
}

// dosMarkdownToHTML is dixie.dossier.markdown_to_html.
func dosMarkdownToHTML(md string) string {
	var out []string
	var table [][]string
	inList := false
	for _, line := range append(dosSplitlines(md), "") {
		if strings.HasPrefix(line, "|") {
			cells := dosCells(line)
			if table == nil {
				table = [][]string{cells}
			} else {
				rule := true
				for _, c := range cells {
					rule = rule && dosMdRule.MatchString(c)
				}
				if !rule {
					table = append(table, cells)
				}
			}
			continue
		}
		if table != nil {
			var b strings.Builder
			b.WriteString("<table><thead><tr>")
			for _, c := range table[0] {
				b.WriteString("<th>" + dosInline(c) + "</th>")
			}
			b.WriteString("</tr></thead><tbody>")
			for _, row := range table[1:] {
				b.WriteString("<tr>")
				for _, c := range row {
					b.WriteString("<td>" + dosInline(c) + "</td>")
				}
				b.WriteString("</tr>")
			}
			out = append(out, b.String()+"</tbody></table>")
			table = nil
		}
		if strings.HasPrefix(line, "- ") {
			if !inList {
				out = append(out, "<ul>")
				inList = true
			}
			out = append(out, "<li>"+dosInline(line[2:])+"</li>")
			continue
		}
		if inList {
			out = append(out, "</ul>")
			inList = false
		}
		if m := dosMdHead.FindStringSubmatch(line); m != nil {
			n := len(m[1])
			out = append(out, fmt.Sprintf("<h%d>%s</h%d>", n, dosInline(m[2]), n))
		} else if strings.TrimSpace(line) != "" {
			out = append(out, "<p>"+dosInline(line)+"</p>")
		}
	}
	return strings.Join(out, "\n")
}
