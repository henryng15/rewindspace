package store

// The read queries of file.history and object.read (T1.4.7, docs/phases/
// phase-1-workspace-protection.md section 6).

import (
	"context"
	"fmt"
)

// FileVersion is one versions row of a path for file.history and
// object.read: the row as the planner reads it, the action it is in (0
// for none) and the length of its stored content (0 when it has none).
type FileVersion struct {
	HistoryRow
	ActionID int64
	PlainLen int64
}

const fileVersionQuery = `SELECT v.id, v.seq, v.kind, v.object_id, coalesce(o.corrupt = 0, 0), coalesce(v.size, 0),
	coalesce(v.mode, 0), coalesce(v.mtime_ns, 0), v.captured_at_ms, coalesce(v.action_id, 0), coalesce(o.plain_len, 0)
	FROM versions v LEFT JOIN objects o ON o.id = v.object_id`

// FileHistory returns at most limit versions of rel with a seq below
// before, newest first; more says older ones follow. next is the version
// of rel right after the newest of the page, nil when there is none: the
// retention rule of a version reads the one after it (section 5.8). A
// path with no version gives an empty page.
func (m *Meta) FileHistory(ctx context.Context, rel string, before int64, limit int) (page []FileVersion, next *FileVersion, more bool, err error) {
	const path = `v.path_id = (SELECT id FROM paths WHERE rel_path = ?)`
	page, err = m.fileVersions(ctx, fileVersionQuery+` WHERE `+path+` AND v.seq < ? ORDER BY v.seq DESC LIMIT ?`, rel, before, limit+1)
	if err != nil {
		return nil, nil, false, err
	}
	if len(page) > limit {
		page, more = page[:limit], true
	}
	after, err := m.fileVersions(ctx, fileVersionQuery+` WHERE `+path+` AND v.seq >= ? ORDER BY v.seq LIMIT 1`, rel, before)
	if err != nil {
		return nil, nil, false, err
	}
	if len(after) > 0 {
		next = &after[0]
	}
	return page, next, more, nil
}

// FileVersionByID returns the versions row id and the next version of its
// path, nil when it is the newest; ok is false when there is no such row.
func (m *Meta) FileVersionByID(ctx context.Context, id int64) (v FileVersion, next *FileVersion, ok bool, err error) {
	got, err := m.fileVersions(ctx, fileVersionQuery+` WHERE v.id = ?`, id)
	if err != nil || len(got) == 0 {
		return FileVersion{}, nil, false, err
	}
	after, err := m.fileVersions(ctx, fileVersionQuery+` WHERE v.path_id = (SELECT path_id FROM versions WHERE id = ?)
		AND v.seq > ? ORDER BY v.seq LIMIT 1`, id, got[0].Seq)
	if err != nil {
		return FileVersion{}, nil, false, err
	}
	if len(after) > 0 {
		next = &after[0]
	}
	return got[0], next, true, nil
}

func (m *Meta) fileVersions(ctx context.Context, query string, args ...any) ([]FileVersion, error) {
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read file history: %w", err)
	}
	defer rows.Close()
	var out []FileVersion
	for rows.Next() {
		var v FileVersion
		var obj []byte
		if err := rows.Scan(&v.ID, &v.Seq, &v.Kind, &obj, &v.Readable, &v.Size, &v.Mode, &v.MtimeNS, &v.CapturedAtMS,
			&v.ActionID, &v.PlainLen); err != nil {
			return nil, fmt.Errorf("read file history: %w", err)
		}
		if obj != nil && len(obj) != len(v.Object) {
			return nil, fmt.Errorf("read versions row %d: object id of %d bytes", v.ID, len(obj))
		}
		copy(v.Object[:], obj)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read file history: %w", err)
	}
	return out, nil
}

// OpenReadObjectStore is an object store over meta and the packs in dir
// that only reads (readStore): it opens no pack for appends and runs no
// recovery, so it changes no pack. object.read uses it on a workspace no
// capture runs for (T1.4.7), such as one unregistered with its history
// kept; Get and GetWriter work, Put does not.
func OpenReadObjectStore(meta *Meta, dir string, storeID [16]byte, keys DerivedKeys) (*ObjectStore, error) {
	return readStore(meta, dir, storeID, keys)
}
