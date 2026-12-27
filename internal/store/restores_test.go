package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

// T1.4.4: the undo of a failed restore closes it as rolled back in the
// transaction that records the undo; a committed one stays committed; a
// restore that is applying, rolled back or unknown cannot be undone, and
// nothing is recorded then.
func TestAddUndoRestore(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	add := func(state RestoreState) int64 {
		t.Helper()
		id, err := m.AddRestore(ctx, []byte("plan"), 1)
		if err != nil {
			t.Fatal(err)
		}
		switch state {
		case RestoreFailed:
			err = m.FailRestore(ctx, id, 3)
		case RestoreCommitted, RestoreRolledBack:
			err = m.FinishRestore(ctx, id, state, 2)
		}
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	failed, committed := add(RestoreFailed), add(RestoreCommitted)
	undo, err := m.AddUndoRestore(ctx, []byte("undo"), 5, failed, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := m.Restore(ctx, failed); err != nil || r.State != RestoreRolledBack || r.RedoBatch != -1 {
		t.Errorf("undone failed restore: %+v, %v; want rolled back with no redo", r, err)
	}
	if r, err := m.Restore(ctx, undo); err != nil || r.State != RestoreApplying || r.RedoBatch != 0 || string(r.Plan) != "undo" {
		t.Errorf("undo: %+v, %v; want applying with redo 0", r, err)
	}
	undo2, err := m.AddUndoRestore(ctx, []byte("undo"), 6, committed, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := m.Restore(ctx, committed); err != nil || r.State != RestoreCommitted {
		t.Errorf("undone committed restore: %+v, %v", r, err)
	}
	if r, err := m.Restore(ctx, undo2); err != nil || r.State != RestoreApplying || r.RedoBatch != -1 {
		t.Errorf("undo of the committed restore: %+v, %v; want applying with no redo", r, err)
	}
	before, err := countRows(m, "restores")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{undo, failed, add(RestoreRolledBack)} {
		if _, err := m.AddUndoRestore(ctx, []byte("undo"), 7, id, 0, -1); !errors.Is(err, ErrRestoreNotUndoable) {
			t.Errorf("undo of restore %d: %v, want ErrRestoreNotUndoable", id, err)
		}
	}
	if _, err := m.AddUndoRestore(ctx, []byte("undo"), 7, 99, 0, -1); !errors.Is(err, ErrNoRestore) {
		t.Errorf("undo of an unknown restore: %v, want ErrNoRestore", err)
	}
	if after, err := countRows(m, "restores"); err != nil || after != before+1 {
		t.Errorf("restores rows %d, %v; want %d (only the rolled back one added)", after, err, before+1)
	}
}

// T1.4.4 second review, finding 2: the rollback of an undo reopens the
// restore it closed, rolled back, as failed with redo_batch 0 and no
// finished_at_ms, in its transaction; a committed restore stays committed;
// AddUndoRestore of a failed undo reopens the same way; an unknown id gives
// ErrNoRestore and changes nothing.
func TestRollBackRestoreReopens(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	add := func() int64 {
		t.Helper()
		id, err := m.AddRestore(ctx, []byte("plan"), 1)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	finished := func(id int64) (state RestoreState, redo sql.NullInt64, at sql.NullInt64) {
		t.Helper()
		if err := m.db.QueryRowContext(ctx, `SELECT state, redo_batch, finished_at_ms FROM restores WHERE id = ?`, id).
			Scan(&state, &redo, &at); err != nil {
			t.Fatal(err)
		}
		return
	}
	committed := add()
	if err := m.FinishRestore(ctx, committed, RestoreCommitted, 2); err != nil {
		t.Fatal(err)
	}
	u1 := add()
	if err := m.RollBackRestore(ctx, u1, committed, 3); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := finished(committed); st != RestoreCommitted {
		t.Errorf("committed restore is %v after the rollback of its undo, want committed", st)
	}
	if st, _, at := finished(u1); st != RestoreRolledBack || at.Int64 != 3 {
		t.Errorf("undo %v at %v, want rolled back at 3", st, at)
	}

	r := add()
	if err := m.FailRestore(ctx, r, 2); err != nil {
		t.Fatal(err)
	}
	u2, err := m.AddUndoRestore(ctx, []byte("undo"), 4, r, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RollBackRestore(ctx, u2, r, 5); err != nil {
		t.Fatal(err)
	}
	if st, redo, at := finished(r); st != RestoreFailed || !redo.Valid || redo.Int64 != 0 || at.Valid {
		t.Errorf("restore after the rollback of its undo: %v, redo %v, finished %v; want failed, redo 0, not finished", st, redo, at)
	}

	// R failed, its undo U2 failed: the undo of U2 closes U2 and reopens R.
	r2 := add()
	if err := m.FailRestore(ctx, r2, -1); err != nil {
		t.Fatal(err)
	}
	u3, err := m.AddUndoRestore(ctx, []byte("undo"), 6, r2, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.FailRestore(ctx, u3, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddUndoRestore(ctx, []byte("undo of undo"), 7, u3, r2, -1); err != nil {
		t.Fatal(err)
	}
	if st, redo, at := finished(r2); st != RestoreFailed || !redo.Valid || redo.Int64 != 0 || at.Valid {
		t.Errorf("restore after the undo of its failed undo: %v, redo %v, finished %v; want failed, redo 0", st, redo, at)
	}
	if st, _, _ := finished(u3); st != RestoreRolledBack {
		t.Errorf("failed undo is %v after its undo, want rolled back", st)
	}

	if err := m.RollBackRestore(ctx, 99, r, 8); !errors.Is(err, ErrNoRestore) {
		t.Errorf("rollback of an unknown restore: %v, want ErrNoRestore", err)
	}
}

// T1.4.6 review 2, nit 4: FailRestore records failed only over an
// applying restore; a committed one stays committed with its redo.
func TestFailRestoreOnlyApplying(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	committed, err := m.AddRestore(ctx, []byte("plan"), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.FinishRestore(ctx, committed, RestoreCommitted, 2); err != nil {
		t.Fatal(err)
	}
	if err := m.FailRestore(ctx, committed, 0); !errors.Is(err, ErrRestoreNotApplying) {
		t.Errorf("FailRestore of a committed restore: %v, want ErrRestoreNotApplying", err)
	}
	if r, err := m.Restore(ctx, committed); err != nil || r.State != RestoreCommitted || r.RedoBatch != -1 {
		t.Errorf("committed restore after FailRestore: %+v, %v; want committed with no redo", r, err)
	}
	if err := m.FailRestore(ctx, committed+100, 0); !errors.Is(err, ErrNoRestore) {
		t.Errorf("FailRestore of an unknown restore: %v, want ErrNoRestore", err)
	}
	applying, err := m.AddRestore(ctx, []byte("plan"), 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.FailRestore(ctx, applying, 0); err != nil {
		t.Fatal(err)
	}
	if r, err := m.Restore(ctx, applying); err != nil || r.State != RestoreFailed || r.RedoBatch != 0 {
		t.Errorf("applying restore after FailRestore: %+v, %v; want failed with redo 0", r, err)
	}
}
