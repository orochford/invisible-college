package starter

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/db"
	"dixie/internal/rag"
	"dixie/migrations"
)

// PackEmbeddingModel is the embedding model of packs whose manifest does not name one.
const PackEmbeddingModel = "fastembed/BAAI/bge-m3"

// ReadManifest opens a pack and returns its manifest.
func ReadManifest(path string) (*Manifest, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return manifestOf(&zr.Reader)
}

func manifestOf(zr *zip.Reader) (*Manifest, error) {
	for _, f := range zr.File {
		if f.Name == "manifest.json" {
			r, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer r.Close()
			var m Manifest
			if err := json.NewDecoder(r).Decode(&m); err != nil {
				return nil, fmt.Errorf("manifest.json: %w", err)
			}
			return &m, nil
		}
	}
	return nil, fmt.Errorf("%s", "not a starter pack (no manifest.json)")
}

// InstallResult says what Install loaded.
type InstallResult struct {
	Tables map[string]int64
	Files  []string
}

// Install loads a pack into the database at dsn (a migrated research area with no documents and no
// collections of the pack's slugs) in one transaction, then sets the sequences; the families model files go
// into workspace/models under the database's name.
func Install(ctx context.Context, path, dsn, dbName, workspace string, say func(string)) (*InstallResult, error) {
	if say == nil {
		say = func(string) {}
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	m, err := manifestOf(&zr.Reader)
	if err != nil {
		return nil, err
	}
	if m.Format > FormatVersion {
		return nil, fmt.Errorf("this starter pack is format %d; this version of the app reads up to %d: update the app", m.Format, FormatVersion)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.Background())
	latest, applied, _, err := db.Status(ctx, conn, migrations.FS)
	if err != nil {
		return nil, err
	}
	have := 0
	for _, v := range applied {
		have = max(have, v)
	}
	if have < m.Schema || latest < m.Schema {
		return nil, fmt.Errorf("the pack needs database schema %04d; this database is at %04d", m.Schema, have)
	}
	var docs int64
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM documents").Scan(&docs); err != nil {
		return nil, err
	}
	if docs > 0 {
		return nil, fmt.Errorf("this research area already has %d document(s): the starter pack goes into a new, empty one", docs)
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background())
	// rows the seeding put in the pack's tables (none today) would collide: the pack replaces them
	res := &InstallResult{Tables: map[string]int64{}}
	for _, t := range m.Tables {
		f := files["data/"+t.Name+".copy"]
		if f == nil {
			return nil, fmt.Errorf("the pack has no data for %s", t.Name)
		}
		cols, err := columns(ctx, conn, t.Name)
		if err != nil {
			return nil, err
		}
		ok := map[string]bool{}
		for _, c := range cols {
			ok[c] = true
		}
		var qc []string
		for _, c := range t.Columns {
			if !ok[c] {
				return nil, fmt.Errorf("%s.%s is not in this database's schema", t.Name, c)
			}
			qc = append(qc, pgx.Identifier{c}.Sanitize())
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		tag, err := tx.Conn().PgConn().CopyFrom(ctx, r, "COPY "+pgx.Identifier{t.Name}.Sanitize()+" ("+strings.Join(qc, ", ")+") FROM STDIN")
		r.Close()
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", t.Name, err)
		}
		res.Tables[t.Name] = tag.RowsAffected()
		say(fmt.Sprintf("%s: %d row(s)", t.Name, tag.RowsAffected()))
	}
	// the model the pack's vectors were made with (packs before the manifest said so: bge-m3 run locally,
	// which gives the same vectors as the hosted API)
	model, _ := m.Embedding["model"].(string)
	if model == "" {
		model = PackEmbeddingModel
	}
	if err := rag.TagEmbeddingModel(ctx, tx, model); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if err := fixSequences(ctx, conn); err != nil {
		return nil, err
	}
	for _, name := range m.Files {
		f := files[name]
		if f == nil || !strings.HasPrefix(name, "files/models/families-run") {
			continue
		}
		dst := filepath.Join(workspace, "models", "families-"+dbName+strings.TrimPrefix(filepath.Base(name), "families"))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		out, err := os.Create(dst)
		if err == nil {
			_, err = io.Copy(out, r)
			out.Close()
		}
		r.Close()
		if err != nil {
			return nil, err
		}
		res.Files = append(res.Files, dst)
	}
	return res, nil
}
