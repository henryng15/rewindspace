package store

// Actions taken while paused (T1.3.8, P1-FR-93; docs/phases/
// phase-1-workspace-protection.md section 5.6, "While paused"): nothing is
// read or stored while paused, so the paused writer stores each action it
// closes as an actions row marked paused, with no version, and the paths
// the watcher reported for it in paused_paths (migration 10).

import (
	"context"
	"fmt"
)

// PausedChange is how the watcher saw a path change while paused.
type PausedChange int64

const (
	PausedDeleted   PausedChange = iota // deleted
	PausedMovedAway                     // moved out of the workspace, or to another path of it
	PausedCreated                       // created
	PausedMovedIn                       // moved in, from outside or from another path of the workspace
)

// Exists says the path is there after a last change c.
func (c PausedChange) Exists() bool { return c == PausedCreated || c == PausedMovedIn }

// PausedPath is a path of an action taken while paused.
type PausedPath struct {
	Path   string
	Change PausedChange // its last change in the action
	// Existed: its first change in the action was a delete or a move
	// away, so it existed when the action started.
	Existed bool
}

// PausedAction is an action taken while paused, to store.
type PausedAction struct {
	Kind  ActionKind
	Label string // sealed as AddActions seals it; "" for none
	// Seq is the seq after the last one stored before the pause: the
	// started_seq and ended_seq of the row. Nothing is stored while paused,
	// so a path's newest version below it is its copy from before the
	// pause, as for the "before" of any action.
	Seq                    int64
	StartedAtMS, EndedAtMS int64
	Paths                  []PausedPath
}

// AddPausedActions stores actions in one transaction and returns the id
// of each row, in order: an actions row marked paused at a.Seq, with its
// label sealed as AddActions seals it, and a paused_paths row for each
// path.
func (m *Meta) AddPausedActions(ctx context.Context, labels *LabelCipher, actions []PausedAction) ([]int64, error) {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("write paused actions: %w", err)
	}
	defer tx.Rollback()
	insert, err := tx.PrepareContext(ctx, `INSERT INTO actions(kind, started_seq, ended_seq, started_at_ms, ended_at_ms, paused)
		VALUES (?1, ?2, ?2, ?3, ?4, 1)`)
	if err != nil {
		return nil, fmt.Errorf("write paused actions: %w", err)
	}
	label, err := tx.PrepareContext(ctx, `UPDATE actions SET label = ? WHERE id = ?`)
	if err != nil {
		return nil, fmt.Errorf("write paused actions: %w", err)
	}
	path, err := tx.PrepareContext(ctx, `INSERT INTO paused_paths(action_id, rel_path, change, existed) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return nil, fmt.Errorf("write paused actions: %w", err)
	}
	ids := make([]int64, 0, len(actions))
	for _, a := range actions {
		res, err := insert.ExecContext(ctx, int64(a.Kind), a.Seq, a.StartedAtMS, a.EndedAtMS)
		if err != nil {
			return nil, fmt.Errorf("write paused actions: %w", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("write paused actions: %w", err)
		}
		if a.Label != "" {
			row := ActionRow{ID: id, Kind: int64(a.Kind), StartedSeq: a.Seq, StartedAtMS: a.StartedAtMS}
			if _, err := label.ExecContext(ctx, labels.Seal(row, a.Label), id); err != nil {
				return nil, fmt.Errorf("write paused actions: %w", err)
			}
		}
		for _, p := range a.Paths {
			if _, err := path.ExecContext(ctx, id, p.Path, int64(p.Change), p.Existed); err != nil {
				return nil, fmt.Errorf("write paused actions: %w", err)
			}
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("write paused actions: %w", err)
	}
	return ids, nil
}

// PausedFile is a path of a stored paused action with its version from
// before the pause.
type PausedFile struct {
	PausedPath
	// Before is the newest version of the path below the action's seq when
	// it holds content or a symlink, 0 otherwise. Whether an undo can
	// restore it is the restore planner's rule (Planner.PausedRestorable).
	Before int64
}

// PausedFiles returns the paths of the paused action id, by path, with the
// version of each from before the pause: its newest version below seq, the
// action's started_seq.
func (m *Meta) PausedFiles(ctx context.Context, id, seq int64) ([]PausedFile, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT pp.rel_path, pp.change, pp.existed,
		CASE WHEN b.kind IN (0, 2) THEN b.id ELSE 0 END
		FROM paused_paths pp LEFT JOIN paths p ON p.rel_path = pp.rel_path
		LEFT JOIN versions b ON b.id = (SELECT id FROM versions WHERE path_id = p.id AND seq < ?2 ORDER BY seq DESC LIMIT 1)
		WHERE pp.action_id = ?1 ORDER BY pp.rel_path`, id, seq)
	if err != nil {
		return nil, fmt.Errorf("read paused action %d: %w", id, err)
	}
	var out []PausedFile
	err = scanRows(rows, func() error {
		var f PausedFile
		if err := rows.Scan(&f.Path, &f.Change, &f.Existed, &f.Before); err != nil {
			return err
		}
		out = append(out, f)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read paused action %d: %w", id, err)
	}
	return out, nil
}

// SetResumedSeq gives seq as the resumed_seq of every paused action that
// has none yet: the capture calls it when a reconcile scan ends, so the
// first one after the pause sets it (section 5.7.2).
func (m *Meta) SetResumedSeq(ctx context.Context, seq int64) error {
	if _, err := m.db.ExecContext(ctx, `UPDATE actions SET resumed_seq = ? WHERE paused = 1 AND resumed_seq IS NULL`, seq); err != nil {
		return fmt.Errorf("set the resumed seq: %w", err)
	}
	return nil
}
