package web

// POST /add/upload and GET /add/status (dixie/web_add.py). The file is sent as the raw body
// (application/octet-stream, one file per request, as the page and the Chat paperclip send it): the size is
// checked before reading, the type from the first bytes (web_add.sniff), and the bytes are streamed to
// <workspace>/uploads/web while hashed. Content already in the library is answered as a duplicate at once
// (recorded as a finished job of kind upload.duplicate, so /add/status can list it); a new file is queued as a
// cli job `import <file> [--collection C] [--tag T …] --no-folder-tags --created-by "web upload"`, and "process
// after import" queues one `process --collection C` job per collection behind the imports (priority 200: the
// imports, at 100, go first, as the Python queue processed when it was empty).
//
// A file whose content matches a document that lacks its file (the starter pack's) is attached to it instead
// (add_attach.go): status "attached", recorded as a finished job of kind upload.attached. A zip is checked
// (readable, no entry outside its folder, file count, room on the disk to unpack it) and queued as
// `import <zip> … --from-upload`, which attaches, imports or skips each file in it.
//
// /add/status answers from the jobs table in web_add's JSON shape: {jobs: [{id, at, status, doc_id, message,
// name, collection, tags, process, size}], queued}, statuses queued, importing, waiting to process, processing,
// done, duplicate, attached, failed. Differences from Python: the ids are job ids; a job lists from the table, so the
// page sees uploads from any session of the last day (Python: since its process started); a running import's
// message is its newest progress line, and a finished one carries the document's title.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/docfile"
	"dixie/internal/jobs"
)

var addTextTypes = map[string]bool{".txt": true, ".md": true, ".csv": true, ".json": true, ".html": true,
	".htm": true, ".xml": true}
var addOfficeZip = map[string]bool{".docx": true, ".xlsx": true, ".pptx": true}
var addImageSig = []struct{ sig, ext string }{{"\x89PNG\r\n\x1a\n", ".png"}, {"\xff\xd8\xff", ".jpg"},
	{"GIF87a", ".gif"}, {"GIF89a", ".gif"}, {"II*\x00", ".tif"}, {"MM\x00*", ".tif"}}

// addPathName is pathlib's PurePosixPath(p).name: the last component, ignoring empty and "." parts.
func addPathName(p string) string {
	parts := strings.Split(p, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "" && parts[i] != "." {
			return parts[i]
		}
	}
	return ""
}

// addSuffix and addStem are PurePath.suffix and .stem (Python 3.12), on the last component as addPathName finds it.
func addSuffix(p string) string {
	n := addPathName(p)
	if i := strings.LastIndexByte(n, '.'); i > 0 && i < len(n)-1 {
		return n[i:]
	}
	return ""
}

func addStem(p string) string {
	n := addPathName(p)
	if i := strings.LastIndexByte(n, '.'); i > 0 && i < len(n)-1 {
		return n[:i]
	}
	return n
}

// addSniff is web_add.sniff: what the file really is, from its first bytes: (suffix to store it under, "") or
// ("", reason).
func addSniff(head []byte, name string) (string, string) {
	suffix := strings.ToLower(addSuffix(name))
	h := string(head)
	if strings.Contains(h[:min(len(h), 1024)], "%PDF-") {
		return ".pdf", ""
	}
	if strings.HasPrefix(h, "PK\x03\x04") {
		// A well-made EPUB starts with its "mimetype" entry, but many EPUBs in circulation are zipped in another
		// order; a zip named .epub, or holding an EPUB's container file, is taken as one (the import reads it
		// properly and says so if it is not).
		if strings.Contains(h[:min(len(h), 200)], "mimetypeapplication/epub+zip") || suffix == ".epub" ||
			strings.Contains(h, "META-INF/container.xml") {
			return ".epub", ""
		}
		if addOfficeZip[suffix] {
			return suffix, ""
		}
		return ".zip", "" // unpacked by the import: each file in it is attached, imported or skipped
	}
	for _, s := range addImageSig {
		if strings.HasPrefix(h, s.sig) {
			switch {
			case (suffix == ".jpg" || suffix == ".jpeg") && s.ext == ".jpg":
				return suffix, ""
			case (suffix == ".tif" || suffix == ".tiff") && s.ext == ".tif":
				return suffix, ""
			}
			return s.ext, ""
		}
	}
	if len(h) >= 12 && h[:4] == "RIFF" && h[8:12] == "WEBP" {
		return ".webp", ""
	}
	if addTextTypes[suffix] {
		if strings.IndexByte(h, 0) >= 0 {
			return "", "says " + suffix + " but holds binary data"
		}
		return suffix, "" // Python falls back to latin-1, which reads any bytes
	}
	if suffix == ".pdf" {
		return "", "says .pdf but is not a PDF"
	}
	what := suffix
	if what == "" {
		what = "no extension"
	}
	return "", "not a supported file (" + what + "): PDF, EPUB, images, Word/Excel/PowerPoint, text, Markdown, CSV, JSON, HTML"
}

var safeNameRE = regexp.MustCompile(`[\x00-\x1f/]`)

// safeName is upload.safe_name: only the file name, without path parts or control characters.
func safeName(name string) string {
	n := addPathName(strings.ReplaceAll(name, `\`, "/"))
	n = strings.Trim(safeNameRE.ReplaceAllString(n, ""), " .")
	n = anCut(n, 180)
	if n == "" {
		return "upload"
	}
	return n
}

// storedName is web_add.stored_name.
func storedName(name, suffix string) string {
	n := safeName(name)
	if strings.ToLower(addSuffix(n)) == suffix {
		return n
	}
	stem := addStem(n)
	if stem == "" {
		stem = "upload"
	}
	return stem + suffix
}

// uniquePath is upload.unique_path: "name (1).pdf", "name (2).pdf" … when taken.
func uniquePath(folder, name string) string {
	target := filepath.Join(folder, name)
	stem, suffix := addStem(name), addSuffix(name)
	for n := 1; ; n++ {
		if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
			return target
		}
		target = filepath.Join(folder, fmt.Sprintf("%s (%d)%s", stem, n, suffix))
	}
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

// pySlugify is research.slugify.
func pySlugify(text string, limit int) string {
	s := strings.Trim(slugRE.ReplaceAllString(strings.ToLower(text), "-"), "-")
	s = strings.TrimRight(anCut(s, limit), "-")
	if s == "" {
		return "topic"
	}
	return s
}

// getCollection is repo.get_collection: by id when the key is all digits, else by slug or name.
func (s *Server) getCollection(ctx context.Context, key string) (int64, string, bool, error) {
	var id int64
	var name string
	var err error
	if n, ok := pyDigits(key); ok {
		err = s.Pool.QueryRow(ctx, "SELECT id, name FROM collections WHERE id=$1", n).Scan(&id, &name)
	} else {
		err = s.Pool.QueryRow(ctx, "SELECT id, name FROM collections co WHERE co.slug=$1 OR lower(co.name)=lower($2)",
			pySlugify(key, 60), key).Scan(&id, &name)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", false, nil
	}
	return id, name, err == nil, err
}

// ensureCollection is repo.ensure_collection(name) with the defaults (kind records).
func (s *Server) ensureCollection(ctx context.Context, name string) (int64, string, error) {
	if id, n, ok, err := s.getCollection(ctx, name); err != nil || ok {
		return id, n, err
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO collections(name, slug, kind, description, source_url, settings)
		VALUES($1,$2,'records','',NULL,'{}'::jsonb) ON CONFLICT (slug) DO NOTHING`, strings.TrimSpace(name),
		pySlugify(name, 60)); err != nil {
		return 0, "", err
	}
	id, n, ok, err := s.getCollection(ctx, name)
	if err == nil && !ok {
		err = fmt.Errorf("AttributeError: no collection %q after creating it", name)
	}
	return id, n, err
}

func epochOf(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }

// addUploadMeta is what an upload job keeps in args.upload (the fields /add/status shows).
func addUploadMeta(name string, coll *string, tags []string, process bool, size int64) map[string]any {
	m := map[string]any{"name": name, "collection": coll, "tags": tags, "process": process}
	if size >= 0 {
		m["size"] = size
	}
	return m
}

func (s *Server) addUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	if !nwSameOrigin(r) {
		nwBad(w, r, http.StatusForbidden, "needs the token and this page's origin")
		return
	}
	ctype := strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0])
	if ctype != "application/octet-stream" && ctype != "" {
		nwBad(w, r, http.StatusUnsupportedMediaType, "send the file's bytes as application/octet-stream")
		return
	}
	limit := addMaxMB() * 1024 * 1024
	length := r.ContentLength
	if length < 0 {
		nwBad(w, r, http.StatusLengthRequired, "the size must be given (Content-Length)")
		return
	}
	name := anCut(pyLastQ(r, "name", "upload"), 300)
	if length > limit || (addIsZip(name) && length > 0) {
		// larger than an ordinary file: a zip, or the missing file of a document (addTooBig)
		if why, err := s.addTooBig(r.Context(), name, length); err != nil {
			anServerErr(w, err)
			return
		} else if why != "" {
			nwBad(w, r, http.StatusRequestEntityTooLarge, why)
			return
		}
	}
	if length == 0 {
		nwBad(w, r, http.StatusBadRequest, "empty file")
		return
	}
	var coll *string
	if c := anCut(strings.Join(pyFields(pyLastQ(r, "collection", "")), " "), 120); c != "" {
		coll = &c
	}
	tags := []string{}
	for _, t := range pyFields(strings.ReplaceAll(pyLastQ(r, "tags", ""), ",", " ")) {
		if strings.Trim(t, "#") != "" {
			tags = append(tags, strings.ToLower(strings.TrimLeft(t, "#")))
		}
	}
	if len(tags) > 20 {
		tags = tags[:20]
	}
	process := pyLastQ(r, "process", "") == "1"
	if process && coll == nil {
		nwBad(w, r, http.StatusBadRequest, "processing after import needs a collection")
		return
	}
	if s.Profile.Workspace == "" {
		anServerErr(w, errors.New("no workspace configured"))
		return
	}
	folder := filepath.Join(s.Profile.Workspace, "uploads", "web")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		anServerErr(w, err)
		return
	}
	// the first bytes tell what it is; nothing is written before that
	head := make([]byte, min(length, 8192))
	if _, err := io.ReadFull(r.Body, head); err != nil {
		nwBad(w, r, http.StatusBadRequest, "the upload was cut short")
		return
	}
	suffix, why := addSniff(head, name)
	// attachOnly: the file is taken only as the missing file of a document (a type this page doesn't import, such
	// as a video, or larger than an ordinary file); a document lacking its file must record this size
	attachOnly := suffix == "" || (length > limit && suffix != ".zip")
	if attachOnly {
		ok := false
		if suffix == "" {
			var err error
			if ok, err = s.addMissingOfSize(r.Context(), length); err != nil {
				anServerErr(w, err)
				return
			}
		} else {
			ok = true // addTooBig found one before
		}
		if !ok {
			// read the rest of the upload first: answering while the browser is still sending makes it report a
			// dropped connection instead of this reason
			io.Copy(io.Discard, r.Body)
			nwBad(w, r, http.StatusUnsupportedMediaType, name+": "+why)
			return
		}
	}
	if why := addNoRoom(folder, length); why != "" {
		io.Copy(io.Discard, r.Body)
		nwBad(w, r, http.StatusInsufficientStorage, why)
		return
	}
	tmp := filepath.Join(folder, fmt.Sprintf(".part-%d-%d", os.Getpid(), time.Now().UnixNano()))
	out, err := os.Create(tmp)
	if err != nil {
		anServerErr(w, err)
		return
	}
	defer os.Remove(tmp) // gone after the rename; removed if anything failed
	sha := sha256.New()
	mw := io.MultiWriter(out, sha)
	mw.Write(head)
	got, err := io.Copy(mw, io.LimitReader(r.Body, length-int64(len(head))))
	got += int64(len(head))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil || got != length {
		nwBad(w, r, http.StatusBadRequest, "the upload was cut short")
		return
	}
	ctx := r.Context()
	digest := hex.EncodeToString(sha.Sum(nil))
	match, err := docfile.Lookup(ctx, s.Pool, digest, s.readerRoots())
	if err != nil {
		anServerErr(w, err)
		return
	}
	if match != nil && match.Missing { // a document without its file (the starter pack's): this is it
		s.addAttach(w, r, tmp, name, match, coll, tags, got)
		return
	}
	if attachOnly && match == nil {
		if why == "" {
			why = fmt.Sprintf("too big: %s MB; the limit is %d MB per file. A larger file is taken only when it is the "+
				"missing file of a document in the library, and this one is not", strconv.FormatFloat(float64(length)/1048576, 'f', 0, 64), addMaxMB())
			nwBad(w, r, http.StatusRequestEntityTooLarge, name+": "+why)
			return
		}
		nwBad(w, r, http.StatusUnsupportedMediaType, name+": "+why)
		return
	}
	if match != nil { // already in the library
		dupID, dupTitle, dupColl := match.ID, match.Title, match.CollectionID
		msg := "already in the library"
		if coll != nil && dupColl == nil {
			cid, cname, err := s.ensureCollection(ctx, *coll)
			if err != nil {
				anServerErr(w, err)
				return
			}
			if _, err := s.Pool.Exec(ctx, "UPDATE documents SET collection_id=$2, updated_at=now() WHERE id = ANY($1::int[])",
				[]int64{dupID}, cid); err != nil {
				anServerErr(w, err)
				return
			}
			msg += "; moved into " + cname
		}
		args := map[string]any{"upload": addUploadMeta(name, coll, tags, false, -1)}
		res := map[string]any{"summary": msg, "status": "duplicate", "doc_id": dupID, "message": msg, "title": dupTitle}
		var id int64
		var at time.Time
		if err := s.Pool.QueryRow(ctx, `INSERT INTO jobs(kind, args, status, result, created_by, started_at, finished_at, max_attempts)
			VALUES('upload.duplicate', $1, 'done', $2, 'web upload', now(), now(), 1) RETURNING id, created_at`,
			args, res).Scan(&id, &at); err != nil {
			anServerErr(w, err)
			return
		}
		nwWriteJSON(w, r, http.StatusOK, grObj{{"id", id}, {"at", epochOf(at)}, {"status", "duplicate"}, {"doc_id", dupID},
			{"message", msg}, {"name", name}, {"collection", coll}, {"tags", tags}, {"process", false}, {"path", nil},
			{"title", dupTitle}})
		return
	}
	isZip := suffix == ".zip"
	if isZip {
		_, unpacked, bad := addZipCheck(tmp)
		if bad == "" {
			bad = addNoRoom(folder, unpacked)
		}
		if bad != "" {
			nwBad(w, r, http.StatusUnprocessableEntity, name+": "+bad)
			return
		}
	}
	final := uniquePath(folder, storedName(name, suffix))
	if err := os.Rename(tmp, final); err != nil {
		anServerErr(w, err)
		return
	}
	q := s.queue()
	meta := addUploadMeta(name, coll, tags, process, got)
	if isZip {
		meta["zip"] = true
	}
	if process {
		pid, err := s.addProcessJob(ctx, *coll)
		if err != nil {
			anServerErr(w, err)
			return
		}
		meta["process_job"] = pid
	}
	argv := []string{"import", final}
	if coll != nil {
		argv = append(argv, "--collection", *coll)
	}
	for _, t := range tags {
		argv = append(argv, "--tag", t)
	}
	argv = append(argv, "--no-folder-tags")
	if isZip { // the zip is the app's own copy: removed once unpacked, matching files moved to their documents
		argv = append(argv, "--from-upload")
	}
	argv = append(argv, "--created-by", "web upload")
	id, err := q.EnqueueOpts(ctx, "cli", map[string]any{"argv": argv, "upload": meta}, "web upload", jobs.Opts{MaxAttempts: 1})
	if err != nil {
		anServerErr(w, err)
		return
	}
	var at time.Time
	s.Pool.QueryRow(ctx, "SELECT created_at FROM jobs WHERE id=$1", id).Scan(&at)
	nwWriteJSON(w, r, http.StatusOK, grObj{{"id", id}, {"at", epochOf(at)}, {"status", "queued"}, {"doc_id", nil},
		{"message", ""}, {"name", name}, {"collection", coll}, {"tags", tags}, {"process", process}, {"size", got}})
}

// addProcessJob is the `process --collection C` job behind the imports: a queued one is shared, else a new one.
func (s *Server) addProcessJob(ctx context.Context, coll string) (int64, error) {
	argv := []string{"process", "--collection", coll}
	var id int64
	err := s.Pool.QueryRow(ctx, `SELECT id FROM jobs WHERE kind='cli' AND status='queued' AND args->'argv' = $1::jsonb
		ORDER BY id LIMIT 1`, argv).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	return s.queue().EnqueueOpts(ctx, "cli", map[string]any{"argv": argv}, "web upload", jobs.Opts{MaxAttempts: 1, Priority: 200})
}

type addJobRow struct {
	id                int64
	kind, status      string
	args, result      []byte
	progress          []byte
	jerr              *string
	createdAt         time.Time
	pStatus           *string
	pResult, pProgres []byte
	pErr              *string
}

// addJob is one upload job in web_add's shape.
func addJob(j addJobRow) grObj {
	up := anJobj(anJobj(anJparse(j.args)).Get("upload"))
	res := anJobj(anJparse(j.result))
	status, message := "queued", ""
	var doc, title any
	switch j.status {
	case "running":
		status, message = "importing", jobLastLine(j.progress)
	case "failed", "cancelled":
		status, message = "failed", anCut(anSp(j.jerr), 300)
	case "done":
		if j.kind == "upload.duplicate" {
			status, doc, message, title = "duplicate", res.Get("doc_id"), nwStrOf(res.Get("message")), res.Get("title")
			break
		}
		if j.kind == "upload.attached" {
			status, doc, message, title = "attached", res.Get("doc_id"), nwStrOf(res.Get("message")), res.Get("title")
			break
		}
		urlCounts := ""
		if up.Has("url") { // an import from a link (pages_add_url.go): several files
			status, doc, message = addURLResult(res)
			urlCounts = message + "; "
		} else if anJtruthy(up.Get("zip")) { // a zip: its files attached, imported or skipped
			status, message = addZipResult(anJlist(res.Get("result")))
			urlCounts = message + "; "
		} else {
			files := anJlist(res.Get("result"))
			if len(files) == 0 {
				status, message = "failed", "nothing was imported"
				break
			}
			f := anJobj(files[len(files)-1])
			doc, title = f.Get("doc_id"), f.Get("title")
			if m := f.Get("message"); m != nil {
				message = nwStrOf(m)
			}
			switch nwStrOf(f.Get("status")) {
			case "imported":
				status = "done"
			case "duplicate":
				status = "duplicate"
			default:
				status = "failed"
			}
		}
		if status == "done" && anJtruthy(up.Get("process")) && j.pStatus != nil {
			switch *j.pStatus {
			case "queued":
				if message != "" {
					message += "; "
				}
				status, message = "waiting to process", message+"processing starts when the queue is empty"
			case "running":
				status, message = "processing", urlCounts+anCut(jobLastLine(j.pProgres), 200)
			case "done":
				var out []string
				for _, x := range anJlist(anJobj(anJparse(j.pResult)).Get("result")) {
					out = append(out, nwStrOf(x))
				}
				message = urlCounts + "processed: " + strings.Join(out, "; ")
			default:
				message = urlCounts + anCut("processing failed: "+anSp(j.pErr), 300)
			}
		}
	}
	o := grObj{{"id", j.id}, {"at", epochOf(j.createdAt)}, {"status", status}, {"doc_id", doc}, {"message", message},
		{"name", up.Get("name")}, {"collection", up.Get("collection")}, {"tags", anToGr(up.Get("tags"))},
		{"process", anJtruthy(up.Get("process"))}}
	if up.Has("size") {
		o = append(o, grKV{"size", up.Get("size")})
	}
	if title != nil {
		o = append(o, grKV{"title", title})
	}
	return o
}

// GET /add/status?ids=1,2 -> {jobs, queued}
func (s *Server) addStatus(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	var want []int64
	for _, x := range strings.Split(pyLastQ(r, "ids", ""), ",") {
		if n, ok := pyDigits(strings.TrimSpace(x)); ok {
			want = append(want, n)
		}
	}
	ctx := r.Context()
	where := "j.created_at > now() - interval '1 day'"
	args := []any{}
	if len(want) > 0 {
		where, args = "j.id = ANY($1::bigint[])", append(args, want)
	}
	rows, err := s.Pool.Query(ctx, `SELECT * FROM (SELECT j.id, j.kind, j.status, j.args, j.result, j.progress, j.error,
		j.created_at, p.status, p.result, p.progress, p.error FROM jobs j
		LEFT JOIN jobs p ON p.id = (j.args->'upload'->>'process_job')::bigint
		WHERE j.kind IN ('cli', 'upload.duplicate', 'upload.attached') AND j.args ? 'upload' AND `+where+`
		ORDER BY j.id DESC LIMIT 300) x ORDER BY 1`, args...)
	if err != nil {
		anServerErr(w, err)
		return
	}
	defer rows.Close()
	list := []any{}
	for rows.Next() {
		var j addJobRow
		if err := rows.Scan(&j.id, &j.kind, &j.status, &j.args, &j.result, &j.progress, &j.jerr, &j.createdAt,
			&j.pStatus, &j.pResult, &j.pProgres, &j.pErr); err != nil {
			anServerErr(w, err)
			return
		}
		list = append(list, addJob(j))
	}
	if err := rows.Err(); err != nil {
		anServerErr(w, err)
		return
	}
	var queued int64
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE kind='cli' AND status='queued' AND args ? 'upload'`).
		Scan(&queued); err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"jobs", list}, {"queued", queued}})
}
