// Package restore plans restores (docs/phases/phase-1-workspace-protection.md
// section 5.7) and applies them. A plan builder only reads the store and the
// workspace; the apply engine (apply.go) is what changes workspace files.
package restore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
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
	OverSize   Reason = "over_size"
	SecretFile Reason = "secret_file"
	Excluded   Reason = "excluded"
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
	PermissionDenied      Reason = "permission_denied"
	BadPath               Reason = "bad_path"
	DestinationExists     Reason = "destination_exists"
	ChangedSince          Reason = "changed_since"    // changed, and what is there cannot be captured
	FileFolderSwap        Reason = "file_folder_swap" // a delete that goes with a path left as it is
	// NameCollision: macOS treats the path and another name, of another
	// target or on disk, as one file (G7).
	NameCollision Reason = "name_collision"
	// GitObjectsUnprotected: some Git objects cannot be hard-linked into
	// the store (status cause git_objects_unprotected, spec 1.5), so the
	// objects folder of a Git directory may not be restored in full.
	GitObjectsUnprotected Reason = "git_objects_unprotected"
)

// ErrInvalid is a plan asked of something that does not exist or does not
// fit the kind: an unknown version, action or checkpoint, a path that is
// not the action's, a checkpoint or restore past its retention. The
// restore.plan and restore.undo IPC methods return it as invalid params.
var ErrInvalid = errors.New("restore plan: invalid request")

// Version is the content a plan item restores.
type Version struct {
	ID                  int64
	Symlink             bool
	Object              [32]byte
	Size, Mode, MtimeNS int64
	// GitLink: the content is the hard link at the item's path in the
	// gitlinks folder (Planner.GitLinks, spec 1.5), not a stored object;
	// Object is its id, taken when the plan was made (T1.4.8).
	GitLink bool
	// Link is the name of that link in the gitlinks folder when it is not
	// the item's path: a link kept in .gone/ (T1.4.8 review).
	Link string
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
	// GitLinks is the gitlinks folder of the workspace store, which holds a
	// hard link to each Git object file (spec 1.5, T1.2.14); "" for none.
	GitLinks string
	// GitObjectsUnprotected: Git objects cannot all be hard-linked now
	// (status cause git_objects_unprotected).
	GitObjectsUnprotected bool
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
	// ctx ends the reads of the disk state too.
	ctx     context.Context
	p       *Planner
	plan    Plan
	root    string
	scope   *capture.Scope
	maxSize int64
	// cutoffMS: a version whose successor was captured before it may have
	// been removed by GC (section 5.8).
	cutoffMS int64
	names    dirNames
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
	return &builder{ctx: ctx, p: p, plan: Plan{Kind: kind}, root: info.Root, scope: scope, maxSize: s.MaxFileSizeMiB << 20,
		cutoffMS: cutoff(s), names: dirNames{}}, nil
}

// cutoff is the capture time before which a version whose successor was
// captured may have been removed by GC (section 5.8).
func cutoff(s store.Settings) int64 {
	return time.Now().Add(-time.Duration(s.RetentionDays) * 24 * time.Hour).UnixMilli()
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
			// A folder above it may be there under another name.
			return nil, b.nameReason(rel), ""
		case err != nil:
			return nil, CannotCheck, ""
		case i < len(segs)-1 && !fi.IsDir():
			// A link here would take the write out of the workspace.
			return nil, ParentNotDirectory, ""
		}
	}
	if why := b.nameReason(rel); why != "" {
		return fi, why, ""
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

// nameReason says why rel cannot be written for how its name, or that of a
// folder above it, is stored.
func (b *builder) nameReason(rel string) Reason {
	switch other, err := b.names.respelled(b.root, rel); {
	case err != nil:
		return CannotCheck
	case other:
		return NameCollision
	}
	return ""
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
			res, err = capture.ReadFile(b.root, rel, func(r io.Reader) ([32]byte, error) {
				return b.p.Objects.ObjectID(cancelable{b.ctx, r})
			})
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
	// why, when set, refuses the path unless it is unchanged.
	why Reason
}

// add puts the restore of one path into the plan, or says why it cannot.
func (b *builder) add(c change) {
	fi, refused, uncovered := b.check(c.path)
	// Before any read of the content: an unchanged path is not hashed, and
	// a corrupt copy of what is on disk does not matter.
	if refused == "" && c.now != nil && unchanged(c.target, *c.now, fi) {
		return
	}
	if c.why != "" {
		b.refuse(c.path, c.why)
		return
	}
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
	b.plan.Items = append(b.plan.Items, Item{Path: c.path, Target: c.target, Expected: c.expected})
	if uncovered != "" {
		b.plan.Uncovered = append(b.plan.Uncovered, Entry{c.path, uncovered})
	}
}

// finish drops the items that are one file with another path of the plan,
// and the deletes that go with a path left as it is, a file that
// became a folder or the reverse: alone they would leave neither side.
// unselected are paths of the action that the plan was not asked for, which
// are left as they are too. It then counts the items.
func (b *builder) finish(unselected ...string) Plan {
	var paths []string
	for _, it := range b.plan.Items {
		paths = append(paths, it.Path)
	}
	for _, e := range b.plan.NotRestorable {
		paths = append(paths, e.Path)
	}
	clash := collisions(b.root, paths)
	dropped := map[string]bool{} // items that became not restorable
	b.plan.Items = slices.DeleteFunc(b.plan.Items, func(it Item) bool {
		if clash[it.Path] {
			b.refuse(it.Path, NameCollision)
			dropped[it.Path] = true
		}
		return clash[it.Path]
	})
	refused := slices.Clone(b.plan.NotRestorable)
	for _, rel := range unselected {
		refused = append(refused, Entry{Path: rel})
	}
	// left holds the paths left as they are, in order: those below a
	// path follow path+"/", and those above it are its prefixes. A delete
	// is never of "" or ".", which check refuses.
	left := make([]string, len(refused))
	for i, e := range refused {
		left[i] = e.Path
	}
	slices.Sort(left)
	has := func(rel string) bool {
		_, found := slices.BinarySearch(left, rel)
		return found
	}
	b.plan.Items = slices.DeleteFunc(b.plan.Items, func(it Item) bool {
		if it.Target != nil {
			return false
		}
		below := it.Path + "/"
		i, _ := slices.BinarySearch(left, below)
		swap := has("") || has(".") || i < len(left) && strings.HasPrefix(left[i], below)
		for j := 0; !swap && j < len(it.Path); j++ {
			swap = it.Path[j] == '/' && has(it.Path[:j])
		}
		if swap {
			b.refuse(it.Path, FileFolderSwap)
			dropped[it.Path] = true
		}
		return swap
	})
	b.plan.Uncovered = slices.DeleteFunc(b.plan.Uncovered, func(e Entry) bool { return dropped[e.Path] })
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

// finishGit adds the Git objects of the plan (gitObjects), under subtree,
// then finishes it as finish does, and lists the objects folder of each
// Git directory the plan writes in as not restorable while Git objects
// are unprotected.
func (b *builder) finishGit(subtree string, unselected ...string) (Plan, error) {
	unprotected, err := b.gitObjects(subtree)
	if err != nil {
		return Plan{}, err
	}
	p := b.finish(unselected...)
	for _, dir := range unprotected {
		p.NotRestorable = append(p.NotRestorable, Entry{dir + "/objects", GitObjectsUnprotected})
	}
	slices.SortFunc(p.NotRestorable, func(x, y Entry) int { return strings.Compare(x.Path, y.Path) })
	return p, nil
}

// gitObjects adds to the plan the Git object files of each Git directory
// that it writes a file in (section 5.7.5, Git objects, T1.4.8): every
// file linked under <dir>/objects/ in gitlinks/, and under subtree, that
// is missing from the workspace, written from its link. An object file
// that exists is never an item: an object's name is its content. The Git
// directory of a written path is the deepest one that holds it, of the
// root .git and those with links. It returns those Git directories when
// Git objects are unprotected.
func (b *builder) gitObjects(subtree string) ([]string, error) {
	var written []string
	for _, it := range b.plan.Items {
		if it.Target != nil && strings.HasPrefix(it.Path, ".git/") {
			written = append(written, it.Path)
		}
	}
	if len(written) == 0 {
		return nil, nil
	}
	links, err := b.gitLinks()
	if err != nil {
		return nil, err
	}
	covered := map[string]bool{}
	for _, rel := range written {
		best := ".git"
		for dir := range links {
			if len(dir) > len(best) && under(rel, dir) {
				best = dir
			}
		}
		covered[best] = true
	}
	taken := map[string]bool{}
	for _, it := range b.plan.Items {
		taken[it.Path] = true
	}
	for _, e := range b.plan.NotRestorable {
		taken[e.Path] = true
	}
	var unprotected []string
	for _, dir := range slices.Sorted(maps.Keys(covered)) {
		if b.p.GitObjectsUnprotected {
			unprotected = append(unprotected, dir)
		}
		for _, l := range links[dir] {
			rel := l.rel
			if taken[rel] || !under(rel, subtree) {
				continue
			}
			if c := b.scope.Decide(rel, false).Class; c != capture.GitObjects && c != capture.InScope {
				continue
			}
			fi, refused, _ := b.check(rel)
			switch {
			case fi != nil:
				continue // there: never touched
			case refused != "":
				b.refuse(rel, refused)
				continue
			}
			v, err := b.linkVersion(rel, l.name)
			if err != nil {
				if b.ctx.Err() != nil {
					return nil, b.ctx.Err()
				}
				b.refuse(rel, CannotCheck)
				continue
			}
			b.plan.Items = append(b.plan.Items, Item{Path: rel, Target: v, Expected: State{Absent: true}})
		}
	}
	slices.SortFunc(b.plan.Items, func(x, y Item) int { return strings.Compare(x.Path, y.Path) })
	return unprotected, nil
}

// gitLink is a Git object file linked in gitlinks/: its workspace path,
// and its name in gitlinks/ when that is not the path (a link in .gone/).
type gitLink struct {
	rel, name string
}

// gitLinks returns the files linked in gitlinks/ by Git directory, each
// list by path, workspace-relative. A link that a release moved to
// gitlinks/.gone/, as <rel>~<inode>, is kept for retention (section 5.8),
// so it is given for its path when no link is in place there: the newest
// of several, by mtime. Temporary names are left out: Git's (tmp_*, a
// quarantine folder incoming-*), the linker's (.tmp-<hex>) and the
// apply's (.rws-tmp-<id>), since each is renamed to a final name whose
// link holds the same file.
func (b *builder) gitLinks() (map[string][]gitLink, error) {
	out := map[string][]gitLink{}
	if b.p.GitLinks == "" {
		return out, nil
	}
	main := map[string]bool{}
	type kept struct {
		name    string
		mtimeNS int64
	}
	released := map[string]kept{}
	err := filepath.WalkDir(b.p.GitLinks, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil && errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case !d.Type().IsRegular():
			return nil
		}
		name, err := filepath.Rel(b.p.GitLinks, p)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		rel, inGone := strings.CutPrefix(name, ".gone/")
		if inGone {
			i := strings.LastIndexByte(rel, '~')
			if i < 0 {
				return nil
			}
			if _, err := strconv.ParseUint(rel[i+1:], 10, 64); err != nil {
				return nil
			}
			rel = rel[:i]
		}
		if !strings.Contains(rel, "/objects/") || gitTemp(rel) {
			return nil
		}
		if !inGone {
			main[rel] = true
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil // gone meanwhile
		}
		if k, ok := released[rel]; !ok || fi.ModTime().UnixNano() > k.mtimeNS {
			released[rel] = kept{name, fi.ModTime().UnixNano()}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("restore plan: Git links: %w", err)
	}
	add := func(l gitLink) {
		dir := l.rel[:strings.LastIndex(l.rel, "/objects/")]
		if dir == ".git" || strings.HasPrefix(dir, ".git/") {
			out[dir] = append(out[dir], l)
		}
	}
	for rel := range main {
		add(gitLink{rel: rel})
	}
	for rel, k := range released {
		if !main[rel] {
			add(gitLink{rel: rel, name: k.name})
		}
	}
	for _, links := range out {
		slices.SortFunc(links, func(x, y gitLink) int { return strings.Compare(x.rel, y.rel) })
	}
	return out, nil
}

// gitTemp reports whether rel, a path in gitlinks/, is a temporary name.
func gitTemp(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		if strings.HasPrefix(seg, "incoming-") {
			return true
		}
	}
	base := path.Base(rel)
	return strings.HasPrefix(base, "tmp_") || strings.Contains(base, ".tmp-") ||
		strings.HasPrefix(base, ".") && strings.Contains(base, ".rws-tmp-")
}

// linkVersion is the target that writes the linked Git object file rel,
// whose link is name in gitlinks/ ("" for rel): its id, size, mode and
// mtime.
func (b *builder) linkVersion(rel, name string) (*Version, error) {
	if b.p.Objects == nil {
		return nil, errors.New("restore plan: no object store to hash a Git object")
	}
	link := name
	if link == "" {
		link = rel
	}
	f, err := os.OpenFile(filepath.Join(b.p.GitLinks, filepath.FromSlash(link)), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// unix.Stat_t, whose mtime has one name on Linux and macOS.
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("restore plan: Git link %s is not a file", rel)
	}
	id, err := b.p.Objects.ObjectID(cancelable{b.ctx, f})
	if err != nil {
		return nil, err
	}
	return &Version{GitLink: true, Link: name, Object: id, Size: st.Size, Mode: int64(st.Mode), MtimeNS: st.Mtim.Nano()}, nil
}

// wanted is the target that restores row r. With Corrupt the target still
// says what r recorded, for the unchanged check.
func wanted(r store.HistoryRow) (*Version, Reason) {
	switch {
	case r.Kind == store.VersionTombstone:
		return nil, ""
	case r.Kind == store.VersionMissed:
		return nil, MissedVersion
	}
	var why Reason
	if !r.Readable {
		why = Corrupt
	}
	return &Version{ID: r.ID, Symlink: r.Kind == store.VersionSymlink, Object: r.Object,
		Size: r.Size, Mode: r.Mode, MtimeNS: r.MtimeNS}, why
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
		err = fmt.Errorf("%w: no version %d", ErrInvalid, id)
	}
	return store.PathHistory{}, store.HistoryRow{}, err
}

// nextRow is the version of h after the row id, nil when id is the newest.
func nextRow(h store.PathHistory, id int64) *store.HistoryRow {
	if i := slices.IndexFunc(h.Rows, func(r store.HistoryRow) bool { return r.ID == id }); i >= 0 && i+1 < len(h.Rows) {
		return &h.Rows[i+1]
	}
	return nil
}

// File plans the restore of one path to the version versionID. A
// version past retention is refused (VersionReason), as file.history and
// object.read refuse it.
func (p *Planner) File(ctx context.Context, versionID int64) (Plan, error) {
	b, err := p.builder(ctx, KindFile)
	if err != nil {
		return Plan{}, err
	}
	h, row, err := p.version(ctx, versionID)
	if err != nil {
		return Plan{}, err
	}
	target, _ := wanted(row)
	if why := VersionReason(row, nextRow(h, versionID), b.cutoffMS); why != "" {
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
	kind := KindActionUndo
	if paths != nil {
		kind = KindSelection
	}
	b, err := p.builder(ctx, kind)
	if err != nil {
		return Plan{}, err
	}
	decided, err := p.undoHistory(ctx, versionIDs, b.cutoffMS)
	if err != nil {
		return Plan{}, err
	}
	selected := slices.Sorted(maps.Keys(decided))
	if paths != nil {
		selected = slices.Compact(slices.Sorted(slices.Values(paths)))
		for _, rel := range selected {
			if _, ok := decided[rel]; !ok {
				return Plan{}, fmt.Errorf("%w: %q is not a path of the action", ErrInvalid, rel)
			}
		}
	}
	for _, rel := range selected {
		d := decided[rel]
		if d.why != "" {
			b.refuse(rel, d.why)
			continue
		}
		b.add(change{path: rel, target: d.target, expected: d.expected})
	}
	var unselected []string
	for rel := range decided {
		if !slices.Contains(selected, rel) {
			unselected = append(unselected, rel)
		}
	}
	return b.finishGit("", unselected...)
}

// Restorable says, for each path of the action that holds versionIDs, by
// path, whether its history holds what an undo of the action restores
// (section 5.7.2), and if not why (action.get). It reads only the store:
// what is on disk now, which restore.plan checks too, is not looked at.
func (p *Planner) Restorable(ctx context.Context, versionIDs []int64) ([]Entry, error) {
	s, err := p.Meta.Settings(ctx)
	if err != nil {
		return nil, err
	}
	decided, err := p.undoHistory(ctx, versionIDs, cutoff(s))
	if err != nil {
		return nil, err
	}
	return entriesOf(decided), nil
}

// entriesOf lists decided by path, with the reason of each.
func entriesOf(decided map[string]undoDecision) []Entry {
	out := make([]Entry, 0, len(decided))
	for _, rel := range slices.Sorted(maps.Keys(decided)) {
		out = append(out, Entry{Path: rel, Reason: decided[rel].why})
	}
	return out
}

// RestorableMany is Restorable for each group of versionIDs (the versions
// of one action each), reading the store once for all of them: the
// histories of every path they touch in one query, the settings and the
// gaps once (timeline.list). An empty group gets no entries.
func (p *Planner) RestorableMany(ctx context.Context, groups [][]int64) ([][]Entry, error) {
	out := make([][]Entry, len(groups))
	var all []int64
	for _, g := range groups {
		all = append(all, g...)
	}
	if len(all) == 0 {
		return out, nil
	}
	s, err := p.Meta.Settings(ctx)
	if err != nil {
		return nil, err
	}
	gaps, err := p.Meta.Gaps(ctx)
	if err != nil {
		return nil, err
	}
	hs, err := p.Meta.VersionHistories(ctx, all)
	if err != nil {
		return nil, err
	}
	byID := map[int64]versionAt{}
	for _, h := range hs {
		for _, r := range h.Rows {
			byID[r.ID] = versionAt{h, r}
		}
	}
	find := func(id int64) (store.PathHistory, store.HistoryRow, error) {
		v, ok := byID[id]
		if !ok {
			return store.PathHistory{}, store.HistoryRow{}, fmt.Errorf("%w: no version %d", ErrInvalid, id)
		}
		return v.h, v.row, nil
	}
	cut := cutoff(s)
	for i, g := range groups {
		if len(g) == 0 {
			continue
		}
		decided, err := p.decideUndo(g, find, gaps, cut)
		if err != nil {
			return nil, err
		}
		out[i] = entriesOf(decided)
	}
	return out, nil
}

// versionAt is a versions row with the history of its path.
type versionAt struct {
	h   store.PathHistory
	row store.HistoryRow
}

// undoDecision is what the undo of an action does with one of its paths,
// from the store alone: the target it restores and the state the action
// left, or why it cannot.
type undoDecision struct {
	target   *Version
	expected State
	why      Reason
}

// undoHistory decides, for each path of the action that holds versionIDs,
// what its undo restores (section 5.7.2), with cutoffMS the retention
// cutoff. It reads the store only.
func (p *Planner) undoHistory(ctx context.Context, versionIDs []int64, cutoffMS int64) (map[string]undoDecision, error) {
	if len(versionIDs) == 0 {
		return nil, fmt.Errorf("%w: the action has no versions", ErrInvalid)
	}
	loaded := map[int64]versionAt{} // every row of the touched paths
	find := func(id int64) (store.PathHistory, store.HistoryRow, error) {
		if v, ok := loaded[id]; ok {
			return v.h, v.row, nil
		}
		h, row, err := p.version(ctx, id)
		if err != nil {
			return h, row, err
		}
		for _, r := range h.Rows {
			loaded[r.ID] = versionAt{h, r}
		}
		return h, row, nil
	}
	// The versions first, so an unknown one is ErrInvalid.
	for _, id := range versionIDs {
		if _, _, err := find(id); err != nil {
			return nil, err
		}
	}
	gaps, err := p.Meta.Gaps(ctx)
	if err != nil {
		return nil, err
	}
	return p.decideUndo(versionIDs, find, gaps, cutoffMS)
}

// decideUndo decides, for each path of the action that holds versionIDs,
// what its undo restores (section 5.7.2), with find giving each version
// and the history of its path, gaps the gaps rows and cutoffMS the
// retention cutoff.
func (p *Planner) decideUndo(versionIDs []int64, find func(int64) (store.PathHistory, store.HistoryRow, error),
	gaps []store.Gap, cutoffMS int64) (map[string]undoDecision, error) {
	if len(versionIDs) == 0 {
		return nil, fmt.Errorf("%w: the action has no versions", ErrInvalid)
	}
	inAction := map[int64]bool{}
	for _, id := range versionIDs {
		inAction[id] = true
	}
	touched := map[string]store.PathHistory{}
	var startSeq, startMS, endMS int64
	for _, id := range versionIDs {
		h, row, err := find(id)
		if err != nil {
			return nil, err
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
	decided := make(map[string]undoDecision, len(touched))
	for rel, h := range touched {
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
			decided[rel] = undoDecision{why: OtherActionBetween}
			continue
		}
		after, ok := state(h.Rows[last])
		if !ok {
			decided[rel] = undoDecision{why: MissedVersion}
			continue
		}
		var target *Version
		var why Reason
		switch {
		case before > 0 && h.Rows[first].CapturedAtMS < cutoffMS:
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
		decided[rel] = undoDecision{target: target, expected: after, why: why}
	}
	return decided, nil
}

// UndoPausedAction plans the undo of an action taken while paused: every
// path goes back to its copy from before the pause, by the rule of
// decidePaused, which PausedRestorable shares.
func (p *Planner) UndoPausedAction(ctx context.Context, a PausedAction) (Plan, error) {
	if a.ResumedSeq < a.PausedSeq {
		return Plan{}, errors.New("restore plan: the reconcile scan of the resume has not ended")
	}
	b, err := p.builder(ctx, KindActionUndo)
	if err != nil {
		return Plan{}, err
	}
	b.plan.PausedAction = true
	paths, hs, err := p.pausedHistories(ctx, a)
	if err != nil {
		return Plan{}, err
	}
	for _, rel := range paths {
		d, now, _ := decidePaused(hs[rel], a, b.cutoffMS)
		if d.why != "" && d.why != Corrupt {
			b.refuse(rel, d.why)
			continue
		}
		b.add(change{path: rel, target: d.target, expected: d.expected, now: &now, why: d.why})
	}
	return b.finishGit("")
}

// PausedRestorable says, for each path of the paused action a, by path,
// whether its undo restores it and if not why: the rule of
// UndoPausedAction, from the store alone (action.get and the protection
// summary of timeline.list, section 5.6). Before the reconcile scan of the
// resume ended (a.ResumedSeq below a.PausedSeq) the state the resume found
// is not known, so missed_version is not given yet. minMS and maxMS bound
// the capture times the rule compared with the retention cutoff that were
// not past it, both 0 when there were none: the answer stays the same
// until the cutoff passes one of them (a capture time past it stays past).
func (p *Planner) PausedRestorable(ctx context.Context, a PausedAction) (out []Entry, minMS, maxMS int64, err error) {
	s, err := p.Meta.Settings(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	paths, hs, err := p.pausedHistories(ctx, a)
	if err != nil {
		return nil, 0, 0, err
	}
	cut := cutoff(s)
	out = make([]Entry, 0, len(paths))
	for _, rel := range paths {
		d, _, atMS := decidePaused(hs[rel], a, cut)
		if atMS >= cut {
			if minMS == 0 || atMS < minMS {
				minMS = atMS
			}
			maxMS = max(maxMS, atMS)
		}
		out = append(out, Entry{Path: rel, Reason: d.why})
	}
	return out, minMS, maxMS, nil
}

// pausedHistories returns the paths of a, sorted without repeats, and the
// history of each that has versions, in one query, from its newest version
// up to a.PausedSeq on: the rows decidePaused reads.
func (p *Planner) pausedHistories(ctx context.Context, a PausedAction) ([]string, map[string]store.PathHistory, error) {
	paths := slices.Compact(slices.Sorted(slices.Values(a.Paths)))
	list, err := p.Meta.PathHistories(ctx, paths, a.PausedSeq)
	if err != nil {
		return nil, nil, err
	}
	hs := make(map[string]store.PathHistory, len(list))
	for _, h := range list {
		hs[h.Path] = h
	}
	return paths, hs, nil
}

// decidePaused is what the undo of the paused action a does with the path
// of history h (empty when the path has no versions), with cutoffMS the
// retention cutoff: the copy from before the pause, refused when there is
// none, when the first version after it may have been removed
// (history_expired), when it cannot be read, or when the reconcile scan of
// the resume recorded a missed marker. now is the version at a.ResumedSeq
// and atMS the capture time compared with cutoffMS, 0 when none was.
func decidePaused(h store.PathHistory, a PausedAction, cutoffMS int64) (d undoDecision, now store.HistoryRow, atMS int64) {
	n := upTo(h.Rows, a.PausedSeq)
	if n == 0 || h.Rows[n-1].Kind == store.VersionTombstone {
		d.why = NoCopyBeforePause
		return d, now, 0
	}
	if n < len(h.Rows) {
		atMS = h.Rows[n].CapturedAtMS
		if atMS < cutoffMS {
			d.why = HistoryExpired
			return d, now, atMS
		}
	}
	d.target, d.why = wanted(h.Rows[n-1])
	if a.ResumedSeq < a.PausedSeq {
		return d, now, atMS
	}
	now = h.Rows[upTo(h.Rows, a.ResumedSeq)-1]
	expected, ok := state(now)
	d.expected = expected
	if d.why == "" && !ok {
		d.why = MissedVersion
	}
	return d, now, atMS
}

// Checkpoint plans a restore to the checkpoint id (section 5.7.3).
func (p *Planner) Checkpoint(ctx context.Context, id int64, o CheckpointOptions) (Plan, error) {
	if o.Subtree != "" && !fs.ValidPath(o.Subtree) {
		return Plan{}, fmt.Errorf("%w: bad subtree %q", ErrInvalid, o.Subtree)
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
		return Plan{}, fmt.Errorf("%w: no checkpoint %d", ErrInvalid, id)
	}
	if !store.CheckpointKept(cp.AtMS, time.Now()) {
		return Plan{}, fmt.Errorf("%w: checkpoint %d is past its retention", ErrInvalid, id)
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
		if why != "" && why != Corrupt {
			b.refuse(h.Path, why)
			return nil
		}
		c := change{path: h.Path, target: target, expected: now, fromDisk: true, why: why}
		if newest.Kind != store.VersionMissed {
			c.now = &newest
		}
		b.add(c)
		return nil
	})
	if err != nil {
		return Plan{}, err
	}
	return b.finishGit(o.Subtree)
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
		return Plan{}, fmt.Errorf("%w: version %d of %q is a deletion, with no content to copy", ErrInvalid, versionID, h.Path)
	}
	target, _ := wanted(row)
	// A version past retention is refused as by File (VersionReason).
	if why := VersionReason(row, nextRow(h, versionID), b.cutoffMS); why != "" {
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
// not restorable, with the checkpoint's reason, except a Git object path
// where the checkpoint found a file (excluded), which the restore did not
// add (T1.4.8). The undo of a failed restore writes again from the store the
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
		return Plan{}, fmt.Errorf("%w: restore %d is past its checkpoint retention", ErrInvalid, id)
	}
	b, err := p.builder(ctx, KindUndo)
	if err != nil {
		return Plan{}, err
	}
	b.plan.Undoes, b.plan.Rewrite = id, rec.State == store.RestoreFailed
	for i, it := range rec.Plan.Items {
		s, want := rec.Pre[i], targetState(it)
		switch {
		case s.Reason == Excluded && it.Target != nil && it.Target.GitLink:
			// The checkpoint found a file at the Git object's path (it
			// stores none), so the restore added nothing there.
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
