package news

import (
	"bytes"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// PageImage picks the picture an article page advertises for itself: og:image (or its secure_url), then
// twitter:image, then <link rel="image_src">, then the first large <img> inside the <article> (or <main>), then
// the first large <img> anywhere. Relative addresses are resolved against the page (or its <base href>). Only
// absolute http(s) addresses are returned; "" when the page has none. The page may be cut short (the fetcher
// reads only its head): the tokenizer stops where the bytes end.
func PageImage(page []byte, pageURL string) string {
	base, _ := url.Parse(pageURL)
	var og, tw, linkImg, articleImg, bodyImg string
	inArticle := 0
	z := html.NewTokenizer(bytes.NewReader(page))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken && tt != html.EndTagToken {
			continue
		}
		name, hasAttr := z.TagName()
		tag := string(name)
		if tt == html.EndTagToken {
			if (tag == "article" || tag == "main") && inArticle > 0 {
				inArticle--
			}
			continue
		}
		attrs := map[string]string{}
		for hasAttr {
			var k, v []byte
			k, v, hasAttr = z.TagAttr()
			key := strings.ToLower(string(k))
			if _, seen := attrs[key]; !seen {
				attrs[key] = strings.TrimSpace(string(v))
			}
		}
		switch tag {
		case "base":
			if h := attrs["href"]; h != "" && base != nil {
				if b, err := base.Parse(h); err == nil {
					base = b
				}
			}
		case "meta":
			prop := strings.ToLower(attrs["property"])
			if prop == "" {
				prop = strings.ToLower(attrs["name"])
			}
			if prop == "" {
				prop = strings.ToLower(attrs["itemprop"])
			}
			c := attrs["content"]
			switch prop {
			case "og:image", "og:image:url", "og:image:secure_url":
				if og == "" || (prop == "og:image:secure_url" && strings.HasPrefix(og, "http:")) {
					if u := resolveImage(base, c); u != "" {
						og = u
					}
				}
			case "twitter:image", "twitter:image:src":
				if tw == "" {
					tw = resolveImage(base, c)
				}
			case "image", "thumbnailurl":
				if linkImg == "" {
					linkImg = resolveImage(base, c)
				}
			}
		case "link":
			if strings.EqualFold(attrs["rel"], "image_src") && linkImg == "" {
				linkImg = resolveImage(base, attrs["href"])
			}
		case "article", "main":
			if tt == html.StartTagToken {
				inArticle++
			}
		case "img":
			if articleImg != "" || (bodyImg != "" && inArticle == 0) {
				continue
			}
			if u := largeImg(base, attrs); u != "" {
				if inArticle > 0 {
					articleImg = u
				} else if bodyImg == "" {
					bodyImg = u
				}
			}
		}
		if og != "" && !strings.HasPrefix(og, "http:") { // the best there is; no need to read on
			break
		}
	}
	for _, c := range []string{og, tw, linkImg, articleImg, bodyImg} {
		if c != "" {
			return c
		}
	}
	return ""
}

var smallImgRE = regexp.MustCompile(`(?i)(logo|icon|sprite|avatar|gravatar|pixel|spacer|blank|badge|emoji|placeholder|loading|/ads?/|doubleclick|feeds\.feedburner|share|button)`)

// largeImg is an <img>'s address when it looks like a picture of the article: not a logo, icon, tracking pixel
// or an SVG, and (when it says how big it is) at least 200 by 120 pixels. Lazy-loading pages keep the real
// address in data-src or srcset.
func largeImg(base *url.URL, a map[string]string) string {
	src := a["src"]
	for _, k := range []string{"data-src", "data-lazy-src", "data-original", "data-url"} {
		if (src == "" || strings.HasPrefix(src, "data:")) && a[k] != "" {
			src = a[k]
		}
	}
	if src == "" || strings.HasPrefix(src, "data:") {
		for _, k := range []string{"srcset", "data-srcset"} {
			if s := strings.TrimSpace(a[k]); s != "" {
				first, _, _ := strings.Cut(s, ",")
				src, _, _ = strings.Cut(strings.TrimSpace(first), " ")
				break
			}
		}
	}
	if src == "" || strings.HasPrefix(src, "data:") {
		return ""
	}
	l := strings.ToLower(src)
	if strings.Contains(l, ".svg") || smallImgRE.MatchString(l) || smallImgRE.MatchString(strings.ToLower(a["class"])) {
		return ""
	}
	w, wok := pxAttr(a["width"])
	h, hok := pxAttr(a["height"])
	if (wok && w < 200) || (hok && h < 120) {
		return ""
	}
	return resolveImage(base, src)
}

func pxAttr(s string) (int, bool) {
	s = strings.TrimSuffix(strings.TrimSpace(s), "px")
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func resolveImage(base *url.URL, ref string) string {
	ref = strings.TrimSpace(html.UnescapeString(ref))
	if ref == "" || strings.HasPrefix(ref, "data:") {
		return ""
	}
	if base != nil {
		if u, err := base.Parse(ref); err == nil {
			ref = u.String()
		}
	}
	return cleanImageURL(ref)
}
