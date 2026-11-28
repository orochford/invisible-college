// Package news is the RSS/Atom reader (port of dixie/rss.py): fetch feeds that are due, parse them, and store
// items not seen before. Scoring and sighting checks stay in the Python job runner (job kind news.process).
package news

import (
	"html"
	"regexp"
	"strings"
)

var (
	dropRE  = []*regexp.Regexp{regexp.MustCompile(`(?is)<script\b.*?</script>`), regexp.MustCompile(`(?is)<style\b.*?</style>`), regexp.MustCompile(`(?is)<iframe\b.*?</iframe>`)}
	liRE    = regexp.MustCompile(`(?i)<\s*li\b[^>]*>`)
	blockRE = regexp.MustCompile(`(?i)<\s*(br|/p|/div|/li|/h[1-6]|/blockquote|/tr)\b[^>]*>`)
	tagRE   = regexp.MustCompile(`<[^>]+>`)
	nl3RE   = regexp.MustCompile(`\n{3,}`)
)

// ToText turns feed HTML into readable plain text, keeping paragraph breaks (rss.to_text).
func ToText(fragment string) string {
	if fragment == "" {
		return ""
	}
	s := fragment
	for _, re := range dropRE {
		s = re.ReplaceAllString(s, "")
	}
	s = liRE.ReplaceAllString(s, "\n• ")
	s = blockRE.ReplaceAllString(s, "\n")
	s = strings.ReplaceAll(html.UnescapeString(tagRE.ReplaceAllString(s, "")), " ", " ")
	lines := strings.Split(splitLinesPy(s), "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return strings.TrimSpace(nl3RE.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// splitLinesPy normalises the line breaks Python's str.splitlines() splits on, so lines match rss.to_text.
func splitLinesPy(s string) string {
	r := strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\x1c", "\n", "\x1d", "\n",
		"\x1e", "\n", "\u0085", "\n", " ", "\n", " ", "\n")
	return r.Replace(s)
}
