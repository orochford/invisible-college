package rag

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The repo's chunk queries (repo.CHUNK_COLS / CHUNK_FROM), verbatim apart from the vector parameter, which is
// sent as text and cast ($1::text::vector) so no pgvector codec is needed. $D is the documents filter.
const (
	chunkCols = "ch.id, ch.document_id, d.title AS document_title, d.tags, ch.idx, ch.content, " +
		"pg.label AS page_label, ch.embedding <=> $1::text::vector AS distance"
	chunkFrom = "FROM chunks ch JOIN documents d ON d.id=ch.document_id " +
		"LEFT JOIN doc_pages pg ON pg.document_id=ch.document_id AND pg.idx=ch.page_idx " +
		"WHERE ($3::text[] IS NULL OR d.tags && $3::text[]) " +
		"AND ($4::int[] IS NULL OR d.collection_id = ANY($4::int[])) " +
		"AND ($D::int[] IS NULL OR ch.document_id = ANY($D::int[]))"
)

// Filters narrow the chunk queries; empty means no filter. Tags must be normalised (NormalizeTags).
// planEachTime runs a query as an unnamed statement, planned with its parameter values every time. A cached
// prepared statement switches to Postgres' generic plan after five runs, and for the vector search that plan is
// an exact sequential scan instead of the HNSW index: ~10x slower, and different (exact) neighbours from the ones
// the index returns, so results would drift from Python's (asyncpg keeps getting custom plans here).
const planEachTime = pgx.QueryExecModeExec

type Filters struct {
	Tags        []string
	Collections []int64
	Documents   []int64
}

func (f Filters) any() bool { return len(f.Tags) > 0 || len(f.Collections) > 0 || len(f.Documents) > 0 }

func (f Filters) args() (tags, colls, docs any) {
	if len(f.Tags) > 0 {
		tags = f.Tags
	}
	if len(f.Collections) > 0 {
		colls = f.Collections
	}
	if len(f.Documents) > 0 {
		docs = f.Documents
	}
	return
}

// VectorLiteral is pgvector's text form of a vector: "[0.1,-0.2,...]". Each value is printed as the shortest
// decimal that reads back as the same float32, so the database sees exactly the vector it was given.
func VectorLiteral(v []float32) string {
	var b strings.Builder
	b.Grow(len(v) * 11)
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(x), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

func scanChunks(rows pgx.Rows, extra int) ([]Chunk, error) {
	defer rows.Close()
	var out []Chunk
	for rows.Next() {
		var c Chunk
		var tags []string
		var dist *float64
		dest := []any{&c.ID, &c.DocumentID, &c.DocumentTitle, &tags, &c.Idx, &c.Content, &c.PageLabel, &dist}
		for range extra {
			var skip any
			dest = append(dest, &skip)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		c.Tags = tags
		if c.Tags == nil {
			c.Tags = []string{}
		}
		if dist != nil {
			c.Score = 1 - *dist
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SearchChunks is repo.search_chunks: the topK nearest chunks by cosine distance, nearest first. With a filter,
// the HNSW index is scanned iteratively (relaxed order, ef_search 200) so filtered searches still fill topK.
func SearchChunks(ctx context.Context, pool *pgxpool.Pool, vec []float32, topK int, f Filters) ([]Chunk, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if f.any() {
		if _, err := tx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = relaxed_order"); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, "SET LOCAL hnsw.ef_search = 200"); err != nil {
			return nil, err
		}
	}
	tags, colls, docs := f.args()
	rows, err := tx.Query(ctx, "SELECT * FROM (SELECT "+chunkCols+" "+strings.ReplaceAll(chunkFrom, "$D", "$5")+
		" ORDER BY ch.embedding <=> $1::text::vector LIMIT $2) s ORDER BY distance",
		planEachTime, VectorLiteral(vec), topK, tags, colls, docs)
	if err != nil {
		return nil, err
	}
	out, err := scanChunks(rows, 0)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// Keyword search limits (keyword_chunks defaults): terms in more than MaxShare of all chunks are left to the
// embedding search, and at most MaxTerms of the rarest query terms count.
const (
	MaxShare = 0.05
	MaxTerms = 8
)

const keywordSQL = "WITH q AS (SELECT DISTINCT lx AS word, coalesce(cl.ndoc, 0) AS ndoc " +
	"  FROM unnest(tsvector_to_array(to_tsvector('english', $5))) lx " +
	"  LEFT JOIN chunk_lexemes cl ON cl.word = lx), " +
	"k AS (SELECT word, ln(1 + ($6::float8 + 1) / (ndoc + 1)) AS idf FROM q " +
	"  WHERE ndoc <= greatest($6::float8 * $7, 1) ORDER BY ndoc LIMIT $8), " +
	"hit AS (SELECT ch.id, sum(k.idf) AS kw FROM k JOIN chunks ch ON ch.tsv @@ quote_literal(k.word)::tsquery " +
	"  GROUP BY ch.id ORDER BY kw DESC LIMIT 2000) "

// KeywordChunks is repo.keyword_chunks: chunks containing the query's rare stemmed terms, ranked by summed idf,
// then by cosine distance. Score is the cosine similarity to vec; with vec nil (the query could not be
// embedded) Score is 0 and ties fall back to chunk id.
func KeywordChunks(ctx context.Context, pool *pgxpool.Pool, query string, vec []float32, topK int, f Filters) ([]Chunk, error) {
	var n int64
	var built *int64
	err := pool.QueryRow(ctx, "SELECT chunks FROM chunk_lexeme_meta WHERE id=1").Scan(&built)
	if err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	if built != nil && *built != 0 {
		n = *built
	} else if err := pool.QueryRow(ctx, "SELECT count(*) FROM chunks").Scan(&n); err != nil {
		return nil, err
	}
	from := strings.ReplaceAll(strings.Replace(chunkFrom, "FROM chunks ch", "FROM hit JOIN chunks ch ON ch.id=hit.id", 1), "$D", "$9")
	cols, order := chunkCols, "ORDER BY hit.kw DESC, distance LIMIT $2"
	var v any
	if vec != nil {
		v = VectorLiteral(vec)
	} else {
		cols = strings.Replace(cols, "ch.embedding <=> $1::text::vector AS distance", "NULL::float8 AS distance", 1)
		order = "AND $1::text IS NULL ORDER BY hit.kw DESC, ch.id LIMIT $2"
	}
	tags, colls, docs := f.args()
	rows, err := pool.Query(ctx, keywordSQL+"SELECT "+cols+", hit.kw "+from+" "+order,
		planEachTime, v, topK, tags, colls, query, float64(n), MaxShare, MaxTerms, docs)
	if err != nil {
		return nil, err
	}
	return scanChunks(rows, 1)
}

// LexemesStale is repo.lexemes_stale: no weights yet, or the chunk count has drifted by more than
// max(50, 10%) since they were built.
func LexemesStale(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var built *int64
	err := pool.QueryRow(ctx, "SELECT chunks FROM chunk_lexeme_meta WHERE id=1").Scan(&built)
	if err == pgx.ErrNoRows || (err == nil && built == nil) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var now int64
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM chunks").Scan(&now); err != nil {
		return false, err
	}
	d := now - *built
	if d < 0 {
		d = -d
	}
	return float64(d) > max(50, 0.1*float64(*built)), nil
}

// RebuildLexemes is repo.rebuild_lexemes: the document frequency of every stemmed term across all chunks.
// Returns the number of terms.
func RebuildLexemes(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	for _, q := range []string{"LOCK TABLE chunk_lexemes IN EXCLUSIVE MODE", "TRUNCATE chunk_lexemes",
		"INSERT INTO chunk_lexemes(word, ndoc) SELECT word, ndoc FROM ts_stat('SELECT tsv FROM chunks')"} {
		if _, err := tx.Exec(ctx, q); err != nil {
			return 0, err
		}
	}
	var n, terms int64
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM chunks").Scan(&n); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO chunk_lexeme_meta(id, chunks, built_at) VALUES (1, $1, now()) "+
		"ON CONFLICT (id) DO UPDATE SET chunks=$1, built_at=now()", n); err != nil {
		return 0, err
	}
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM chunk_lexemes").Scan(&terms); err != nil {
		return 0, err
	}
	return terms, tx.Commit(ctx)
}

// LexemeCheckEvery is how often EnsureLexemes looks at the weights again (Python: 10 min).
const LexemeCheckEvery = 10 * time.Minute

var (
	lexMu      sync.Mutex
	lexChecked = map[*pgxpool.Pool]time.Time{}
	lexRefresh = map[*pgxpool.Pool]bool{} // a background rebuild is running
)

// EnsureLexemes is RAG.ensure_lexemes: the keyword weights must exist before the first keyword search (built
// inline); after that they are rebuilt in the background when the chunk count has drifted, checked at most
// every LexemeCheckEvery per pool.
func EnsureLexemes(ctx context.Context, pool *pgxpool.Pool) error {
	lexMu.Lock()
	if last, ok := lexChecked[pool]; ok && time.Since(last) < LexemeCheckEvery {
		lexMu.Unlock()
		return nil
	}
	lexChecked[pool] = time.Now()
	lexMu.Unlock()
	var one int
	err := pool.QueryRow(ctx, "SELECT 1 FROM chunk_lexeme_meta WHERE id=1").Scan(&one)
	if err == pgx.ErrNoRows {
		_, err = RebuildLexemes(ctx, pool)
		return err
	}
	if err != nil {
		return err
	}
	stale, err := LexemesStale(ctx, pool)
	if err != nil || !stale {
		return err
	}
	lexMu.Lock()
	if lexRefresh[pool] {
		lexMu.Unlock()
		return nil
	}
	lexRefresh[pool] = true
	lexMu.Unlock()
	go func() {
		defer func() { lexMu.Lock(); delete(lexRefresh, pool); lexMu.Unlock() }()
		bctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if _, err := RebuildLexemes(bctx, pool); err != nil {
			log.Printf("rag: rebuilding keyword weights failed: %v", err)
		}
	}()
	return nil
}

// ForgetLexemeChecks makes the next EnsureLexemes look again (tests).
func ForgetLexemeChecks() {
	lexMu.Lock()
	lexChecked = map[*pgxpool.Pool]time.Time{}
	lexMu.Unlock()
}
