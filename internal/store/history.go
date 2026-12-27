package store

// Read queries of the restore planner (T1.4.1).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"
)

// HistoryRow is one versions row of a path.
type HistoryRow struct {
	ID, Seq, Kind int64
	Object        [32]byte // zero for a tombstone or a missed marker
	// Readable says that the object of a content or symlink version is in
	// the index and not marked corrupt.
	Readable            bool
	Size, Mode, MtimeNS int64
	CapturedAtMS        int64
}

// PathHistory is the versions of one path, by seq.
type PathHistory struct {
	Path         string
	FirstSeenSeq int64
	Rows         []HistoryRow
}

// CheckpointRow is a checkpoints row.
type CheckpointRow struct {
	Seq, AtMS int64
	BarrierOK bool
}

const historyQuery = `SELECT p.rel_path, p.first_seen_seq, v.id, v.seq, v.kind, v.object_id,
	coalesce(o.corrupt = 0, 0), coalesce(v.size, 0), coalesce(v.mode, 0), coalesce(v.mtime_ns, 0), v.captured_at_ms
	FROM paths p JOIN versions v ON v.path_id = p.id LEFT JOIN objects o ON o.id = v.object_id`

// History returns the versions of rel. ok is false when rel has none.
func (m *Meta) History(ctx context.Context, rel string) (h PathHistory, ok bool, err error) {
	err = m.histories(ctx, func(got PathHistory) error {
		h, ok = got, true
		return nil
	}, historyQuery+` WHERE p.rel_path = ? ORDER BY v.seq`, rel)
	if err != nil {
		return PathHistory{}, false, err
	}
	return h, ok, nil
}

// Histories calls f with the versions of every path in the folder or file dir,
// "" or "." for all, one path at a time and by path.
func (m *Meta) Histories(ctx context.Context, dir string, f func(PathHistory) error) error {
	if dir == "" || dir == "." {
		return m.histories(ctx, f, historyQuery+` ORDER BY p.rel_path, v.seq`)
	}
	// '0' follows '/': the range is the paths below dir.
	return m.histories(ctx, f, historyQuery+` WHERE p.rel_path = ? OR p.rel_path >= ? AND p.rel_path < ?
		ORDER BY p.rel_path, v.seq`, dir, dir+"/", dir+"0")
}

func (m *Meta) histories(ctx context.Context, f func(PathHistory) error, query string, args ...any) error {
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read history: %w", err)
	}
	defer rows.Close()
	var h PathHistory
	for rows.Next() {
		var rel string
		var first int64
		var r HistoryRow
		var obj []byte
		if err := rows.Scan(&rel, &first, &r.ID, &r.Seq, &r.Kind, &obj, &r.Readable,
			&r.Size, &r.Mode, &r.MtimeNS, &r.CapturedAtMS); err != nil {
			return fmt.Errorf("read history: %w", err)
		}
		if obj != nil && len(obj) != len(r.Object) {
			return fmt.Errorf("read versions row %d: object id of %d bytes", r.ID, len(obj))
		}
		copy(r.Object[:], obj)
		if h.Path != rel {
			if h.Path != "" {
				if err := f(h); err != nil {
					return err
				}
			}
			h = PathHistory{Path: rel, FirstSeenSeq: first}
		}
		h.Rows = append(h.Rows, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read history: %w", err)
	}
	if h.Path == "" {
		return nil
	}
	return f(h)
}

// VersionHistories returns the history of every path that holds one of
// the versions rows ids, in one query (by path id, not by path), from the
// rows that the undo rule reads (restore.Planner.RestorableMany, section
// 5.7.2) on: for each path, from its newest row before the first of ids
// by seq, or from its first row when it has none before. The older rows
// are left out, so the read does not grow with the depth of the history
// (T1.3.9 review). Rows[0] is then the path's first row only when it is
// the first of ids or comes after it.
func (m *Meta) VersionHistories(ctx context.Context, ids []int64) ([]PathHistory, error) {
	var out []PathHistory
	if len(ids) == 0 {
		return out, nil
	}
	err := m.histories(ctx, func(h PathHistory) error {
		out = append(out, h)
		return nil
	}, `WITH given AS MATERIALIZED (SELECT path_id, seq FROM versions WHERE id IN (SELECT value FROM json_each(?))),
		start AS MATERIALIZED (SELECT min(seq) AS seq FROM given)
		`+historyQuery+` WHERE p.id IN (SELECT path_id FROM given)
		AND v.seq >= coalesce((SELECT max(b.seq) FROM versions b WHERE b.path_id = p.id AND b.seq < (SELECT seq FROM start)),
			-9223372036854775808)
		ORDER BY v.path_id, v.seq`, jsonIDs(ids))
	return out, err
}

// PathHistories returns the history of each path of rels that has
// versions, by path, in one query, from its newest version with a seq up to
// seq on (all its rows when it has none): what the undo of an action taken
// while paused reads (restore.Planner.PausedRestorable), bounded as
// VersionHistories so it does not grow with the depth of the history.
func (m *Meta) PathHistories(ctx context.Context, rels []string, seq int64) ([]PathHistory, error) {
	var out []PathHistory
	if len(rels) == 0 {
		return out, nil
	}
	list, err := json.Marshal(rels)
	if err != nil {
		return nil, fmt.Errorf("read history: %w", err)
	}
	err = m.histories(ctx, func(h PathHistory) error {
		out = append(out, h)
		return nil
	}, historyQuery+` WHERE p.rel_path IN (SELECT value FROM json_each(?1))
		AND v.seq >= coalesce((SELECT max(b.seq) FROM versions b WHERE b.path_id = p.id AND b.seq <= ?2),
			-9223372036854775808)
		ORDER BY p.rel_path, v.seq`, string(list), seq)
	return out, err
}

// jsonIDs is ids as a JSON array, for json_each: one parameter, however
// many ids.
func jsonIDs(ids []int64) string {
	b := make([]byte, 0, 8*len(ids)+2)
	b = append(b, '[')
	for i, id := range ids {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, id, 10)
	}
	return string(append(b, ']'))
}

// VersionPath returns the path of the versions row id. ok is false when there
// is none.
func (m *Meta) VersionPath(ctx context.Context, id int64) (string, bool, error) {
	var rel string
	err := m.db.QueryRowContext(ctx, `SELECT p.rel_path FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE v.id = ?`, id).Scan(&rel)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read the path of version %d: %w", id, err)
	}
	return rel, true, nil
}

// Checkpoint returns the checkpoints row id. ok is false when there is none.
func (m *Meta) Checkpoint(ctx context.Context, id int64) (CheckpointRow, bool, error) {
	var c CheckpointRow
	err := m.db.QueryRowContext(ctx, `SELECT seq, at_ms, barrier_ok FROM checkpoints WHERE id = ?`, id).
		Scan(&c.Seq, &c.AtMS, &c.BarrierOK)
	if errors.Is(err, sql.ErrNoRows) {
		return CheckpointRow{}, false, nil
	}
	if err != nil {
		return CheckpointRow{}, false, fmt.Errorf("read checkpoint %d: %w", id, err)
	}
	return c, true, nil
}

// CheckpointKept reports whether GC still keeps the state of every path at a
// checkpoint taken at atMS.
func CheckpointKept(atMS int64, now time.Time) bool {
	return atMS >= now.Add(-checkpointRetention).UnixMilli()
}

// ObjectID is the id that r's content would be stored under. Nothing is stored.
func (s *ObjectStore) ObjectID(r io.Reader) ([32]byte, error) {
	h := s.idHash.Clone()
	if _, err := io.Copy(h, r); err != nil {
		return [32]byte{}, fmt.Errorf("object store: read content: %w", err)
	}
	return sumID(h), nil
}
