package news

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	// Blogger/Google photo sizes in a path segment: /s72-c/, /s72-w583-h264-c/, /w640-h400/
	bloggerSeg = regexp.MustCompile(`^(s\d+|w\d+|h\d+)(-[a-z]\d*)*$`)
	// or as a suffix: ...=s72-c, ...=w640-h400-p-k-no-nu
	bloggerSuffix = regexp.MustCompile(`=(s|w|h)\d+[-a-z0-9]*$`)
)

// FullSizeURL asks image hosts that serve resized copies for a card-sized one. Blogger feeds give 72-pixel
// thumbnails ("s72-c"), too small for a card; the same address with "s1600" is the full picture.
func FullSizeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	h := strings.ToLower(u.Hostname())
	if !(h == "blogger.googleusercontent.com" || strings.HasSuffix(h, ".bp.blogspot.com") || strings.HasSuffix(h, ".googleusercontent.com")) {
		return raw
	}
	if bloggerSuffix.MatchString(u.Path) {
		u.Path = bloggerSuffix.ReplaceAllString(u.Path, "=s1600")
		u.RawPath = ""
		return u.String()
	}
	segs := strings.Split(u.EscapedPath(), "/")
	for i := len(segs) - 2; i >= 1; i-- { // the size segment sits just before the file name
		if bloggerSeg.MatchString(segs[i]) {
			segs[i] = "s1600"
			u2 := *u
			if p, err := url.PathUnescape(strings.Join(segs, "/")); err == nil {
				u2.Path, u2.RawPath = p, strings.Join(segs, "/")
				return u2.String()
			}
			break
		}
	}
	return raw
}
