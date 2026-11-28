// Package migrations embeds the numbered schema migrations (NNNN_slug.sql) shared by the Go server and the
// Python code (dixie/migrate.py). Both apply them under the same advisory lock and record them in
// schema_migrations, so either side can bring a database up to date.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
