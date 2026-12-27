package store

// Manual checkpoints (T1.4.7, P1-FR-45): checkpoint.create stores a
// checkpoint with the reason CheckpointManual and a manual_checkpoint
// action that shows it on the Timeline.

import (
	"context"
	"fmt"
)

// CheckpointManual is the reason of a checkpoint stored by
// checkpoint.create. Its manual_checkpoint action has the checkpoint's seq
// as started_seq; the Timeline finds the checkpoint's barrier_ok by that
// seq and this reason.
const CheckpointManual = "manual"

// AddManualCheckpoint inserts a checkpoint with the reason CheckpointManual,
// the gaps of what it does not cover, and its manual_checkpoint action, in
// one transaction, and returns the checkpoint's id. The action is open (no
// ended_seq, no ended_at_ms) as it holds no versions; its label is sealed
// with labels, none when label is empty.
func (m *Meta) AddManualCheckpoint(ctx context.Context, labels *LabelCipher, seq, atMS int64, label string, barrierOK bool, gaps []Gap) (int64, error) {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("record checkpoint: %w", err)
	}
	defer tx.Rollback()
	id, err := insertCheckpoint(ctx, tx, seq, atMS, CheckpointManual, barrierOK, gaps)
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO actions(kind, started_seq, started_at_ms) VALUES (?, ?, ?)`,
		int64(ActionManualCheckpoint), seq, atMS)
	if err != nil {
		return 0, fmt.Errorf("record checkpoint action: %w", err)
	}
	if label != "" {
		aid, err := res.LastInsertId()
		if err != nil {
			return 0, fmt.Errorf("record checkpoint action: %w", err)
		}
		row := ActionRow{ID: aid, Kind: int64(ActionManualCheckpoint), StartedSeq: seq, StartedAtMS: atMS}
		if _, err := tx.ExecContext(ctx, `UPDATE actions SET label = ? WHERE id = ?`, labels.Seal(row, label), aid); err != nil {
			return 0, fmt.Errorf("record checkpoint action: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("record checkpoint: %w", err)
	}
	return id, nil
}
