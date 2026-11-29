package clijobs

// Exported for the Go agent tools (internal/tools/library), which reuse the importer's storage code.

import (
	"context"
	"errors"
	"strings"

	"dixie/internal/extract"
)

// ChunkText is rag.chunk_text.
func ChunkText(text string) []string { return chunkText(text) }

// EmbeddingModel is settings.dixie_embedding_model.
func EmbeddingModel() string { return embeddingModel() }

// IngestText is RAG.ingest_text_id: one page of text stored under the source key (replacing an earlier document
// with that key, keeping its tags and collection). Returns (doc id, chunks); id 0 when the text is empty.
func IngestText(ctx context.Context, env *Env, title, key, text string, tags []string, createdBy, kind string) (int64, int, error) {
	src := &extract.Source{Title: title, Kind: kind, Pages: []extract.Page{{Label: "1", Text: strings.TrimSpace(text)}}}
	return env.ingestSource(ctx, src, key, tags, createdBy, nil)
}

// SkyCheck is skycheck.check for one sighting row: ok false when it has no full date or coordinates.
func SkyCheck(id int64, date, timeOfDay, geoPrecision *string, lat, lon *float32) (basis, summary string, data map[string]any, ok bool, err error) {
	res, err := skyCheck(skyRow{id: id, date: date, timeOfDay: timeOfDay, geoPrec: geoPrecision, lat: lat, lon: lon})
	if err != nil || res == nil {
		return "", "", nil, false, err
	}
	return res.basis, res.summary, res.data, true, nil
}

// DecodePyJSON is json.loads of an object, numbers as Python reads them (PyStr formats them).
func DecodePyJSON(b []byte) (map[string]any, error) { return decodePyJSON(b) }

// PyStr is str(v) / f"{v}" of a value decoded by DecodePyJSON or computed by SkyCheck.
func PyStr(v any) string { return pyStrVal(v) }

// AuditProblem and AuditFinding are graph_audit.audit's rows.
type AuditProblem = problem
type AuditFinding = auditFinding

// GraphAudit is graph_audit.audit(db, limit, [typ] or None).
func GraphAudit(ctx context.Context, env *Env, limit int, typ string) ([]AuditFinding, error) {
	return graphAudit(ctx, env, limit, typ)
}

// NewsFeedsText is rss.describe(rss.list_feeds(repo)); n is how many feeds there are.
func NewsFeedsText(ctx context.Context, env *Env) (text string, n int, err error) {
	feeds, err := listRSSFeeds(ctx, env)
	if err != nil {
		return "", 0, err
	}
	return describeRSS(feeds), len(feeds), nil
}

// FindNewsFeed is rss.find_feed: the feed's id, or ok false.
func FindNewsFeed(ctx context.Context, env *Env, key string) (id int64, ok bool, err error) {
	f, err := findRSSFeed(ctx, env, key)
	if err != nil || f == nil {
		return 0, false, err
	}
	return f.ID, true, nil
}

// AddWatch is news_intel.add_watch: the stored term and its linked entity (0 = none).
func AddWatch(ctx context.Context, env *Env, term string) (string, int64, error) {
	w, err := addWatch(ctx, env, term)
	if err != nil {
		return "", 0, err
	}
	return pyStr(w["term"]), int64(asInt(w["entity_id"])), nil
}

// GraphExtract is graph_tools.graph_extract for agent `agent` (the summary it returns, or the error).
func GraphExtract(ctx context.Context, env *Env, docID int64, scope string, start, count int, model, agent string) (string, error) {
	out, err := env.graphExtractTool(ctx, docID, scope, start, count, model, agent)
	var te *toolError
	if errors.As(err, &te) {
		return "", &ToolError{te.msg}
	}
	return out, err
}

// IngestTarget is RAG.ingest_target(target, tags, created_by, collection_id): (doc id, chunks, title).
func IngestTarget(ctx context.Context, env *Env, target string, tags []string, createdBy string, collID *int64) (int64, int, string, error) {
	return env.ingestTarget(ctx, target, tags, createdBy, collID)
}

// SaveNewsItem is rss.save_item: the library document the item's article was saved as.
func SaveNewsItem(ctx context.Context, env *Env, itemID int64, collection, createdBy string) (int64, error) {
	return env.saveItem(ctx, itemID, collection, createdBy)
}

// SetOpenLibraryBase points the Open Library lookups elsewhere (tests); it returns the restore function.
func SetOpenLibraryBase(u string) func() {
	old := openLibraryBase
	openLibraryBase = u
	return func() { openLibraryBase = old }
}
