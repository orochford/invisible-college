package extract

import (
	"strings"

	trafilatura "github.com/markusmobius/go-trafilatura"
	"golang.org/x/net/html"
	"golang.org/x/text/unicode/norm"
)

// TrafilaturaText is trafilatura.extract(page, include_comments=False, include_tables=True, favor_precision or
// favor_recall, include_links=False, include_images=False) as dixie.sourcecheck.extract.extract_html calls it:
// the article as plain text (xmltotxt's lines, NFC), and the page's metadata title. ok is false where Python's
// extract returns None.
func TrafilaturaText(page string, recall bool) (text, title string, ok bool) {
	doc, err := html.Parse(strings.NewReader(page))
	if err != nil {
		return "", "", false
	}
	opts := trafilatura.Options{
		EnableFallback:  true,
		Focus:           trafilatura.FavorPrecision,
		ExcludeComments: true,
		ExcludeTables:   false,
	}
	if recall {
		opts.Focus = trafilatura.FavorRecall
	}
	res, err := trafilatura.ExtractDocument(doc, opts)
	if err != nil || res == nil {
		return "", "", false
	}
	text = articleText(res.ContentNode)
	if pyStrip(text) == "" {
		text = res.ContentText
	}
	text = norm.NFC.String(printable(pyStrip(text)))
	return text, printable(res.Metadata.Title), text != ""
}

// TrafilaturaVersion names the extractor in the captures (Python stores trafilatura.__version__).
const TrafilaturaVersion = "go-trafilatura 1.12.2"
