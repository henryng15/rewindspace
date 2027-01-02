// Apply engine (section 5.7.4; spec sections 4.1 to 4.3). It is the only
// code here that writes, renames or deletes a workspace file. Every path is
// resolved from the workspace root without following a link, and every
// change goes through the descriptor of the parent directory.

package restore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/osfs"
	"github.com/henryng15/rewindspace/internal/store"
)

// ConflictPolicy says what apply does with a path that changed since the
// plan (spec section 4.2). A caller that asks the user passes the answer
// as one of these.
type ConflictPolicy string

// The policies.
const (
	PolicySkip      ConflictPolicy = "skip"
	PolicyOverwrite ConflictPolicy = "overwrite"
)

// Reasons of an item that apply skipped, besides those of a plan.
const (
	Conflict     Reason = "conflict"
	QuotaReached Reason = "quota_reached"
	StoreFull    Reason = "store_disk_full"
	Unstable     Reason = "unstable"
)

// Outcome is what apply did with one item.
type Outcome string

// The outcomes.
const (
	Applied Outcome = "applied"
	Done    Outcome = "done" // it already held the target content
	Skipped Outcome = "skipped"
)

// Result is what happened to one item.
type Result struct {
	Path    string
	Outcome Outcome
	Reason  Reason // Skipped only
}

// Snapshot is the pre-restore copy of one path.
type Snapshot struct {
	State  State  // what was captured
	Reason Reason // why nothing was captured, "" when State was
	// Copy is the stored copy of State, with its mode and mtime: what a
	// rollback writes back (T1.4.3). Nil when State is Absent or nothing
	// was captured; a captured state without it fails the rollback.
	Copy *Version
}

// Snapshotter takes the pre-restore checkpoint (T1.4.4).
type Snapshotter interface {
	// Snapshot captures what is at each path now and returns one Snapshot
	// per path, in order. A captured state is durable when it returns. A
	// path that cannot be captured has a Reason; an error means that no
	// checkpoint was taken.
	Snapshot(ctx context.Context, paths []string) ([]Snapshot, error)
}

// Journal records a restore (T1.4.3, journal.go).
type Journal interface {
	// Begin records the plan and the checkpoint as applying, before any
	// workspace file changes. The id, unique to the restore, names its
	// temporary files.
	Begin(ctx context.Context, p Plan, policy ConflictPolicy, pre []Snapshot) (id int64, err error)
	// BatchDone records that the first n items are done with. A pending
	// redo stays until the restore ends.
	BatchDone(ctx context.Context, id int64, n int) error
	// Failed records that a batch failed, and with e.Redo that a resume
	// writes it again in full, with every later batch (a lower redo
	// already pending stays).
	Failed(ctx context.Context, id int64, e *BatchError) error
	// Committed records that the last batch is done.
	Committed(ctx context.Context, id int64) error
	// Load reads restore id.
	Load(ctx context.Context, id int64) (Record, error)
	// Restart records that restore id, failed, is applied again. It
	// fails with ErrNotFailed when the restore is not failed.
	Restart(ctx context.Context, id int64) error
	// RollingBack records that a rollback of restore id starts: its
	// progress goes back to 0, so a resume after it checks every item
	// again; redo >= 0 is the first item of a batch to write again in
	// full, as in Failed.
	RollingBack(ctx context.Context, id int64, redo int) error
	// Redo records that a resume writes again in full the batch that
	// begins at item start, and every later one, as in Failed, and leaves
	// the state as it is.
	Redo(ctx context.Context, id int64, start int) error
	// RolledBack records that the rollback of restore id is done.
	RolledBack(ctx context.Context, id int64) error
	// Unfinished returns the ids of the restores that are applying or
	// failed.
	Unfinished(ctx context.Context) ([]int64, error)
}

// BatchError is a restore that stopped in the batch of the items
// [Start, End).
type BatchError struct {
	Start, End int
	// Redo: a sync failed, so written data may be lost and a resume has to
	// write the whole batch again (spec section 4.3 step 3).
	Redo bool
	Err  error
}

func (e *BatchError) Error() string {
	return fmt.Sprintf("restore apply: items %d to %d: %v", e.Start, e.End-1, e.Err)
}

func (e *BatchError) Unwrap() error { return e.Err }

// Applier applies the plans of one workspace.
type Applier struct {
	Root    string // the workspace root, with no link in it
	Objects *store.ObjectStore
	// GitLinks is the gitlinks folder of the workspace store, where the
	// Git objects of a plan are linked from (Version.GitLink).
	GitLinks string
	// Unsupported are the folders of the unsupported subtrees, as in
	// Planner; nothing in them is written.
	Unsupported []string
	// Mounts maps the folder of each known mount point, "." being the one
	// that holds the root, to its mount id. A folder on another mount than
	// the one Mounts gives it, or else the root's, is not written into.
	Mounts    map[string]uint64
	Snapshots Snapshotter
	Journal   Journal
	// OnSkip, when set, is told each item that a run of restore id
	// skipped: nothing was written at its path.
	OnSkip func(id int64, path string)
}

// The limits of one batch (spike S4). batchItems is a variable so that a
// test can make small batches.
var batchItems = 1000

const batchBytes = 256 << 20

// Variables so that a test can count the calls, fail them, or change the
// workspace between the two phases of a batch.
var (
	syncfs   = osfs.SyncFS
	fsync    = osfs.Sync
	renameat = unix.Renameat
	unlinkat = unix.Unlinkat // of an item, not of a temporary file
	link     = osfs.Link     // of a Git object from its link (T1.4.8)
	// renameNoReplace is the rename of an item over no file.
	renameNoReplace = osfs.RenameNoReplace
	// noSyncfs: there is no syncfs, as on macOS, so the fallback of spec
	// section 4.3 step 3 applies: each temporary file and each touched
	// folder is synced. syncfs (osfs.SyncFS) is then called once for each
	// such folder and is a full sync of that folder only, not of the
	// filesystem.
	noSyncfs = runtime.GOOS == "darwin"
)

// run is one apply in the making.
type run struct {
	a         *Applier
	items     []Item
	pre       []Snapshot
	uncovered map[string]bool
	overwrite bool
	single    bool // one item: fsync, no syncfs (spec section 4.1)
	// redo is set during a batch that a resume writes again in full after
	// a sync error: an item already done is written or unlinked again.
	redo bool
	// collides are the items that are one file with another one; names
	// are the folders read to find the ones stored otherwise.
	collides map[string]bool
	names    dirNames
	id       int64
	results  []Result
}

// Apply restores the items of plan and reports each one. It stops at the
// first batch that fails, with a *BatchError; the results are those of the
// items handled until then. A canceled ctx records nothing: the restore
// stays applying, as after a crash.
func (a *Applier) Apply(ctx context.Context, plan Plan, policy ConflictPolicy) ([]Result, error) {
	if policy != PolicySkip && policy != PolicyOverwrite {
		return nil, fmt.Errorf("restore apply: unknown conflict policy %q", policy)
	}
	// An undo with nothing to revert still closes the failed restore it
	// undoes (section 5.7.8).
	if len(plan.Items) == 0 && plan.Undoes == 0 {
		return nil, nil
	}
	items := slices.Clone(plan.Items)
	slices.SortStableFunc(items, func(x, y Item) int { return strings.Compare(x.Path, y.Path) })
	plan.Items = items
	paths := make([]string, len(items))
	for i, it := range items {
		paths[i] = it.Path
	}
	pre, err := a.Snapshots.Snapshot(ctx, paths)
	if err != nil {
		return nil, fmt.Errorf("restore apply: pre-restore checkpoint: %w", err)
	}
	if len(pre) != len(items) {
		return nil, fmt.Errorf("restore apply: pre-restore checkpoint has %d of %d paths", len(pre), len(items))
	}
	if plan.Undoes != 0 {
		// Begin closes a failed restore undone, after which daemon start
		// no longer removes its temporary files: they go now, as daemon
		// start would.
		if rec, err := a.Journal.Load(ctx, plan.Undoes); err == nil && rec.State == store.RestoreFailed {
			a.removeTemps(rec.ID, rec.Plan.Items)
		}
	}
	r := a.newRun(plan, policy, pre)
	if r.id, err = a.Journal.Begin(ctx, plan, policy, pre); err != nil {
		return nil, fmt.Errorf("restore apply: journal: %w", err)
	}
	redo := -1
	if plan.Rewrite {
		redo = 0
	}
	return r.forward(ctx, 0, redo, true)
}

// newRun is an apply of the items of plan, sorted by path, with the
// pre-restore checkpoint pre.
func (a *Applier) newRun(plan Plan, policy ConflictPolicy, pre []Snapshot) *run {
	r := &run{a: a, items: plan.Items, pre: pre, uncovered: map[string]bool{}, overwrite: policy == PolicyOverwrite,
		single: len(plan.Items) == 1, results: make([]Result, len(plan.Items)), names: dirNames{}}
	paths := make([]string, len(plan.Items))
	for i, it := range plan.Items {
		paths[i] = it.Path
	}
	r.collides = collisions(a.Root, paths)
	for _, e := range plan.Uncovered {
		r.uncovered[e.Path] = true
	}
	return r
}

// forward applies the batches from the item start on and records each one
// in the journal, then the commit. Every batch that begins at item redo or
// later is written again in full; -1 is none. With record, a batch that fails is
// recorded as failed; without, the caller decides (a resume at daemon
// start rolls back). A canceled ctx records nothing.
func (r *run) forward(ctx context.Context, start, redo int, record bool) ([]Result, error) {
	err := r.batches(ctx, start, redo, func(end int) error { return r.a.Journal.BatchDone(ctx, r.id, end) })
	var be *BatchError
	if errors.As(err, &be) && record {
		return r.handled(), errors.Join(be, r.a.Journal.Failed(context.WithoutCancel(ctx), r.id, be))
	}
	if err != nil {
		return r.handled(), err
	}
	if err := r.a.Journal.Committed(ctx, r.id); err != nil {
		return r.handled(), fmt.Errorf("restore apply: journal: %w", err)
	}
	return r.handled(), nil
}

// batches applies the batches from the item start on, calling done with
// the end of each one. A batch that fails returns a *BatchError, unless
// ctx was canceled and no sync failed.
func (r *run) batches(ctx context.Context, start, redo int, done func(end int) error) error {
	for start < len(r.items) {
		end, size := start, int64(0)
		for ; end < len(r.items) && end-start < batchItems; end++ {
			if t := r.items[end].Target; t != nil {
				if size += t.Size; size > batchBytes && end > start {
					break
				}
			}
		}
		// The journal keeps only the lowest batch whose sync failed, so
		// every batch that holds or follows it is written again in full.
		// The batch bounds may differ from the run that recorded it.
		r.redo = redo >= 0 && end > redo
		if err := r.batch(ctx, start, end); err != nil {
			// A failed sync is recorded even when ctx is canceled too: the
			// resume must not trust what is in the page cache.
			var be *BatchError
			synced := errors.As(err, &be)
			if !synced && ctx.Err() != nil {
				return ctx.Err()
			}
			if !synced {
				be = &BatchError{Err: err}
			}
			be.Start, be.End = start, end
			return be
		}
		if err := done(end); err != nil {
			return fmt.Errorf("restore apply: journal: %w", err)
		}
		start = end
	}
	return nil
}

func (r *run) handled() []Result {
	return slices.DeleteFunc(r.results, func(x Result) bool { return x.Outcome == "" })
}

func (r *run) result(i int, o Outcome, why Reason) {
	r.results[i] = Result{r.items[i].Path, o, why}
	if o == Skipped && r.a.OnSkip != nil {
		r.a.OnSkip(r.id, r.items[i].Path)
	}
}

// writable reports whether item i is at a path that a restore may write.
func (r *run) writable(i int) bool {
	rel := r.items[i].Path
	return fs.ValidPath(rel) && rel != "." &&
		!slices.ContainsFunc(r.a.Unsupported, func(dir string) bool { return under(rel, dir) })
}

// collision says why item i cannot be changed when its name and another one
// are one file (G7).
func (r *run) collision(i int) (Reason, error) {
	rel := r.items[i].Path
	if r.collides[rel] {
		return NameCollision, nil
	}
	other, err := r.names.respelled(r.a.Root, rel)
	if err != nil {
		return skipOrStop(err)
	}
	if other {
		return NameCollision, nil
	}
	return "", nil
}

// blocked says why item i, shown as covered, must not be changed: it has
// no pre-restore copy (spec section 4.3 step 1).
func (r *run) blocked(i int) Reason {
	if r.uncovered[r.items[i].Path] {
		return ""
	}
	return r.pre[i].Reason
}

// syncEach reports whether each file is synced as it is written.
func (r *run) syncEach() bool { return r.single || noSyncfs }

// dirID is a filesystem, by its device, or with noSyncfs one folder of it.
type dirID struct{ dev, ino uint64 }

// batch writes the temporary files of the items [start, end), syncs,
// replaces each target and syncs again.
func (r *run) batch(ctx context.Context, start, end int) (err error) {
	// One descriptor per filesystem, opened before anything is written so
	// that syncfs reports the writeback errors of the batch; with noSyncfs
	// one per folder that the batch touches.
	devs := map[dirID]int{}
	temps := map[int]bool{} // items with a temporary file
	defer func() {
		for i := range temps {
			r.removeTemp(i)
		}
		for _, fd := range devs {
			unix.Close(fd)
		}
	}()
	// Names first: the temporary files change the folders, which would have
	// each one read again for every item.
	for i := start; i < end; i++ {
		if !r.writable(i) {
			continue // prepare says why
		}
		why, err := r.collision(i)
		if err != nil {
			return err
		}
		if why != "" {
			r.result(i, Skipped, why)
		}
	}
	for i := start; i < end; i++ {
		if r.results[i].Outcome != "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		why, err := r.prepare(ctx, i, devs, temps)
		if err != nil {
			return err
		}
		if why != "" {
			r.result(i, Skipped, why)
		}
	}
	if !r.single {
		if err := syncAll(devs); err != nil {
			return err
		}
	}
	for i := start; i < end; i++ {
		if r.results[i].Outcome != "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		o, why, err := r.replace(ctx, i, devs, temps)
		if err != nil {
			return err
		}
		r.result(i, o, why)
	}
	if r.single {
		return nil
	}
	return syncAll(devs)
}

func syncAll(devs map[dirID]int) error {
	for _, fd := range devs {
		err := failpoint.Inject("restore.syncfs")
		if err == nil {
			err = syncfs(fd)
		}
		if err != nil {
			return &BatchError{Redo: true, Err: fmt.Errorf("syncfs: %w", err)}
		}
	}
	return nil
}

func syncFD(fd int) error {
	err := failpoint.Inject("restore.fsync")
	if err == nil {
		err = fsync(fd)
	}
	if err != nil {
		return &BatchError{Redo: true, Err: fmt.Errorf("fsync: %w", err)}
	}
	return nil
}

// reasonOf maps an error of one path to the reason to skip it. Any other
// error, such as a full or failing disk, stops the restore.
func reasonOf(err error) (Reason, bool) {
	if errors.Is(err, errMount) {
		return UnsupportedFilesystem, true
	}
	for _, m := range []struct {
		errno unix.Errno
		why   Reason
	}{
		{unix.ENOTDIR, ParentNotDirectory}, {unix.ELOOP, ParentNotDirectory},
		{unix.EACCES, PermissionDenied}, {unix.EPERM, PermissionDenied},
		{unix.ENOENT, Conflict}, {unix.EEXIST, Conflict}, {unix.EISDIR, Conflict},
		{unix.ENOTEMPTY, Conflict}, {unix.EBUSY, Conflict}, {unix.EAGAIN, Conflict},
		{unix.ENAMETOOLONG, BadPath},
	} {
		if errors.Is(err, m.errno) {
			return m.why, true
		}
	}
	return "", false
}

// errStore marks an error of reading the store, which is never one of the
// workspace path.
var errStore = errors.New("restore apply: cannot read the store")

// destination keeps the error of writing to w apart from those of the store.
type destination struct {
	w   io.Writer
	err error
}

func (d *destination) Write(p []byte) (int, error) {
	n, err := d.w.Write(p)
	d.err = err
	return n, err
}

// errRoot hides the errno of a workspace root that cannot be opened, which
// is no fault of one path.
var errRoot = errors.New("restore apply: cannot open the workspace root")

// errMount is a folder on a mount that the apply does not know: made since
// the mount table was read, it may hide the files to restore.
var errMount = errors.New("restore apply: on an unknown mount")

// checkMount returns errMount when the folder dir, open as fd, is not on
// the mount of its deepest known mount point, or else of the root fd.
func (r *run) checkMount(root, fd int, dir string) error {
	got, ok, err := mountID(fd)
	if !ok {
		return err
	}
	for d := dir; ; d = path.Dir(d) {
		if want, known := r.a.Mounts[d]; known {
			if got != want {
				return errMount
			}
			return nil
		}
		if d == "." {
			break
		}
	}
	want, ok, err := mountID(root)
	if ok && got != want {
		return errMount
	}
	return err
}

// openParent opens the directory that holds rel, resolved from the root
// with no link followed and nothing above the root. With create it makes
// the directories that are missing. It fails with errMount rather than
// open, or make a folder in, one on an unknown mount.
func (r *run) openParent(rel string, create bool) (int, error) {
	root, err := osfs.OpenNoSymlinks(r.a.Root, osfs.DirFlags)
	if err != nil {
		return -1, fmt.Errorf("%w %s: %v", errRoot, r.a.Root, err)
	}
	defer unix.Close(root)
	dir := path.Dir(rel)
	open := func() (int, error) {
		return osfs.OpenBeneath(root, dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	}
	checked := func() (int, error) {
		fd, err := open()
		if err != nil {
			return -1, err
		}
		if err := r.checkMount(root, fd, dir); err != nil {
			unix.Close(fd)
			return -1, err
		}
		return fd, nil
	}
	fd, err := checked()
	if !errors.Is(err, unix.ENOENT) {
		return fd, err
	}
	// A folder is missing. The last one that is there is checked too: a new
	// mount may be what hides it.
	cur, err := unix.Dup(root)
	if err != nil {
		return -1, err
	}
	defer func() { unix.Close(cur) }()
	at := "."
	for _, seg := range strings.Split(dir, "/") {
		if err := r.checkMount(root, cur, at); err != nil {
			return -1, err
		}
		at = path.Join(at, seg)
		var err error = unix.EEXIST // without create, nothing is made
		if create {
			err = unix.Mkdirat(cur, seg, 0o777)
		}
		switch {
		case err == nil && r.syncEach():
			// cur has osfs.DirFlags, which cannot be synced.
			p, err := unix.Openat(cur, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				return -1, err
			}
			err = syncFD(p)
			unix.Close(p)
			if err != nil {
				return -1, err
			}
		case err != nil && !errors.Is(err, unix.EEXIST):
			return -1, err
		}
		next, err := unix.Openat(cur, seg, osfs.DirFlags|unix.O_NOFOLLOW, 0)
		if err != nil {
			return -1, err
		}
		unix.Close(cur)
		cur = next
	}
	return checked() // again from the root, in case a folder moved meanwhile
}

// addDev keeps fd's filesystem in devs, or with noSyncfs the folder fd.
func addDev(devs map[dirID]int, fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	id := dirID{dev: uint64(st.Dev)}
	if noSyncfs {
		id.ino = st.Ino
	}
	if _, ok := devs[id]; ok {
		return nil
	}
	dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return err
	}
	devs[id] = dup
	return nil
}

// tempName is the name of the temporary file of item i: .<name>.rws-tmp-<id>,
// with a shorter name and the item number when that is too long.
func (r *run) tempName(i int) string {
	name, suffix := path.Base(r.items[i].Path), ".rws-tmp-"+strconv.FormatInt(r.id, 10)
	if len(name)+len(suffix)+1 > 255 {
		suffix = "~" + strconv.Itoa(i) + suffix
		n := 255 - 1 - len(suffix)
		for n > 0 && !utf8.RuneStart(name[n]) { // APFS takes only UTF-8
			n--
		}
		name = name[:n]
	}
	return "." + name + suffix
}

// removeTemp removes the temporary file of item i. If its folder has moved
// it stays where it is: nothing is removed outside the workspace.
func (r *run) removeTemp(i int) {
	fd, err := r.openParent(r.items[i].Path, false)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	_ = unix.Unlinkat(fd, r.tempName(i), 0)
}

// prepare is the first phase of item i: it writes its temporary file.
func (r *run) prepare(ctx context.Context, i int, devs map[dirID]int, temps map[int]bool) (Reason, error) {
	it := r.items[i]
	if !fs.ValidPath(it.Path) || it.Path == "." {
		return BadPath, nil
	}
	if slices.ContainsFunc(r.a.Unsupported, func(dir string) bool { return under(it.Path, dir) }) {
		return UnsupportedFilesystem, nil
	}
	write := it.Target != nil && r.blocked(i) == ""
	fd, err := r.openParent(it.Path, write)
	if err != nil {
		if !write && errors.Is(err, unix.ENOENT) {
			return "", nil
		}
		return skipOrStop(err)
	}
	defer unix.Close(fd)
	if err := addDev(devs, fd); err != nil {
		return "", err
	}
	if !write {
		return "", nil
	}
	if err := failpoint.Inject("restore.temp"); err != nil {
		return "", err
	}
	temp := func() error { return r.writeTemp(ctx, fd, r.tempName(i), *it.Target) }
	if it.Target.GitLink {
		temp = func() error { return r.linkTemp(ctx, fd, r.tempName(i), it.Path, *it.Target) }
	}
	if err := temp(); err != nil {
		// A failed sync in the cleanup of the temporary file fails the
		// batch, whatever else went wrong.
		var be *BatchError
		if errors.As(err, &be) {
			return "", err
		}
		if errors.Is(err, errStore) {
			damaged := errors.Is(err, store.ErrObjectCorrupt) && !store.IOFailure(err)
			if damaged || errors.Is(err, store.ErrObjectNotFound) {
				return Corrupt, nil
			}
			// A store that cannot be read now says nothing about the copy.
			return "", err
		}
		// A temporary file that is there already is not ours to replace.
		if errors.Is(err, unix.EEXIST) {
			return "", err
		}
		return skipOrStop(err)
	}
	temps[i] = true
	return "", nil
}

func skipOrStop(err error) (Reason, error) {
	var be *BatchError
	if why, ok := reasonOf(err); ok && !errors.As(err, &be) {
		return why, nil
	}
	return "", err
}

func times(mtimeNS int64) []unix.Timespec {
	return []unix.Timespec{{Nsec: utimeOmit}, unix.NsecToTimespec(mtimeNS)}
}

// writeTemp creates the temporary file name in fd with the content, mode
// and mtime of v, synced for a one-item restore or with noSyncfs.
func (r *run) writeTemp(ctx context.Context, fd int, name string, v Version) (err error) {
	created := false
	defer func() {
		if err != nil && created {
			_ = unix.Unlinkat(fd, name, 0)
			if r.single {
				err = errors.Join(err, syncFD(fd))
			}
		}
	}()
	if v.Symlink {
		target, err := r.a.Objects.Get(ctx, v.Object)
		if err != nil {
			return fmt.Errorf("%w: %w", errStore, err)
		}
		if err := unix.Symlinkat(string(target), fd, name); err != nil {
			return err
		}
		created = true
		if err := unix.UtimesNanoAt(fd, name, times(v.MtimeNS), unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if r.syncEach() {
			if err := r.syncLink(fd, name); err != nil {
				return err
			}
		}
		if r.single {
			return syncFD(fd)
		}
		return nil
	}
	tfd, err := unix.Openat(fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	created = true
	f := os.NewFile(uintptr(tfd), name)
	defer func() { err = errors.Join(err, f.Close()) }()
	dst := &destination{w: f}
	if err := r.a.Objects.GetWriter(ctx, v.Object, dst); err != nil {
		if dst.err != nil {
			return dst.err
		}
		return fmt.Errorf("%w: %w", errStore, err)
	}
	if err := unix.Fchmod(tfd, uint32(v.Mode)&0o7777); err != nil {
		return err
	}
	if err := unix.UtimesNanoAt(fd, name, times(v.MtimeNS), unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if r.syncEach() {
		return syncFD(tfd)
	}
	return nil
}

// linkTemp makes the temporary file name in fd a hard link of the Git
// object file rel in gitlinks/ (or its v.Link there, T1.4.8), or, when the link fails, a copy
// of it with its mode and mtime, synced for a one-item restore or with
// noSyncfs. A link
// that is gone, or is no longer the file the plan saw (another size or
// mtime), is a missing copy.
func (r *run) linkTemp(ctx context.Context, fd int, name, rel string, v Version) (err error) {
	missing := fmt.Errorf("%w: Git link %s: %w", errStore, rel, store.ErrObjectNotFound)
	if r.a.GitLinks == "" {
		return missing
	}
	if v.Link != "" {
		rel = v.Link
	}
	// The folder of the source is opened for link, which may need its name.
	full := filepath.Join(r.a.GitLinks, filepath.FromSlash(rel))
	var src *os.File
	srcDir, err := unix.Open(filepath.Dir(full), osfs.DirFlags, 0)
	if err == nil {
		defer unix.Close(srcDir)
		src, err = os.OpenFile(full, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	}
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return missing
	case err != nil:
		return fmt.Errorf("%w: %w", errStore, err)
	}
	defer src.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(src.Fd()), &st); err != nil {
		return fmt.Errorf("%w: %w", errStore, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size != v.Size || st.Mtim.Nano() != v.MtimeNS {
		return missing
	}
	err = link(int(src.Fd()), srcDir, filepath.Base(full), fd, name)
	switch {
	case err == nil && r.syncEach():
		// The content is what Git wrote, which Git may not have synced.
		if err := syncFD(int(src.Fd())); err != nil {
			_ = unix.Unlinkat(fd, name, 0)
			return errors.Join(err, syncFD(fd))
		}
		return nil
	case err == nil, errors.Is(err, unix.EEXIST):
		return err
	}
	created := false
	defer func() {
		if err != nil && created {
			_ = unix.Unlinkat(fd, name, 0)
			if r.single {
				err = errors.Join(err, syncFD(fd))
			}
		}
	}()
	tfd, err := unix.Openat(fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	created = true
	f := os.NewFile(uintptr(tfd), name)
	defer func() { err = errors.Join(err, f.Close()) }()
	dst := &destination{w: f}
	if _, err := io.Copy(dst, cancelable{ctx, src}); err != nil {
		if dst.err != nil {
			return dst.err
		}
		return fmt.Errorf("%w: %w", errStore, err)
	}
	if err := unix.Fchmod(tfd, uint32(v.Mode)&0o7777); err != nil {
		return err
	}
	if err := unix.UtimesNanoAt(fd, name, times(v.MtimeNS), unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if r.syncEach() {
		return syncFD(tfd)
	}
	return nil
}

// current is the state of name in the directory fd.
func (r *run) current(ctx context.Context, fd int, name string) (State, Reason, error) {
	// The descriptor, not a path, so that what is read is what the rename
	// or unlink below acts on.
	hash := func(rd io.Reader) ([32]byte, error) { return r.a.Objects.ObjectID(cancelable{ctx, rd}) }
	for try := 0; try < 5; try++ {
		var st unix.Stat_t
		switch err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
		case errors.Is(err, unix.ENOENT):
			return State{Absent: true}, "", nil
		case err != nil:
			return State{}, CannotCheck, nil
		}
		var res capture.ReadResult
		var err error
		link := st.Mode&unix.S_IFMT == unix.S_IFLNK
		switch {
		case link:
			var target string
			target, res, err = capture.ReadLinkAt(fd, name)
			if err == nil && res.Status == capture.ReadDone {
				res.ID, err = r.a.Objects.ObjectID(strings.NewReader(target))
			}
		case st.Mode&unix.S_IFMT == unix.S_IFREG:
			res, err = capture.ReadFileAt(fd, name, hash)
		default:
			return State{}, Conflict, nil
		}
		switch {
		case ctx.Err() != nil:
			return State{}, "", ctx.Err()
		case err != nil:
			return State{}, CannotCheck, nil
		case res.Status == capture.ReadDone:
			return State{Symlink: link, Object: res.ID}, "", nil
		case res.Status == capture.ReadDenied:
			return State{}, PermissionDenied, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return State{}, Unstable, nil
}

// cancelable ends a read once ctx is canceled.
type cancelable struct {
	ctx context.Context
	r   io.Reader
}

func (c cancelable) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// replace is the second phase of item i: the conflict check of spec
// section 4.2 and, right after it, the rename or unlink.
func (r *run) replace(ctx context.Context, i int, devs map[dirID]int, temps map[int]bool) (outcome Outcome, why Reason, err error) {
	it := r.items[i]
	want := State{Absent: true}
	if it.Target != nil {
		want = State{Symlink: it.Target.Symlink, Object: it.Target.Object}
	}
	skip := func(err error) (Outcome, Reason, error) {
		why, err := skipOrStop(err)
		return Skipped, why, err
	}
	// The folder is resolved again: it may have moved or become a link.
	fd, err := r.openParent(it.Path, false)
	cur := State{Absent: true}
	name := path.Base(it.Path)
	switch {
	case errors.Is(err, unix.ENOENT):
		fd = -1
	case err != nil:
		return skip(err)
	default:
		defer unix.Close(fd)
		// The temporary file of an item that is not renamed goes now, so
		// that the sync that follows makes its removal durable too.
		defer func() {
			if err != nil || outcome == Applied {
				return
			}
			removal := r.names.writing(fd)
			removed := temps[i] && unix.Unlinkat(fd, r.tempName(i), 0) == nil
			if removed {
				removal(r.tempName(i), false)
				delete(temps, i)
			}
			if r.single && (removed || outcome == Done) {
				if serr := syncFD(fd); serr != nil {
					outcome, why, err = "", "", serr
				}
			}
		}()
		if err := addDev(devs, fd); err != nil {
			return "", "", err
		}
		// The disk may have changed since the first phase.
		if why, err = r.collision(i); err != nil {
			return "", "", err
		} else if why != "" {
			return Skipped, why, nil
		}
		if cur, why, err = r.current(ctx, fd, name); err != nil {
			return "", "", err
		} else if why != "" {
			return Skipped, why, nil
		}
	}
	blocked, pre := r.blocked(i), r.pre[i]
	done := cur == want
	// A done item of a batch written again after a sync error is renamed
	// or unlinked again (spec section 4.3 step 3).
	rewrite := done && r.redo && fd >= 0 && blocked == ""
	if done && !rewrite {
		// A Git object that is there is never touched: its mode and mtime
		// are those of its link, or Git's.
		if fd >= 0 && it.Target != nil && blocked == "" && !it.Target.GitLink {
			if err := r.setMeta(fd, name, *it.Target); err != nil {
				return skip(err)
			}
		}
		return Done, "", nil
	}
	if !done {
		switch {
		case blocked != "" && it.Target != nil && it.Target.GitLink:
			// Another file at a Git object's path, which the checkpoint
			// does not capture (it stores no Git object).
			return Skipped, Conflict, nil
		case blocked != "":
			return Skipped, blocked, nil
		}
		captured := pre.Reason == ""
		if captured && cur != pre.State || (!captured || !r.overwrite) && cur != it.Expected || fd < 0 {
			return Skipped, Conflict, nil
		}
	}
	if err := failpoint.Inject("restore.replace"); err != nil {
		return "", "", err
	}
	wrote := func(string, bool) {}
	if fd >= 0 {
		wrote = r.names.writing(fd)
	}
	switch {
	case it.Target == nil:
		err = unlinkat(fd, name, 0)
		if rewrite && errors.Is(err, unix.ENOENT) {
			return Done, "", nil
		}
	case cur.Absent:
		// Never over a file created since the check.
		err = renameNoReplace(fd, r.tempName(i), name)
	default:
		err = renameat(fd, r.tempName(i), fd, name)
	}
	if err != nil {
		return skip(err)
	}
	if it.Target != nil && it.Target.GitLink {
		// rename(2) does nothing when both names are links of one file
		// (a redo of an object this restore linked), so the temporary
		// name may still be there.
		_ = unix.Unlinkat(fd, r.tempName(i), 0)
	}
	delete(temps, i)
	wrote(name, it.Target != nil)
	if r.single {
		if err := syncFD(fd); err != nil {
			return "", "", err
		}
	}
	return Applied, "", nil
}

// syncLink syncs the symlink name in fd itself, where the system can open
// one.
func (r *run) syncLink(fd int, name string) error {
	l, ok, err := openSymlink(fd, name)
	if !ok {
		return err
	}
	defer unix.Close(l)
	return syncFD(l)
}

// setMeta sets the mode and mtime of a path that already holds its target.
func (r *run) setMeta(fd int, name string, v Version) error {
	if v.Symlink {
		if err := unix.UtimesNanoAt(fd, name, times(v.MtimeNS), unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if r.syncEach() {
			return r.syncLink(fd, name)
		}
		return nil
	}
	f, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(f)
	if err := unix.Fchmod(f, uint32(v.Mode)&0o7777); err != nil {
		return err
	}
	if err := unix.UtimesNanoAt(fd, name, times(v.MtimeNS), unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if r.syncEach() {
		return syncFD(f)
	}
	return nil
}
