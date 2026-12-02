package clijobs

// dixie fetch URL (dixie/fetcher.py fetch_listing, cli job_fetch): download the files a release page links to
// (documents and media, not site chrome), optionally following same-site pagination, with a size cap, resume by
// size, unpacking ZIPs (safe_unzip) and a polite delay. --import imports the folder afterwards (importer.go).

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html/charset"

	"dixie/internal/fetcherr"
	"dixie/internal/localmodels"
)

func init() {
	register(&Command{
		Name: "fetch",
		Opts: append([]Opt{Str("--into", nil), Str("--follow", nil), Int("--max-pages", 20), Int("--max-mb", 2048),
			Str("--match", nil), Bool("--keep-zips"), Bool("--dry-run"), Bool("--import").To("import_after")},
			importFlags()...),
		Pos: []Pos{{Dest: "url"}},
		Run: runFetch,
	})
}

// importFlags are cli._add_import_flags (accepted so a command line parses; only --collection is used here).
func importFlags() []Opt {
	return []Opt{Str("--collection", nil).S("-c"), Str("--kind", nil).OneOf("records", "books", "research", "web", "mixed"),
		Bool("--copy"), appendStr("--tag").S("-t"), Bool("--graph"), Int("--graph-pages", 40),
		Str("--ocr", "local").OneOf("local", "hosted", "off"), Bool("--no-vision"), Bool("--no-transcribe"),
		Int("--max-frames", 24), Bool("--no-folder-tags"), Bool("--reverse"), Str("--created-by", "import"),
		Bool("--from-upload")}
}

func appendStr(long string) Opt { return Opt{Long: long, Kind: kAppendStr} }

const fetchUA = "dixie-flatline/0.1 (personal research tool)"

var (
	fetchImage = setOf(".jpg", ".jpeg", ".png", ".tif", ".tiff", ".gif", ".webp", ".bmp")
	// fetcher.FILE_TYPES
	fetchTypes = setOf(".3gp", ".aac", ".avi", ".bmp", ".csv", ".doc", ".docx", ".epub", ".flac", ".gif", ".jpeg", ".jpg",
		".json", ".m4a", ".m4v", ".md", ".mkv", ".mov", ".mp3", ".mp4", ".mpeg", ".mpg", ".oga", ".ogg", ".opus", ".pdf",
		".png", ".ppt", ".pptx", ".tif", ".tiff", ".ts", ".txt", ".wav", ".webm", ".webp", ".wma", ".wmv", ".xls", ".xlsx",
		".xml", ".zip")
	// importer.SUPPORTED - {".zip"}: what safe_unzip keeps
	unzipTypes = setOf(".3gp", ".aac", ".avi", ".bmp", ".c", ".cpp", ".csv", ".docx", ".epub", ".flac", ".gif", ".go", ".h",
		".htm", ".html", ".java", ".jpeg", ".jpg", ".js", ".json", ".log", ".m4a", ".m4v", ".markdown", ".md", ".mkv",
		".mov", ".mp3", ".mp4", ".mpeg", ".mpg", ".oga", ".ogg", ".opus", ".pdf", ".png", ".pptx", ".py", ".rs", ".rst",
		".sh", ".sql", ".tif", ".tiff", ".toml", ".ts", ".tsx", ".txt", ".wav", ".webm", ".webp", ".wma", ".wmv", ".xlsx",
		".xml", ".yaml", ".yml")
	fetchChrome  = regexp.MustCompile(`(?i)/(desktopmodules|themes?|assets/img|static/img|icons?|sprites?)/|logo|favicon|banner|seal`)
	fetchHref    = regexp.MustCompile(`(?i)(?:href|src)\s*=\s*["']([^"'#]+)["']`)
	fetchTextEnc = regexp.MustCompile(`(?i)\.(utf-?8|ascii|latin-?1)$`)
	fetchTypeExt = map[string]string{"text/plain": ".txt", "application/pdf": ".pdf", "application/epub+zip": ".epub",
		"application/zip": ".zip", "image/jpeg": ".jpg", "image/png": ".png", "image/tiff": ".tif",
		"video/mp4": ".mp4", "audio/mpeg": ".mp3", "text/csv": ".csv", "application/json": ".json",
		"application/msword": ".doc",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx"}
	slugRe = regexp.MustCompile(`[^a-z0-9]+`)
	// fetchDelay is the pause after each download (fetch_listing's delay); tests shorten it.
	fetchDelay = 500 * time.Millisecond
)

const (
	minImageBytes = 30_000
	maxUnzipped   = int64(40) << 30
)

var fetchJunk = []string{"__MACOSX/", ".DS_Store", "Thumbs.db", "desktop.ini"}

// slugify is research.slugify.
func slugify(text string, limit int) string {
	s := strings.Trim(slugRe.ReplaceAllString(PyLower(text), "-"), "-")
	s = strings.TrimRight(Trunc(s, limit), "-")
	if s == "" {
		return "topic"
	}
	return s
}

// ── Python's urllib.parse, on strings ───────────────────────────────────────────────────────────────────────

var schemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*:`)

type pySplit struct{ scheme, netloc, path, query, fragment string }

// urlsplit is urllib.parse.urlsplit (scheme given as the default).
func urlsplit(u, scheme string) pySplit {
	var s pySplit
	s.scheme = scheme
	if m := schemeRe.FindString(u); m != "" {
		s.scheme, u = strings.ToLower(m[:len(m)-1]), u[len(m):]
	}
	if strings.HasPrefix(u, "//") {
		rest := u[2:]
		i := strings.IndexAny(rest, "/?#")
		if i < 0 {
			i = len(rest)
		}
		s.netloc, u = rest[:i], rest[i:]
	}
	if i := strings.IndexByte(u, '#'); i >= 0 {
		u, s.fragment = u[:i], u[i+1:]
	}
	if i := strings.IndexByte(u, '?'); i >= 0 {
		u, s.query = u[:i], u[i+1:]
	}
	s.path = u
	return s
}

func urlunsplit(s pySplit) string {
	u := s.path
	if s.netloc != "" || (s.scheme != "" && usesNetloc[s.scheme] && !strings.HasPrefix(u, "//")) {
		if u != "" && u[0] != '/' {
			u = "/" + u
		}
		u = "//" + s.netloc + u
	}
	if s.scheme != "" {
		u = s.scheme + ":" + u
	}
	if s.query != "" {
		u += "?" + s.query
	}
	if s.fragment != "" {
		u += "#" + s.fragment
	}
	return u
}

var usesNetloc = setOf("", "ftp", "http", "gopher", "nntp", "telnet", "imap", "wais", "file", "mms", "https", "shttp",
	"snews", "prospero", "rtsp", "rtsps", "rtspu", "rsync", "svn", "svn+ssh", "sftp", "nfs", "git", "git+ssh", "ws", "wss", "itms-services")

var relSchemes = setOf("", "ftp", "http", "gopher", "nntp", "imap", "wais", "file", "https", "shttp", "mms", "prospero",
	"rtsp", "rtsps", "rtspu", "sftp", "svn", "svn+ssh", "ws", "wss")

// urljoin is urllib.parse.urljoin.
func urljoin(base, ref string) string {
	if base == "" {
		return ref
	}
	if ref == "" {
		return base
	}
	b := urlsplit(base, "")
	r := urlsplit(ref, b.scheme)
	if r.scheme != b.scheme || !relSchemes[r.scheme] {
		return ref
	}
	if r.netloc != "" {
		return urlunsplit(r)
	}
	r.netloc = b.netloc
	if r.path == "" {
		r.path = b.path
		if r.query == "" {
			r.query = b.query
		}
		return urlunsplit(r)
	}
	baseParts := strings.Split(b.path, "/")
	if baseParts[len(baseParts)-1] != "" {
		baseParts = baseParts[:len(baseParts)-1]
	}
	var segs []string
	if strings.HasPrefix(r.path, "/") {
		segs = strings.Split(r.path, "/")
	} else {
		segs = append(append([]string{}, baseParts...), strings.Split(r.path, "/")...)
		if len(segs) > 2 {
			mid := []string{segs[0]}
			for _, x := range segs[1 : len(segs)-1] {
				if x != "" {
					mid = append(mid, x)
				}
			}
			segs = append(mid, segs[len(segs)-1])
		}
	}
	var out []string
	for _, s := range segs {
		switch s {
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		case ".":
		default:
			out = append(out, s)
		}
	}
	if last := segs[len(segs)-1]; last == "." || last == ".." {
		out = append(out, "")
	}
	r.path = strings.Join(out, "/")
	if r.path == "" {
		r.path = "/"
	}
	return urlunsplit(r)
}

// urlPath is urlparse(u).path: the path without ;params on its last segment.
func urlPath(u string) string {
	p := urlsplit(u, "").path
	if i := strings.LastIndexByte(p, '/'); strings.Contains(p[i+1:], ";") {
		p = p[:i+1] + p[i+1:][:strings.IndexByte(p[i+1:], ';')]
	}
	return p
}

// pyUnquote is urllib.parse.unquote: %XX decoded as UTF-8 bytes (bad bytes replaced), invalid escapes kept.
func pyUnquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b []byte
	hex := func(c byte) (byte, bool) {
		switch {
		case c >= '0' && c <= '9':
			return c - '0', true
		case c >= 'a' && c <= 'f':
			return c - 'a' + 10, true
		case c >= 'A' && c <= 'F':
			return c - 'A' + 10, true
		}
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			h, ok1 := hex(s[i+1])
			l, ok2 := hex(s[i+2])
			if ok1 && ok2 {
				b = append(b, h<<4|l)
				i += 2
				continue
			}
		}
		b = append(b, s[i])
	}
	return strings.ToValidUTF8(string(b), "�")
}

// pySuffix is PurePath(p).suffix.lower(): the last ".ext" of the last part ("" for ".bashrc" or "a.").
func pySuffix(p string) string {
	name := p[strings.LastIndexByte(p, '/')+1:]
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 {
		return ""
	}
	return PyLower(name[i:])
}

func pyBase(p string) string { return p[strings.LastIndexByte(p, '/')+1:] }

// fileLinks is fetcher.file_links.
func fileLinks(page, base string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range fetchHref.FindAllStringSubmatch(page, -1) {
		u := urljoin(base, html.UnescapeString(PyStrip(m[1])))
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			continue
		}
		suf := pySuffix(pyUnquote(urlPath(u)))
		if fetchTypes[suf] && !seen[u] && !(fetchImage[suf] && fetchChrome.MatchString(u)) {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// pageLinks is fetcher.page_links.
func pageLinks(page, base string, rx *regexp.Regexp) []string {
	host := urlsplit(base, "").netloc
	var out []string
	seen := map[string]bool{}
	for _, m := range fetchHref.FindAllStringSubmatch(page, -1) {
		u := urljoin(base, html.UnescapeString(PyStrip(m[1])))
		u, _, _ = strings.Cut(u, "#")
		if urlsplit(u, "").netloc == host && rx.MatchString(u) && !seen[u] && u != base {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// safeName is filenames.safe_name.
var ctlSlash = regexp.MustCompile(`[\x00-\x1f/]`)

func safeName(name string) string {
	name = pyBase(strings.ReplaceAll(name, `\`, "/"))
	if name == "." || name == ".." {
		name = ""
	}
	name = strings.Trim(ctlSlash.ReplaceAllString(name, ""), " .")
	name = Trunc(name, 180)
	if name == "" {
		return "upload"
	}
	return name
}

// uniquePath is filenames.unique_path.
func uniquePath(folder, name string) string {
	target := filepath.Join(folder, name)
	suf := ""
	if i := strings.LastIndexByte(name, '.'); i > 0 && i < len(name)-1 {
		suf = name[i:]
	}
	stem := strings.TrimSuffix(name, suf)
	for n := 1; ; n++ {
		if _, err := os.Stat(target); err != nil {
			return target
		}
		target = filepath.Join(folder, fmt.Sprintf("%s (%d)%s", stem, n, suf))
	}
}

// httpStatusError is an HTTP error reply as a plain sentence (fetcherr), the status and address kept for the
// detail. noun says what was fetched (fetcherr.Page, fetcherr.File).
func httpStatusError(resp *http.Response, noun string) error {
	return fetcherr.Status(resp.StatusCode, resp.Request.URL.String(), noun, false)
}

// requestURL makes a URL Go's client can send from one Python built (spaces and the like escaped, as httpx does).
func requestURL(u string) string {
	if _, err := url.Parse(u); err == nil && !strings.ContainsAny(u, " \"<>\\^`{|}") {
		return u
	}
	var b strings.Builder
	for _, r := range u {
		if r == ' ' || r == '"' || r == '<' || r == '>' || r == '\\' || r == '^' || r == '`' || r == '{' || r == '|' || r == '}' || r >= 0x80 {
			for _, c := range []byte(string(r)) {
				fmt.Fprintf(&b, "%%%02X", c)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

type fetchResult struct {
	Links      []string    `json:"links"`
	Pages      []string    `json:"pages"`
	Downloaded []string    `json:"downloaded"`
	Skipped    [][2]string `json:"skipped"`
	Failed     [][2]string `json:"failed"`
	Imported   any         `json:"imported,omitempty"`
}

func newFetchResult() *fetchResult {
	return &fetchResult{Links: []string{}, Pages: []string{}, Downloaded: []string{}, Skipped: [][2]string{}, Failed: [][2]string{}}
}

// pyExcName is the text of a fetch error for the person: a plain sentence for an HTTP or network failure
// (fetcherr), the error's own text otherwise.
func pyExcName(err error) string {
	var pe *PyError
	if errors.As(err, &pe) {
		return pe.Error()
	}
	if s := fetchErrText(err); s != "" {
		return s
	}
	return "Exception: " + err.Error()
}

// plainError is an error already worded for the person (no exception name in front).
type plainError string

func (e plainError) Error() string { return string(e) }

// fetchErrText is the plain sentence for an HTTP or network error (fetcherr) or a plainError, "" for any other
// error.
func fetchErrText(err error) string {
	var pe plainError
	if errors.As(err, &pe) {
		return string(pe)
	}
	var se *fetcherr.StatusError
	var ne *fetcherr.NetError
	var ue *url.Error
	if errors.As(err, &se) || errors.As(err, &ne) || errors.As(err, &ue) {
		return fetcherr.Plain(err)
	}
	return ""
}

func runFetch(ctx context.Context, env *Env, a Args) (any, error) {
	into := filepath.Join(env.Workspace, "downloads", "release")
	if a.Str("into") != "" {
		into = expandUser(a.Str("into"))
	} else if a.Str("collection") != "" {
		into = filepath.Join(env.Workspace, "collections", slugify(a.Str("collection"), 60))
	}
	var follow, match *regexp.Regexp
	if a.Str("follow") != "" {
		follow = pyre(a.Str("follow"))
	}
	if a.Str("match") != "" {
		match = pyre("(?i)" + a.Str("match"))
	}
	res, err := fetchListing(ctx, env, a.Str("url"), into, a.Int("max_mb"), follow, a.Int("max_pages"), a.Bool("dry_run"),
		match, a.Bool("keep_zips"))
	if err != nil {
		return nil, err
	}
	if !a.Bool("dry_run") {
		env.Sayf("downloaded %d, skipped %d, failed %d into %s", len(res.Downloaded), len(res.Skipped), len(res.Failed), into)
		for i, f := range res.Failed {
			if i == 20 {
				break
			}
			env.Sayf("failed %s: %s", f[0], f[1])
		}
		if a.Bool("import_after") { // the folder imported afterwards (importer.go)
			imp, err := env.fetchImport(ctx, a, into, a.Str("url"))
			if err != nil {
				return nil, err
			}
			res.Imported = imp
		}
	}
	return res, nil
}

// fetchText is httpx's response.text: the charset of the Content-Type, else UTF-8 (bad bytes replaced).
func fetchText(body []byte, ctype string) string {
	if _, params, err := mime.ParseMediaType(ctype); err == nil && params["charset"] != "" {
		if r, err := charset.NewReaderLabel(params["charset"], strings.NewReader(string(body))); err == nil {
			if b, err := io.ReadAll(r); err == nil {
				return string(b)
			}
		}
	}
	if utf8.Valid(body) {
		return string(body)
	}
	return strings.ToValidUTF8(string(body), "�")
}

func fetchListing(ctx context.Context, env *Env, start, into string, maxMB int, follow *regexp.Regexp, maxPages int,
	dryRun bool, match *regexp.Regexp, keepZips bool) (*fetchResult, error) {
	if err := os.MkdirAll(into, 0o755); err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 60 * time.Second}
	if env.HTTP != nil && env.HTTP.Transport != nil {
		client.Transport = env.HTTP.Transport
	}
	get := func(method, u string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, requestURL(u), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", fetchUA)
		return client.Do(req)
	}
	seen := map[string]bool{}
	queue := []string{start}
	var links []string
	linkSeen := map[string]bool{}
	for len(queue) > 0 && len(seen) < maxPages {
		page := queue[0]
		queue = queue[1:]
		if seen[page] {
			continue
		}
		seen[page] = true
		resp, err := get("GET", page)
		if err != nil {
			return nil, fetcherr.Net(page, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, fetcherr.Net(page, err)
		}
		if resp.StatusCode >= 400 {
			return nil, httpStatusError(resp, fetcherr.Page)
		}
		full := resp.Header.Get("Content-Type")
		ctype := PyLower(PyStrip(strings.SplitN(full, ";", 2)[0]))
		if page == start && ctype != "" && !strings.Contains(ctype, "html") {
			return directFile(env, resp, body, start, into, ctype, maxMB, dryRun)
		}
		final := resp.Request.URL.String()
		text := fetchText(body, full)
		for _, l := range fileLinks(text, final) {
			if !linkSeen[l] {
				linkSeen[l] = true
				links = append(links, l)
			}
		}
		if follow != nil {
			for _, p := range pageLinks(text, final, follow) {
				if !seen[p] {
					queue = append(queue, p)
				}
			}
		}
	}
	if match != nil {
		var keep []string
		for _, u := range links {
			if match.MatchString(u) {
				keep = append(keep, u)
			}
		}
		links = keep
	}
	env.Sayf("%d file link(s) on %d page(s)", len(links), len(seen))
	res := newFetchResult()
	if links != nil {
		res.Links = links
	}
	for p := range seen {
		res.Pages = append(res.Pages, p)
	}
	sort.Strings(res.Pages)
	if dryRun {
		return res, nil
	}
	capBytes := int64(maxMB) * 1024 * 1024
	for i, link := range links {
		name := safeName(pyUnquote(pyBase(urlPath(link))))
		target := filepath.Join(into, name)
		skip, err := func() (string, error) {
			head, err := get("HEAD", link)
			if err != nil {
				return "", err
			}
			head.Body.Close()
			size, _ := strconv.ParseInt(head.Header.Get("Content-Length"), 10, 64)
			if size > 0 && size > capBytes {
				return fmt.Sprintf("%.0f MB over the %d MB cap", float64(size)/1e6, maxMB), nil
			}
			if fetchImage[pySuffix(name)] && size > 0 && size < minImageBytes {
				return "small image, likely page decoration", nil
			}
			if st, err := os.Stat(target); err == nil {
				if size > 0 && st.Size() == size {
					return "already downloaded", nil
				}
				target = uniquePath(into, name)
			}
			part := target + ".part"
			resp, err := get("GET", link)
			if err != nil {
				return "", err
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 400 {
				return "", httpStatusError(resp, fetcherr.File)
			}
			f, err := os.Create(part)
			if err != nil {
				return "", err
			}
			var got int64
			buf := make([]byte, 1<<20)
			for {
				n, rerr := resp.Body.Read(buf)
				if n > 0 {
					got += int64(n)
					if got > capBytes {
						f.Close()
						return "", plainError(fmt.Sprintf("The file is over the %d MB limit.", maxMB))
					}
					if _, err := f.Write(buf[:n]); err != nil {
						f.Close()
						return "", err
					}
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					f.Close()
					return "", &PyError{"ReadError", rerr.Error()}
				}
			}
			if err := f.Close(); err != nil {
				return "", err
			}
			if err := os.Rename(part, target); err != nil {
				return "", err
			}
			env.Sayf("[%d/%d] %s %.1f MB", i+1, len(links), name, float64(got)/1e6)
			if pySuffix(target) == ".zip" {
				stem := strings.TrimSuffix(filepath.Base(target), filepath.Ext(target))
				dest := filepath.Join(into, stem)
				files, err := safeUnzip(target, dest)
				if err != nil {
					return "", err
				}
				if !keepZips {
					os.Remove(target)
				}
				env.Sayf("  unpacked %d file(s) into %s", len(files), dest)
				res.Downloaded = append(res.Downloaded, files...)
			} else {
				res.Downloaded = append(res.Downloaded, target)
			}
			return "", nil
		}()
		if skip != "" {
			res.Skipped = append(res.Skipped, [2]string{link, skip})
			continue // no pause after a skip, as in Python
		}
		if err != nil {
			res.Failed = append(res.Failed, [2]string{link, Trunc(pyExcName(err), 200)})
			os.Remove(filepath.Join(into, name+".part"))
		}
		time.Sleep(fetchDelay)
	}
	return res, nil
}

// directFile is fetcher._direct_file: the address is a file, not a page of links.
func directFile(env *Env, resp *http.Response, body []byte, start, into, ctype string, maxMB int, dryRun bool) (*fetchResult, error) {
	name := pyBase(pyUnquote(urlPath(resp.Request.URL.String())))
	if name == "" {
		name = "download"
	}
	if ext, ok := fetchTypeExt[ctype]; ok && !strings.HasSuffix(PyLower(name), ext) {
		if m := fetchTextEnc.FindStringIndex(name); m != nil {
			name = name[:m[0]]
		}
		if !strings.HasSuffix(PyLower(name), ext) {
			name += ext
		}
	}
	res := newFetchResult()
	res.Links, res.Pages = []string{start}, []string{start}
	if dryRun {
		return res, nil
	}
	size := len(body)
	if float64(size) > float64(maxMB)*1e6 {
		res.Skipped = append(res.Skipped, [2]string{start, fmt.Sprintf("%.0f MB over the %d MB cap", float64(size)/1e6, maxMB)})
		return res, nil
	}
	target := filepath.Join(into, name)
	if st, err := os.Stat(target); err == nil && st.Size() == int64(size) {
		res.Skipped = append(res.Skipped, [2]string{start, "already downloaded"})
		return res, nil
	}
	if err := os.WriteFile(target, body, 0o644); err != nil {
		return nil, err
	}
	env.Sayf("saved %s (%.1f MB): the address is a file, not a page of links", name, float64(size)/1e6)
	res.Downloaded = append(res.Downloaded, target)
	return res, nil
}

// safeUnzip is fetcher.safe_unzip: the importable files of a ZIP, never outside dest, no links, at most 40 GB.
func safeUnzip(zipPath, dest string) ([]string, error) {
	out, _, err := safeUnzipReport(zipPath, dest, unzipLimits{})
	return out, err
}

// unzipLimits bound what an archive may unpack to: MaxFiles entries (0 = any number) and FreeFor, when set, the
// folder whose disk must keep 512 MB free after unpacking.
type unzipLimits struct {
	MaxFiles int
	FreeFor  string
}

// unzipSkip is an archive entry left out, with the reason in words.
type unzipSkip struct{ Name, Why string }

// safeUnzipReport is safeUnzip that also names the entries it leaves out (a type the importer can't read, a
// link) and checks the limits before writing anything. An entry that would land outside dest refuses the
// whole archive.
func safeUnzipReport(zipPath, dest string, lim unzipLimits) ([]string, []unzipSkip, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return nil, nil, &PyError{"BadZipFile", err.Error()}
	}
	defer zr.Close()
	if abs, err := filepath.Abs(dest); err == nil {
		dest = abs
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(dest)); err == nil {
		dest = filepath.Join(parent, filepath.Base(dest))
	}
	base := filepath.Base(zipPath)
	var infos []*zip.File
	var skipped []unzipSkip
	var total int64
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		junk := false
		for _, j := range fetchJunk {
			if strings.Contains(f.Name, j) {
				junk = true
			}
		}
		if junk {
			continue
		}
		target := filepath.Clean(filepath.Join(dest, f.Name))
		if !strings.HasPrefix(target, dest+string(filepath.Separator)) {
			return nil, nil, valueError("%s: entry %s would escape the folder", base, PyRepr(f.Name))
		}
		if f.Mode()&os.ModeSymlink != 0 {
			skipped = append(skipped, unzipSkip{f.Name, "a link, not a file"})
			continue
		}
		if !unzipTypes[pySuffix(filepath.ToSlash(target))] {
			suf := pySuffix(filepath.ToSlash(target))
			if suf == "" {
				suf = "no extension"
			}
			skipped = append(skipped, unzipSkip{f.Name, suf + " not supported"})
			continue
		}
		infos = append(infos, f)
		total += int64(f.UncompressedSize64)
	}
	if total > maxUnzipped {
		return nil, nil, valueError("%s would expand to %.1f GB (limit %.0f GB)", base, float64(total)/1e9, float64(maxUnzipped)/1e9)
	}
	if lim.MaxFiles > 0 && len(infos) > lim.MaxFiles {
		return nil, nil, valueError("%s holds %d files; at most %d are unpacked at once. Unpack it yourself and add the files in smaller groups",
			base, len(infos), lim.MaxFiles)
	}
	if lim.FreeFor != "" {
		if free, err := localmodels.FreeBytes(lim.FreeFor); err == nil && free < total+unzipFreeMargin {
			return nil, nil, valueError("%s would expand to %.1f GB, but the disk has only %.1f GB free. Free some space and try again",
				base, float64(total)/1e9, float64(free)/1e9)
		}
	}
	var out []string
	for _, f := range infos {
		target := filepath.Clean(filepath.Join(dest, f.Name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, nil, err
		}
		if st, err := os.Stat(target); err == nil && st.Size() == int64(f.UncompressedSize64) {
			out = append(out, target)
			continue
		}
		if err := extractOne(f, target); err != nil {
			return nil, nil, err
		}
		out = append(out, target)
	}
	return out, skipped, nil
}

// unzipFreeMargin is what unpacking leaves free on the disk at least.
const unzipFreeMargin = int64(512) << 20

func extractOne(f *zip.File, target string) error {
	src, err := f.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	w, err := os.Create(target)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, src); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}
