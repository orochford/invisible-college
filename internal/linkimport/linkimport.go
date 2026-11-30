// Package linkimport is what the web pages share with the importer about files found through a link (the Add
// page's "Import from a link", the News page's Sources): the kinds of file, the pattern a page watch uses to
// pick them, and List, which says what an address is. List is installed by internal/clijobs (which fetches with
// fetch's rules); the web package can't import clijobs, whose tests import it.
package linkimport

import (
	"context"
	"errors"
	"sort"
	"strings"
)

// Link is a document a page links to.
type Link struct {
	URL  string `json:"url"`
	Name string `json:"name"`
	Ext  string `json:"ext"`
	Type string `json:"type"` // pdf | zip | docx | image | video | audio | office | text | other
}

// Listing is what an address is.
type Listing struct {
	URL   string // after redirects
	Kind  string // file | page
	Name  string // a file's name
	CType string
	Size  int64 // bytes, when the server says (a file)
	Title string
	Links []Link
}

// Types are the kinds of file, in the forms' order; DefaultTypes those ticked by default.
var (
	Types        = []string{"pdf", "zip", "docx", "image", "video", "audio", "office", "text"}
	DefaultTypes = []string{"pdf", "zip", "docx", "image", "video"}
)

// exts are the extensions of each kind (those `fetch` downloads).
var exts = map[string][]string{
	"pdf":    {"pdf"},
	"zip":    {"zip"},
	"docx":   {"doc", "docx"},
	"image":  {"bmp", "gif", "jpeg", "jpg", "png", "tif", "tiff", "webp"},
	"video":  {"3gp", "avi", "m4v", "mkv", "mov", "mp4", "mpeg", "mpg", "ts", "webm", "wmv"},
	"audio":  {"aac", "flac", "m4a", "mp3", "oga", "ogg", "opus", "wav", "wma"},
	"office": {"epub", "ppt", "pptx", "xls", "xlsx"},
	"text":   {"csv", "json", "md", "txt", "xml"},
}

// Type is the kind of file an extension (".pdf" or "pdf") names.
func Type(ext string) string {
	ext = strings.TrimPrefix(strings.ToLower(ext), ".")
	for _, t := range Types {
		for _, e := range exts[t] {
			if e == ext {
				return t
			}
		}
	}
	return "other"
}

// TypesMatch is the regular expression a page watch uses to pick the links of these kinds ("" = every file).
func TypesMatch(types []string) string {
	var es []string
	n := 0
	for _, t := range Types {
		if contains(types, t) {
			es = append(es, exts[t]...)
			n++
		}
	}
	if len(es) == 0 || n == len(Types) {
		return ""
	}
	sort.Strings(es)
	return `\.(` + strings.Join(es, "|") + `)(\?|$)`
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// List says what an address is: one file, or a page with the documents it links to (internal/clijobs.ListURL).
var List func(ctx context.Context, u string) (*Listing, error)

// ErrNoLister: List was not installed (a binary without internal/clijobs).
var ErrNoLister = errors.New("importing from a link is not available in this program")
