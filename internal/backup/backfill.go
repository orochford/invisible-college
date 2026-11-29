package backup

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"

	"dixie/internal/paths"
)

// BackfillResult is what BackfillLibraryPaths found.
type BackfillResult struct {
	WithPath int `json:"with_path"`
	Already  int `json:"already"`
	Updated  int `json:"updated"` // updated, or (dry) would update
	Outside  int `json:"outside"`
}

// BackfillLibraryPaths is `dixie paths backfill`: it adds meta.library_path / meta.library_frames to documents
// whose original_path (frames) lie under root, the library root they were imported under. It only adds JSON keys
// (original_path is kept), is idempotent, runs in one transaction, and with dry counts in a read-only one.
func BackfillLibraryPaths(ctx context.Context, dsn, root string, dry bool) (BackfillResult, error) {
	var r BackfillResult
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return r, err
	}
	defer conn.Close(ctx)
	mode := pgx.ReadWrite
	if dry {
		mode = pgx.ReadOnly
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: mode})
	if err != nil {
		return r, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT id, meta->>'original_path', meta->'frames', meta ? 'library_path'
		FROM documents WHERE meta ? 'original_path' OR jsonb_typeof(meta->'frames') = 'array' ORDER BY id`)
	if err != nil {
		return r, err
	}
	type upd struct {
		id    int64
		patch map[string]any
	}
	var todo []upd
	for rows.Next() {
		var id int64
		var orig *string
		var framesRaw []byte
		var has bool
		if err := rows.Scan(&id, &orig, &framesRaw, &has); err != nil {
			rows.Close()
			return r, err
		}
		r.WithPath++
		if has {
			r.Already++
			continue
		}
		patch := map[string]any{}
		if orig != nil {
			if rel := paths.LibraryRelFrom(root, *orig); rel != "" {
				patch["library_path"] = rel
			}
		}
		var frames []string
		if json.Unmarshal(framesRaw, &frames) == nil && len(frames) > 0 {
			rel := make([]string, len(frames))
			ok := false
			for i, f := range frames {
				rel[i] = paths.LibraryRelFrom(root, f)
				ok = ok || rel[i] != ""
			}
			if ok {
				patch["library_frames"] = rel
			}
		}
		if len(patch) == 0 {
			r.Outside++
			continue
		}
		todo = append(todo, upd{id, patch})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}
	r.Updated = len(todo)
	if dry {
		return r, nil
	}
	for _, u := range todo {
		js, _ := json.Marshal(u.patch)
		if _, err := tx.Exec(ctx, `UPDATE documents SET meta = meta || $2::jsonb WHERE id=$1 AND NOT meta ? 'library_path'`, u.id, js); err != nil {
			return r, err
		}
	}
	return r, tx.Commit(ctx)
}
