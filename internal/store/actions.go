package store

// Timeline queries (T1.3.6): the actions rows, newest first, one page at a
// time, with the counts of each action (docs/phases/
// phase-1-workspace-protection.md section 5.6, "Timeline queries"). The
// rows are written by the timeline writer (T1.3.7, AddActions).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// actionKindNames are the names of the action kinds, in the order of
// actions.kind (docs/02-architecture.md section 4.2).
var actionKindNames = [...]string{
	"terminal_command", "git_op", "editor_session", "external_burst", "restore",
	"manual_checkpoint", "agent_session", "agent_turn", "tool_call",
}

// String returns the protocol name of k.
func (k ActionKind) String() string {
	if k >= 0 && int(k) < len(actionKindNames) {
		return actionKindNames[k]
	}
	return fmt.Sprintf("ActionKind(%d)", int(k))
}

// ParseActionKind returns the kind named s. ok is false for an unknown name.
func ParseActionKind(s string) (k ActionKind, ok bool) {
	i := slices.Index(actionKindNames[:], s)
	return ActionKind(max(i, 0)), i >= 0
}

// TimelineQuery selects a page of actions.
type TimelineQuery struct {
	Before int64 // only actions with started_seq < Before
	Limit  int   // at most this many actions; more than 0
	// Path keeps the actions with a version of a path that matches this
	// SQLite GLOB pattern; "" keeps all.
	Path  string
	Kinds []ActionKind // empty keeps all
	// SinceMS and UntilMS keep the actions with started_at_ms in [SinceMS,
	// UntilMS); UntilMS 0 has no upper bound.
	SinceMS, UntilMS int64
}

// TimelineAction is an actions row with the counts of its versions.
type TimelineAction struct {
	ID                     int64
	Kind                   ActionKind
	Label                  string // decrypted, not masked: the caller masks it
	StartedSeq, EndedSeq   int64  // EndedSeq 0 while open
	StartedAtMS, EndedAtMS int64  // EndedAtMS 0 while open
	// Files counts the paths with a version in the action; Path is the one
	// path when Files is 1.
	Files int64
	Path  string
	// Created, Modified and Deleted compare each path's state before the
	// action with its newest version in the action.
	Created, Modified, Deleted int64
	BytesChanged               int64
	// Paused: started_at_ms is inside a gap with reason "paused".
	Paused bool
	// Risky: the risky action detector found the action risky
	// (actions.risky, T1.3.4).
	Risky bool
	// PausedRow: the paused writer stored it (actions.paused, T1.3.8). It
	// has no versions, its paths are in paused_paths, and StartedSeq is
	// the seq after the last one stored before the pause. ResumedSeq is a
	// seq above every version of the first reconcile scan after the pause,
	// set once it ended, 0 until then.
	PausedRow  bool
	ResumedSeq int64
	// BarrierOK is the barrier_ok of a manual_checkpoint's checkpoint,
	// nil for any other kind (T1.4.7).
	BarrierOK *bool
	// WhileNotRunning: the reconcile scan at a start of the daemon found
	// its changes (markNotRunning, T1.7.11).
	WhileNotRunning bool
	// LabelErr says the stored label could not be decrypted
	// (ErrLabelMalformed or ErrLabelAuth); Label is then empty.
	LabelErr error
}

// Timeline returns the actions that match q, by started_seq then id, newest
// first, and next, the Before of the next page: the started_seq of the last
// action of the page, 0 when there is no next page. The
// actions that share a started_seq are never split across pages: when they
// would cross the end of the page they start the next one, and when they
// alone are more than q.Limit the page holds all of them. Each label is
// decrypted with labels.
func (m *Meta) Timeline(ctx context.Context, labels *LabelCipher, q TimelineQuery) (page []TimelineAction, next int64, err error) {
	if q.Limit <= 0 {
		return nil, 0, fmt.Errorf("timeline: limit %d", q.Limit)
	}
	where, args := []string{"a.started_seq < ?"}, []any{q.Before}
	if len(q.Kinds) > 0 {
		where = append(where, "a.kind IN (?"+strings.Repeat(", ?", len(q.Kinds)-1)+")")
		for _, k := range q.Kinds {
			args = append(args, int64(k))
		}
	}
	if q.SinceMS != 0 {
		where, args = append(where, "a.started_at_ms >= ?"), append(args, q.SinceMS)
	}
	if q.UntilMS != 0 {
		where, args = append(where, "a.started_at_ms < ?"), append(args, q.UntilMS)
	}
	if q.Path != "" {
		where = append(where, `(EXISTS (SELECT 1 FROM versions fv JOIN paths fp ON fp.id = fv.path_id
			WHERE fv.action_id = a.id AND fp.rel_path GLOB ?) OR EXISTS (SELECT 1 FROM paused_paths fpp
			WHERE fpp.action_id = a.id AND fpp.rel_path GLOB ?))`)
		args = append(args, q.Path, q.Path)
	}
	page, err = m.timelinePage(ctx, labels, strings.Join(where, " AND "), append(args, q.Limit+1))
	if err != nil || len(page) <= q.Limit {
		return page, 0, err
	}
	// One more than a page: the page ends before the started_seq of the
	// action after it, so the next page starts with all that share it.
	s := page[q.Limit].StartedSeq
	page = slices.DeleteFunc(page, func(a TimelineAction) bool { return a.StartedSeq == s })
	if len(page) > 0 {
		return page, page[len(page)-1].StartedSeq, nil
	}
	// The actions of one started_seq fill more than the page: all of them.
	where[0], args[0] = "a.started_seq = ?", s
	page, err = m.timelinePage(ctx, labels, strings.Join(where, " AND "), append(args, -1))
	if err != nil {
		return nil, 0, err
	}
	return page, s, nil
}

// timelineQuery reads the actions rows of the page with the counts of
// their versions in one statement, so one snapshot. Each path of an action
// is counted by its newest version in the action, "after", and its newest
// version from before the action started, "before". A path whose earlier
// rows GC removed (first seen before the action, no row before it) existed
// before: GC keeps the newest tombstone of a deleted path (T1.5.8). That
// holds for actions within retention; for an older action the tombstone
// just before it can be gone, so a file it recreated counts as modified
// (phase 1 section 5.6, "Timeline queries"). A missed marker counts as an
// existing file whose content is not known. A paused action (T1.3.8) has
// no versions: each of its paused_paths rows says whether the path existed
// before and after it, its size before is that of its newest version below
// the action's started_seq (all from before the pause), and its size after
// is not known (nothing was read). A manual_checkpoint action has no
// versions; its barrier_ok is that of the checkpoint with its started_seq
// (seqs are unique) and the reason CheckpointManual (T1.4.7). No index
// covers checkpoints.seq yet, so each such action scans the checkpoints.
const timelineQuery = `
WITH page AS MATERIALIZED (
	SELECT a.id, a.kind, a.label, a.started_seq, a.ended_seq, a.started_at_ms, a.ended_at_ms, a.risky, a.paused,
		a.resumed_seq FROM actions a
	WHERE %s ORDER BY a.started_seq DESC, a.id DESC LIMIT ?
), last AS MATERIALIZED (
	SELECT v.action_id AS aid, v.path_id AS pid, max(v.seq) AS seq, v.kind AS kind, v.size AS size
	FROM versions v WHERE v.action_id IN (SELECT id FROM page) GROUP BY v.action_id, v.path_id
), files AS (
	SELECT l.aid, p.rel_path AS rel, l.size AS after_size, b.size AS before_size, l.kind IN (0, 2, 3) AS after,
		CASE WHEN b.id IS NULL THEN p.first_seen_seq < pg.started_seq ELSE b.kind IN (0, 2, 3) END AS before
	FROM last l JOIN page pg ON pg.id = l.aid JOIN paths p ON p.id = l.pid
	LEFT JOIN versions b ON b.id = (SELECT id FROM versions WHERE path_id = l.pid AND seq < pg.started_seq
		ORDER BY seq DESC LIMIT 1)
	UNION ALL
	SELECT pp.action_id, pp.rel_path, 0, b.size, pp.change IN (2, 3), pp.existed
	FROM paused_paths pp JOIN page pg ON pg.id = pp.action_id
	LEFT JOIN paths p ON p.rel_path = pp.rel_path
	LEFT JOIN versions b ON b.id = (SELECT id FROM versions WHERE path_id = p.id AND seq < pg.started_seq
		ORDER BY seq DESC LIMIT 1)
)
SELECT pg.id, pg.kind, pg.label, pg.started_seq, coalesce(pg.ended_seq, 0), pg.started_at_ms,
	coalesce(pg.ended_at_ms, 0),
	count(f.rel),
	CASE WHEN count(f.rel) = 1 THEN min(f.rel) ELSE '' END,
	coalesce(sum(NOT f.before AND f.after), 0),
	coalesce(sum(f.before AND f.after), 0),
	coalesce(sum(f.before AND NOT f.after), 0),
	coalesce(sum(CASE WHEN f.after THEN coalesce(f.after_size, 0) WHEN f.before THEN coalesce(f.before_size, 0) ELSE 0 END), 0),
	pg.paused OR EXISTS (SELECT 1 FROM gaps g WHERE g.reason = 'paused' AND g.from_ms <= pg.started_at_ms
		AND (g.to_ms IS NULL OR pg.started_at_ms < g.to_ms)),
	pg.risky, pg.paused, coalesce(pg.resumed_seq, 0),
	CASE WHEN pg.kind = 5 THEN (SELECT c.barrier_ok FROM checkpoints c WHERE c.seq = pg.started_seq
		AND c.reason = 'manual') END
FROM page pg LEFT JOIN files f ON f.aid = pg.id
GROUP BY pg.id ORDER BY pg.started_seq DESC, pg.id DESC`

// timelinePage runs timelineQuery with where as the filter of the actions
// rows; the last argument is the LIMIT.
func (m *Meta) timelinePage(ctx context.Context, labels *LabelCipher, where string, args []any) ([]TimelineAction, error) {
	rows, err := m.db.QueryContext(ctx, fmt.Sprintf(timelineQuery, where), args...)
	if err != nil {
		return nil, fmt.Errorf("read timeline: %w", err)
	}
	defer rows.Close()
	var page []TimelineAction
	for rows.Next() {
		var a TimelineAction
		var label []byte
		var barrierOK sql.NullBool
		if err := rows.Scan(&a.ID, &a.Kind, &label, &a.StartedSeq, &a.EndedSeq, &a.StartedAtMS, &a.EndedAtMS,
			&a.Files, &a.Path, &a.Created, &a.Modified, &a.Deleted, &a.BytesChanged, &a.Paused, &a.Risky,
			&a.PausedRow, &a.ResumedSeq, &barrierOK); err != nil {
			return nil, fmt.Errorf("read timeline: %w", err)
		}
		if a.Kind < 0 || int(a.Kind) >= len(actionKindNames) {
			return nil, fmt.Errorf("read timeline: actions row %d has unknown kind %d", a.ID, int(a.Kind))
		}
		if barrierOK.Valid {
			a.BarrierOK = &barrierOK.Bool
		}
		if label != nil {
			a.Label, a.LabelErr = labels.Open(ActionRow{ID: a.ID, Kind: int64(a.Kind), StartedSeq: a.StartedSeq, StartedAtMS: a.StartedAtMS}, label)
		}
		page = append(page, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read timeline: %w", err)
	}
	rows.Close()
	if err := m.markNotRunning(ctx, page); err != nil {
		return nil, err
	}
	return page, nil
}

// AddActions writes closed actions, each with its versions, in one
// transaction (T1.3.7): an actions row with ended_seq and ended_at_ms, its
// label sealed with labels (none when it is empty), and the action_id of
// each of its versions. A version that is gone (GC) or that has an action
// already is skipped, and an action left with no version is not written,
// so writing the same actions again, after a COMMIT that returned an
// error but committed, changes nothing. A restore's action whose restore
// has a version in an action already adds its versions to that action,
// whose seqs and times it extends, so a restore is one action however
// late its writes are captured (T1.4.5); a restore action has no label.
func (m *Meta) AddActions(ctx context.Context, labels *LabelCipher, actions []Action) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("write actions: %w", err)
	}
	defer tx.Rollback()
	insert, err := tx.PrepareContext(ctx, `INSERT INTO actions(kind, started_seq, ended_seq, started_at_ms, ended_at_ms)
		VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("write actions: %w", err)
	}
	label, err := tx.PrepareContext(ctx, `UPDATE actions SET label = ? WHERE id = ?`)
	if err != nil {
		return fmt.Errorf("write actions: %w", err)
	}
	version, err := tx.PrepareContext(ctx, `UPDATE versions SET action_id = ? WHERE id = ? AND action_id IS NULL`)
	if err != nil {
		return fmt.Errorf("write actions: %w", err)
	}
	remove, err := tx.PrepareContext(ctx, `DELETE FROM actions WHERE id = ?`)
	if err != nil {
		return fmt.Errorf("write actions: %w", err)
	}
	restoreAction, err := tx.PrepareContext(ctx, `SELECT action_id FROM versions WHERE restore_id = ? AND action_id IS NOT NULL LIMIT 1`)
	if err != nil {
		return fmt.Errorf("write actions: %w", err)
	}
	extend, err := tx.PrepareContext(ctx, `UPDATE actions SET started_seq = min(started_seq, ?2), ended_seq = max(coalesce(ended_seq, ?3), ?3),
		started_at_ms = min(started_at_ms, ?4), ended_at_ms = max(coalesce(ended_at_ms, ?5), ?5) WHERE id = ?1`)
	if err != nil {
		return fmt.Errorf("write actions: %w", err)
	}
	for _, a := range actions {
		var id int64
		joined := false
		if a.Kind == ActionRestore && a.RestoreID != 0 {
			switch err := restoreAction.QueryRowContext(ctx, a.RestoreID).Scan(&id); {
			case err == nil:
				joined = true
			case !errors.Is(err, sql.ErrNoRows):
				return fmt.Errorf("write actions: %w", err)
			}
		}
		if !joined {
			res, err := insert.ExecContext(ctx, int64(a.Kind), a.StartedSeq, a.EndedSeq, a.StartedAtMS, a.EndedAtMS)
			if err != nil {
				return fmt.Errorf("write actions: %w", err)
			}
			if id, err = res.LastInsertId(); err != nil {
				return fmt.Errorf("write actions: %w", err)
			}
		}
		// The label is bound to the row's id, known only now.
		if a.Label != "" && !joined {
			row := ActionRow{ID: id, Kind: int64(a.Kind), StartedSeq: a.StartedSeq, StartedAtMS: a.StartedAtMS}
			if _, err := label.ExecContext(ctx, labels.Seal(row, a.Label), id); err != nil {
				return fmt.Errorf("write actions: %w", err)
			}
		}
		var set int64
		for _, v := range a.VersionIDs {
			res, err := version.ExecContext(ctx, id, v)
			if err != nil {
				return fmt.Errorf("write actions: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("write actions: %w", err)
			}
			set += n
		}
		switch {
		case joined && set > 0:
			if _, err := extend.ExecContext(ctx, id, a.StartedSeq, a.EndedSeq, a.StartedAtMS, a.EndedAtMS); err != nil {
				return fmt.Errorf("write actions: %w", err)
			}
		case !joined && set == 0:
			if _, err := remove.ExecContext(ctx, id); err != nil {
				return fmt.Errorf("write actions: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("write actions: %w", err)
	}
	return nil
}

// MarkRisky sets actions.risky of the action id (T1.3.4).
func (m *Meta) MarkRisky(ctx context.Context, id int64) error {
	if _, err := m.db.ExecContext(ctx, `UPDATE actions SET risky = 1 WHERE id = ?`, id); err != nil {
		return fmt.Errorf("mark action %d risky: %w", id, err)
	}
	return nil
}

// Ungrouped returns the versions that belong to no action, by seq, as
// changes at their captured_at_ms with their NoEvent and restore id: those
// of a daemon that stopped before it grouped them (T1.3.7). A pre-restore
// copy of a restore that was never recorded (restore_id 0) is left out:
// that restore changed nothing, so it has no action (T1.4.5).
func (m *Meta) Ungrouped(ctx context.Context) ([]Change, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT v.id, v.seq, p.rel_path, v.captured_at_ms, v.no_event, coalesce(v.restore_id, 0)
		FROM versions v JOIN paths p ON p.id = v.path_id WHERE v.action_id IS NULL AND v.restore_id IS NOT 0
		ORDER BY v.seq, v.id`)
	if err != nil {
		return nil, fmt.Errorf("read ungrouped versions: %w", err)
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.VersionID, &c.Seq, &c.Path, &c.AtMS, &c.NoEvent, &c.RestoreID); err != nil {
			return nil, fmt.Errorf("read ungrouped versions: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read ungrouped versions: %w", err)
	}
	return out, nil
}

// EventIDBefore returns the afterID of Events that starts the read, of the
// events rows after afterID, at the first one in id order whose at_ms is
// at least atMS: the id before that row, or the highest id (at least
// afterID) when no such row exists. The rows of an extension that was
// behind are stored late, so at_ms does not grow with id, but every row
// the read skips has an at_ms before atMS.
func (m *Meta) EventIDBefore(ctx context.Context, afterID, atMS int64) (int64, error) {
	var id int64
	err := m.db.QueryRowContext(ctx, `SELECT coalesce(
		(SELECT min(id) - 1 FROM events WHERE id > ?1 AND at_ms >= ?2),
		max(?1, (SELECT coalesce(max(id), 0) FROM events)))`, afterID, atMS).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("find events row: %w", err)
	}
	return id, nil
}
