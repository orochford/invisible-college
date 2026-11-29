package web

// Guards shared by the pages' write routes, as the Python web UI checks them (web_chat.same_origin and the
// pages' JSON-body guards).

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// nwNetloc is urllib.parse.urlsplit(u).netloc.
func nwNetloc(u string) string {
	u = strings.TrimLeft(u, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\t\n\x0b\x0c\r\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")
	letter := func(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
	if i := strings.IndexByte(u, ':'); i > 0 {
		ok := letter(u[0])
		for j := 1; j < i && ok; j++ {
			c := u[j]
			ok = letter(c) || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
		}
		if ok {
			u = u[i+1:]
		}
	}
	if !strings.HasPrefix(u, "//") {
		return ""
	}
	u = u[2:]
	if i := strings.IndexAny(u, "/?#"); i >= 0 {
		u = u[:i]
	}
	return u
}

// nwSameOrigin is web_chat.same_origin: Origin (or Referer) host equals Host; a missing or "null" origin with no
// Referer fails, unless the browser's Sec-Fetch-Site says same-origin (fetchedSameOrigin).
// (frame.go's SameOrigin is the form-post guard: it also takes the token from the form and lets an empty Host
// through.)
func nwSameOrigin(r *http.Request) bool {
	if fetchedSameOrigin(r) && r.Host != "" {
		return true
	}
	host := r.Host
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" {
		origin = r.Header.Get("Referer")
	}
	if host == "" || origin == "" || origin == "null" {
		return false
	}
	return nwNetloc(origin) == host
}

// jsonPost is the JSON-POST guard of the Python pages (web_news.body and friends): the token, this site's
// origin, a Content-Type starting with application/json and a body that is one JSON object (key order kept).
// nil when any check fails.
func (s *Server) jsonPost(r *http.Request) *anObj {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return nil
	}
	return s.jsonPostBody(r)
}

// jsonPostAnyType is jsonPost for pages whose guard only asks that the Content-Type contain application/json
// (web_dossier.body).
func (s *Server) jsonPostAnyType(r *http.Request) *anObj {
	if !strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		return nil
	}
	return s.jsonPostBody(r)
}

func (s *Server) jsonPostBody(r *http.Request) *anObj {
	if !s.Authorized(r) || !nwSameOrigin(r) {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	v, err := anJvalue(d)
	if err != nil {
		return nil
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) { // json.loads refuses trailing data
		return nil
	}
	o, _ := v.(*anObj)
	return o
}
