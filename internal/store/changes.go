package store

// The state of each file of a group of versions before and after it, for
// the risky action detector (T1.3.4, docs/phases/
// phase-1-workspace-protection.md section 5.6, "Risky action").

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// FileChange is one path of a group of versions: whether the file existed
// before the group and after it, as the Timeline counts them (section 5.6,
// "Timeline queries"), and its sizes then.
type FileChange struct {
	Path          string
	Before, After bool
	// Copy says that the version before the group is content or a
	// symlink whose object is stored and not marked corrupt: the file
	// can be brought back as it was.
	Copy                  bool
	BeforeSize, AfterSize int64
	// Moved says that the file is gone after the group and its content
	// is the content of a path the group left in place: a rename (capture
	// records one as a tombstone of the old path and a version of the
	// new path with the same object), or a copy followed by a delete.
	// FileChanges sets it.
	Moved bool
}

// changesBatch is how many ids or paths one statement binds, below
// SQLite's limit of bound variables.
const changesBatch = 500

// beforeColumns are the columns of a path's newest version below a seq,
// in the order scanBefore reads them; b is that version, p its paths row,
// and the seq is bound in the join of b.
const beforeColumns = `b.id IS NOT NULL, coalesce(b.kind IN (0, 2, 3), 0),
	coalesce(b.kind IN (0, 2) AND o.corrupt = 0, 0), coalesce(b.size, 0), p.first_seen_seq, b.object_id`

const beforeJoin = `LEFT JOIN versions b ON b.id = (SELECT id FROM versions WHERE path_id = p.id AND seq < ?
		ORDER BY seq DESC LIMIT 1)
	LEFT JOIN objects o ON o.id = b.object_id`

// scanBefore fills the before state of f from the beforeColumns of a row
// below seq: a path with no version before seq existed when it was first
// seen before seq (GC removed its rows; it keeps the newest tombstone of a
// deleted path, T1.5.8), with no copy.
func scanBefore(f *FileChange, has, exists, copied bool, size, firstSeen, seq int64) {
	if has {
		f.Before, f.Copy, f.BeforeSize = exists, copied, size
	} else {
		f.Before = firstSeen < seq
	}
}

// FileChanges returns, by path, each path of versionIDs: after is its
// newest version among versionIDs, before its newest version with a seq
// below startedSeq. A path with no version before that was first seen
// before startedSeq existed (GC removed its rows), with no copy. A
// version that is gone is left out. A deleted path whose object before is
// the object after of a path of the group is Moved.
func (m *Meta) FileChanges(ctx context.Context, startedSeq int64, versionIDs []int64) ([]FileChange, error) {
	type change struct {
		FileChange
		seq                 int64
		beforeObj, afterObj []byte
	}
	newest := map[string]change{}
	for ids := range slices.Chunk(versionIDs, changesBatch) {
		args := []any{startedSeq}
		for _, id := range ids {
			args = append(args, id)
		}
		rows, err := m.db.QueryContext(ctx, `SELECT p.rel_path, a.seq, a.kind IN (0, 2, 3), coalesce(a.size, 0), a.object_id, `+beforeColumns+`
			FROM versions a JOIN paths p ON p.id = a.path_id `+beforeJoin+`
			WHERE a.id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("read file changes: %w", err)
		}
		err = scanRows(rows, func() error {
			var c change
			var has, exists, copied bool
			var size, first int64
			if err := rows.Scan(&c.Path, &c.seq, &c.After, &c.AfterSize, &c.afterObj, &has, &exists, &copied, &size, &first, &c.beforeObj); err != nil {
				return err
			}
			if !c.After {
				c.AfterSize = 0
			}
			scanBefore(&c.FileChange, has, exists, copied, size, first, startedSeq)
			if old, ok := newest[c.Path]; !ok || c.seq > old.seq {
				newest[c.Path] = c
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("read file changes: %w", err)
		}
	}
	kept := map[string]bool{}
	for _, c := range newest {
		if c.After && c.afterObj != nil {
			kept[string(c.afterObj)] = true
		}
	}
	out := make([]FileChange, 0, len(newest))
	for _, c := range newest {
		c.Moved = c.Before && !c.After && c.beforeObj != nil && kept[string(c.beforeObj)]
		out = append(out, c.FileChange)
	}
	slices.SortFunc(out, func(a, b FileChange) int { return cmp.Compare(a.Path, b.Path) })
	return out, nil
}

// FilesBefore returns, in the order of rels, the state of each path before
// seq: its newest version with a seq below seq. After is false, and a path
// with no row is absent.
func (m *Meta) FilesBefore(ctx context.Context, rels []string, seq int64) ([]FileChange, error) {
	found := map[string]FileChange{}
	for batch := range slices.Chunk(rels, changesBatch) {
		args := []any{seq}
		for _, rel := range batch {
			args = append(args, rel)
		}
		rows, err := m.db.QueryContext(ctx, `SELECT p.rel_path, `+beforeColumns+` FROM paths p `+beforeJoin+`
			WHERE p.rel_path IN (?`+strings.Repeat(", ?", len(batch)-1)+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("read files before: %w", err)
		}
		err = scanRows(rows, func() error {
			var f FileChange
			var has, exists, copied bool
			var size, first int64
			var obj []byte
			if err := rows.Scan(&f.Path, &has, &exists, &copied, &size, &first, &obj); err != nil {
				return err
			}
			scanBefore(&f, has, exists, copied, size, first, seq)
			found[f.Path] = f
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("read files before: %w", err)
		}
	}
	out := make([]FileChange, len(rels))
	for i, rel := range rels {
		out[i] = found[rel]
		out[i].Path = rel
	}
	return out, nil
}

// scanRows calls scan for each row of rows, then closes them.
func scanRows(rows *sql.Rows, scan func() error) error {
	defer rows.Close()
	for rows.Next() {
		if err := scan(); err != nil {
			return err
		}
	}
	return rows.Err()
}

// VersionAction returns the action of the version id, 0 when it has none
// or is gone.
func (m *Meta) VersionAction(ctx context.Context, id int64) (int64, error) {
	var action sql.NullInt64
	err := m.db.QueryRowContext(ctx, `SELECT action_id FROM versions WHERE id = ?`, id).Scan(&action)
	if err != nil && err != sql.ErrNoRows {
		return 0, fmt.Errorf("read the action of a version: %w", err)
	}
	return action.Int64, nil
}
