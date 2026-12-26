// Package restore plans restores (docs/phases/phase-1-workspace-protection.md
// section 5.7). A plan only reads the store and stats the workspace: nothing
// here writes, renames or deletes a workspace file.
package restore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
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
	ChangedSince          Reason = "changed_since"    // changed, and what is there cannot be captured
	FileFolderSwap        Reason = "file_folder_swap" // a delete that goes with a path left as it is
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
	// Objects gives the id of what is on disk, for an item whose current
	// content cannot be captured. It only hashes; nothing is stored.
	Objects *store.ObjectStore
	// CompleteSince is a seq since which every file of the workspace has
	// been stored: the initial ingest had ended, and no exclude rule,
	// secret answer or size limit has kept a file out since. The store
	// keeps no record of that, so with 0, unknown, no plan deletes a file
	// on the grounds that it did not exist. An undo needs an action that
	// started after it, a checkpoint one taken at or after it.
	CompleteSince int64
}

// PausedAction is an action taken while paused, which has no versions.
type PausedAction struct {
	Paths      []string // the files the action touched
	PausedSeq  int64    // the last seq before the pause
	ResumedSeq int64    // the last seq when the reconcile scan at resume ended
}

// CheckpointOptions narrow a restore to a checkpoint.
type CheckpointOptions struct {
	Subtree string // workspace-relative folder or file, "" for the workspace
	Exact   bool   // also delete files created after the checkpoint
}

// builder is one plan in the making, with what it needs of the workspace.
type builder struct {
	p       *Planner
	plan    Plan
	root    string
	scope   *capture.Scope
	maxSize int64
	// cutoffMS: a version whose successor was captured before it may have
	// been removed by GC (section 5.8).
	cutoffMS int64
}

func (p *Planner) builder(ctx context.Context, kind Kind) (*builder, error) {
	info, ok, err := p.Meta.Workspace(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("restore plan: the workspace database has no root")
	}
	if fi, err := os.Stat(info.Root); err != nil {
		return nil, fmt.Errorf("restore plan: workspace root: %w", err)
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("restore plan: workspace root %s is not a directory", info.Root)
	}
	s, err := p.Meta.Settings(ctx)
	if err != nil {
		return nil, err
	}
	scope, err := capture.NewScope(os.DirFS(info.Root), s.Exclude, info.ProtectSecrets, s.ProtectGitDir)
	if err != nil {
		return nil, fmt.Errorf("restore plan: %w", err)
	}
	return &builder{p: p, plan: Plan{Kind: kind}, root: info.Root, scope: scope, maxSize: s.MaxFileSizeMiB << 20,
		cutoffMS: time.Now().Add(-time.Duration(s.RetentionDays) * 24 * time.Hour).UnixMilli()}, nil
}

func (b *builder) refuse(rel string, why Reason) {
	b.plan.NotRestorable = append(b.plan.NotRestorable, Entry{rel, why})
}

// under reports whether rel is dir or in it; "" and "." are the workspace.
func under(rel, dir string) bool {
	return dir == "" || dir == "." || rel == dir || strings.HasPrefix(rel, dir+"/")
}

// check looks at what is at rel now, following no link. exists says whether
// there is anything; refused, why rel cannot be written; uncovered, why what
// is there cannot be captured.
func (b *builder) check(rel string) (exists bool, refused, uncovered Reason) {
	if !fs.ValidPath(rel) || rel == "." {
		return false, BadPath, ""
	}
	if slices.ContainsFunc(b.p.Unsupported, func(dir string) bool { return under(rel, dir) }) {
		return false, UnsupportedFilesystem, ""
	}
	full := b.root
	segs := strings.Split(rel, "/")
	var fi fs.FileInfo
	for i, seg := range segs {
		full = filepath.Join(full, seg)
		var err error
		fi, err = os.Lstat(full)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, "", ""
		case err != nil:
			return false, CannotCheck, ""
		case i < len(segs)-1 && !fi.IsDir():
			// A link here would take the write out of the workspace.
			return false, ParentNotDirectory, ""
		}
	}
	switch mode := fi.Mode(); {
	case mode.IsDir():
		return true, IsDirectory, ""
	case !mode.IsRegular() && mode&fs.ModeSymlink == 0:
		return true, NotAFile, ""
	}
	switch b.scope.Decide(rel, false).Class {
	case capture.InScope:
	case capture.ExcludedSecret:
		return true, "", SecretFile
	default:
		return true, "", Excluded
	}
	if fi.Mode().IsRegular() {
		if fi.Size() > b.maxSize {
			return true, "", OverSize
		}
		switch err := unix.Access(full, unix.R_OK); {
		case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
			return true, "", PermissionDenied
		case err != nil:
			return true, CannotCheck, ""
		}
	}
	return true, "", ""
}

// add puts the restore of rel into the plan, or says why it cannot.
func (b *builder) add(rel string, target *Version, expected State) {
	_, refused, uncovered := b.check(rel)
	if refused != "" {
		b.refuse(rel, refused)
		return
	}
	b.plan.Items = append(b.plan.Items, Item{Path: rel, Target: target, Expected: expected})
	if uncovered != "" {
		b.plan.Uncovered = append(b.plan.Uncovered, Entry{rel, uncovered})
	}
	if target == nil {
		b.plan.Deletes++
		return
	}
	b.plan.Files++
	b.plan.Bytes += target.Size
}

// wanted is the target that restores row r.
func wanted(r store.HistoryRow) (*Version, Reason) {
	switch {
	case r.Kind == store.VersionTombstone:
		return nil, ""
	case r.Kind == store.VersionMissed:
		return nil, MissedVersion
	case !r.Readable:
		return nil, Corrupt
	}
	return &Version{ID: r.ID, Symlink: r.Kind == store.VersionSymlink, Object: r.Object,
		Size: r.Size, Mode: r.Mode, MtimeNS: r.MtimeNS}, ""
}

// state is the state row r recorded; ok is false for a missed marker.
func state(r store.HistoryRow) (State, bool) {
	switch r.Kind {
	case store.VersionTombstone:
		return State{Absent: true}, true
	case store.VersionMissed:
		return State{}, false
	}
	return State{Symlink: r.Kind == store.VersionSymlink, Object: r.Object}, true
}

// current is the state of the newest durable version of rows.
func current(rows []store.HistoryRow) (State, bool) {
	for _, r := range slices.Backward(rows) {
		if s, ok := state(r); ok {
			return s, true
		}
	}
	return State{}, false
}

// upTo is the number of rows with a seq up to seq.
func upTo(rows []store.HistoryRow, seq int64) int {
	n := 0
	for n < len(rows) && rows[n].Seq <= seq {
		n++
	}
	return n
}

// intact says that no row of h was ever removed or lost before its first.
func intact(h store.PathHistory) bool { return h.Rows[0].Seq == h.FirstSeenSeq }

// version returns the history of the path of the versions row id and the row.
func (p *Planner) version(ctx context.Context, id int64) (store.PathHistory, store.HistoryRow, error) {
	rel, ok, err := p.Meta.VersionPath(ctx, id)
	if err == nil && ok {
		var h store.PathHistory
		if h, ok, err = p.Meta.History(ctx, rel); err == nil && ok {
			if i := slices.IndexFunc(h.Rows, func(r store.HistoryRow) bool { return r.ID == id }); i >= 0 {
				return h, h.Rows[i], nil
			}
		}
	}
	if err == nil {
		err = fmt.Errorf("restore plan: no version %d", id)
	}
	return store.PathHistory{}, store.HistoryRow{}, err
}

// File plans the restore of one path to the version versionID.
func (p *Planner) File(ctx context.Context, versionID int64) (Plan, error) {
	b, err := p.builder(ctx, KindFile)
	if err != nil {
		return Plan{}, err
	}
	h, row, err := p.version(ctx, versionID)
	if err != nil {
		return Plan{}, err
	}
	target, why := wanted(row)
	now, ok := current(h.Rows)
	switch {
	case why != "":
		b.refuse(h.Path, why)
	case !ok:
		b.refuse(h.Path, MissedVersion)
	default:
		b.add(h.Path, target, now)
	}
	return b.plan, nil
}

// UndoAction plans the undo of the action that holds versionIDs (section
// 5.7.2). paths narrows it to selected files of the action.
func (p *Planner) UndoAction(ctx context.Context, versionIDs []int64, paths []string) (Plan, error) {
	if len(versionIDs) == 0 {
		return Plan{}, errors.New("restore plan: the action has no versions")
	}
	kind := KindActionUndo
	if paths != nil {
		kind = KindSelection
	}
	b, err := p.builder(ctx, kind)
	if err != nil {
		return Plan{}, err
	}
	inAction := map[int64]bool{}
	for _, id := range versionIDs {
		inAction[id] = true
	}
	touched := map[string]store.PathHistory{}
	var startSeq, startMS, endMS int64
	for id := range inAction {
		h, row, err := p.version(ctx, id)
		if err != nil {
			return Plan{}, err
		}
		touched[h.Path] = h
		if startSeq == 0 || row.Seq < startSeq {
			startSeq = row.Seq
		}
		if startMS == 0 || row.CapturedAtMS < startMS {
			startMS = row.CapturedAtMS
		}
		endMS = max(endMS, row.CapturedAtMS)
	}
	selected := slices.Sorted(maps.Keys(touched))
	if paths != nil {
		selected = slices.Compact(slices.Sorted(slices.Values(paths)))
		for _, rel := range selected {
			if _, ok := touched[rel]; !ok {
				return Plan{}, fmt.Errorf("restore plan: %q is not a path of the action", rel)
			}
		}
	}
	gaps, err := p.Meta.Gaps(ctx)
	if err != nil {
		return Plan{}, err
	}
	for _, rel := range selected {
		h := touched[rel]
		first := slices.IndexFunc(h.Rows, func(r store.HistoryRow) bool { return inAction[r.ID] })
		last := first
		for i, r := range h.Rows {
			if inAction[r.ID] {
				last = i
			}
		}
		// Another action's version since this one started would be undone
		// with it (issue #136, and combined commands).
		before := upTo(h.Rows, startSeq-1)
		if slices.ContainsFunc(h.Rows[before:last+1], func(r store.HistoryRow) bool { return !inAction[r.ID] }) {
			b.refuse(rel, OtherActionBetween)
			continue
		}
		after, ok := state(h.Rows[last])
		if !ok {
			b.refuse(rel, MissedVersion)
			continue
		}
		var target *Version
		var why Reason
		switch {
		case before == 0:
			// The undo deletes the file, so it must be proven new.
			gap := slices.ContainsFunc(gaps, func(g store.Gap) bool {
				return under(rel, g.Scope) && g.FromMS <= endMS && (g.ToMS == 0 || g.ToMS >= startMS)
			})
			if !intact(h) || p.CompleteSince == 0 || startSeq <= p.CompleteSince || gap {
				why = AbsenceUnknown
			}
		case h.Rows[first].CapturedAtMS < b.cutoffMS:
			why = HistoryExpired
		default:
			target, why = wanted(h.Rows[before-1])
		}
		if why != "" {
			b.refuse(rel, why)
			continue
		}
		b.add(rel, target, after)
	}
	return b.plan, nil
}

// UndoPausedAction plans the undo of an action taken while paused: every
// path goes back to its copy from before the pause.
func (p *Planner) UndoPausedAction(ctx context.Context, a PausedAction) (Plan, error) {
	if a.ResumedSeq < a.PausedSeq {
		return Plan{}, errors.New("restore plan: the reconcile scan of the resume has not ended")
	}
	b, err := p.builder(ctx, KindActionUndo)
	if err != nil {
		return Plan{}, err
	}
	b.plan.PausedAction = true
	for _, rel := range slices.Compact(slices.Sorted(slices.Values(a.Paths))) {
		h, _, err := p.Meta.History(ctx, rel)
		if err != nil {
			return Plan{}, err
		}
		n := upTo(h.Rows, a.PausedSeq)
		if n == 0 || h.Rows[n-1].Kind == store.VersionTombstone {
			b.refuse(rel, NoCopyBeforePause)
			continue
		}
		if n < len(h.Rows) && h.Rows[n].CapturedAtMS < b.cutoffMS {
			b.refuse(rel, HistoryExpired)
			continue
		}
		target, why := wanted(h.Rows[n-1])
		expected, ok := state(h.Rows[upTo(h.Rows, a.ResumedSeq)-1])
		if why == "" && !ok {
			why = MissedVersion
		}
		if why != "" {
			b.refuse(rel, why)
			continue
		}
		b.add(rel, target, expected)
	}
	return b.plan, nil
}

// Checkpoint plans a restore to the checkpoint id (section 5.7.3).
func (p *Planner) Checkpoint(ctx context.Context, id int64, o CheckpointOptions) (Plan, error) {
	if o.Subtree != "" && !fs.ValidPath(o.Subtree) {
		return Plan{}, fmt.Errorf("restore plan: bad subtree %q", o.Subtree)
	}
	b, err := p.builder(ctx, KindCheckpoint)
	if err != nil {
		return Plan{}, err
	}
	cp, ok, err := p.Meta.Checkpoint(ctx, id)
	if err != nil {
		return Plan{}, err
	}
	if !ok {
		return Plan{}, fmt.Errorf("restore plan: no checkpoint %d", id)
	}
	if !store.CheckpointKept(cp.AtMS, time.Now()) {
		return Plan{}, fmt.Errorf("restore plan: checkpoint %d is past its retention", id)
	}
	var gaps []store.Gap
	if !cp.BarrierOK {
		all, err := p.Meta.Gaps(ctx)
		if err != nil {
			return Plan{}, err
		}
		for _, g := range all {
			if g.FromMS <= cp.AtMS && (g.ToMS == 0 || g.ToMS >= cp.AtMS) {
				gaps = append(gaps, g)
			}
		}
	}
	histories, err := p.Meta.Histories(ctx)
	if err != nil {
		return Plan{}, err
	}
	for _, h := range histories {
		if !under(h.Path, o.Subtree) {
			continue
		}
		n := upTo(h.Rows, cp.Seq)
		existed := n > 0 && h.Rows[n-1].Kind != store.VersionTombstone
		now, known := current(h.Rows)
		switch {
		case !existed && (n == len(h.Rows) || !o.Exact || known && now.Absent):
			continue // not there then, and not there now or kept
		case slices.ContainsFunc(gaps, func(g store.Gap) bool { return under(h.Path, g.Scope) }):
			b.refuse(h.Path, GapAtCheckpoint)
			continue
		case n == 0 && (!cp.BarrierOK || !intact(h)):
			b.refuse(h.Path, AbsenceUnknown)
			continue
		}
		var target *Version
		var why Reason
		if existed {
			target, why = wanted(h.Rows[n-1])
		}
		if why == "" && !known {
			why = MissedVersion
		}
		if why != "" {
			b.refuse(h.Path, why)
			continue
		}
		b.add(h.Path, target, now)
	}
	return b.plan, nil
}

// ToCopy plans writing the version versionID to the path dest, which must not
// exist (P1-FR-64).
func (p *Planner) ToCopy(ctx context.Context, versionID int64, dest string) (Plan, error) {
	b, err := p.builder(ctx, KindToCopy)
	if err != nil {
		return Plan{}, err
	}
	h, row, err := p.version(ctx, versionID)
	if err != nil {
		return Plan{}, err
	}
	if row.Kind == store.VersionTombstone {
		return Plan{}, fmt.Errorf("restore plan: version %d of %q is a deletion, with no content to copy", versionID, h.Path)
	}
	target, why := wanted(row)
	if why != "" {
		b.refuse(h.Path, why)
		return b.plan, nil
	}
	if exists, _, _ := b.check(dest); exists {
		b.refuse(dest, DestinationExists)
		return b.plan, nil
	}
	b.add(dest, target, State{Absent: true})
	return b.plan, nil
}
