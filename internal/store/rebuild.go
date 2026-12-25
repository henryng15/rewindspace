package store

// This file reads what the start of a capture rebuilds its Path State
// Table from (T1.2.8).

import (
	"context"
	"database/sql"
)

// LatestVersion is the versions row with the highest seq of one path.
type LatestVersion struct {
	Path     string
	ID, Kind int64
	// HasObject says the row names an object.
	HasObject bool
	// Young marks a version whose read was young and that no later read
	// confirmed (Version.Young).
	Young                               bool
	Size, Mode, MtimeNS, CtimeNS, Inode sql.NullInt64
	// LastObject, for a missed marker, is the id of the last version of
	// the path that has an object, 0 when there is none.
	LastObject int64
	// Damaged says the row cannot be used: a column does not read as its
	// type, the kind is unknown, a content or symlink version has no
	// object id, or its object is missing or marked corrupt. Only Path
	// and ID are then set.
	Damaged bool
}

// LatestVersions calls fn with the latest version of every path that has
// one.
func (m *Meta) LatestVersions(ctx context.Context, fn func(LatestVersion)) error {
	panic("not implemented")
}
