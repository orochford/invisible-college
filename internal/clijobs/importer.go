package clijobs

// dixie import <folder|file> (cli.job_import, dixie/importer.py import_drop): every supported file under the
// folder is hashed, skipped when that content is already in the library, read (OCR, vision, transcription:
// importread.go), stored as pages and page-anchored chunks (ingest.go) and optionally graph-extracted
// (graphextract.go). A JSON-lines log goes to <workspace>/imports/<collection slug>-<stamp>.jsonl; an import
// claim per content hash (import_claims) keeps two imports from reading the same file at once. A .zip is
// unpacked into <workspace>/collections/<slug>/<name>/ first.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/docfile"
	"dixie/internal/extract"
)

func init() {
	register(&Command{
		Name: "import",
		Opts: importFlags(),
		Pos:  []Pos{{Dest: "path"}},
		Run:  runImport,
	})
}

// importSupported is importer.SUPPORTED.
var importSupported = func() map[string]bool {
	m := map[string]bool{".pdf": true, ".epub": true}
	for k := range extract.Uploadable {
		m[k] = true
	}
	for k := range extract.Media {
		m[k] = true
	}
	for _, k := range []string{".py", ".js", ".ts", ".tsx", ".yaml", ".yml", ".toml", ".sql", ".sh", ".go", ".rs", ".java",
		".c", ".h", ".cpp"} {
		m[k] = true
	}
	return m
}()

var importSkipDirs = map[string]bool{".git": true, "__pycache__": true, "node_modules": true}

// importOpts is importer.ImportOptions.
type importOpts struct {
	Tags           []string
	Collection     string
	CollectionKind string
	SourceURL      string
	FolderTags     bool
	Graph          *bool
	Copy           *bool
	GraphPages     int
	GraphModel     string
	Media          mediaOpts
	CreatedBy      string
	Reverse        bool
	// FromUpload: the path is the app's own copy of an upload (Add documents): a zip is removed once unpacked,
	// and a file attached to a document that lacked it is moved there instead of copied.
	FromUpload bool
	zipSkipped []*fileResult // the archive's entries left out when it was unpacked
}

// fileResult is importer.FileResult (stored in the log and the job result in this field order).
type fileResult struct {
	Path    string
	Status  string // imported | attached | duplicate | failed | unsupported
	DocID   *int64
	Title   string
	Kind    string
	Pages   int
	Chunks  int
	Seconds float64
	Message string
	Graph   string
	// Warnings counts what went wrong after the document was stored (graph extraction, the catalogue lookup):
	// the file stays imported, the warnings are in Message. Not part of the log or the job result.
	Warnings int
}

func (r *fileResult) dict() jdict {
	var doc any
	if r.DocID != nil {
		doc = *r.DocID
	}
	return jdict{{"path", r.Path}, {"status", r.Status}, {"doc_id", doc}, {"title", r.Title}, {"kind", r.Kind},
		{"pages", r.Pages}, {"chunks", r.Chunks}, {"seconds", PyFloat(r.Seconds)}, {"message", r.Message},
		{"graph", r.Graph}}
}

// logLine is json.dumps(r.__dict__).
func (r *fileResult) logLine() string {
	var b strings.Builder
	w := bufio.NewWriter(&b)
	d := r.dict()
	o := pyObj{}
	for _, kv := range d {
		v := kv.V
		if f, ok := v.(PyFloat); ok {
			v = float64(f)
		}
		o.Keys = append(o.Keys, kv.K)
		o.Vals = append(o.Vals, v)
	}
	writePyJSON(w, o)
	w.Flush()
	return b.String()
}

// kindOf is importer.kind_of.
func kindOf(path string) string {
	s := extract.Suffix(path)
	switch {
	case extract.Video[s]:
		return "video"
	case extract.Audio[s]:
		return "audio"
	case extract.Image[s]:
		return "image"
	case s == ".docx" || s == ".xlsx" || s == ".pptx":
		return "office"
	case s == ".pdf":
		return "pdf"
	}
	return "text"
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// collectFiles is importer.collect_files: (supported, unsupported) files under root, in Path order, hidden
// files and folders (and .git, __pycache__, node_modules) skipped.
func collectFiles(root string) ([]string, []string, error) {
	st, err := os.Stat(root)
	if err != nil {
		return nil, nil, err
	}
	if !st.IsDir() {
		if st.Mode().IsRegular() && importSupported[extract.Suffix(root)] {
			return []string{root}, nil, nil
		}
		if st.Mode().IsRegular() {
			return nil, []string{root}, nil
		}
		return nil, nil, nil
	}
	var all []string
	var walk func(dir string)
	walk = func(dir string) {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			p := filepath.Join(dir, e.Name())
			all = append(all, p)
			isDir := e.IsDir()
			if e.Type()&fs.ModeSymlink != 0 {
				if st, err := os.Stat(p); err == nil && st.IsDir() {
					isDir = true
				}
			}
			if isDir {
				walk(p)
			}
		}
	}
	walk(root)
	// sorted(root.rglob("*")): Path order compares the parts
	sort.Slice(all, func(i, j int) bool {
		a, b := strings.Split(all[i], "/"), strings.Split(all[j], "/")
		for k := 0; k < len(a) && k < len(b); k++ {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return len(a) < len(b)
	})
	var ok, bad []string
	for _, f := range all {
		rel, _ := filepath.Rel(root, f)
		skip := false
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if strings.HasPrefix(part, ".") || importSkipDirs[part] {
				skip = true
				break
			}
		}
		if skip || !isFile(f) {
			continue
		}
		if importSupported[extract.Suffix(f)] {
			ok = append(ok, f)
		} else {
			bad = append(bad, f)
		}
	}
	return ok, bad, nil
}

// planSummary is importer.plan_summary.
func planSummary(files, unsupported []string) string {
	kinds := newCounter()
	var size int64
	for _, f := range files {
		kinds.add(kindOf(f))
		if st, err := os.Stat(f); err == nil {
			size += st.Size()
		}
	}
	var parts []string
	for _, k := range kinds.mostCommon() {
		parts = append(parts, fmt.Sprintf("%d %s", kinds.n[k], k))
	}
	line := fmt.Sprintf("%d file(s), %.1f MB: ", len(files), float64(size)/1e6) + strings.Join(parts, ", ")
	if len(unsupported) > 0 {
		exts := newCounter()
		legacy := 0
		for _, f := range unsupported {
			s := extract.Suffix(f)
			if extract.LegacyOffice[s] {
				legacy++
			}
			if s == "" {
				s = "(none)"
			}
			exts.add(s)
		}
		var ep []string
		ek := exts.mostCommon()
		if len(ek) > 8 {
			ek = ek[:8]
		}
		for _, k := range ek {
			ep = append(ep, fmt.Sprintf("%s %d", k, exts.n[k]))
		}
		line += fmt.Sprintf("; %d unsupported (", len(unsupported)) + strings.Join(ep, ", ") + ")"
		if legacy > 0 {
			line += fmt.Sprintf("; %d old-format .doc/.xls/.ppt need saving as .docx/.xlsx/.pptx", legacy)
		}
	}
	return line
}

// ── claims ─────────────────────────────────────────────────────────────────────────────────────────────────

// claim is importer.claim: a claim on a content hash so two imports never read the same file at once; a claim
// of a dead process on this machine is taken over, others expire after six hours.
func (e *Env) claim(ctx context.Context, sha string) (bool, error) {
	host, _ := os.Hostname()
	pid := os.Getpid()
	if _, err := e.Pool.Exec(ctx, "DELETE FROM import_claims WHERE claimed_at < now() - interval '6 hours'"); err != nil {
		return false, err
	}
	var hHost *string
	var hPid *int
	err := e.Pool.QueryRow(ctx, "SELECT host, pid FROM import_claims WHERE sha256=$1", sha).Scan(&hHost, &hPid)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if err == nil && hHost != nil && *hHost == host && hPid != nil && *hPid != 0 && !pidAlive(*hPid) {
		if _, err := e.Pool.Exec(ctx, "DELETE FROM import_claims WHERE sha256=$1 AND pid=$2", sha, *hPid); err != nil {
			return false, err
		}
	}
	var got string
	err = e.Pool.QueryRow(ctx, "INSERT INTO import_claims(sha256, host, pid) VALUES($1,$2,$3) ON CONFLICT DO NOTHING "+
		"RETURNING sha256", sha, host, pid).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (e *Env) release(ctx context.Context, sha string) {
	e.Pool.Exec(ctx, "DELETE FROM import_claims WHERE sha256=$1", sha)
}

// ── the command ────────────────────────────────────────────────────────────────────────────────────────────

func boolPtr(b bool) *bool { return &b }

// importOptsFrom is cli.job_import's ImportOptions from the parsed flags.
func importOptsFrom(a Args, sourceURL string) importOpts {
	o := importOpts{Tags: a.Strs("tag"), Collection: a.Str("collection"), CollectionKind: a.Str("kind"),
		SourceURL: sourceURL, FolderTags: !a.Bool("no_folder_tags"), GraphPages: a.Int("graph_pages"),
		GraphModel: "role:extraction", Reverse: a.Bool("reverse"), CreatedBy: a.Str("created_by"), FromUpload: a.Bool("from_upload"),
		Media: mediaOpts{OCR: a.Str("ocr"), Vision: !a.Bool("no_vision"), Transcribe: !a.Bool("no_transcribe"),
			MaxFrames: a.Int("max_frames")}}
	if a.Bool("graph") {
		o.Graph = boolPtr(true)
	}
	if a.Bool("copy") {
		o.Copy = boolPtr(true)
	}
	if o.CreatedBy == "" {
		o.CreatedBy = "import"
	}
	return o
}

func runImport(ctx context.Context, env *Env, a Args) (any, error) {
	rs, err := env.jobImport(ctx, a, a.Str("path"), "")
	if err != nil {
		return nil, err
	}
	return importResult(rs), nil
}

// jobImport is cli.job_import: unpack a .zip first, then import_drop.
func (e *Env) jobImport(ctx context.Context, a Args, path, sourceURL string) ([]*fileResult, error) {
	src := expandUser(path)
	if extract.Suffix(src) == ".zip" && isFile(src) {
		slug := "imports"
		if c := a.Str("collection"); c != "" {
			slug = slugify(c, 60)
		}
		base := filepath.Base(src)
		dest := filepath.Join(e.Workspace, "collections", slug, strings.TrimSuffix(base, extOf(base)))
		opts := importOptsFrom(a, sourceURL)
		files, skipped, err := safeUnzipReport(src, dest, unzipLimits{MaxFiles: importZipMaxFiles, FreeFor: filepath.Dir(dest)})
		if err != nil {
			return nil, err
		}
		e.Sayf("unpacked %d file(s) from %s into %s", len(files), base, dest)
		if len(skipped) > 0 {
			e.Sayf("%d file(s) in %s left out: a type the importer can't read", len(skipped), base)
		}
		if opts.FromUpload { // the app's own copy of the upload: the unpacked files are what is kept
			os.Remove(src)
		}
		for _, sk := range skipped {
			opts.zipSkipped = append(opts.zipSkipped, &fileResult{Path: base + "/" + sk.Name, Status: "unsupported", Message: sk.Why})
		}
		rs, err := e.importDrop(ctx, dest, opts)
		if opts.FromUpload {
			removeEmptyDirs(dest) // attached files were moved to their documents' places
		}
		return rs, err
	}
	return e.importDrop(ctx, path, importOptsFrom(a, sourceURL))
}

// importZipMaxFiles is the most files an archive may unpack for one import.
const importZipMaxFiles = 20000

// removeEmptyDirs removes the empty folders under root, and root itself when it ends up empty.
func removeEmptyDirs(root string) {
	var walk func(dir string) bool
	walk = func(dir string) bool {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return false
		}
		empty := true
		for _, en := range ents {
			if en.IsDir() && walk(filepath.Join(dir, en.Name())) {
				continue
			}
			empty = false
		}
		return empty && os.Remove(dir) == nil
	}
	walk(root)
}

// resolvePath is Path(p).expanduser().resolve(): absolute, symlinks followed where they exist.
func resolvePath(p string) string {
	p = expandUser(p)
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	return abs
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, st.ModTime(), st.ModTime())
}

// importDrop is importer.import_drop.
func (e *Env) importDrop(ctx context.Context, rootArg string, opts importOpts) ([]*fileResult, error) {
	root := resolvePath(rootArg)
	if _, err := os.Stat(root); err != nil {
		return nil, &PyError{"FileNotFoundError", root}
	}
	rootIsDir := false
	if st, err := os.Stat(root); err == nil {
		rootIsDir = st.IsDir()
	}
	files, unsupported, err := collectFiles(root)
	if err != nil {
		return nil, err
	}
	if opts.Reverse {
		for i, j := 0, len(files)-1; i < j; i, j = i+1, j-1 {
			files[i], files[j] = files[j], files[i]
		}
	}
	var coll *collection
	if opts.Collection != "" {
		if coll, err = e.ensureCollection(ctx, opts.Collection, opts.CollectionKind, opts.SourceURL); err != nil {
			return nil, err
		}
	}
	defaults := map[string]any{}
	if coll != nil {
		defaults = coll.Settings
	}
	graph := pyTruthy(defaults["graph"])
	if opts.Graph != nil {
		graph = *opts.Graph
	}
	cp := pyTruthy(defaults["copy"])
	if opts.Copy != nil {
		cp = *opts.Copy
	}
	m := opts.Media
	if m.OCR == "local" && m.Vision && m.Transcribe && m.MaxFrames == 24 { // flags left at defaults: the collection wins
		if v, ok := defaults["ocr"].(string); ok {
			m.OCR = v
		}
		if v, ok := defaults["vision"]; ok {
			m.Vision = pyTruthy(v)
		}
		if v, ok := defaults["transcribe"]; ok {
			m.Transcribe = pyTruthy(v)
		}
		if v, ok := defaults["max_frames"]; ok {
			if n, ok := jInt(v); ok {
				m.MaxFrames = n
			}
		}
		opts.Media = m
	}
	store := ""
	if coll != nil && cp {
		store = filepath.Join(e.Workspace, "collections", coll.Slug)
	}
	logDir := filepath.Join(e.Workspace, "imports")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, err
	}
	stamp := time.Now().Format("20060102-150405")
	prefix := "import"
	if coll != nil {
		prefix = coll.Slug
	}
	logPath := filepath.Join(logDir, prefix+"-"+stamp+".jsonl")
	var results []*fileResult
	for _, f := range unsupported {
		suf := extOf(filepath.Base(f))
		if suf == "" {
			suf = "no extension"
		}
		results = append(results, &fileResult{Path: f, Status: "unsupported", Message: suf + " not supported"})
	}
	results = append(results, opts.zipSkipped...)
	e.Sayf("import %s: %s; log %s", root, planSummary(files, unsupported), logPath)
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	defer lf.Close()
	logw := bufio.NewWriter(lf)
	defer logw.Flush()
	writeLog := func(r *fileResult) { logw.WriteString(r.logLine() + "\n") }
	for _, r := range results {
		writeLog(r)
	}
	for n, f := range files {
		n++
		if e.Stopped() {
			e.Say("import stopped; run it again to continue (finished files are skipped)")
			break
		}
		started := time.Now()
		res := &fileResult{Path: f, Status: "failed", Kind: kindOf(f)}
		name := filepath.Base(f)
		cont, sha := e.importOne(ctx, root, rootIsDir, f, n, len(files), opts, coll, defaults, graph, store, res)
		if sha != "" && res.Message != "another import is reading this file now" {
			e.release(context.WithoutCancel(ctx), sha)
		}
		if cont {
			results = append(results, res)
			writeLog(res)
			continue
		}
		res.Seconds = pyRound1(time.Since(started).Seconds())
		results = append(results, res)
		writeLog(res)
		logw.Flush()
		line := fmt.Sprintf("[%d/%d] %s: %s", n, len(files), name, res.Status)
		if res.Status == "imported" {
			line += fmt.Sprintf(" as doc %d", *res.DocID)
		} else if res.Status == "attached" {
			line += fmt.Sprintf(" to doc %d", *res.DocID)
		}
		if res.Message != "" {
			line += "; " + res.Message
		}
		if res.Graph != "" {
			line += "; graph " + res.Graph
		}
		e.Say(line)
	}
	e.Say(importSummary(results))
	return results, nil
}

func pyRound1(x float64) float64 {
	s := fmt.Sprintf("%.1f", x)
	var f float64
	fmt.Sscanf(s, "%g", &f)
	return f
}

// importOne reads and stores one file into res. cont: the file was a duplicate (Python's `continue`, with no
// status line and no timing). sha: the content hash, released by the caller (Python's finally).
func (e *Env) importOne(ctx context.Context, root string, rootIsDir bool, f string, n, total int, opts importOpts,
	coll *collection, defaults map[string]any, graph bool, store string, res *fileResult) (cont bool, sha string) {
	fail := func(err error) {
		res.Status, res.Message = "failed", Trunc(pyExcText(err), 400)
	}
	var err error
	sha, err = extract.SHA256File(f)
	if err != nil {
		fail(err)
		return false, ""
	}
	match, err := docfile.Lookup(ctx, e.Pool, sha, docfile.Roots(e.Workspace))
	if err != nil {
		fail(err)
		return false, sha
	}
	if match != nil && match.Missing {
		// a document without its file (the starter pack's, or a file moved away): this is it
		e.attach(ctx, f, match, opts.FromUpload, opts.Media.MaxFrames, res)
		return false, sha
	}
	dup := match != nil
	var dupID int64
	var dupTitle string
	var dupColl *int64
	if dup {
		dupID, dupTitle, dupColl = match.ID, match.Title, match.CollectionID
	}
	if !dup {
		ok, err := e.claim(ctx, sha)
		if err != nil {
			fail(err)
			return false, sha
		}
		if !ok {
			res.Status, res.Message = "duplicate", "another import is reading this file now"
			return true, sha
		}
	}
	if dup {
		res.Status, res.DocID, res.Title, res.Message = "duplicate", &dupID, dupTitle, "already imported"
		if coll != nil && dupColl == nil {
			if _, err := e.Pool.Exec(ctx, "UPDATE documents SET collection_id=$2, updated_at=now() WHERE id = ANY($1::int[])",
				[]int64{dupID}, coll.ID); err != nil {
				fail(err)
				return false, sha
			}
			res.Message = "already imported; moved into " + coll.Name
		} else if coll != nil && *dupColl != coll.ID {
			other, err := e.getCollection(ctx, fmt.Sprint(*dupColl))
			if err != nil {
				fail(err)
				return false, sha
			}
			label := fmt.Sprint(*dupColl)
			if other != nil {
				label = other.Name
			}
			res.Message = "already imported, in collection " + label
		}
		return true, sha
	}
	name := filepath.Base(f)
	e.Sayf("[%d/%d] %s", n, total, name)
	var relParts []string
	if rootIsDir {
		rel, _ := filepath.Rel(root, f)
		parts := strings.Split(rel, string(filepath.Separator))
		relParts = parts[:len(parts)-1]
	}
	tags := append([]string{}, opts.Tags...)
	tags = normalizeTags(append(normalizeTags(tags), func() []string {
		if opts.FolderTags {
			return relParts
		}
		return nil
	}()...))
	media := opts.Media
	media.FramesDir = filepath.Join(e.Workspace, "media", sha[:16])
	path := f
	if store != "" && !strings.HasPrefix(f, store+string(filepath.Separator)) {
		if rootIsDir {
			rel, _ := filepath.Rel(root, f)
			path = filepath.Join(store, rel)
		} else {
			path = filepath.Join(store, name)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			fail(err)
			return false, sha
		}
		if _, err := os.Stat(path); err != nil {
			if err := copyFile(f, path); err != nil {
				fail(err)
				return false, sha
			}
		}
	}
	src, err := e.readAny(ctx, path, media)
	if err != nil {
		fail(err)
		return false, sha
	}
	if src.Meta == nil {
		src.Meta = map[string]any{}
	}
	st, _ := os.Stat(f)
	src.Meta["sha256"] = sha
	src.Meta["original_path"] = path
	setLibraryPaths(src.Meta)
	src.Meta["file_name"] = name
	src.Meta["size"] = st.Size()
	src.Meta["imported_at"] = pyIsoNow()
	if path != f {
		src.Meta["copied_from"] = f
	}
	if opts.SourceURL != "" && src.URL == "" {
		if _, ok := src.Meta["release"]; !ok {
			src.Meta["release"] = opts.SourceURL
		}
	}
	isBook := coll != nil && coll.Kind == "books" && (src.Kind == "pdf" || src.Kind == "epub")
	if isBook {
		if book, ok := src.Meta["book"].(map[string]any); ok {
			if y, _ := book["copyright_year"].(string); y != "" {
				src.Published = y // file dates are scan dates
			}
		}
	}
	var cid *int64
	if coll != nil {
		cid = &coll.ID
	}
	docID, chunks, err := e.ingestSource(ctx, src, "file:"+sha, tags, opts.CreatedBy, cid)
	if err != nil {
		fail(err)
		return false, sha
	}
	if docID == 0 {
		res.Status, res.Message = "failed", "no text could be extracted"
		return false, sha
	}
	res.Status, res.DocID, res.Title, res.Chunks = "imported", &docID, src.Title, chunks
	res.Pages = len(src.Pages)
	// From here on the document and its pages are stored: whatever fails now is a warning on an imported file.
	var warnings []string
	warn := func(w string) {
		warnings = append(warnings, w)
		res.Warnings++
	}
	extra := []string{pagesText(res.Pages)}
	if v, ok := src.Meta["ocr_pages"].([]any); ok && len(v) > 0 {
		extra = append(extra, fmt.Sprintf("OCR on %d of %d", len(v), res.Pages))
	}
	if v, ok := src.Meta["described_pages"].([]any); ok && len(v) > 0 {
		extra = append(extra, fmt.Sprintf("%d image page(s) described", len(v)))
	}
	if v, ok := src.Meta["speech_segments"].(int); ok && v > 0 {
		extra = append(extra, fmt.Sprintf("%d speech segment(s)", v))
	}
	if v, ok := src.Meta["frames"].([]any); ok && len(v) > 0 {
		extra = append(extra, fmt.Sprintf("%d keyframe(s)", len(v)))
	}
	enrich := true
	if v, ok := defaults["enrich"]; ok {
		enrich = pyTruthy(v)
	}
	if isBook && enrich {
		msg, err := e.enrichDocument(ctx, docID)
		if err != nil {
			extra = append(extra, "catalogue lookup failed ("+excName(err)+")")
			res.Warnings++
		} else {
			if _, rest, ok := strings.Cut(msg, ": "); ok {
				msg = rest
			}
			extra = append(extra, "catalogue: "+Trunc(msg, 160))
		}
	}
	if graph && !isBook {
		pages := min(res.Pages, opts.GraphPages)
		if problem := e.modelProblem(ctx, opts.GraphModel); problem != "" {
			warn("graph extraction skipped: " + noModelNote)
			if err := e.markGraphPending(ctx, docID, "pages", pages, problem); err != nil {
				warn("could not mark it for graph extraction: " + oneLine(err))
			}
		} else {
			e.Sayf("[%d/%d] %s: graph extraction", n, total, name)
			out, err := e.extractGraph(ctx, docID, res.Pages, opts.GraphModel, opts.GraphPages, nil, "")
			if err != nil {
				warn("graph extraction failed: " + oneLine(err))
				if err := e.markGraphPending(ctx, docID, "pages", pages, oneLine(err)); err != nil {
					warn("could not mark it for graph extraction: " + oneLine(err))
				}
			} else {
				res.Graph = out
				if err := e.markGraphed(ctx, docID, "pages", pages); err != nil {
					warn("could not record the graph extraction: " + oneLine(err))
				}
			}
		}
	}
	res.Message = strings.Join(append([]string{strings.Join(extra, ", ")}, warnings...), "; ")
	return false, sha
}

// pagesText is "1 page" or "N pages".
func pagesText(n int) string {
	if n == 1 {
		return "1 page"
	}
	return fmt.Sprintf("%d pages", n)
}

// oneLine is an error as one short line for a status message.
func oneLine(err error) string {
	s := strings.Join(strings.Fields(pyExcText(err)), " ")
	return Trunc(s, 200)
}

// importSummary is importer.summary.
func importSummary(results []*fileResult) string {
	c := map[string]int{}
	warned := 0
	secs := 0.0
	var fails []*fileResult
	for _, r := range results {
		c[r.Status]++
		if r.Status == "imported" && r.Warnings > 0 {
			warned++
		}
		secs += r.Seconds
		if r.Status == "failed" && len(fails) < 10 {
			fails = append(fails, r)
		}
	}
	attached := ""
	if c["attached"] > 0 {
		attached = fmt.Sprintf("%d attached to documents that lacked their file, ", c["attached"])
	}
	out := fmt.Sprintf("done: %d imported, %s%d already there, %d failed, %d unsupported, %.1f min",
		c["imported"], attached, c["duplicate"], c["failed"], c["unsupported"], secs/60)
	if warned > 0 {
		out += fmt.Sprintf("\n%d imported with warnings (see each file's line)", warned)
	}
	if len(fails) > 0 {
		var ls []string
		for _, r := range fails {
			ls = append(ls, "- "+filepath.Base(r.Path)+": "+r.Message)
		}
		out += "\nfailed:\n" + strings.Join(ls, "\n")
	}
	return out
}

// importResult is the job result: the FileResults as dicts (jobs_runner._jsonable).
func importResult(rs []*fileResult) []any {
	out := make([]any, len(rs))
	for i, r := range rs {
		out[i] = r.dict()
	}
	return out
}
