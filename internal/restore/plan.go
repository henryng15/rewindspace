// Package restore plans restores (docs/phases/phase-1-workspace-protection.md
// section 5.7) and applies them. A plan builder only reads the store and the
// workspace; the apply engine (apply.go) is what changes workspace files.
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
	KindUndo       Kind = "restore_undo" // Undo restore (section 5.7.8)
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
	// Undoes is the restore that an Undo restore plan undoes; the journal
	// closes it as rolled back, when it is failed, as the apply starts.
	Undoes int64
	// Rewrite: the apply writes again from the store every item that
	// already holds its target, as after a sync error (the undo of a
	// failed restore, section 5.7.8).
	Rewrite bool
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

// check looks at what is at rel now, following no link. fi is nil when
// there is nothing or it was not looked at; refused, why rel cannot be written; uncovered, why what
// is there cannot be captured.
func (b *builder) check(rel string) (fi fs.FileInfo, refused, uncovered Reason) {
	if !fs.ValidPath(rel) || rel == "." {
		return nil, BadPath, ""
	}
	if slices.ContainsFunc(b.p.Unsupported, func(dir string) bool { return under(rel, dir) }) {
		return nil, UnsupportedFilesystem, ""
	}
	full := b.root
	segs := strings.Split(rel, "/")
	for i, seg := range segs {
		full = filepath.Join(full, seg)
		var err error
		fi, err = os.Lstat(full)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, "", ""
		case err != nil:
			return nil, CannotCheck, ""
		case i < len(segs)-1 && !fi.IsDir():
			// A link here would take the write out of the workspace.
			return nil, ParentNotDirectory, ""
		}
	}
	switch mode := fi.Mode(); {
	case mode.IsDir():
		return fi, IsDirectory, ""
	case !mode.IsRegular() && mode&fs.ModeSymlink == 0:
		return fi, NotAFile, ""
	}
	switch b.scope.Decide(rel, false).Class {
	case capture.InScope:
	case capture.ExcludedSecret:
		return fi, "", SecretFile
	default:
		return fi, "", Excluded
	}
	if fi.Mode().IsRegular() {
		if fi.Size() > b.maxSize {
			return fi, "", OverSize
		}
		switch err := unix.Access(full, unix.R_OK); {
		case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
			return fi, PermissionDenied, ""
		case err != nil:
			return fi, CannotCheck, ""
		}
	}
	return fi, "", ""
}

// diskState is the state of what is at rel now, a file or a link.
func (b *builder) diskState(rel string, fi fs.FileInfo) (State, Reason) {
	if b.p.Objects == nil {
		return State{}, CannotCheck
	}
	// A read can find the file just changed; a few tries get past that.
	for try := 0; try < 3; try++ {
		var res capture.ReadResult
		var target string
		var err error
		link := fi.Mode()&fs.ModeSymlink != 0
		if link {
			target, res, err = capture.ReadLink(b.root, rel)
		} else {
			res, err = capture.ReadFile(b.root, rel, b.p.Objects.ObjectID)
		}
		if err == nil && link && res.Status == capture.ReadDone {
			res.ID, err = b.p.Objects.ObjectID(strings.NewReader(target))
		}
		switch {
		case err != nil:
			return State{}, CannotCheck
		case res.Status == capture.ReadDone:
			return State{Symlink: link, Object: res.ID}, ""
		case res.Status == capture.ReadDenied:
			return State{}, PermissionDenied
		}
		time.Sleep(10 * time.Millisecond)
	}
	return State{}, CannotCheck
}

// unchanged says that there is nothing to restore: the newest version of
// the path is the target, and the disk still has its type, size, mode and
// mtime.
func unchanged(target *Version, now store.HistoryRow, fi fs.FileInfo) bool {
	if target == nil || fi == nil || now.Object != target.Object || uint32(now.Mode) != uint32(target.Mode) {
		return false
	}
	link := fi.Mode()&fs.ModeSymlink != 0
	return link == target.Symlink && link == (now.Kind == store.VersionSymlink) &&
		fi.Size() == now.Size && fi.ModTime().UnixNano() == now.MtimeNS &&
		(link || fi.Mode().Perm() == fs.FileMode(now.Mode).Perm())
}

// change is one path to put into the plan.
type change struct {
	path     string
	target   *Version
	expected State
	// fromDisk: what cannot be captured is expected as it is on disk (spec
	// section 4.2). Else expected is what an action recorded, and a path
	// that no longer has it is refused.
	fromDisk bool
	// now, when set, is the newest durable row: the path is left out when
	// it is unchanged.
	now *store.HistoryRow
}

// add puts the restore of one path into the plan, or says why it cannot.
func (b *builder) add(c change) {
	fi, refused, uncovered := b.check(c.path)
	if refused == "" && uncovered != "" {
		disk, why := b.diskState(c.path, fi)
		switch {
		case why != "":
			refused = why
		case c.fromDisk:
			c.expected = disk
		case disk != c.expected:
			refused = ChangedSince
		}
	}
	if refused != "" {
		b.refuse(c.path, refused)
		return
	}
	if c.now != nil && unchanged(c.target, *c.now, fi) {
		return
	}
	b.plan.Items = append(b.plan.Items, Item{Path: c.path, Target: c.target, Expected: c.expected})
	if uncovered != "" {
		b.plan.Uncovered = append(b.plan.Uncovered, Entry{c.path, uncovered})
	}
}

// finish drops the deletes that go with a path left as it is, a file that
// became a folder or the reverse: alone they would leave neither side.
// unselected are paths of the action that the plan was not asked for, which
// are left as they are too. It then counts the items.
func (b *builder) finish(unselected ...string) Plan {
	refused := slices.Clone(b.plan.NotRestorable)
	for _, rel := range unselected {
		refused = append(refused, Entry{Path: rel})
	}
	b.plan.Items = slices.DeleteFunc(b.plan.Items, func(it Item) bool {
		swap := it.Target == nil && slices.ContainsFunc(refused, func(e Entry) bool {
			return e.Path != it.Path && (under(e.Path, it.Path) || under(it.Path, e.Path))
		})
		if swap {
			b.refuse(it.Path, FileFolderSwap)
			b.plan.Uncovered = slices.DeleteFunc(b.plan.Uncovered, func(e Entry) bool { return e.Path == it.Path })
		}
		return swap
	})
	slices.SortFunc(b.plan.NotRestorable, func(x, y Entry) int { return strings.Compare(x.Path, y.Path) })
	for _, it := range b.plan.Items {
		if it.Target == nil {
			b.plan.Deletes++
			continue
		}
		b.plan.Files++
		b.plan.Bytes += it.Target.Size
	}
	return b.plan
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
	if why != "" {
		b.refuse(h.Path, why)
	} else {
		now, _ := current(h.Rows) // row itself is durable
		b.add(change{path: h.Path, target: target, expected: now, fromDisk: true})
	}
	return b.finish(), nil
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
	loaded := map[int64]store.HistoryRow{} // every row of the touched paths
	for _, id := range versionIDs {
		row, ok := loaded[id]
		if !ok {
			var h store.PathHistory
			if h, row, err = p.version(ctx, id); err != nil {
				return Plan{}, err
			}
			touched[h.Path] = h
			for _, r := range h.Rows {
				loaded[r.ID] = r
			}
		}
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
		case before > 0 && h.Rows[first].CapturedAtMS < b.cutoffMS:
			why = HistoryExpired
		case before > 0:
			target, why = wanted(h.Rows[before-1])
		}
		if why == "" && target == nil {
			// The undo deletes the file, so it must be proven that there
			// was none when the action started.
			gap := slices.ContainsFunc(gaps, func(g store.Gap) bool {
				return under(rel, g.Scope) && g.FromMS <= endMS && (g.ToMS == 0 || g.ToMS >= startMS)
			})
			if before == 0 && !intact(h) || p.CompleteSince == 0 || startSeq <= p.CompleteSince || gap {
				why = AbsenceUnknown
			}
		}
		if why != "" {
			b.refuse(rel, why)
			continue
		}
		b.add(change{path: rel, target: target, expected: after})
	}
	var unselected []string
	for rel := range touched {
		if !slices.Contains(selected, rel) {
			unselected = append(unselected, rel)
		}
	}
	return b.finish(unselected...), nil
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
		resumed := h.Rows[upTo(h.Rows, a.ResumedSeq)-1]
		expected, ok := state(resumed)
		if why == "" && !ok {
			why = MissedVersion
		}
		if why != "" {
			b.refuse(rel, why)
			continue
		}
		b.add(change{path: rel, target: target, expected: expected, now: &resumed})
	}
	return b.finish(), nil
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
	err = p.Meta.Histories(ctx, o.Subtree, func(h store.PathHistory) error {
		n := upTo(h.Rows, cp.Seq)
		existed := n > 0 && h.Rows[n-1].Kind != store.VersionTombstone
		newest := h.Rows[len(h.Rows)-1]
		switch {
		case !existed && (!o.Exact || newest.Kind == store.VersionTombstone):
			return nil // not there then, and kept or not there now
		case slices.ContainsFunc(gaps, func(g store.Gap) bool { return under(h.Path, g.Scope) }):
			b.refuse(h.Path, GapAtCheckpoint)
			return nil
		case !existed && newest.Kind == store.VersionMissed:
			b.refuse(h.Path, MissedVersion)
			return nil
		case !existed && (!cp.BarrierOK || p.CompleteSince == 0 || cp.Seq < p.CompleteSince || n == 0 && !intact(h)):
			b.refuse(h.Path, AbsenceUnknown)
			return nil
		}
		var target *Version
		var why Reason
		if existed {
			target, why = wanted(h.Rows[n-1])
		}
		now, known := current(h.Rows)
		if why == "" && !known {
			why = MissedVersion
		}
		if why != "" {
			b.refuse(h.Path, why)
			return nil
		}
		c := change{path: h.Path, target: target, expected: now, fromDisk: true}
		if newest.Kind != store.VersionMissed {
			c.now = &newest
		}
		b.add(c)
		return nil
	})
	if err != nil {
		return Plan{}, err
	}
	return b.finish(), nil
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
		return b.finish(), nil
	}
	if fi, _, _ := b.check(dest); fi != nil {
		b.refuse(dest, DestinationExists)
		return b.finish(), nil
	}
	b.add(change{path: dest, target: target, expected: State{Absent: true}})
	return b.finish(), nil
}

// UndoRestore plans the undo of restore id, committed or failed (Undo
// restore, spec section 4.3 step 6, section 5.7.8). Every item whose
// pre-restore checkpoint captured a state other than the restore's target
// goes back to that copy, or is deleted when the path was absent, with the
// restore's target as the expected state: the conflict check of the apply
// skips anything changed since. An item the checkpoint did not capture is
// not restorable, with the checkpoint's reason. The undo of a failed restore writes again from the store the
// items that hold their copy already, since a rollback whose sync failed
// may have left them only in the page cache (section 5.7.7).
func (p *Planner) UndoRestore(ctx context.Context, id int64) (Plan, error) {
	rec, err := (&MetaJournal{Meta: p.Meta}).Load(ctx, id)
	if err != nil {
		return Plan{}, err
	}
	if rec.State != store.RestoreCommitted && rec.State != store.RestoreFailed {
		return Plan{}, fmt.Errorf("restore plan: restore %d: %w", id, store.ErrRestoreNotUndoable)
	}
	// GC may have removed the copies of a finished restore once its
	// pre-restore checkpoint is past retention; it does not run while
	// one is failed (section 5.8).
	if rec.State == store.RestoreCommitted && !store.CheckpointKept(rec.CreatedAtMS, time.Now()) {
		return Plan{}, fmt.Errorf("restore plan: restore %d is past its checkpoint retention", id)
	}
	b, err := p.builder(ctx, KindUndo)
	if err != nil {
		return Plan{}, err
	}
	b.plan.Undoes, b.plan.Rewrite = id, rec.State == store.RestoreFailed
	for i, it := range rec.Plan.Items {
		s, want := rec.Pre[i], targetState(it)
		switch {
		case s.Reason != "":
			// No copy: the path is left as it is.
			b.refuse(it.Path, s.Reason)
		case s.State == want:
		case !s.State.Absent && s.Copy == nil:
			b.refuse(it.Path, Corrupt)
		default:
			// The checkpoint proves the path was absent: no delete needs
			// CompleteSince here.
			b.add(change{path: it.Path, target: s.Copy, expected: want})
		}
	}
	return b.finish(), nil
}
