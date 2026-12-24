package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	_ "modernc.org/sqlite" // registers the pure Go "sqlite" driver
)

// MetaFileName is the metadata database inside a workspace store directory
// (docs/02-architecture.md section 4).
const MetaFileName = "meta.sqlite3"

// migrations holds the forward-only schema migrations. migrations[i] moves
// the schema from version i to version i+1, so the index is the version and
// the list cannot be out of order.
var migrations = [...]string{
	schemaV1,
}

// SchemaVersion is the newest metadata schema version this binary knows.
const SchemaVersion = len(migrations)

// schemaV1 is the schema of record, docs/02-architecture.md section 4.2.
const schemaV1 = ``

// busyTimeoutMS is how long a connection waits for a lock before SQLITE_BUSY.
const busyTimeoutMS = 5000

// SchemaTooNewError reports a metadata database written by a newer binary.
type SchemaTooNewError struct {
	Path    string
	Version int // schema version found in the database
	Known   int // newest version this binary knows
}

func (e *SchemaTooNewError) Error() string {
	return fmt.Sprintf("%s has schema version %d, newer than version %d that this binary knows", e.Path, e.Version, e.Known)
}

// Meta is an open workspace metadata database.
type Meta struct {
	db *sql.DB
}

// OpenMeta opens or creates dir/meta.sqlite3 and migrates it to
// SchemaVersion.
func OpenMeta(ctx context.Context, dir string) (*Meta, error) {
	return openMeta(ctx, dir, migrations[:])
}

func openMeta(ctx context.Context, dir string, migs []string) (*Meta, error) {
	return nil, errors.New("not implemented")
}

// Close closes the database.
func (m *Meta) Close() error {
	return errors.New("not implemented")
}
