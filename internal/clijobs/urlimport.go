package clijobs

// Import from a URL (the Add page's "Import from a link"): ListURL looks at an address and says what it is, a
// single file (a PDF, a zip, ...) or a page linking to documents (a release page), listing those links; the
// command `urlimport URL [--pick LINK ...]` then downloads the file, or the picked links, into the collection's
// folder, unpacks zips and imports what came down (importer.go). The Add page queues it as a cli job and
// `process -c` behind it, as for uploads.
//
// The fetching rules are fetch's: its honest User-Agent (fetchUA), a size cap per file, http(s) to public
// addresses only (every connection's peer is checked, redirects included: SSRF), and robots.txt respected for
// reading a page to list its links (a single file the person asked for is downloaded as a browser would).

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"dixie/internal/linkimport"
)

func init() {
	register(&Command{
		Name: "urlimport",
		Opts: []Opt{appendStr("--pick"), Str("--collection", nil).S("-c"), appendStr("--tag").S("-t"),
			Int("--max-mb", 2048), Str("--created-by", "web url import")},
		Pos: []Pos{{Dest: "url"}},
		Run: runURLImport,
	})
}

// SetPublicOnly turns the public-address check of fetched pages and files off for tests (httptest servers listen
// on 127.0.0.1) and returns what restores it.
func SetPublicOnly(on bool) (restore func()) {
	old := webFetchPublicOnly
	webFetchPublicOnly = on
	return func() { webFetchPublicOnly = old }
}

// publicClient is webPageClient without the overall timeout (a large file takes a while): connections only to
// public addresses, redirects followed (each new connection checked), at most five.
func publicClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	if webFetchPublicOnly {
		d := &net.Dialer{Timeout: 30 * time.Second, Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			a, err := netip.ParseAddr(strings.SplitN(host, "%", 2)[0])
			if err != nil || !isGlobalIP(a) {
				return fmt.Errorf("SSRF protection: connection to non-public address blocked: %s", host)
			}
			return nil
		}}
		tr.DialContext = d.DialContext
	}
	tr.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	}}
}

func init() { linkimport.List = ListURL }

// URLType is the kind of file an extension names (linkimport.Type).
func URLType(ext string) string { return linkimport.Type(ext) }

func uaGet(ctx context.Context, client *http.Client, method, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, requestURL(u), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", fetchUA)
	return client.Do(req)
}

// robotsAllow reads the host's robots.txt (a missing one allows everything; 401/403 on it refuses, as
// urllib.robotparser does) and says whether fetchUA may read u.
func robotsAllow(ctx context.Context, client *http.Client, u string) (bool, error) {
	s := urlsplit(u, "")
	resp, err := uaGet(ctx, client, "GET", s.scheme+"://"+s.netloc+"/robots.txt")
	if err != nil {
		return true, nil // unreachable robots.txt: the page's own request will say what is wrong
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return false, nil
	}
	if resp.StatusCode != 200 {
		return true, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	return parseRobots(pySplitlines(respText(resp, body))).canFetch(fetchUA, u), nil
}

const listPageMax = 8 << 20

var titleRx = pyre(`(?is)<title[^>]*>(.*?)</title>`)

// ListURL says what an address is: a file (its name, type and size) or a page, with the documents it links to.
func ListURL(ctx context.Context, u string) (*linkimport.Listing, error) {
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, errors.New("give an http:// or https:// address")
	}
	client := publicClient()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	allowed, _ := robotsAllow(ctx, client, u)
	method := "GET"
	if !allowed { // robots.txt asks not to read the page: only see whether it is a file
		method = "HEAD"
	}
	resp, err := uaGet(ctx, client, method, u)
	if err != nil {
		return nil, fmt.Errorf("could not reach %s: %s", u, pyExcName(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("%s answered HTTP %d", urlsplit(u, "").netloc, resp.StatusCode)
	}
	final := resp.Request.URL.String()
	ctype := PyLower(PyStrip(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if ctype != "" && !strings.Contains(ctype, "html") {
		name := safeName(pyUnquote(pyBase(urlPath(final))))
		if ext, ok := fetchTypeExt[ctype]; ok && pySuffix(name) == "" {
			name += ext
		}
		return &linkimport.Listing{URL: final, Kind: "file", Name: name, CType: ctype, Size: max(resp.ContentLength, 0),
			Links: []linkimport.Link{}}, nil
	}
	if !allowed {
		return nil, fmt.Errorf("the robots.txt of %s asks programs not to read this page; open it in your browser "+
			"and import its files by their own links", urlsplit(u, "").netloc)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, listPageMax+1))
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %s", u, pyExcName(err))
	}
	if len(body) > listPageMax {
		return nil, errors.New("the page is over 8 MB: not a list of documents")
	}
	text := fetchText(body, resp.Header.Get("Content-Type"))
	out := &linkimport.Listing{URL: final, Kind: "page", Links: []linkimport.Link{}}
	if m := titleRx.FindStringSubmatch(text); m != nil {
		out.Title = Trunc(strings.Join(strings.Fields(html.UnescapeString(m[1])), " "), 200)
	}
	for _, l := range fileLinks(text, final) {
		name := safeName(pyUnquote(pyBase(urlPath(l))))
		ext := pySuffix(name)
		out.Links = append(out.Links, linkimport.Link{URL: l, Name: name, Ext: strings.TrimPrefix(ext, "."), Type: URLType(ext)})
	}
	return out, nil
}

// download saves one file into folder (unpacking a zip there): the files written.
func download(ctx context.Context, client *http.Client, u, folder string, capBytes int64, say func(string)) ([]string, error) {
	resp, err := uaGet(ctx, client, "GET", u)
	if err != nil {
		return nil, errors.New(pyExcName(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	ctype := PyLower(PyStrip(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if strings.Contains(ctype, "html") {
		return nil, errors.New("this is a web page, not a file: list its links first")
	}
	if resp.ContentLength > capBytes {
		return nil, fmt.Errorf("%.0f MB is over the %d MB limit", float64(resp.ContentLength)/1e6, capBytes>>20)
	}
	name := safeName(pyUnquote(pyBase(urlPath(resp.Request.URL.String()))))
	if ext, ok := fetchTypeExt[ctype]; ok && pySuffix(name) == "" {
		name += ext
	}
	target := uniquePath(folder, name)
	part := target + ".part"
	f, err := os.Create(part)
	if err != nil {
		return nil, err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, capBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > capBytes {
		err = fmt.Errorf("over the %d MB limit", capBytes>>20)
	}
	if err != nil {
		os.Remove(part)
		return nil, err
	}
	if err := os.Rename(part, target); err != nil {
		return nil, err
	}
	say(fmt.Sprintf("downloaded %s (%.1f MB)", filepath.Base(target), float64(n)/1e6))
	if pySuffix(target) != ".zip" {
		return []string{target}, nil
	}
	dest := strings.TrimSuffix(target, filepath.Ext(target))
	files, err := safeUnzip(target, dest)
	os.Remove(target)
	if err != nil {
		return nil, err
	}
	say(fmt.Sprintf("  unpacked %d file(s) from %s", len(files), filepath.Base(target)))
	return files, nil
}

// runURLImport is `urlimport URL [--pick LINK ...] [-c COLLECTION] [-t TAG ...]`: without --pick the address is
// one file (or a zip); with it, the picked links are downloaded. Then the folder is imported.
func runURLImport(ctx context.Context, env *Env, a Args) (any, error) {
	u := PyStrip(a.Str("url"))
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, valueError("give an http:// or https:// address")
	}
	links := a.Strs("pick")
	if len(links) == 0 {
		links = []string{u}
	}
	coll := strings.TrimSpace(a.Str("collection"))
	host := slugify(urlsplit(u, "").netloc, 40)
	base := filepath.Join(env.Workspace, "downloads", "url")
	if coll != "" {
		base = filepath.Join(env.Workspace, "collections", slugify(coll, 60))
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, err
	}
	folder, err := os.MkdirTemp(base, host+"-"+time.Now().UTC().Format("20060102-150405")+"-")
	if err != nil {
		return nil, err
	}
	os.Chmod(folder, 0o755)
	client := publicClient()
	capBytes := int64(a.Int("max_mb")) << 20
	var got []string
	failed := [][2]string{}
	for i, l := range links {
		if env.Stopped() {
			break
		}
		if !strings.HasPrefix(l, "http://") && !strings.HasPrefix(l, "https://") {
			failed = append(failed, [2]string{l, "not an http(s) address"})
			continue
		}
		env.Sayf("[%d/%d] %s", i+1, len(links), l)
		dctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		files, err := download(dctx, client, l, folder, capBytes, env.Say)
		cancel()
		if err != nil {
			env.Sayf("  failed: %s", err.Error())
			failed = append(failed, [2]string{l, Trunc(err.Error(), 200)})
			continue
		}
		got = append(got, files...)
		if i < len(links)-1 {
			time.Sleep(fetchDelay)
		}
	}
	res := map[string]any{"url": u, "folder": folder, "downloaded": len(got), "failed": failed, "imported": []any{}}
	if len(got) == 0 {
		os.Remove(folder)
		if len(failed) > 0 {
			return nil, valueError("nothing downloaded: %s", failed[0][1])
		}
		env.Say("nothing to download")
		return res, nil
	}
	opts := importOpts{Collection: coll, Tags: a.Strs("tag"), FolderTags: false, SourceURL: u, GraphPages: 40,
		GraphModel: "role:extraction", CreatedBy: a.Str("created_by"), Media: defaultMedia(), Graph: boolPtr(false)}
	rs, err := env.importDrop(ctx, folder, opts)
	if err != nil {
		return nil, err
	}
	res["imported"] = importResult(rs)
	c := map[string]int{}
	for _, r := range rs {
		c[r.Status]++
	}
	line := fmt.Sprintf("%d downloaded: %d imported, %d already in the library, %d failed", len(got), c["imported"],
		c["duplicate"], c["failed"]+c["unsupported"])
	if len(failed) > 0 {
		line += fmt.Sprintf("; %d download(s) failed", len(failed))
	}
	env.Say(line)
	return res, nil
}
