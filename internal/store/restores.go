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
	RedoBatch   int
	CreatedAtMS int64
	// FinishedAtMS is when it was committed or rolled back, 0 before;
	// only RecentRestores sets it.
	FinishedAtMS int64
}

// ErrNoRestore is a restore id with no restores row.
var ErrNoRestore = errors.New("store: no such restore")

// AddRestore inserts a restore that is being applied, with its plan, and
// returns its id. In the same transaction the versions copies, its
// pre-restore copies, get its id as their restore_id (claimCopies).
func (m *Meta) AddRestore(ctx context.Context, plan []byte, atMS int64, copies ...int64) (int64, error) {
	tx, err := m.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE, see metaDSN
	if err != nil {
		return 0, fmt.Errorf("record restore: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO restores(state, plan, created_at_ms) VALUES (?, ?, ?)`,
		RestoreApplying, plan, atMS)
	if err != nil {
		return 0, fmt.Errorf("record restore: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("record restore: %w", err)
	}
	if err := claimCopies(ctx, tx, id, copies); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("record restore: %w", err)
	}
	return id, nil
}

// claimCopies sets restore id as the restore_id of the versions copies:
// the pre-restore checkpoint stored them with restore_id 0, as the
// restore had no id yet (T1.4.5).
func claimCopies(ctx context.Context, tx *sql.Tx, id int64, copies []int64) error {
	for _, v := range copies {
		if _, err := tx.ExecContext(ctx, `UPDATE versions SET restore_id = ? WHERE id = ?`, id, v); err != nil {
			return fmt.Errorf("record restore %d: claim copy %d: %w", id, v, err)
		}
	}
	return nil
}

// ErrRestoreNotApplying is a failure recorded for a restore that is no
// longer applying: FailRestore leaves it as it is.
var ErrRestoreNotApplying = errors.New("store: the restore is not applying")

// ErrRestoreNotUndoable is an undo of a restore that is neither committed
// nor failed (spec section 4.3 step 6).
var ErrRestoreNotUndoable = errors.New("store: the restore is neither committed nor failed")

// AddUndoRestore inserts, as applying, a restore that undoes restore
// undone, with its plan, and returns its id. redo >= 0 is the first item
// of a batch to write again in full, with every later one, as in
// SetRestoreRedo. undone must be committed or failed
// (ErrRestoreNotUndoable). A failed one is closed as rolled back at atMS
// in the same transaction: its undo has started (spec section 4.3 step 6).
// reopen, when not 0, is the restore that undone itself undid: closing
// undone puts back its partial result, so it is reopened as failed
// (reopenRestore).
// copies are the pre-restore copies of the undo, as in AddRestore.
func (m *Meta) AddUndoRestore(ctx context.Context, plan []byte, atMS, undone, reopen int64, redo int, copies ...int64) (int64, error) {
	tx, err := m.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE, see metaDSN
	if err != nil {
		return 0, fmt.Errorf("record restore: %w", err)
	}
	defer tx.Rollback()
	var state RestoreState
	switch err := tx.QueryRowContext(ctx, `SELECT state FROM restores WHERE id = ?`, undone).Scan(&state); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, fmt.Errorf("restore %d: %w", undone, ErrNoRestore)
	case err != nil:
		return 0, fmt.Errorf("read restore %d: %w", undone, err)
	case state != RestoreCommitted && state != RestoreFailed:
		return 0, fmt.Errorf("restore %d: %w", undone, ErrRestoreNotUndoable)
	}
	if state == RestoreFailed {
		if _, err := tx.ExecContext(ctx, `UPDATE restores SET state = ?, redo_batch = NULL, finished_at_ms = ? WHERE id = ?`,
			RestoreRolledBack, atMS, undone); err != nil {
			return 0, fmt.Errorf("record restore %d: %w", undone, err)
		}
		if err := reopenRestore(ctx, tx, reopen); err != nil {
			return 0, err
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO restores(state, plan, redo_batch, created_at_ms) VALUES (?, ?, ?, ?)`,
		RestoreApplying, plan, sql.NullInt64{Int64: int64(redo), Valid: redo >= 0}, atMS)
	if err != nil {
		return 0, fmt.Errorf("record restore: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("record restore: %w", err)
	}
	if err := claimCopies(ctx, tx, id, copies); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("record restore: %w", err)
	}
	return id, nil
}

// RollBackRestore marks restore id rolled back at atMS, as FinishRestore
// does, and in the same transaction reopens restore reopen, when not 0:
// id undid it, and its rollback put back reopen's partial result.
func (m *Meta) RollBackRestore(ctx context.Context, id, reopen, atMS int64) error {
	tx, err := m.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE, see metaDSN
	if err != nil {
		return fmt.Errorf("record restore %d: %w", id, err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE restores SET state = ?, redo_batch = NULL, finished_at_ms = ? WHERE id = ?`,
		RestoreRolledBack, atMS, id)
	if err != nil {
		return fmt.Errorf("record restore %d: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("record restore %d: %w", id, err)
	} else if n != 1 {
		return fmt.Errorf("record restore %d: %w", id, ErrNoRestore)
	}
	if err := reopenRestore(ctx, tx, reopen); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record restore %d: %w", id, err)
	}
	return nil
}

// reopenRestore marks restore id failed again when it is rolled back: the
// undo that closed it is over without its effect, so the restore is
// partial again and can be resumed or undone (spec section 4.3 step 6,
// phase 1 section 5.7.8). Its pending redo was cleared when it was
// closed, so every batch from its progress on is written again in full
// (redo 0). A committed restore stays committed; id 0 is none.
func reopenRestore(ctx context.Context, tx *sql.Tx, id int64) error {
	if id == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE restores SET state = ?, redo_batch = 0, finished_at_ms = NULL WHERE id = ? AND state = ?`,
		RestoreFailed, id, RestoreRolledBack); err != nil {
		return fmt.Errorf("record restore %d: %w", id, err)
	}
	return nil
}

// Restore reads restore id.
func (m *Meta) Restore(ctx context.Context, id int64) (RestoreRow, error) {
	r := RestoreRow{ID: id}
	var redo sql.NullInt64
	err := m.db.QueryRowContext(ctx, `SELECT state, plan, progress, redo_batch, created_at_ms FROM restores WHERE id = ?`, id).
		Scan(&r.State, &r.Plan, &r.Progress, &redo, &r.CreatedAtMS)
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

// RecentRestores returns the restores recorded at or after sinceMS,
// newest first, at most limit of them, without their plan.
func (m *Meta) RecentRestores(ctx context.Context, sinceMS int64, limit int) ([]RestoreRow, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id, state, created_at_ms, finished_at_ms FROM restores
		WHERE created_at_ms >= ? ORDER BY id DESC LIMIT ?`, sinceMS, limit)
	if err != nil {
		return nil, fmt.Errorf("read restores: %w", err)
	}
	defer rows.Close()
	var out []RestoreRow
	for rows.Next() {
		var r RestoreRow
		var finished sql.NullInt64
		if err := rows.Scan(&r.ID, &r.State, &r.CreatedAtMS, &finished); err != nil {
			return nil, fmt.Errorf("read restores: %w", err)
		}
		r.FinishedAtMS = finished.Int64
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read restores: %w", err)
	}
	return out, nil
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

// FailRestore marks restore id failed when it is applying. redo >= 0 is
// the first item of a batch to write again in full, recorded in the same
// statement as in SetRestoreRedo; with -1 the pending redo stays. A
// restore that is not applying is left as it is (ErrRestoreNotApplying).
func (m *Meta) FailRestore(ctx context.Context, id int64, redo int) error {
	err := m.updateRestore(ctx, id, `UPDATE restores SET state = ?, redo_batch = `+lowerRedo+` WHERE id = ? AND state = ?`,
		RestoreFailed, redo, redo, redo, id, RestoreApplying)
	if errors.Is(err, ErrNoRestore) {
		if _, rerr := m.Restore(ctx, id); rerr == nil {
			return fmt.Errorf("record restore %d: %w", id, ErrRestoreNotApplying)
		}
	}
	return err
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
