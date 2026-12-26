package store

// The restores table: the journal of a restore (docs/01-protection-
// guarantees.md section 4.3, phase 1 section 5.7.4). The restore package
// encodes the plan; this file only reads and writes the rows.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// RestoreState is a restores.state value, numbered in the order the schema
// lists the states (docs/02-architecture.md section 4.2).
type RestoreState int64

// The restore states. Committed and rolled back restores are over; any
// other one is unfinished.
const (
	RestorePlanned RestoreState = iota
	RestoreApplying
	RestoreCommitted
	RestoreRolledBack
	RestoreFailed
)

// RestoreRow is a restores row.
type RestoreRow struct {
	ID       int64
	State    RestoreState
	Plan     []byte
	Progress int // items done with: the end of the last batch recorded done
	// RedoBatch is the first item of the lowest batch whose sync failed:
	// a resume writes again in full that batch and every later one, until
	// the restore ends. -1 when there is none.
	RedoBatch int
}

// ErrNoRestore is a restore id with no restores row.
var ErrNoRestore = errors.New("store: no such restore")

// AddRestore inserts a restore that is being applied, with its plan, and
// returns its id.
func (m *Meta) AddRestore(ctx context.Context, plan []byte, atMS int64) (int64, error) {
	res, err := m.db.ExecContext(ctx, `INSERT INTO restores(state, plan, created_at_ms) VALUES (?, ?, ?)`,
		RestoreApplying, plan, atMS)
	if err != nil {
		return 0, fmt.Errorf("record restore: %w", err)
	}
	return res.LastInsertId()
}

// Restore reads restore id.
func (m *Meta) Restore(ctx context.Context, id int64) (RestoreRow, error) {
	r := RestoreRow{ID: id}
	var redo sql.NullInt64
	err := m.db.QueryRowContext(ctx, `SELECT state, plan, progress, redo_batch FROM restores WHERE id = ?`, id).
		Scan(&r.State, &r.Plan, &r.Progress, &redo)
	if errors.Is(err, sql.ErrNoRows) {
		return r, fmt.Errorf("restore %d: %w", id, ErrNoRestore)
	}
	if err != nil {
		return r, fmt.Errorf("read restore %d: %w", id, err)
	}
	r.RedoBatch = -1
	if redo.Valid {
		r.RedoBatch = int(redo.Int64)
	}
	return r, nil
}

// UnfinishedRestores returns the ids of the restores that are applying or
// failed, by id.
func (m *Meta) UnfinishedRestores(ctx context.Context) ([]int64, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id FROM restores WHERE state IN (?, ?) ORDER BY id`,
		RestoreApplying, RestoreFailed)
	if err != nil {
		return nil, fmt.Errorf("read restores: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read restores: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read restores: %w", err)
	}
	return ids, nil
}

// SetRestoreProgress records that the first n items of restore id are done
// with. A pending redo stays: one column holds only the lowest batch whose
// sync failed, so a later batch may have failed too, and only the end of
// the restore proves that every batch from the redo on was written and
// synced again.
func (m *Meta) SetRestoreProgress(ctx context.Context, id int64, n int) error {
	return m.updateRestore(ctx, id, `UPDATE restores SET progress = ? WHERE id = ?`, n, id)
}

// lowerRedo is the redo_batch that keeps the lower of the stored redo and
// the new one, the first parameter (given twice more), -1 being none.
const lowerRedo = `CASE WHEN ? < 0 THEN redo_batch WHEN redo_batch IS NULL OR ? < redo_batch THEN ? ELSE redo_batch END`

// SetRestoreRedo records that the batch that begins at item redo of
// restore id, and every later one, is written again in full by the next
// resume; a lower redo already pending stays. The state and the progress
// stay.
func (m *Meta) SetRestoreRedo(ctx context.Context, id int64, redo int) error {
	return m.updateRestore(ctx, id, `UPDATE restores SET redo_batch = `+lowerRedo+` WHERE id = ?`, redo, redo, redo, id)
}

// FailRestore marks restore id failed. redo >= 0 is the first item of a
// batch to write again in full, recorded in the same statement as in
// SetRestoreRedo; with -1 the pending redo stays.
func (m *Meta) FailRestore(ctx context.Context, id int64, redo int) error {
	return m.updateRestore(ctx, id, `UPDATE restores SET state = ?, redo_batch = `+lowerRedo+` WHERE id = ?`,
		RestoreFailed, redo, redo, redo, id)
}

// RestartRestore marks restore id applying again when it is failed, and
// reports whether it was.
func (m *Meta) RestartRestore(ctx context.Context, id int64) (bool, error) {
	res, err := m.db.ExecContext(ctx, `UPDATE restores SET state = ? WHERE id = ? AND state = ?`,
		RestoreApplying, id, RestoreFailed)
	if err != nil {
		return false, fmt.Errorf("record restore %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record restore %d: %w", id, err)
	}
	return n == 1, nil
}

// ResetRestoreProgress sets the progress of restore id to 0: a rollback
// starts, after which every item has to be checked again. redo >= 0 is
// the first item of a batch to write again in full, recorded in the same
// statement as in SetRestoreRedo; with -1 the pending redo stays.
func (m *Meta) ResetRestoreProgress(ctx context.Context, id int64, redo int) error {
	return m.updateRestore(ctx, id, `UPDATE restores SET progress = 0, redo_batch = `+lowerRedo+` WHERE id = ?`,
		redo, redo, redo, id)
}

// FinishRestore marks restore id committed or rolled back at atMS.
func (m *Meta) FinishRestore(ctx context.Context, id int64, state RestoreState, atMS int64) error {
	if state != RestoreCommitted && state != RestoreRolledBack {
		return fmt.Errorf("record restore %d: state %d is not an end", id, state)
	}
	return m.updateRestore(ctx, id, `UPDATE restores SET state = ?, redo_batch = NULL, finished_at_ms = ? WHERE id = ?`,
		state, atMS, id)
}

func (m *Meta) updateRestore(ctx context.Context, id int64, query string, args ...any) error {
	res, err := m.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("record restore %d: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("record restore %d: %w", id, err)
	} else if n != 1 {
		return fmt.Errorf("record restore %d: %w", id, ErrNoRestore)
	}
	return nil
}
