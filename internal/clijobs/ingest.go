package clijobs

// Storing what a reader returned (rag.RAG.ingest_source): the document, its pages and its page-anchored chunks
// (rag.chunk_text, embedded with DIXIE_EMBEDDING_MODEL through the Python worker's /embed, or the Hugging Face
// API for huggingface/ models: rag.Worker), plus the repo helpers the importer needs (collections, tags) and the
// worker's /ocr (RapidOCR, media.ocr_image_bytes) for --ocr local.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"dixie/internal/config"
	"dixie/internal/extract"
	"dixie/internal/llm"
	"dixie/internal/rag"
)

// chunkSettings are settings.dixie_chunk_size / dixie_chunk_overlap (DIXIE_CHUNK_SIZE 1200, DIXIE_CHUNK_OVERLAP 150).
func chunkSettings() (int, int) {
	size, overlap := 1200, 150
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("DIXIE_CHUNK_SIZE"))); err == nil && n != 0 {
		size = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("DIXIE_CHUNK_OVERLAP"))); err == nil {
		overlap = n
	}
	return size, overlap
}

func runeLastIndex(s []rune, sep []rune) int {
	for i := len(s) - len(sep); i >= 0; i-- {
		ok := true
		for j := range sep {
			if s[i+j] != sep[j] {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

// chunkText is rag.chunk_text: overlapping chunks of at most size characters (code points), each cut at a
// paragraph, line, sentence or word boundary inside the last 30% of its window.
func chunkText(text string) []string {
	size, overlap := chunkSettings()
	t := []rune(PyStrip(text))
	if len(t) == 0 {
		return nil
	}
	if len(t) <= size {
		return []string{string(t)}
	}
	var chunks []string
	start, n := 0, len(t)
	seps := [][]rune{[]rune("\n\n"), []rune("\n"), []rune(". "), []rune(" ")}
	for start < n {
		end := min(start+size, n)
		if end < n {
			window := t[start:end]
			floor := int(float64(size) * 0.7)
			for _, sep := range seps {
				if cut := runeLastIndex(window, sep); cut >= floor {
					end = start + cut + len(sep)
					break
				}
			}
		}
		if piece := PyStrip(string(t[start:end])); piece != "" {
			chunks = append(chunks, piece)
		}
		if end >= n {
			break
		}
		start = max(end-overlap, start+1)
	}
	return chunks
}

// normalizeTags is repo.normalize_tags: lower case, trimmed, no leading '#', spaces to dashes, de-duplicated.
func normalizeTags(tags []string) []string {
	out := []string{}
	for _, t := range tags {
		t = strings.ReplaceAll(PyLower(strings.TrimLeft(PyStrip(t), "#")), " ", "-")
		if t != "" && !contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// ── embeddings and the worker ──────────────────────────────────────────────────────────────────────────────

const defaultWorkerURL = "http://127.0.0.1:8770"

// workerURL is the Python worker's address: Env.WorkerURL, else $DIXIE_WORKER_URL, else the default port.
func (e *Env) workerURL() string {
	if e.WorkerURL != "" {
		return strings.TrimRight(e.WorkerURL, "/")
	}
	if u := strings.TrimRight(os.Getenv("DIXIE_WORKER_URL"), "/"); u != "" {
		return u
	}
	return defaultWorkerURL
}

// embedder is llm.embed's model client: the worker's /embed for fastembed/ models (Hugging Face for
// huggingface/), one llm_usage row (kind embed) per call.
func (e *Env) embedder() rag.Models {
	if e.Embed == nil {
		w := rag.EnvWorker()
		w.URL = e.workerURL()
		w.Recorder = llm.PGRecorder{DB: e.Pool}
		e.Embed = w
	}
	return e.Embed
}

// EmbeddingTagKey is the settings key naming the model the area's stored vectors were made with: written with
// the first chunks (TagEmbeddingModel), read by System > Retrieval and cmd/dixie to keep queries on that model.
const EmbeddingTagKey = "embedding_model"

// TagEmbeddingModel records model as the library's embedding model unless one is recorded already.
func TagEmbeddingModel(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, model string) error {
	_, err := q.Exec(ctx, "INSERT INTO settings(key, value) VALUES($1, $2) ON CONFLICT (key) DO NOTHING", EmbeddingTagKey, model)
	return err
}

// embeddingModel is settings.dixie_embedding_model.
func embeddingModel() string {
	if m := os.Getenv("DIXIE_EMBEDDING_MODEL"); m != "" {
		return m
	}
	return config.EmbeddingDefault()
}

// LocalOCR reads an image's text without the worker (internal/localocr: Tesseract), set by cmd/dixie unless
// DIXIE_MODELS_BACKEND=worker. Nil (tests): the worker's /ocr.
var LocalOCR func(ctx context.Context, img []byte) (string, error)

// ocrImage is local OCR: LocalOCR, else media.ocr_image_bytes (RapidOCR on the CPU) run in the worker:
// POST /ocr {"image": base64}.
func (e *Env) ocrImage(ctx context.Context, img []byte) (string, error) {
	if LocalOCR != nil {
		return LocalOCR(ctx, img)
	}
	w := rag.EnvWorker()
	w.URL = e.workerURL()
	var out struct {
		Text string `json:"text"`
	}
	if err := workerPost(ctx, e, w, "/ocr", map[string]any{"image": base64.StdEncoding.EncodeToString(img)}, &out); err != nil {
		var we *rag.WorkerError
		if errors.As(err, &we) && we.Status == 404 {
			return "", &PyError{"RuntimeError", "local OCR needs the worker's /ocr (restart the worker with this " +
				"version), or import with --ocr hosted"}
		}
		return "", err
	}
	return out.Text, nil
}

// workerPost posts JSON to the worker (as rag.Worker does for /embed), with its token, 10 min timeout.
func workerPost(ctx context.Context, e *Env, w *rag.Worker, path string, payload, out any) error {
	raw, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := newJSONRequest(ctx, w.URL+path, raw)
	if err != nil {
		return &rag.WorkerError{Path: path, Err: err}
	}
	if w.Token != "" {
		req.Header.Set("X-Dixie-Worker-Token", w.Token)
	}
	client := e.HTTP
	if client == nil || client.Timeout != 0 && client.Timeout < 10*time.Minute {
		client = longHTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		return &rag.WorkerError{Path: path, Err: err}
	}
	defer resp.Body.Close()
	b, err := readAllLimit(resp.Body, 64<<20)
	if err != nil {
		return &rag.WorkerError{Path: path, Err: err}
	}
	if resp.StatusCode != 200 {
		return &rag.WorkerError{Path: path, Status: resp.StatusCode, Body: Trunc(string(b), 300)}
	}
	if err := json.Unmarshal(b, out); err != nil {
		return &rag.WorkerError{Path: path, Status: resp.StatusCode, Body: "bad JSON: " + err.Error(), Err: err}
	}
	return nil
}

// ── storing a source ────────────────────────────────────────────────────────────────────────────────────────

// pyMeta makes a reader's meta JSON-able the way json.dumps(meta, default=str) writes it: floats stay floats
// (30.0, not 30), nested maps and lists likewise.
func pyMeta(v any) any {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return x
		}
		return PyFloat(x)
	case float32:
		return PyFloat(float64(x))
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = pyMeta(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = pyMeta(e)
		}
		return out
	case jdict:
		out := make(jdict, len(x))
		for i, kv := range x {
			out[i] = jkv{kv.K, pyMeta(kv.V)}
		}
		return out
	}
	return v
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ingestSource is RAG.ingest_source: chunk every page, embed the chunks, replace any earlier document with this
// source key (keeping its tags and collection), store the document, pages and chunks. Returns (doc id, chunks);
// id 0 when there was no text at all.
func (e *Env) ingestSource(ctx context.Context, src *extract.Source, key string, tags []string, createdBy string,
	collectionID *int64) (int64, int, error) {
	if key == "" {
		switch {
		case src.URL != "":
			key = src.URL
		case src.Path != "":
			key = src.Path
		default:
			key = src.Kind + "://" + src.Title
		}
	}
	var pieces []string
	var pageIdx []int
	for i, p := range src.Pages {
		for _, c := range chunkText(p.Text) {
			pieces = append(pieces, c)
			pageIdx = append(pageIdx, i)
		}
	}
	if len(pieces) == 0 {
		return 0, 0, nil
	}
	vectors, err := e.embedder().Embed(ctx, embeddingModel(), pieces)
	if err != nil {
		return 0, 0, err
	}
	if len(vectors) != len(pieces) {
		return 0, 0, fmt.Errorf("embedding: %d vectors for %d chunks", len(vectors), len(pieces))
	}
	// one transaction: a failure part way leaves neither a half-stored document nor the earlier one deleted
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback(ctx)
	var priorTags []string
	var priorColl *int64
	err = tx.QueryRow(ctx, "SELECT tags, collection_id FROM documents WHERE source=$1 ORDER BY id DESC LIMIT 1", key).
		Scan(&priorTags, &priorColl)
	prior := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, err
	}
	merged := append(append([]string{}, priorTags...), tags...)
	if collectionID == nil && prior {
		collectionID = priorColl
	}
	if _, err := tx.Exec(ctx, "DELETE FROM documents WHERE source=$1", key); err != nil {
		return 0, 0, err
	}
	meta := src.Meta
	if meta == nil {
		meta = map[string]any{}
	}
	mj, err := json.Marshal(pyMeta(meta))
	if err != nil {
		return 0, 0, err
	}
	var id int64
	if err := tx.QueryRow(ctx, "INSERT INTO documents(title,source,tags,created_by,kind,author,published,url,meta,collection_id) "+
		"VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10) RETURNING id", src.Title, key, normalizeTags(merged), nullStr(createdBy),
		src.Kind, nullStr(src.Author), nullStr(src.Published), nullStr(src.URL), string(mj), collectionID).Scan(&id); err != nil {
		return 0, 0, err
	}
	batch := &pgx.Batch{}
	for i, p := range src.Pages {
		batch.Queue("INSERT INTO doc_pages(document_id,idx,label,text) VALUES($1,$2,$3,$4)", id, i, p.Label, p.Text)
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return 0, 0, err
	}
	batch = &pgx.Batch{}
	for i := range pieces {
		batch.Queue("INSERT INTO chunks(document_id,idx,content,embedding,page_idx) VALUES($1,$2,$3,$4::text::vector,$5)",
			id, i, pieces[i], rag.VectorLiteral(vectors[i]), pageIdx[i])
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return 0, 0, err
	}
	if err := TagEmbeddingModel(ctx, tx, embeddingModel()); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return id, len(pieces), nil
}

// ── collections ─────────────────────────────────────────────────────────────────────────────────────────────

type collection struct {
	ID        int64
	Name      string
	Slug      string
	Kind      string
	SourceURL *string
	Settings  map[string]any
}

var collectionKinds = []string{"records", "books", "research", "web", "mixed"}

// getCollection is repo.get_collection: by id, slug or name (case-insensitive); nil when there is none.
func (e *Env) getCollection(ctx context.Context, key string) (*collection, error) {
	var row pgx.Row
	const cols = "SELECT id, name, slug, kind, source_url, settings::text FROM collections "
	if isDigits(key) {
		n, _ := pyInt(key)
		row = e.Pool.QueryRow(ctx, cols+"WHERE id=$1", n)
	} else {
		row = e.Pool.QueryRow(ctx, cols+"WHERE slug=$1 OR lower(name)=lower($2)", slugify(key, 60), key)
	}
	var c collection
	var settings string
	if err := row.Scan(&c.ID, &c.Name, &c.Slug, &c.Kind, &c.SourceURL, &settings); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	c.Settings = map[string]any{}
	if v, ok := jsonDecodePy(settings).(map[string]any); ok {
		c.Settings = v
	}
	return &c, nil
}

// ensureCollection is repo.ensure_collection(name, kind, source_url=...): the collection, created if new
// (kind records unless a known kind is given); a missing source URL is filled in.
func (e *Env) ensureCollection(ctx context.Context, name, kind, sourceURL string) (*collection, error) {
	return e.ensureCollectionDesc(ctx, name, kind, "", sourceURL)
}

// ensureCollectionDesc is ensure_collection with a description (for a new collection).
func (e *Env) ensureCollectionDesc(ctx context.Context, name, kind, description, sourceURL string) (*collection, error) {
	c, err := e.getCollection(ctx, name)
	if err != nil {
		return nil, err
	}
	if c != nil {
		if sourceURL != "" && (c.SourceURL == nil || *c.SourceURL == "") {
			if _, err := e.Pool.Exec(ctx, "UPDATE collections SET source_url=$2, updated_at=now() WHERE id=$1", c.ID, sourceURL); err != nil {
				return nil, err
			}
			c.SourceURL = &sourceURL
		}
		return c, nil
	}
	if !contains(collectionKinds, kind) {
		kind = "records"
	}
	if _, err := e.Pool.Exec(ctx, "INSERT INTO collections(name, slug, kind, description, source_url, settings) "+
		"VALUES($1,$2,$3,$4,$5,$6::jsonb) ON CONFLICT (slug) DO NOTHING", PyStrip(name), slugify(name, 60), kind, description,
		nullStr(sourceURL), "{}"); err != nil {
		return nil, err
	}
	return e.getCollection(ctx, name)
}

// pyIsoNow is datetime.now().isoformat(timespec="seconds"): local time, no zone.
func pyIsoNow() string { return time.Now().Format("2006-01-02T15:04:05") }

// pyIsoUTCNow is datetime.now(timezone.utc).isoformat(timespec="seconds").
func pyIsoUTCNow() string { return time.Now().UTC().Format("2006-01-02T15:04:05") + "+00:00" }

// mergeMeta is repo.update_document_fields(id, meta_merge=...): meta || merge.
func (e *Env) mergeMeta(ctx context.Context, docID int64, merge any) error {
	b, err := json.Marshal(merge)
	if err != nil {
		return err
	}
	_, err = e.Pool.Exec(ctx, "UPDATE documents SET meta = meta || $2::jsonb, updated_at=now() WHERE id=$1", docID, string(b))
	return err
}

var longHTTP = &http.Client{Timeout: 10 * time.Minute}

func newJSONRequest(ctx context.Context, url string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

func readAllLimit(r io.Reader, n int64) ([]byte, error) { return io.ReadAll(io.LimitReader(r, n)) }
