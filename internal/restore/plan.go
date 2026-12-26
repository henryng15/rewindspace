// Package restore plans restores (docs/phases/phase-1-workspace-protection.md
// section 5.7). A plan only reads the store and stats the workspace: nothing
// here writes, renames or deletes a workspace file.
package restore

import (
	"context"
	"errors"

	"github.com/henryng15/rewindspace/internal/store"
)

// Kind is the kind of a plan (section 5.7.1).
type Kind string

// The plan kinds.
const (
	KindFile       Kind = "file"
	KindActionUndo Kind = "action_undo"
	KindSelection  Kind = "selection"
	KindCheckpoint Kind = "checkpoint"
	KindToCopy     Kind = "to_copy"
)

// Reason says why a path is in Uncovered or NotRestorable.
type Reason string

// Reasons of an uncovered path: the pre-restore checkpoint cannot capture
// what is there now (spec section 4.3 step 1).
const (
	OverSize         Reason = "over_size"
	SecretFile       Reason = "secret_file"
	Excluded         Reason = "excluded"
	PermissionDenied Reason = "permission_denied"
)

// Reasons of a path that no plan item changes.
const (
	MissedVersion         Reason = "missed_version"          // the wanted or the expected state was not captured
	Corrupt               Reason = "corrupt"                 // the stored copy is corrupt or gone
	OtherActionBetween    Reason = "changed_by_other_action" // undo would also revert another action
	AbsenceUnknown        Reason = "absence_unknown"         // nothing proves the file did not exist
	HistoryExpired        Reason = "history_expired"         // retention may have removed the wanted version
	NoCopyBeforePause     Reason = "no_copy_before_pause"
	GapAtCheckpoint       Reason = "gap_at_checkpoint"
	UnsupportedFilesystem Reason = "unsupported_filesystem"
	IsDirectory           Reason = "is_directory"
	NotAFile              Reason = "not_a_file" // a FIFO, a socket or a device
	ParentNotDirectory    Reason = "parent_not_directory"
	CannotCheck           Reason = "cannot_check" // the current state cannot be read
	BadPath               Reason = "bad_path"
	DestinationExists     Reason = "destination_exists"
)

// Version is the content a plan item restores.
type Version struct {
	ID                  int64
	Symlink             bool
	Object              [32]byte
	Size, Mode, MtimeNS int64
}

// State is the current state a plan item expects (spec section 4.2).
type State struct {
	Absent, Symlink bool
	Object          [32]byte // zero when Absent
}

// Item is one path to restore.
type Item struct {
	Path     string   // workspace-relative
	Target   *Version // nil: the path is deleted
	Expected State
}

// Entry is a path and why it is listed.
type Entry struct {
	Path   string
	Reason Reason
}

// Plan is a restore plan. Apply changes the paths of Items and no others.
type Plan struct {
	Kind  Kind
	Items []Item // by path
	// Uncovered lists the items whose current content cannot be captured,
	// so the restore of them cannot be undone. The preview shows them
	// before the user confirms (spec section 4.3).
	Uncovered []Entry
	// NotRestorable lists paths that are left as they are. None is in Items.
	NotRestorable []Entry
	PausedAction  bool  // undo of an action taken while paused
	Files         int   // items that write a file
	Deletes       int   // items that delete a path
	Bytes         int64 // size of the content to write
}

// Planner builds the plans of one workspace.
type Planner struct {
	Meta *store.Meta
	// Unsupported are the folders of the unsupported subtrees (spec 6.3),
	// workspace-relative; nothing in them is ever a plan item.
	Unsupported []string
	// BaselineSeq is a seq by which the initial ingest had stored every
	// in-scope file, 0 when unknown. Undo deletes a file that has no
	// earlier version only for an action that started after it.
	BaselineSeq int64
}

// PausedAction is an action taken while paused, which has no versions.
type PausedAction struct {
	Paths       []string // the files the action touched
	PausedSeq   int64    // the last seq before the pause
	ResumedSeq  int64    // the last seq when the reconcile scan at resume ended
	StartedAtMS int64
}

// CheckpointOptions narrow a restore to a checkpoint.
type CheckpointOptions struct {
	Subtree string // workspace-relative folder or file, "" for the workspace
	Exact   bool   // also delete files created after the checkpoint
}

var errTODO = errors.New("not implemented")

// File plans the restore of one path to the version versionID.
func (p *Planner) File(ctx context.Context, versionID int64) (Plan, error) { return Plan{}, errTODO }

// UndoAction plans the undo of the action that holds versionIDs (section
// 5.7.2). paths narrows it to selected files of the action.
func (p *Planner) UndoAction(ctx context.Context, versionIDs []int64, paths []string) (Plan, error) {
	return Plan{}, errTODO
}

// UndoPausedAction plans the undo of an action taken while paused.
func (p *Planner) UndoPausedAction(ctx context.Context, a PausedAction) (Plan, error) {
	return Plan{}, errTODO
}

// Checkpoint plans a restore to the checkpoint id (section 5.7.3).
func (p *Planner) Checkpoint(ctx context.Context, id int64, o CheckpointOptions) (Plan, error) {
	return Plan{}, errTODO
}

// ToCopy plans writing the version versionID to the path dest, which must not
// exist (P1-FR-64).
func (p *Planner) ToCopy(ctx context.Context, versionID int64, dest string) (Plan, error) {
	return Plan{}, errTODO
}
