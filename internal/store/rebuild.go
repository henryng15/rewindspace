package store

// This file reads what the start of a capture rebuilds its Path State
// Table from (T1.2.8).

import (
	"context"
	"database/sql"
	"fmt"
)

// LatestVersion is the versions row with the highest seq of one path.
type LatestVersion struct {
	Path     string
	ID, Kind int64
	// Object is the object id the row names, when HasObject.
	Object    [32]byte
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
// one, in no particular order. A row whose columns cannot be used is
// reported Damaged, not as an error; an error is one of the database.
func (m *Meta) LatestVersions(ctx context.Context, fn func(LatestVersion)) error {
	rows, err := m.db.QueryContext(ctx, `SELECT p.rel_path, v.id, v.kind, v.object_id, v.size, v.mode,
		v.mtime_ns, v.ctime_ns, v.inode, v.young, o.corrupt,
		CASE WHEN v.kind = 3 THEN (SELECT id FROM versions WHERE path_id = p.id AND object_id IS NOT NULL
			ORDER BY seq DESC LIMIT 1) END
		FROM paths p
		JOIN versions v ON v.id = (SELECT id FROM versions WHERE path_id = p.id ORDER BY seq DESC LIMIT 1)
		LEFT JOIN objects o ON o.id = v.object_id`)
	if err != nil {
		return fmt.Errorf("read the latest versions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v LatestVersion
		var rel, kind, object, size, mode, mtime, ctime, inode, young, corrupt, last any
		if err := rows.Scan(&rel, &v.ID, &kind, &object, &size, &mode, &mtime, &ctime, &inode, &young, &corrupt, &last); err != nil {
			return fmt.Errorf("read the latest versions: %w", err)
		}
		ok := true
		integer := func(x any) (n sql.NullInt64) {
			n.Int64, n.Valid = x.(int64)
			ok = ok && (n.Valid || x == nil)
			return n
		}
		// A path that is not text is not one capture wrote.
		v.Path, _ = rel.(string)
		k := integer(kind)
		v.Kind = k.Int64
		v.Size, v.Mode, v.MtimeNS = integer(size), integer(mode), integer(mtime)
		v.CtimeNS, v.Inode = integer(ctime), integer(inode)
		v.Young = integer(young).Int64 != 0
		v.LastObject = integer(last).Int64
		switch b, isBlob := object.([]byte); {
		case v.Kind == VersionContent || v.Kind == VersionSymlink:
			v.HasObject = isBlob && len(b) == 32
			// corrupt is NULL when the object has no row.
			ok = ok && v.HasObject && corrupt == int64(0)
			if v.HasObject {
				v.Object = [32]byte(b)
			}
		case v.Kind != VersionTombstone && v.Kind != VersionMissed:
			ok = false
		}
		if !ok || !k.Valid {
			v = LatestVersion{Path: v.Path, ID: v.ID, Damaged: true}
		}
		fn(v)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the latest versions: %w", err)
	}
	return nil
}
