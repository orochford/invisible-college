package extract

import (
	"errors"
	"os"
	"os/user"
	"regexp"
	"strings"
)

// ParseTargets splits text typed, pasted or dragged into the terminal into paths/URLs and #tags
// (sources.parse_targets). It handles 'quoted paths', back\ slash\ escapes, file:// URLs, unquoted paths with
// spaces and several dropped files at once.
func ParseTargets(raw string) (targets, tags []string) {
	raw = pyStrip(raw)
	words, err := shlexSplit(raw)
	if err != nil { // unbalanced quote
		words = pyFields(raw)
	}
	var rest []string
	for _, w := range words {
		if strings.HasPrefix(w, "#") && len(w) > 1 {
			tags = append(tags, w[1:])
		} else {
			rest = append(rest, w)
		}
	}
	if len(rest) == 0 {
		return nil, tags
	}
	parts := make([]string, len(rest))
	all := true
	for i, w := range rest {
		parts[i] = cleanTarget(w)
		if !isURL(parts[i]) && !exists(parts[i]) {
			all = false
		}
	}
	if all {
		return parts, tags
	}
	if joined := cleanTarget(strings.Join(rest, " ")); exists(joined) { // an unquoted path containing spaces
		return []string{joined}, tags
	}
	return parts, tags
}

func isURL(s string) bool { return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") }

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// cleanTarget is one pasted path: file:// URL, ~, surrounding quotes (sources._clean_target).
func cleanTarget(word string) string {
	word = strings.Trim(pyStrip(word), `'"`)
	if strings.HasPrefix(word, "file://") {
		word = pyUnquote(urlPathOf(word))
	}
	if isURL(word) {
		return word
	}
	return expandUser(pyPath(word))
}

// urlPathOf is urlparse(word).path for a file:// URL: after the netloc, before any query or fragment.
func urlPathOf(word string) string {
	rest := strings.TrimPrefix(word, "file://")
	i := strings.IndexAny(rest, "/?#")
	if i < 0 || rest[i] != '/' {
		return ""
	}
	rest = rest[i:]
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// pyUnquote is urllib.parse.unquote: %XX sequences decoded as UTF-8 with replacement.
func pyUnquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var out []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			out = append(out, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
			continue
		}
		out = append(out, s[i])
	}
	return decodeUTF8(out)
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	}
	return c - '0'
}

// pyPath is str(PurePosixPath(p)): empty and "." components dropped, trailing slash removed, "//" kept as a
// leading pair only, "" becomes ".".
func pyPath(p string) string {
	if p == "" {
		return "."
	}
	lead := ""
	switch {
	case strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///"):
		lead = "//"
	case strings.HasPrefix(p, "/"):
		lead = "/"
	}
	var parts []string
	for _, c := range strings.Split(p, "/") {
		if c != "" && c != "." {
			parts = append(parts, c)
		}
	}
	s := lead + strings.Join(parts, "/")
	if s == "" {
		return "."
	}
	return s
}

// expandUser is Path.expanduser on an already normalised path.
func expandUser(p string) string {
	if !strings.HasPrefix(p, "~") {
		return p
	}
	first, rest, _ := strings.Cut(p, "/")
	var home string
	if first == "~" {
		home = os.Getenv("HOME")
		if home == "" {
			if u, err := user.Current(); err == nil {
				home = u.HomeDir
			}
		}
	} else if u, err := user.Lookup(first[1:]); err == nil {
		home = u.HomeDir
	}
	if home == "" {
		return p // Python raises RuntimeError here
	}
	if rest == "" {
		return pyPath(home)
	}
	return pyPath(home + "/" + rest)
}

var foreignRE = regexp.MustCompile(`^(?:[A-Za-z]:[\\/]|\\\\|/Users/|/Volumes/)`)

// MissingHint says why a pasted path is not here (sources.missing_hint).
func MissingHint(target string) string {
	home := expandUser("~")
	if foreignRE.MatchString(target) || (strings.HasPrefix(target, "/home/") && !strings.HasPrefix(target, home)) {
		return target + " is not on this machine. A path dragged into an SSH terminal points at your own " +
			"computer; upload it with /upload (browser), or scp it into the inbox and press u."
	}
	return "no such file or folder: " + target
}

var errShlex = errors.New("shlex: unbalanced quote or trailing escape")

// shlexSplit is shlex.split(s) in POSIX mode without comments.
func shlexSplit(s string) ([]string, error) {
	var out []string
	var tok strings.Builder
	inTok, quoted := false, false
	state := ' ' // ' ' between words, 'a' in a word, '\'' or '"' in quotes
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch state {
		case '\'':
			if c == '\'' {
				state = 'a'
			} else {
				tok.WriteRune(c)
			}
		case '"':
			switch c {
			case '"':
				state = 'a'
			case '\\':
				if i+1 >= len(rs) {
					return nil, errShlex
				}
				n := rs[i+1]
				if n != '"' && n != '\\' {
					tok.WriteRune('\\')
				}
				tok.WriteRune(n)
				i++
			default:
				tok.WriteRune(c)
			}
		default:
			switch {
			case c == ' ' || c == '\t' || c == '\r' || c == '\n':
				if state == 'a' && (tok.Len() > 0 || quoted) {
					out = append(out, tok.String())
				}
				tok.Reset()
				inTok, quoted, state = false, false, ' '
			case c == '\'' || c == '"':
				state, quoted, inTok = c, true, true
			case c == '\\':
				if i+1 >= len(rs) {
					return nil, errShlex
				}
				tok.WriteRune(rs[i+1])
				i++
				state, inTok = 'a', true
			default:
				tok.WriteRune(c)
				state, inTok = 'a', true
			}
		}
	}
	if state == '\'' || state == '"' {
		return nil, errShlex
	}
	if inTok && (tok.Len() > 0 || quoted) {
		out = append(out, tok.String())
	}
	return out, nil
}
