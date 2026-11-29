// Package starter builds and installs the starter pack: the disclosure records Invisible College may ship
// (US government works and other collections whose licence clearly allows redistribution), as a zip of
// table data plus a manifest of licences and attribution.
//
// Rule (Oliver): "we can ship the disclosure data, but not the books", and only what we feel safe about. A
// collection is shippable only when its licence flag says so (collections.settings.licence.shippable, or the
// licence file passed to the export, which wins); the default is not shippable.
//
// Export (Export): a fresh database is created and migrated; the flagged collections' documents, pages, chunks
// and embeddings are copied from the source in one read-only snapshot, with the derived rows (sightings, sky
// checks, graph entities, relations and evidence) only where their source document is flagged; host paths are
// dropped from the documents' meta (library_path is kept). The checks then prove no row points at an unflagged
// document and no quote in a derived row comes from one; the models (events, families, resemblance, flaps,
// graph communities, keyword statistics) are recomputed on the subset; and the result is written as a zip.
// The source is never written to: its session is read-only (default_transaction_read_only), so Postgres
// refuses any write.
//
// Install (Install): into a research area's database that has no documents yet (the setup wizard, or
// `dixie starter install FILE`), table by table in one transaction, then the sequences.
package starter

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
	"github.com/jackc/pgx/v5"
)

// Licence is one collection's licence flag (collections.settings.licence).
type Licence struct {
	Shippable   bool   `toml:"shippable" json:"shippable"`
	Licence     string `toml:"licence" json:"licence"`
	Attribution string `toml:"attribution" json:"attribution"`
	Source      string `toml:"source" json:"source,omitempty"`
	Checked     string `toml:"checked" json:"checked,omitempty"` // when and by whom the licence was checked
	Note        string `toml:"note" json:"note,omitempty"`
}

// LicenceFile is packaging/starter-licences.toml: [collections.<slug>] tables.
type LicenceFile struct {
	Collections map[string]Licence `toml:"collections"`
}

// LoadLicences reads a licence file ("" = none).
func LoadLicences(path string) (LicenceFile, error) {
	var f LicenceFile
	if path == "" {
		return f, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	if _, err := toml.Decode(string(b), &f); err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// Collection is a source collection with its effective licence flag.
type Collection struct {
	ID        int64   `json:"-"`
	Slug      string  `json:"slug"`
	Name      string  `json:"name"`
	SourceURL string  `json:"source_url,omitempty"`
	Licence   Licence `json:"licence"`
	Documents int64   `json:"documents"`
	FlagFrom  string  `json:"flag_from"` // "database", "licence file" or "default"
}

// Flags reads every collection of the source and its licence: the licence file's entry when it has one, else
// collections.settings.licence, else not shippable.
func Flags(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, lf LicenceFile) ([]Collection, error) {
	rows, err := q.Query(ctx, `SELECT c.id, c.slug, c.name, coalesce(c.source_url,''), c.settings->'licence',
		(SELECT count(*) FROM documents d WHERE d.collection_id = c.id) FROM collections c ORDER BY c.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Collection
	for rows.Next() {
		var c Collection
		var raw []byte
		if err := rows.Scan(&c.ID, &c.Slug, &c.Name, &c.SourceURL, &raw, &c.Documents); err != nil {
			return nil, err
		}
		c.FlagFrom = "default"
		if len(raw) > 0 && string(raw) != "null" {
			if json.Unmarshal(raw, &c.Licence) == nil {
				c.FlagFrom = "database"
			}
		}
		if l, ok := lf.Collections[c.Slug]; ok {
			c.Licence, c.FlagFrom = l, "licence file"
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetFlag writes a collection's licence flag into collections.settings.licence (the Collections page and
// `dixie starter flag`; never run by the export).
func SetFlag(ctx context.Context, conn *pgx.Conn, slug string, l Licence) error {
	js, _ := json.Marshal(l)
	tag, err := conn.Exec(ctx, `UPDATE collections SET settings = jsonb_set(settings, '{licence}', $2::jsonb), updated_at = now()
		WHERE slug = $1`, slug, js)
	if err == nil && tag.RowsAffected() == 0 {
		err = fmt.Errorf("no collection %q", slug)
	}
	return err
}
