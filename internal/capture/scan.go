// This file holds the reconcile scanner (T1.2.4, phase 1 sections 5.3 and
// 5.4, architecture section 3.1): a stat scan of the whole workspace or of
// one subtree that compares what is on disk with the last known state and
// returns typed change candidates for the scheduler (T1.2.6).

package capture

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Stat is the stat tuple the scanner compares for a file or symlink:
// architecture section 3.1 names (size, mtime_ns, ctime_ns, inode), and
// Mode adds the file type and permission bits, which versions store.
// Two tuples are the same state only when every field is equal.
type Stat struct {
	// Mode is st_mode as lstat returns it: file type and permission bits.
	Mode    uint32
	Size    int64
	MtimeNs int64
	CtimeNs int64
	Inode   uint64
}

// ChangeKind is the kind of a Change.
type ChangeKind uint8

const (
	// ChangeCreated is an in-scope path on disk that the known state
	// does not have.
	ChangeCreated ChangeKind = iota + 1
	// ChangeModified is a known path whose stat tuple differs on disk.
	ChangeModified
	// ChangeDeleted is a known in-scope path that is no longer on disk.
	ChangeDeleted
)

// String returns a stable id for the kind.
func (k ChangeKind) String() string {
	switch k {
	case ChangeCreated:
		return "created"
	case ChangeModified:
		return "modified"
	case ChangeDeleted:
		return "deleted"
	}
	return fmt.Sprintf("change(%d)", int(k))
}

// Change is one change candidate.
type Change struct {
	Kind ChangeKind
	Path string
	// Stat is the tuple on disk; zero for ChangeDeleted.
	Stat Stat
}

// Known is the last known state a scan compares with: the Path State
// Table (Table) or a plain map (KnownMap). A scan reads it after its walk
// and changes nothing in it. A nil Known and a nil *Table are the empty
// state.
//
// Known may be live, as the table is (issue #56): a path recorded after
// its directory was listed then comes out deleted, and one removed from
// it after the path was stat'ed comes out created. The caller checks
// such candidates before it acts on them, as Scheduler.Scanned does.
type Known interface {
	// LookupStat returns the tuple of path and whether path is known.
	LookupStat(path string) (Stat, bool)
	// SubtreeStats yields every known path at or below dir ("." for
	// all) with its tuple, in no particular order.
	SubtreeStats(dir string) iter.Seq2[string, Stat]
}

// KnownMap is a Known held in a map from path to tuple.
type KnownMap map[string]Stat

// LookupStat returns the tuple of path.
func (m KnownMap) LookupStat(path string) (Stat, bool) {
	st, ok := m[path]
	return st, ok
}

// SubtreeStats yields the paths of m at or below dir.
func (m KnownMap) SubtreeStats(dir string) iter.Seq2[string, Stat] {
	return func(yield func(string, Stat) bool) {
		for p, st := range m {
			if inSubtree(p, dir) && !yield(p, st) {
				return
			}
		}
	}
}

// ScanResult is what one scan found.
type ScanResult struct {
	// Changes are the candidates, sorted by Path, one per path.
	Changes []Change
	// State is the new known state of the scanned subtree: every
	// in-scope file and symlink found at or below the scanned directory,
	// plus the known paths below an Unreadable directory or a mount the
	// scan did not enter, which keep their known tuple.
	State map[string]Stat
	// Unreadable lists, sorted, the directories that could not be opened
	// or whose entries could not be stat'ed (EACCES, EPERM). Known paths
	// below them are neither deleted nor changed: the scan cannot tell.
	Unreadable []string
	// Hidden lists the folders not entered because each is the root of a
	// mount that the scope does not know: the caller reads the mount
	// table again.
	Hidden []string
	// Unhidden lists, sorted, the mount points of Mounts.Since with a
	// Since above 0 whose whole folder the scan walked and below which it
	// found every known path that the mount could hide (T1.2.21).
	Unhidden []string
}

// Scan compares the in-scope files and symlinks at or below dir with
// known, the last known state, and returns the change candidates.
//
// root is the workspace root (an absolute path); dir is a slash-separated
// path relative to it, "." for a full scan. known gives the last tuple of
// paths relative to root (nil, or a nil *Table, is the empty state); only its paths at or
// below dir count, and Scan does not change it. A path is created when it
// is on disk and not in known, modified when its tuple differs (any
// field) and deleted when it is in known, in scope (scope.Decide) and not
// on disk. A known path that scope now excludes is neither: it is left
// out of the result. Renames are not paired: a renamed file is the
// deletion of its old path and the creation of its new one, and the
// reader's dedup keeps its content from being stored again.
//
// Directories are descended with openat and O_NOFOLLOW, so no link is
// ever followed, also not when an ancestor of dir was replaced by a link
// (then nothing at or below dir is on disk). A dir that is a file or a
// link is scanned as that one entry. Directories that scope excludes are
// not entered, nor is the root .git/ folder while protectGitDir is
// false. An unsupported subtree (Mounts.Unsupported) is out of scope, so
// it is not entered either and its known paths are not deleted (spec
// 6.3). Nor is a folder other than the root that is the root of a mount
// the scope does not have in Mounts.Supported: a mount made since the
// mount table was read; its known paths keep their known tuple, and the
// caller scans it once the scope has the mount. A known path that a mount
// hides is not deleted either: one below a mount point of Mounts.Since
// whose latest version is not newer than that mount (spec 6.3); a mount
// point whose folder the scan walked to the end with no such path kept,
// and nothing there left unchecked, is listed in Unhidden (T1.2.21).
// Other file types (FIFOs, sockets, devices) are not files in scope. An entry or directory that vanishes or is replaced while the
// scan runs (between openat, getdents and fstatat) counts as absent. The
// root must be a directory that can be opened and listed: a missing root
// is an error, never the deletion of every known file.
//
// Scan holds no state between calls and changes nothing on disk. Run
// alongside writes, it sees each directory and each entry at some moment
// during the scan, so the result may mix states from different moments;
// every candidate is still a path that was in that state, and the
// changes made after a directory was read come as watcher events or the
// next scan.
func Scan(root string, scope *Scope, dir string, known Known) (ScanResult, error) {
	return ScanContext(context.Background(), root, scope, dir, known)
}

// ScanContext is Scan, which stops with ctx's error at the next directory
// once ctx is done.
func ScanContext(ctx context.Context, root string, scope *Scope, dir string, known Known) (ScanResult, error) {
	if !fs.ValidPath(dir) {
		return ScanResult{}, fmt.Errorf("capture: scan %s: invalid path %q", root, dir)
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return ScanResult{}, fmt.Errorf("capture: scan %s: %w", root, err)
	}
	rootDir := os.NewFile(uintptr(fd), root)
	defer rootDir.Close()

	w := &scanner{ctx: ctx, scope: scope, state: map[string]Stat{}}
	if err := w.start(rootDir, dir); err != nil {
		return ScanResult{}, fmt.Errorf("capture: scan %s: %w", root, err)
	}
	if known == nil {
		known = KnownMap(nil)
	}
	return w.result(dir, known), nil
}

// scanner holds what one Scan found on disk.
type scanner struct {
	ctx        context.Context
	scope      *Scope
	state      map[string]Stat
	unreadable []string
	// hidden lists the folders not entered because each is the root of a
	// mount that the scope does not know (T1.2.16).
	hidden []string
	// walked lists the mount points of Mounts.Since with a Since above 0
	// whose folder was walked to the end (T1.2.21).
	walked []string
}

// gone reports whether err says that an entry vanished or was replaced
// (by a file or a link) between two steps of the scan.
func gone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
}

// denied reports whether err is a permission error.
func denied(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM)
}

// start walks dir: the root itself, or the ancestors of dir one openat at
// a time and then dir as an entry of its parent.
func (w *scanner) start(rootDir *os.File, dir string) error {
	if dir == "." {
		return w.walk(rootDir, ".")
	}
	segs := strings.Split(dir, "/")
	// Below a .git/ folder nothing is in scope; .git itself is visited,
	// and visit enters it only if it is in scope.
	if len(segs) > 1 && w.scope.gitContentOut(segs) {
		return nil
	}
	parent := rootDir
	for i := range len(segs) - 1 {
		rel := strings.Join(segs[:i+1], "/")
		if w.scope.decideOne(segs[:i+1], true).Class != InScope {
			return nil
		}
		next, err := w.open(parent, segs[i], rel)
		if parent != rootDir {
			parent.Close()
		}
		if next == nil || err != nil {
			return err
		}
		parent = next
	}
	if parent != rootDir {
		defer parent.Close()
	}
	parentRel := "."
	if len(segs) > 1 {
		parentRel = strings.Join(segs[:len(segs)-1], "/")
	}
	err := w.visit(parent, parentRel, segs[len(segs)-1])
	if errors.Is(err, errDenied) {
		w.unreadable = append(w.unreadable, parentRel)
		return nil
	}
	return err
}

// open opens the directory name in parent without following a link. It
// returns nil and no error when the directory is gone or not readable,
// or is the root of a mount that the scope does not know as a supported
// mount point; the latter two are recorded.
func (w *scanner) open(parent *os.File, name, rel string) (*os.File, error) {
	scanHook("open", rel)
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case err == nil && !w.scope.mountPoint(rel):
		root, err := mountRoot(fd)
		if err != nil || root {
			unix.Close(fd)
		}
		if err != nil {
			return nil, fmt.Errorf("statx %s: %w", rel, err)
		}
		if root {
			w.hidden = append(w.hidden, rel)
			return nil, nil
		}
		return os.NewFile(uintptr(fd), rel), nil
	case err == nil:
		return os.NewFile(uintptr(fd), rel), nil
	case gone(err):
		return nil, nil
	case denied(err):
		w.unreadable = append(w.unreadable, rel)
		return nil, nil
	}
	return nil, fmt.Errorf("open %s: %w", rel, err)
}

// walk records every entry of the open directory d, whose path is rel.
func (w *scanner) walk(d *os.File, rel string) error {
	scanHook("list", rel)
	if err := w.ctx.Err(); err != nil {
		return err
	}
	names, err := d.Readdirnames(-1)
	if err != nil {
		// A directory removed after it was opened fails getdents with
		// ENOENT: it counts as absent, like one gone before openat. Only
		// the root, which must exist, is an error.
		if gone(err) && rel != "." {
			return nil
		}
		return fmt.Errorf("list %s: %w", rel, err)
	}
	for _, name := range names {
		if err := w.visit(d, rel, name); err != nil {
			if errors.Is(err, errDenied) {
				w.unreadable = append(w.unreadable, rel)
				return nil
			}
			return err
		}
	}
	if w.scope.mounts.Since[rel] > 0 {
		w.walked = append(w.walked, rel)
	}
	return nil
}

// mountRoot reports whether the open directory fd is the root of a mount:
// a mount made since the scope's mount table was read (spec 6.3), which
// the scan must not enter, since it may hide files that were not deleted
// or be of a refused type. A btrfs subvolume is on another device but is
// not a mount root, so it is entered. Where statx is refused (ENOSYS,
// EPERM from a seccomp filter) or does not report mount roots (Linux
// before 5.8), no folder counts as one: only the mount table shows the
// new mount, at its next poll.
func mountRoot(fd int) (bool, error) {
	var stx unix.Statx_t
	err := statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_TYPE, &stx)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return stx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 && stx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, nil
}

// statx is unix.Statx; tests replace it to refuse the call.
var statx = unix.Statx

// scanHook is called with the step ("open", "list" or "stat") and the
// path just before each system call of the walk. Tests replace it to
// change the tree at that exact point.
var scanHook = func(step, rel string) {}

// errDenied says that an entry of a directory could not be stat'ed: the
// directory is unreadable as a whole.
var errDenied = errors.New("permission denied")

// visit records the entry name of the open directory parent (path
// parentRel): a file or symlink in scope goes to the state, a directory
// in scope is walked.
func (w *scanner) visit(parent *os.File, parentRel, name string) error {
	rel := name
	if parentRel != "." {
		rel = parentRel + "/" + name
	}
	var st unix.Stat_t
	scanHook("stat", rel)
	if err := unix.Fstatat(int(parent.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		switch {
		case gone(err):
			return nil
		case denied(err):
			return errDenied
		}
		return fmt.Errorf("stat %s: %w", rel, err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG, unix.S_IFLNK:
		if w.scope.decideOne(strings.Split(rel, "/"), false).Class == InScope {
			w.state[rel] = statOf(&st)
		}
	case unix.S_IFDIR:
		segs := strings.Split(rel, "/")
		if w.scope.decideOne(segs, true).Class != InScope || w.scope.gitContentOut(segs) {
			return nil
		}
		d, err := w.open(parent, name, rel)
		if d == nil || err != nil {
			return err
		}
		defer d.Close()
		return w.walk(d, rel)
	}
	return nil
}

// statOf converts an lstat result to the tuple.
func statOf(st *unix.Stat_t) Stat {
	return Stat{
		Mode:    st.Mode,
		Size:    st.Size,
		MtimeNs: st.Mtim.Nano(),
		CtimeNs: st.Ctim.Nano(),
		Inode:   st.Ino,
	}
}

// inSubtree reports whether rel is dir or below it.
func inSubtree(rel, dir string) bool {
	return dir == "." || rel == dir || strings.HasPrefix(rel, dir+"/")
}

// result compares what the scan found with known.
func (w *scanner) result(dir string, known Known) ScanResult {
	slices.Sort(w.unreadable)
	w.unreadable = slices.Compact(w.unreadable)
	res := ScanResult{State: w.state, Unreadable: w.unreadable, Hidden: w.hidden}
	for p, st := range w.state {
		old, ok := known.LookupStat(p)
		switch {
		case !ok:
			res.Changes = append(res.Changes, Change{Kind: ChangeCreated, Path: p, Stat: st})
		case old != st:
			res.Changes = append(res.Changes, Change{Kind: ChangeModified, Path: p, Stat: st})
		}
	}
	// The paths not found are judged after the walk of known, which may
	// hold the lock of a *Table that versionOf takes again.
	type missing struct {
		path string
		st   Stat
	}
	var gone []missing
	for p, st := range known.SubtreeStats(dir) {
		if _, ok := w.state[p]; !ok {
			gone = append(gone, missing{p, st})
		}
	}
	// The mount points that a known path kept as hidden shows may hide
	// something (T1.2.21).
	hiding := map[string]bool{}
	for _, m := range gone {
		p := m.path
		if w.scope.Decide(p, false).Class != InScope {
			continue
		}
		if slices.ContainsFunc(w.unreadable, func(u string) bool { return inSubtree(p, u) }) ||
			slices.ContainsFunc(w.hidden, func(h string) bool { return inSubtree(p, h) }) {
			w.state[p] = m.st
			continue
		}
		if ds := w.scope.hiders(p, versionOf(known, p)); len(ds) > 0 {
			for _, d := range ds {
				hiding[d] = true
			}
			w.state[p] = m.st
			continue
		}
		res.Changes = append(res.Changes, Change{Kind: ChangeDeleted, Path: p})
	}
	res.Unhidden = w.unhidden(hiding)
	slices.SortFunc(res.Changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
	return res
}

// unhidden returns, sorted, the mount points walked to the end that hide
// nothing: no known path below one that its Since may hide was kept as
// hidden (hiding), and no folder at or below it, nor above it, could not
// be read or was the root of a mount the scope does not know, since the
// known paths there could not be checked.
func (w *scanner) unhidden(hiding map[string]bool) []string {
	var out []string
	for _, d := range w.walked {
		overlaps := func(u string) bool { return inSubtree(u, d) || inSubtree(d, u) }
		if hiding[d] || slices.ContainsFunc(w.unreadable, overlaps) || slices.ContainsFunc(w.hidden, overlaps) {
			continue
		}
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

// versionOf is the id of the latest version of the known path p, when
// known holds versions (a *Table), else 0.
func versionOf(known Known, p string) int64 {
	if t, ok := known.(interface{ Lookup(string) (Entry, bool) }); ok {
		e, _ := t.Lookup(p)
		return e.Version
	}
	return 0
}

// ScanDir says which reconcile scan an event of the watcher calls for
// (section 5.4): the whole workspace (".") after OpOverflow, events having
// been lost, and the directory itself after a directory OpCreate or
// OpMovedTo, since files may have been made in it before its watch
// existed. Other events call for no scan here. A directory OpDelete ends
// in a subtree scan of that directory after the 200 ms grace of section
// 5.4, which reports its known files deleted; the scheduler (T1.2.6)
// starts it after the delay. A directory OpMovedFrom without its pair
// needs no scan: the scheduler gives a tombstone to each known path it
// took out of the table at the moved-from.
func (e Event) ScanDir() (string, bool) {
	switch {
	case e.Op == OpOverflow:
		return ".", true
	case e.Dir && (e.Op == OpCreate || e.Op == OpMovedTo):
		return e.Path, true
	}
	return "", false
}

// unwatchedPeriod is the period of the stat scan of the directories
// without a live watch (spec 6.2, scenario S-13).
const unwatchedPeriod = 30 * time.Second

// UnwatchedLoop protects the directories of one workspace that have no
// live watch (spec 6.2, scenario S-13, issue #52): every 30 s it retries
// their watches (Watcher.RetryWatches), then scans each of them with Scan
// and hands the result to the scheduler as a scan the caller ran
// (Scheduler.Scanned), whose candidates are read as reconcile changes.
// A change in an unwatched directory is so offered within 30 s plus the
// scan time. A scan that fails or cannot read its directory keeps its gap
// open in scan mode, as for any other scan.
//
// The owner of the workspace starts Run and stops it with its context
// before it closes the watcher and the scheduler.
type UnwatchedLoop struct {
	w *Watcher
	s *Scheduler
	// ticker returns the channel of a ticker with period d and its stop
	// function. Tests replace it so they do not wait 30 s.
	ticker func(d time.Duration) (<-chan time.Time, func())
}

// NewUnwatchedLoop returns the loop of the workspace that w watches and
// s schedules. The scans compare with the Path State Table of s.
func NewUnwatchedLoop(w *Watcher, s *Scheduler) *UnwatchedLoop {
	s.mu.Lock()
	s.watched = w.Watched
	s.mu.Unlock()
	return &UnwatchedLoop{w: w, s: s, ticker: newTicker}
}

func newTicker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// Run runs Tick every 30 s until ctx is done. A pass that takes longer
// than the period delays the next one; passes never overlap.
func (l *UnwatchedLoop) Run(ctx context.Context) {
	tick, stop := l.ticker(unwatchedPeriod)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			l.Tick()
		}
	}
}

// Tick runs one pass: it lists the directories without a watch, retries
// their watches, then scans every listed directory that has no listed
// ancestor. The scan comes after the retry, so a directory watched again
// misses nothing: a change from before its watch is found by the scan, a
// later one comes as an event. A pass with nothing unwatched does
// nothing.
func (l *UnwatchedLoop) Tick() {
	// The retry covers every folder without a watch, also those of .git/
	// that UnwatchedDirs leaves out while protectGitDir is false: they are
	// watched for git_op. Only the listed ones are scanned.
	dirs := l.w.UnwatchedDirs()
	if len(dirs) == 0 && !l.w.anyUnwatched() {
		return
	}
	listed := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		listed[d] = true
	}
	tops := slices.DeleteFunc(slices.Clone(dirs), func(d string) bool {
		return hasAncestorIn(d, listed) // the scan of the ancestor covers d
	})
	// Before the retry gives a folder its watch: a barrier still counts it
	// as unwatched until its scan has reported (spec 2.2).
	works := make(map[string]Work, len(tops))
	for _, d := range tops {
		l.s.Expose(d)
		works[d] = l.s.TrackScanAt(d, 1)
	}
	l.w.RetryWatches()
	for _, d := range tops {
		res, err := Scan(l.w.root, l.w.currentScope(), d, l.s.table)
		l.s.Scanned(works[d], res, err)
	}
}

// hasAncestorIn reports whether a directory strictly above rel is in set.
func hasAncestorIn(rel string, set map[string]bool) bool {
	for rel != "." {
		rel = path.Dir(rel)
		if set[rel] {
			return true
		}
	}
	return false
}
