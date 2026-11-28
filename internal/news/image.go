package news

import (
	"html"
	"regexp"
	"strings"

	"github.com/mmcdole/gofeed"
	ext "github.com/mmcdole/gofeed/extensions"
)

var imgRE = regexp.MustCompile(`(?is)<img\b[^>]*?\bsrc\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)

// itemImage picks the picture a feed gives for an item, in the same order as rss.item_image: media:thumbnail, then
// an image media:content (also inside media:group), an image enclosure, the item's own image, then the first
// <img src> in the content or description HTML. Only absolute http(s) addresses are kept ("//host/x" becomes https).
func itemImage(e *gofeed.Item) string {
	var cands []string
	if media, ok := e.Extensions["media"]; ok {
		cands = append(cands, mediaImages(media)...)
		for _, g := range media["group"] {
			cands = append(cands, mediaImages(g.Children)...)
		}
	}
	for _, enc := range e.Enclosures {
		if enc != nil && strings.HasPrefix(strings.ToLower(enc.Type), "image/") {
			cands = append(cands, enc.URL)
		}
	}
	if e.Image != nil {
		cands = append(cands, e.Image.URL)
	}
	for _, doc := range []string{e.Content, e.Description} {
		if m := imgRE.FindStringSubmatch(doc); m != nil {
			cands = append(cands, html.UnescapeString(m[1]+m[2]+m[3]))
		}
	}
	for _, c := range cands {
		if u := cleanImageURL(c); u != "" {
			return u
		}
	}
	return ""
}

func mediaImages(m map[string][]ext.Extension) []string {
	var out []string
	for _, t := range m["thumbnail"] {
		out = append(out, t.Attrs["url"])
	}
	for _, c := range m["content"] {
		typ, medium := strings.ToLower(c.Attrs["type"]), strings.ToLower(c.Attrs["medium"])
		if strings.HasPrefix(typ, "image/") || medium == "image" || (typ == "" && medium == "") {
			out = append(out, c.Attrs["url"])
		}
	}
	return out
}

func cleanImageURL(u string) string {
	u = strings.TrimSpace(u)
	if strings.HasPrefix(u, "//") {
		u = "https:" + u
	}
	l := strings.ToLower(u)
	if !strings.HasPrefix(l, "http://") && !strings.HasPrefix(l, "https://") || len(u) > 2000 {
		return ""
	}
	return u
}
