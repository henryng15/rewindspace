//go:build linux

// This file holds the inotify watcher (T1.2.3, phase 1 section 5.4): one
// inotify instance per workspace, one watch per in-scope directory, and
// the ENOSPC and IN_Q_OVERFLOW handling of spec section 6.2. It turns raw
// inotify events into a small typed stream for the scheduler (T1.2.6).

package capture

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Op is the kind of an Event.
type Op uint8

const (
	// OpCreate is IN_CREATE: a file, directory or link was created.
	OpCreate Op = iota + 1
	// OpModify is IN_MODIFY: a file was written to.
	OpModify
	// OpCloseWrite is IN_CLOSE_WRITE: a file open for writing was closed.
	OpCloseWrite
	// OpAttrib is IN_ATTRIB: metadata changed (mode, owner, times, links).
	OpAttrib
	// OpDelete is IN_DELETE: an entry was removed.
	OpDelete
	// OpMovedFrom is IN_MOVED_FROM: an entry was renamed away from Path.
	OpMovedFrom
	// OpMovedTo is IN_MOVED_TO: an entry was renamed to Path.
	OpMovedTo
	// OpOverflow means events of this workspace may have been lost: the
	// kernel queue overflowed (IN_Q_OVERFLOW), or a directory renamed
	// inside the workspace landed after a directory in its subtree was
	// renamed again or replaced, so its watches could not be moved
	// without dropping queued events. It is the gap signal of section
	// 5.4: the caller starts a gap and a full reconcile scan (T1.2.4) of
	// this workspace. Path is empty.
	OpOverflow
	// OpRootGone says the workspace root was deleted, moved or unmounted
	// (IN_DELETE_SELF, IN_MOVE_SELF or IN_UNMOUNT on the root). It comes
	// once; Path is empty.
	OpRootGone
	// OpSync answers Sync: every event that was queued when it was asked
	// for has been delivered before it. Cookie is the id given to Sync.
	OpSync
)

// String returns the name of the op.
func (o Op) String() string {
	switch o {
	case OpCreate:
		return "create"
	case OpModify:
		return "modify"
	case OpCloseWrite:
		return "close_write"
	case OpAttrib:
		return "attrib"
	case OpDelete:
		return "delete"
	case OpMovedFrom:
		return "moved_from"
	case OpMovedTo:
		return "moved_to"
	case OpOverflow:
		return "overflow"
	case OpRootGone:
		return "root_gone"
	case OpSync:
		return "sync"
	}
	return fmt.Sprintf("op(%d)", int(o))
}

// Event is one change the watcher saw.
//
// Path is slash-separated and relative to the workspace root. It may be
// an excluded path (a secret file, a node_modules directory created in a
// watched directory): the watcher only guarantees that no watch exists at
// or below an excluded directory, so the caller applies the scope to every
// event. A rename is an OpMovedFrom and an OpMovedTo with the same nonzero
// Cookie; the watcher does not pair them for the caller (T1.2.6 does), and
// a half without its pair moved out of or into the workspace. The two
// halves can come in either order: events from inside a directory that is
// being renamed are held until that directory's pair arrives, so a
// subdirectory moved out of it meanwhile can show its moved-to first.
//
// An OpCreate or OpMovedTo event of a directory comes only after the
// watcher has watched that directory and every in-scope directory below
// it, so a scan of the subtree that starts after the event misses no
// change: anything that changes later produces its own event.
type Event struct {
	Op     Op
	Path   string
	Dir    bool
	Cookie uint32
}

// eventBuffer is the capacity of the event channel. When the caller falls
// further behind, the reader stops reading and the kernel queue
// (fs.inotify.max_queued_events) fills until it overflows, which the
// caller learns as OpOverflow.
const eventBuffer = 4096

// readBuffer holds the raw events of one read.
const readBuffer = 64 << 10

// maxEventSize is the size of the largest raw event: the header and a
// name of NAME_MAX bytes with its NUL.
const maxEventSize = unix.SizeofInotifyEvent + 255 + 1

// movePairWindow is how long a directory's IN_MOVED_FROM waits for the
// IN_MOVED_TO with its cookie (section 5.4 pairs renames within 100 ms).
// Without it, the directory moved out of the workspace and its watches go.
const movePairWindow = 100 * time.Millisecond

// watchMask is what every watch asks for. IN_ONLYDIR and IN_DONT_FOLLOW
// keep a directory that was replaced by a file or a symlink from being
// watched (links are never followed, spec 1.1). IN_EXCL_UNLINK drops
// events on files after they were unlinked.
const watchMask = unix.IN_CREATE | unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB |
	unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF |
	unix.IN_ONLYDIR | unix.IN_DONT_FOLLOW | unix.IN_EXCL_UNLINK

// addWatchFunc is inotify_add_watch. Tests replace it to run out of
// watches at a chosen count.
type addWatchFunc func(fd int, path string, mask uint32) (int, error)

// Watcher watches the in-scope directories of one workspace with its own
// inotify instance, so the queue limit and IN_Q_OVERFLOW are per
// workspace (section 5.4).
//
// The watch registry is a tree of the directories the watcher knows, each
// with its watch descriptor or none. A directory has no watch when
// inotify_add_watch failed with ENOSPC on it or on an ancestor (spec 6.2:
// the subtree is unwatched) or with another error such as EACCES;
// UnwatchedDirs lists them for the status (`unwatched_dirs`) and for the
// periodic stat scan of unwatched subtrees.
type Watcher struct {
	root     string
	fsys     fs.FS
	scope    *Scope
	addWatch addWatchFunc

	file   *os.File // the inotify instance, read through the runtime poller
	fd     int      // its descriptor, used under mu while the file is open
	events chan Event

	done      chan struct{} // closed by Close
	exited    chan struct{} // closed when the reader returns
	closeOnce sync.Once
	closeErr  error

	mu       sync.Mutex
	closed   bool
	err      error
	rootDir  *dirNode
	byWD     map[int]*dirNode
	pending  map[uint32]*pendingMove // directories moved away, by cookie
	rootGone bool
	syncs    []*syncReq
}

// syncReq is a Sync not answered yet. The reader counts, then, the bytes
// queued and the directory moves waiting for their pair.
type syncReq struct {
	id      uint32
	counted bool
	left    int
	moves   []uint32
}

// dirNode is one directory of the registry.
type dirNode struct {
	parent   *dirNode
	name     string
	wd       int // -1 when the directory has no watch
	children map[string]*dirNode
	// moving is set on a directory that was renamed away and waits for
	// its IN_MOVED_TO. While set, the node has no parent.
	moving *pendingMove
}

// pendingMove is a directory renamed away whose IN_MOVED_TO has not come.
type pendingMove struct {
	node     *dirNode
	deadline time.Time
	// held are raw events from inside the subtree that came before the
	// pair was resolved: their path is known only once it is.
	held []rawEvent
}

type rawEvent struct {
	wd     int
	mask   uint32
	cookie uint32
	name   string
}

// NewWatcher creates an inotify instance for the workspace at root (an
// absolute path), watches root and every in-scope directory below it
// that scope allows, and starts delivering events. root must be a
// directory that can be watched; running out of watches (ENOSPC) is not
// an error: the directories left over are listed by UnwatchedDirs.
func NewWatcher(root string, scope *Scope) (*Watcher, error) {
	return newWatcher(root, scope, unix.InotifyAddWatch)
}

func newWatcher(root string, scope *Scope, add addWatchFunc) (*Watcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("capture: inotify_init1: %w", err)
	}
	w := &Watcher{
		root:     root,
		fsys:     os.DirFS(root),
		scope:    scope,
		addWatch: add,
		// A non-blocking descriptor is read through the runtime poller,
		// so Close interrupts a read and read deadlines work.
		file:    os.NewFile(uintptr(fd), "inotify"),
		fd:      fd,
		events:  make(chan Event, eventBuffer),
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
		rootDir: &dirNode{wd: -1},
		byWD:    map[int]*dirNode{},
		pending: map[uint32]*pendingMove{},
	}
	if _, err := w.addWatch(fd, root, watchMask); err != nil && !errors.Is(err, unix.ENOSPC) {
		w.file.Close()
		return nil, fmt.Errorf("capture: watch %s: %w", root, err)
	}
	w.mu.Lock()
	w.addTree(w.rootDir, ".", nil)
	w.mu.Unlock()
	go w.run()
	return w, nil
}

// Events returns the event stream. It is closed after Close, or after a
// read error that Err returns.
func (w *Watcher) Events() <-chan Event { return w.events }

// Sync asks for an OpSync event with id after every event that the kernel
// has queued by now, so that a barrier drains them (spec 2.2 step 1).
func (w *Watcher) Sync(id uint32) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.syncs = append(w.syncs, &syncReq{id: id})
	// Wakes the reader, which is waiting for events.
	_ = w.file.SetReadDeadline(time.Unix(1, 0))
}

// Watched reports whether the directory rel has a live watch.
func (w *Watcher) Watched(rel string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.rootDir
	if rel != "." {
		for _, name := range strings.Split(rel, "/") {
			if n = n.children[name]; n == nil {
				return false
			}
		}
	}
	return n.wd >= 0
}

// queued is the number of bytes of events in the kernel queue, 0 when it
// cannot be told. It runs with w.mu held.
func (w *Watcher) queued() int {
	n, err := unix.IoctlGetInt(w.fd, unix.TIOCINQ)
	if err != nil {
		return 0
	}
	return n
}

// answered counts the syncs not counted yet and returns the OpSync events
// of those that are done. It runs with w.mu held.
func (w *Watcher) answered() []Event {
	var out []Event
	w.syncs = slices.DeleteFunc(w.syncs, func(r *syncReq) bool {
		if !r.counted {
			r.counted, r.left = true, w.queued()
			for cookie := range w.pending {
				r.moves = append(r.moves, cookie)
			}
		}
		done := r.left <= 0 && !slices.ContainsFunc(r.moves, func(c uint32) bool { return w.pending[c] != nil })
		if done {
			out = append(out, Event{Op: OpSync, Cookie: r.id})
		}
		return done
	})
	return out
}

// UnwatchedDirs lists the directories that have no live watch, sorted,
// as paths relative to the root ("." for the root itself). The root .git/
// and its folders are left out while protectGitDir is false: they are
// watched only for git_op, and are out of scope (spec 1.5 and 2.2).
func (w *Watcher) UnwatchedDirs() []string {
	return w.dirs(func(n *dirNode, rel string) bool {
		return n.wd < 0 && !w.scope.gitContentOut(strings.Split(rel, "/"))
	})
}

// anyUnwatched reports whether a directory has no live watch, including
// those that UnwatchedDirs leaves out.
func (w *Watcher) anyUnwatched() bool {
	return len(w.dirs(func(n *dirNode, _ string) bool { return n.wd < 0 })) > 0
}

// RetryWatches tries again to watch the directories that have no live
// watch (spec 6.2), so a raised fs.inotify.max_user_watches, or a
// directory that became readable, takes effect without a restart. Each
// directory without a watch whose parent has one (or the root) is walked
// again as at start: its subtree is watched as far as the limit now
// allows, directories made in it meanwhile join the registry and those
// removed meanwhile leave it, as no event reported them.
//
// A directory that gets its watch here reports no event for what changed
// while it had none: the caller scans it after this call (UnwatchedLoop),
// so a change from before the watch is found by that scan and a later one
// comes as an event.
func (w *Watcher) RetryWatches() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	var tops []*dirNode
	var visit func(n *dirNode)
	visit = func(n *dirNode) {
		if n.wd < 0 {
			tops = append(tops, n)
			return
		}
		for _, c := range n.children {
			visit(c)
		}
	}
	visit(w.rootDir)
	for _, n := range tops {
		rel, pm, ok := w.rel(n)
		if !ok || pm != nil {
			continue
		}
		seen := map[*dirNode]bool{n: true}
		if !w.addTree(n, rel, seen) && n != w.rootDir {
			// The directory vanished or was replaced.
			w.removeTree(n)
		}
		w.prune(n, seen)
	}
}

// SetScope replaces the scope of the watcher, after a settings change or
// a re-register (T1.2.12), and walks the tree again as at start: every
// directory the new scope keeps in scope is watched, and every directory
// it takes out loses its watch and leaves the registry. Directories
// renamed away and waiting for their pair keep waiting. A directory that
// gets its watch here reports no event for what it holds: the caller
// scans what the new scope brings in after this call.
func (w *Watcher) SetScope(scope *Scope) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.scope = scope
	seen := map[*dirNode]bool{w.rootDir: true}
	w.addTree(w.rootDir, ".", seen)
	w.prune(w.rootDir, seen)
}

// currentScope returns the scope, which SetScope may replace.
func (w *Watcher) currentScope() *Scope {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.scope
}

// watchedDirs lists the directories that have a live watch, sorted.
func (w *Watcher) watchedDirs() []string {
	return w.dirs(func(n *dirNode, _ string) bool { return n.wd >= 0 })
}

func (w *Watcher) dirs(keep func(n *dirNode, rel string) bool) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	var visit func(n *dirNode, rel string)
	visit = func(n *dirNode, rel string) {
		if keep(n, rel) {
			out = append(out, rel)
		}
		for name, c := range n.children {
			visit(c, path.Join(rel, name))
		}
	}
	visit(w.rootDir, ".")
	slices.Sort(out)
	return out
}

// Err returns the read error that ended the event stream, if any.
func (w *Watcher) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Close stops the watcher and closes its inotify instance, which removes
// every watch. It waits for the reader to stop; the event stream is then
// closed. Calling it again returns the first result.
func (w *Watcher) Close() error {
	w.closeOnce.Do(func() {
		close(w.done)
		w.mu.Lock()
		w.closed = true
		w.closeErr = w.file.Close()
		w.mu.Unlock()
	})
	<-w.exited
	return w.closeErr
}

// run reads raw events until Close or a read error.
func (w *Watcher) run() {
	defer close(w.exited)
	defer close(w.events)
	buf := make([]byte, readBuffer)
	for {
		w.mu.Lock()
		if synced := w.answered(); len(synced) > 0 {
			w.mu.Unlock()
			if !w.send(synced) {
				return
			}
			continue
		}
		deadline := w.nextDeadline()
		if !deadline.IsZero() {
			// A deadline already past would fail the read without trying
			// it; queued events come first.
			deadline = later(deadline, time.Now().Add(time.Millisecond))
		}
		// Setting a deadline fails only once the file is closed, which
		// the read reports.
		_ = w.file.SetReadDeadline(deadline)
		// Unlocked only now, so that a Sync wakes the read.
		w.mu.Unlock()
		n, err := w.file.Read(buf)

		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			return
		}
		for _, r := range w.syncs {
			if r.counted {
				r.left -= n
			}
		}
		out, err := w.step(buf[:max(n, 0)], err, time.Now())
		if err != nil {
			w.err = err
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()

		if !w.send(out) {
			return
		}
	}
}

// send delivers out, and reports false once the watcher is closed.
func (w *Watcher) send(out []Event) bool {
	for _, ev := range out {
		select {
		case w.events <- ev:
		case <-w.done:
			return false
		}
	}
	return true
}

// step handles the result of one read: raw holds the events read, err
// the read error. It runs with w.mu held and returns the events for the
// caller, or the error that ends the stream. now is the time of the read.
func (w *Watcher) step(raw []byte, err error, now time.Time) ([]Event, error) {
	var out []Event
	// drained says the kernel queue was empty after this read, so every
	// event queued before it has been handled. Only then can a directory
	// renamed away be sure its IN_MOVED_TO is not waiting in the queue
	// behind a reader that fell behind.
	var drained bool
	switch {
	case err == nil:
		out = w.handle(raw, out)
		drained = len(raw) <= readBuffer-maxEventSize
	case errors.Is(err, os.ErrDeadlineExceeded):
		// A Sync wakes the reader with events still queued.
		drained = w.queued() == 0
	default:
		return nil, fmt.Errorf("capture: read inotify events: %w", err)
	}
	if drained {
		w.expire(now)
	}
	return out, nil
}

// handle translates the raw events of one read.
func (w *Watcher) handle(buf []byte, out []Event) []Event {
	for len(buf) >= unix.SizeofInotifyEvent {
		ev := rawEvent{
			wd:     int(int32(binary.NativeEndian.Uint32(buf[0:]))),
			mask:   binary.NativeEndian.Uint32(buf[4:]),
			cookie: binary.NativeEndian.Uint32(buf[8:]),
		}
		size := int(binary.NativeEndian.Uint32(buf[12:]))
		name := buf[unix.SizeofInotifyEvent:min(len(buf), unix.SizeofInotifyEvent+size)]
		for len(name) > 0 && name[len(name)-1] == 0 {
			name = name[:len(name)-1]
		}
		ev.name = string(name)
		buf = buf[min(len(buf), unix.SizeofInotifyEvent+size):]
		out = w.translate(ev, out)
	}
	return out
}

// opFor returns the op of a raw event mask, 0 for none.
func opFor(mask uint32) Op {
	switch {
	case mask&unix.IN_CREATE != 0:
		return OpCreate
	case mask&unix.IN_MODIFY != 0:
		return OpModify
	case mask&unix.IN_CLOSE_WRITE != 0:
		return OpCloseWrite
	case mask&unix.IN_ATTRIB != 0:
		return OpAttrib
	case mask&unix.IN_DELETE != 0:
		return OpDelete
	case mask&unix.IN_MOVED_FROM != 0:
		return OpMovedFrom
	case mask&unix.IN_MOVED_TO != 0:
		return OpMovedTo
	}
	return 0
}

// translate updates the registry for one raw event and appends what the
// caller sees, following section 5.4.
func (w *Watcher) translate(ev rawEvent, out []Event) []Event {
	if ev.mask&unix.IN_Q_OVERFLOW != 0 {
		// Events were lost, so the registry may miss directories created
		// or keep ones removed meanwhile. Fix it before the caller starts
		// its reconcile scan.
		w.resync()
		return append(out, Event{Op: OpOverflow})
	}
	n := w.byWD[ev.wd]
	if n == nil {
		// A watch the registry already dropped: its queued events and its
		// IN_IGNORED still arrive.
		return out
	}
	if ev.mask&unix.IN_IGNORED != 0 {
		// The kernel removed the watch: the directory is gone, or its
		// filesystem was unmounted.
		delete(w.byWD, ev.wd)
		n.wd = -1
		if n == w.rootDir {
			return w.gone(out)
		}
		w.removeTree(n)
		return out
	}
	if ev.name == "" {
		// An event on the watched directory itself. Its parent reports
		// the same change with a name, except for the root.
		if n == w.rootDir && ev.mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_UNMOUNT) != 0 {
			return w.gone(out)
		}
		return out
	}
	rel, pm, ok := w.rel(n)
	if !ok {
		return out
	}
	if pm != nil {
		pm.held = append(pm.held, ev)
		return out
	}
	op := opFor(ev.mask)
	if op == 0 {
		return out
	}
	dir := ev.mask&unix.IN_ISDIR != 0
	childRel := path.Join(rel, ev.name)
	e := Event{Op: op, Path: childRel, Dir: dir, Cookie: ev.cookie}
	if !dir {
		return append(out, e)
	}
	switch op {
	case OpCreate:
		w.addChild(n, ev.name, childRel)
	case OpMovedTo:
		if pm := w.pending[ev.cookie]; pm != nil {
			delete(w.pending, ev.cookie)
			return w.landed(pm, n, ev.name, childRel, e, out)
		}
		w.addChild(n, ev.name, childRel)
	case OpMovedFrom:
		if c := n.children[ev.name]; c != nil {
			n.unlink(c)
			c.moving = &pendingMove{node: c, deadline: time.Now().Add(movePairWindow)}
			w.pending[ev.cookie] = c.moving
		}
	case OpDelete:
		if c := n.children[ev.name]; c != nil {
			w.removeTree(c)
		}
	}
	return append(out, e)
}

// addChild watches the new directory name of parent, at rel, and its
// subtree, unless the scope excludes it.
func (w *Watcher) addChild(parent *dirNode, name, rel string) {
	if w.scope.Decide(rel, true).Class != InScope {
		if old := parent.children[name]; old != nil {
			w.removeTree(old)
		}
		return
	}
	if c := parent.child(name); !w.addTree(c, rel, nil) {
		// The directory vanished or was replaced before the walk.
		w.removeTree(c)
	}
}

// landed attaches a directory renamed inside the workspace at its new
// place, then replays the events held while it was away.
func (w *Watcher) landed(pm *pendingMove, parent *dirNode, name, rel string, e Event, out []Event) []Event {
	c := pm.node
	c.moving = nil
	if old := parent.children[name]; old != nil {
		// rename(2) replaced an empty directory.
		w.removeTree(old)
	}
	parent.link(name, c)
	if w.scope.Decide(rel, true).Class != InScope {
		// Renamed to an excluded name such as node_modules.
		w.removeTree(c)
	} else {
		// A directory made in the subtree just before the rename was gone
		// from its old path when its IN_CREATE was handled, so that walk
		// could not watch it (T1.2.3: a directory's OpMovedTo comes once
		// every directory below it is watched). Walk the subtree again at
		// its new path; the watches it has come back with their
		// descriptors. If rel is gone already, c is renamed or removed
		// again and its next event says where to.
		if _, stale := w.walk(c, rel, nil, true); stale {
			// A watched directory of the subtree was renamed again or
			// replaced before this event: the events still queued on its
			// watch cannot be placed, and replacing the watch would drop
			// them quietly. Report a loss, as for IN_Q_OVERFLOW, so the
			// caller records a gap and scans (spec 2.2).
			out = append(out, e)
			w.resync()
			return append(out, Event{Op: OpOverflow})
		}
	}
	out = append(out, e)
	for _, h := range pm.held {
		out = w.translate(h, out)
	}
	return out
}

// gone reports the loss of the root once.
func (w *Watcher) gone(out []Event) []Event {
	if w.rootGone {
		return out
	}
	w.rootGone = true
	return append(out, Event{Op: OpRootGone})
}

// rel returns the path of n relative to the root. pm is set when n lies in
// a directory renamed away whose pair has not come yet. ok is false when
// n is no longer in the tree.
func (w *Watcher) rel(n *dirNode) (rel string, pm *pendingMove, ok bool) {
	var names []string
	top := n
	for top.parent != nil {
		names = append(names, top.name)
		top = top.parent
	}
	switch {
	case top == w.rootDir:
	case top.moving != nil:
		return "", top.moving, true
	default:
		return "", nil, false
	}
	slices.Reverse(names)
	return path.Join(append([]string{"."}, names...)...), nil, true
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// nextDeadline is the earliest deadline of the pending moves, zero for
// none.
func (w *Watcher) nextDeadline() time.Time {
	var d time.Time
	for _, pm := range w.pending {
		if d.IsZero() || pm.deadline.Before(d) {
			d = pm.deadline
		}
	}
	return d
}

// expire drops the directories renamed away whose pair did not come in
// time: they left the workspace (section 5.4, IN_MOVED_FROM without pair),
// so their watches go and their held events are dropped.
func (w *Watcher) expire(now time.Time) {
	for cookie, pm := range w.pending {
		if !now.Before(pm.deadline) {
			delete(w.pending, cookie)
			pm.node.moving = nil
			w.removeTree(pm.node)
		}
	}
}

// child returns the node of the subdirectory name, creating it unwatched.
func (n *dirNode) child(name string) *dirNode {
	if c := n.children[name]; c != nil {
		return c
	}
	c := &dirNode{wd: -1}
	n.link(name, c)
	return c
}

func (n *dirNode) isAncestorOf(c *dirNode) bool {
	for p := c.parent; p != nil; p = p.parent {
		if p == n {
			return true
		}
	}
	return false
}

func (n *dirNode) link(name string, c *dirNode) {
	if n.children == nil {
		n.children = map[string]*dirNode{}
	}
	c.parent, c.name = n, name
	n.children[name] = c
}

func (n *dirNode) unlink(c *dirNode) {
	delete(n.children, c.name)
	c.parent = nil
}

// removeTree takes n and its subtree out of the registry and removes
// their watches.
func (w *Watcher) removeTree(n *dirNode) {
	if n.parent != nil {
		n.parent.unlink(n)
	}
	var drop func(n *dirNode)
	drop = func(n *dirNode) {
		if n.wd >= 0 {
			delete(w.byWD, n.wd)
			// The watch may be gone already (EINVAL); its IN_IGNORED is
			// dropped as the descriptor is no longer known.
			_, _ = unix.InotifyRmWatch(w.fd, uint32(n.wd))
			n.wd = -1
		}
		for _, c := range n.children {
			drop(c)
		}
		n.children = nil
	}
	drop(n)
}

// addTree watches the directory rel, whose node n is in the tree, and
// every in-scope directory below it. seen, when not nil, collects every
// node the walk visited. It returns false, leaving n as it was, when rel
// is gone or no longer a directory.
func (w *Watcher) addTree(n *dirNode, rel string, seen map[*dirNode]bool) bool {
	found, _ := w.walk(n, rel, seen, false)
	return found
}

// walk is addTree. With strict set it never takes a live watch away: when
// a node with a watch would get another descriptor or none, or a node
// would take the descriptor of another one, it stops and returns stale,
// leaving those watches as they were.
func (w *Watcher) walk(n *dirNode, rel string, seen map[*dirNode]bool, strict bool) (found, stale bool) {
	nodes := map[string]*dirNode{}
	err := WalkDirs(w.fsys, w.scope, rel, func(p string, d fs.DirEntry) error {
		node := n
		if p != rel {
			parent := nodes[path.Dir(p)]
			if parent == nil {
				return fs.SkipDir
			}
			node = parent.child(d.Name())
			if parent.wd < 0 {
				// spec 6.2: below a directory without a watch the whole
				// subtree is unwatched; do not try.
				w.unwatch(node)
				nodes[p] = node
				if seen != nil {
					seen[node] = true
				}
				return nil
			}
		}
		ok, conflict := w.watch(node, p, strict)
		if conflict {
			stale = true
			return fs.SkipAll
		}
		if !ok {
			if node != n {
				w.removeTree(node)
			}
			return fs.SkipDir
		}
		found = found || node == n
		nodes[p] = node
		if seen != nil {
			seen[node] = true
		}
		return nil
	})
	return err == nil && found && !stale, stale
}

// watch adds the watch of node, a directory at rel. It returns false when
// the directory is gone or no longer a directory. With strict set, it
// changes nothing and returns conflict when node has a watch and would
// get another descriptor or none, or when another node holds the
// descriptor.
func (w *Watcher) watch(node *dirNode, rel string, strict bool) (ok, conflict bool) {
	wd, err := w.addWatch(w.fd, filepath.Join(w.root, filepath.FromSlash(rel)), watchMask)
	if strict && node.wd >= 0 && (err != nil || wd != node.wd) {
		if err == nil && w.byWD[wd] == nil {
			// A watch made just now for another directory.
			_, _ = unix.InotifyRmWatch(w.fd, uint32(wd))
		}
		return false, true
	}
	switch {
	case err == nil:
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return false, false
	default:
		// ENOSPC (spec 6.2) or a directory that cannot be watched, such as
		// EACCES: it stays in the tree without a watch.
		w.unwatch(node)
		return true, false
	}
	if other := w.byWD[wd]; other != nil && other != node {
		if other.isAncestorOf(node) {
			// A bind mount of an ancestor: watching and walking it again
			// would loop.
			return false, false
		}
		if strict {
			return false, true
		}
		// The same directory is known at another place: it was renamed
		// while events were lost. Its old node is stale; its
		// subdirectories are found again here.
		if other.parent != nil {
			other.parent.unlink(other)
		}
		other.wd = -1
	}
	if node.wd >= 0 && node.wd != wd {
		// The directory was replaced by another one with the same name.
		delete(w.byWD, node.wd)
		_, _ = unix.InotifyRmWatch(w.fd, uint32(node.wd))
	}
	node.wd = wd
	w.byWD[wd] = node
	return true, false
}

// unwatch marks node as having no watch.
func (w *Watcher) unwatch(node *dirNode) {
	if node.wd >= 0 {
		delete(w.byWD, node.wd)
		_, _ = unix.InotifyRmWatch(w.fd, uint32(node.wd))
		node.wd = -1
	}
}

// resync brings the registry in line with the filesystem after events
// were lost: it walks the whole tree, adding a watch for every in-scope
// directory (an existing watch comes back with its descriptor, which also
// finds directories renamed meanwhile), and drops every directory the walk
// did not find. Directories without a watch are tried again.
func (w *Watcher) resync() {
	for cookie, pm := range w.pending {
		delete(w.pending, cookie)
		pm.node.moving = nil
	}
	seen := map[*dirNode]bool{w.rootDir: true}
	w.addTree(w.rootDir, ".", seen)
	w.prune(w.rootDir, seen)
	for wd, n := range w.byWD {
		if !seen[n] {
			delete(w.byWD, wd)
			_, _ = unix.InotifyRmWatch(w.fd, uint32(wd))
			n.wd = -1
		}
	}
}

// prune drops every directory below n that seen does not hold: the walk
// that filled seen did not find it.
func (w *Watcher) prune(n *dirNode, seen map[*dirNode]bool) {
	for _, c := range n.children {
		if seen[c] {
			w.prune(c, seen)
		} else {
			w.removeTree(c)
		}
	}
}

// WalkDirs calls fn for start and every directory below it that the
// watcher watches: the directories that scope keeps in scope
// (Scope.Decide), in lexical pre-order, as slash-separated paths relative
// to the root of fsys. start is such a path, "." for the root. WalkDirs
// does not descend into excluded directories or unsupported subtrees
// (spec 6.3) and never follows symlinks.
// A directory that cannot be listed (removed meanwhile, permission denied)
// is skipped after fn saw it. An excluded start visits nothing; a start
// that does not exist is an error.
func WalkDirs(fsys fs.FS, scope *Scope, start string, fn func(rel string, d fs.DirEntry) error) error {
	return fs.WalkDir(fsys, start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d == nil {
				return err
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if scope.Decide(p, true).Class != InScope {
			return fs.SkipDir
		}
		return fn(p, d)
	})
}
