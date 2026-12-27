package store

// One action and its files, for action.get (T1.4.6, docs/phases/
// phase-1-workspace-protection.md section 6).

import (
	"context"
	"fmt"
)

// Action returns the actions row id with its counts, as Timeline gives
// them; ok is false when there is none.
func (m *Meta) Action(ctx context.Context, labels *LabelCipher, id int64) (a TimelineAction, ok bool, err error) {
	page, err := m.timelinePage(ctx, labels, "a.id = ?", []any{id, 1})
	if err != nil || len(page) == 0 {
		return TimelineAction{}, false, err
	}
	return page[0], true, nil
}

// ActionFile is one path of an action: its newest version in the action
// and its newest version from before the action started, with the rule of
// the Timeline counts (section 5.6, "Timeline queries").
type ActionFile struct {
	Path string
	// Before and After are the ids of those versions when they hold
	// content or a symlink, 0 otherwise.
	Before, After int64
	// Existed and Exists say whether the path existed before the action
	// and after it; a missed marker counts as an existing file.
	Existed, Exists bool
}

// ActionFiles returns the paths of the action id, by path, and the ids of
// all its versions. The action starts at startedSeq.
func (m *Meta) ActionFiles(ctx context.Context, id, startedSeq int64) (files []ActionFile, versionIDs []int64, err error) {
	rows, err := m.db.QueryContext(ctx, `
WITH last AS (SELECT path_id AS pid, max(seq) AS seq FROM versions WHERE action_id = ?1 GROUP BY path_id)
SELECT p.rel_path, a.id, a.kind, coalesce(b.id, 0), b.kind, p.first_seen_seq < ?2
FROM last l JOIN paths p ON p.id = l.pid JOIN versions a ON a.path_id = l.pid AND a.seq = l.seq
LEFT JOIN versions b ON b.id = (SELECT id FROM versions WHERE path_id = l.pid AND seq < ?2 ORDER BY seq DESC LIMIT 1)
ORDER BY p.rel_path`, id, startedSeq)
	if err != nil {
		return nil, nil, fmt.Errorf("read action %d: %w", id, err)
	}
	defer rows.Close()
	holds := func(kind int64) bool { return kind == VersionContent || kind == VersionSymlink }
	for rows.Next() {
		var f ActionFile
		var afterKind int64
		var beforeKind *int64
		var seenBefore bool
		if err := rows.Scan(&f.Path, &f.After, &afterKind, &f.Before, &beforeKind, &seenBefore); err != nil {
			return nil, nil, fmt.Errorf("read action %d: %w", id, err)
		}
		f.Exists = afterKind != VersionTombstone
		if !holds(afterKind) {
			f.After = 0
		}
		switch {
		case beforeKind == nil:
			// GC keeps the newest tombstone of a deleted path, so a path
			// first seen before the action existed then.
			f.Existed = seenBefore
		default:
			f.Existed = *beforeKind != VersionTombstone
			if !holds(*beforeKind) {
				f.Before = 0
			}
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read action %d: %w", id, err)
	}
	if versionIDs, err = m.ActionVersionIDs(ctx, id); err != nil {
		return nil, nil, err
	}
	return files, versionIDs, nil
}

// ActionVersionIDs returns the ids of the versions action id holds, in
// capture order.
func (m *Meta) ActionVersionIDs(ctx context.Context, id int64) ([]int64, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id FROM versions WHERE action_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, fmt.Errorf("read action %d: %w", id, err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("read action %d: %w", id, err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read action %d: %w", id, err)
	}
	return out, nil
}

// ActionVersions is the versions of an action: their ids in capture order,
// and the earliest and latest of their capture times.
type ActionVersions struct {
	IDs          []int64
	MinMS, MaxMS int64
}

// ActionsVersionIDs returns the versions of each action of ids, in one
// query. An action with no versions is absent.
func (m *Meta) ActionsVersionIDs(ctx context.Context, ids []int64) (map[int64]ActionVersions, error) {
	out := map[int64]ActionVersions{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := m.db.QueryContext(ctx, `SELECT action_id, id, captured_at_ms FROM versions
		WHERE action_id IN (SELECT value FROM json_each(?)) ORDER BY action_id, seq`, jsonIDs(ids))
	if err != nil {
		return nil, fmt.Errorf("read actions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a, v, at int64
		if err := rows.Scan(&a, &v, &at); err != nil {
			return nil, fmt.Errorf("read actions: %w", err)
		}
		av, ok := out[a]
		if !ok || at < av.MinMS {
			av.MinMS = at
		}
		av.MaxMS = max(av.MaxMS, at)
		av.IDs = append(av.IDs, v)
		out[a] = av
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read actions: %w", err)
	}
	return out, nil
}
