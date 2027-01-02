// This file holds the FSEvents watcher of macOS (T1.10.1, macOS plan section
// 2.2): one stream over the workspace and a private sync folder, whose
// records the translator (fsevents_translate.go) turns into the events the
// inotify watcher of Linux emits.

package capture

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/macos"
	"github.com/henryng15/rewindspace/internal/mounts"
)

const (
	// eventBuffer is the capacity of the event channel. When the caller falls
	// further behind, the watcher stops reading the stream, whose queue fills
	// until it drops, which the caller learns as OpOverflow.
	eventBuffer = 4096
	// streamQueue is the number of records the stream holds for the watcher.
	streamQueue = 1 << 16
	// streamLatency is the time FSEvents may wait to group events (S7).
	streamLatency = 10 * time.Millisecond
)

// Watcher watches one workspace through its own FSEvents stream. The stream
// covers the whole tree and has no watch limit (G5), so no folder is ever
// unwatched; excluded folders are filtered out of the events instead.
//
// A file that stays open reports nothing until it is closed (S7, G2).
type Watcher struct {
	root    string // as FSEvents reports it
	rootDir fs.FS
	syncDir string // private, outside the workspace, the stream's second path
	stream  *macos.Stream
	events  chan Event

	done      chan struct{} // closed by Close
	exited    chan struct{} // closed when run returns
	closeOnce sync.Once
	closeErr  error
	// files is held while a sync file is written, and while Close removes
	// the sync folder: no Sync makes it again after that.
	files sync.Mutex

	// tr belongs to run.
	tr *fsTranslator

	mu     sync.Mutex
	closed bool
	err    error
	scope  *Scope
	syncs  map[string]uint32 // Sync ids by the name of their sync file
	syncN  uint64
}

// NewWatcher starts an FSEvents stream for the workspace at root (an
// absolute path of a directory) and delivers the events of what scope keeps
// in scope from now on. It creates a private sync folder in the daemon's
// state folder, which Close removes.
func NewWatcher(root string, scope *Scope) (*Watcher, error) {
	return newWatcher(root, scope, streamQueue)
}

func newWatcher(root string, scope *Scope, queueLen int) (*Watcher, error) {
	root, err := mounts.RealPath(root)
	if err != nil {
		return nil, fmt.Errorf("capture: watch: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(root, &st); err != nil {
		return nil, fmt.Errorf("capture: watch %s: %w", root, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, fmt.Errorf("capture: watch %s: %w", root, unix.ENOTDIR)
	}
	syncDir, err := newSyncDir(root)
	if err != nil {
		return nil, fmt.Errorf("capture: sync folder: %w", err)
	}
	// One stream: two would not keep the order of the events (S7).
	stream, err := macos.Open([]string{root, syncDir}, streamLatency, queueLen)
	if err != nil {
		_ = os.RemoveAll(syncDir)
		return nil, fmt.Errorf("capture: watch %s: %w", root, err)
	}
	w := &Watcher{
		root:    root,
		rootDir: os.DirFS(root),
		syncDir: syncDir,
		stream:  stream,
		events:  make(chan Event, eventBuffer),
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
		tr:      newFSTranslator(st.Ino),
		scope:   scope,
		syncs:   map[string]uint32{},
	}
	go w.run()
	return w, nil
}

// newSyncDir makes a private folder for the sync files of one watcher, in
// the state folder of the daemon (StateDir), which
// macOS does not clean up as it does $TMPDIR. A workspace that holds the
// state folder, such as a home folder, gets it in $TMPDIR.
func newSyncDir(root string) (string, error) {
	var errs error
	for _, parent := range []string{StateDir(os.Getenv), os.TempDir()} {
		if parent == "" {
			continue
		}
		if err := os.MkdirAll(parent, 0o700); err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		real, err := mounts.RealPath(parent)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if _, inside := below(root, real); inside {
			errs = errors.Join(errs, fmt.Errorf("%s is inside the workspace", real))
			continue
		}
		return os.MkdirTemp(real, SyncDirPrefix+"*")
	}
	return "", errs
}

// below returns p relative to dir, "." for dir itself, and false when p is
// not in dir.
func below(dir, p string) (string, bool) {
	if p == dir {
		return ".", true
	}
	return strings.CutPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// Events returns the event stream. It is closed after Close.
func (w *Watcher) Events() <-chan Event { return w.events }

// Sync asks for an OpSync event with id after every event of a change made
// before this call, so that a barrier drains them (spec 2.2 step 1). It
// writes a sync file, whose record FSEvents delivers after them, and makes
// the sync folder again when it was removed. No answer comes when the record
// is dropped, which an OpOverflow reports, or the disk is full: the barrier
// times out. A sync folder that cannot be written otherwise ends the watcher,
// and Err says why.
func (w *Watcher) Sync(id uint32) {
	w.files.Lock()
	defer w.files.Unlock()
	w.mu.Lock()
	if w.closed || w.err != nil {
		w.mu.Unlock()
		return
	}
	w.syncN++
	name := strconv.FormatUint(w.syncN, 10)
	w.syncs[name] = id
	w.mu.Unlock()
	// Registered first: the record can come before WriteFile returns.
	file := filepath.Join(w.syncDir, name)
	write := func() error { return os.WriteFile(file, []byte{'\n'}, 0o600) }
	if write() == nil {
		return
	}
	// The stream watches the path, so a folder made again is still watched.
	err := os.MkdirAll(w.syncDir, 0o700)
	if err == nil {
		err = write()
	}
	if err != nil && !errors.Is(err, unix.ENOSPC) && !errors.Is(err, unix.EDQUOT) {
		w.mu.Lock()
		w.err = fmt.Errorf("capture: sync folder: %w", err)
		w.mu.Unlock()
		// Ends run, which closes the events.
		_ = w.stream.Close()
	}
}

// Watched reports whether rel is a folder that scope keeps in scope: the
// stream covers all of them.
func (w *Watcher) Watched(rel string) bool {
	if w.currentScope().Decide(rel, true).Class != InScope {
		return false
	}
	fi, err := fs.Lstat(w.rootDir, rel)
	return err == nil && fi.IsDir()
}

// UnwatchedDirs returns none: FSEvents has no watch limit (G5).
func (w *Watcher) UnwatchedDirs() []string { return nil }

// RetryWatches does nothing: no folder is unwatched.
func (w *Watcher) RetryWatches() {}

// SetScope replaces the scope of the watcher. The stream covers the whole
// tree already: the caller scans what the new scope brings in.
func (w *Watcher) SetScope(scope *Scope) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scope = scope
}

func (w *Watcher) currentScope() *Scope {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.scope
}

// Err returns the error of the sync folder that ended the event stream, if
// any.
func (w *Watcher) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Close stops the stream and removes the sync folder. It waits for the
// events channel to be closed. Calling it again returns the first result.
func (w *Watcher) Close() error {
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
		close(w.done)
		_ = w.stream.Close()
		<-w.exited
		w.files.Lock()
		defer w.files.Unlock()
		w.closeErr = os.RemoveAll(w.syncDir)
	})
	return w.closeErr
}

// run translates the deliveries of the stream until Close.
func (w *Watcher) run() {
	defer close(w.exited)
	defer close(w.events)
	deliveries := make(chan []macos.Record)
	go func() {
		defer close(deliveries)
		for {
			recs, err := w.stream.Read()
			if err != nil {
				return
			}
			select {
			case deliveries <- recs:
			case <-w.done:
				return
			}
		}
	}()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		if d := w.tr.deadline(); d.IsZero() {
			timer.Stop()
		} else {
			timer.Reset(time.Until(d))
		}
		select {
		case <-w.done:
			return
		case recs, ok := <-deliveries:
			if !ok || !w.send(w.handle(recs)) {
				return
			}
		case <-timer.C:
			// The translator sees every delivery received before it decides
			// a held record alone.
			select {
			case recs, ok := <-deliveries:
				if !ok || !w.send(w.handle(recs)) {
					return
				}
			default:
			}
			exp := w.tr.expire(time.Now())
			if os.Getenv("RWS_DEBUG_FSEVENTS") != "" {
				for _, e := range exp {
					fmt.Fprintf(os.Stderr, "DBG %s expire-ev %s %s\n", time.Now().Format("15:04:05.000000"), e.Op, e.Path)
				}
			}
			if !w.send(w.inScope(exp)) {
				return
			}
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

// handle turns one delivery into events. The records of the sync folder
// answer their Sync; the others get the lstat of their path and go through
// the translator.
func (w *Watcher) handle(recs []macos.Record) []Event {
	var out []Event
	var batch []fsRecord
	names := folderNames{}
	translate := func() {
		// Mounts are the daemon's to poll; one on the root itself can take
		// the root away.
		events, mounted := w.tr.translate(batch, time.Now())
		out = append(out, events...)
		if mounted {
			gone, _ := w.tr.translate([]fsRecord{{Path: ".", Flags: fsRootChanged, Now: w.lstat(fsRecord{Path: "."}, names)}}, time.Now())
			out = append(out, gone...)
		}
		batch = batch[:0]
	}
	for _, m := range recs {
		r := fsRecord{Flags: m.Flags, ID: m.ID, Inode: m.Inode}
		if m.Flags&(macos.MustScanSubDirs|macos.UserDropped|macos.KernelDropped) != 0 {
			// Of any path, also of a lost record, which has none.
			batch = append(batch, r)
			continue
		}
		if name, ok := below(w.syncDir, m.Path); ok {
			if done := w.answered(name); len(done) > 0 {
				// Every record of a change made before Sync came before this
				// one, so a held record has no partner still to come.
				translate()
				out = w.tr.flush(out)
				out = append(out, done...)
			}
			continue
		}
		switch rel, ok := below(w.root, m.Path); {
		case m.Flags&macos.RootChanged != 0:
			r.Path = "." // of the root or a folder above it
		case ok:
			r.Path = rel
		case m.Flags&(macos.Mount|macos.Unmount) != 0:
			r.Path = "."
		default:
			// No such record is known (none came on the runners): the paths
			// may not be compared right, so nothing is taken as seen.
			r.Flags |= fsMustScanSubDirs
			batch = append(batch, r)
			continue
		}
		r.Now = w.lstat(r, names)
		if os.Getenv("RWS_DEBUG_FSEVENTS") != "" {
			fmt.Fprintf(os.Stderr, "DBG %s rec %s flags=%#x id=%d ino=%d now=%+v\n", time.Now().Format("15:04:05.000000"), r.Path, r.Flags, r.ID, r.Inode, r.Now)
		}
		batch = append(batch, r)
	}
	translate()
	if os.Getenv("RWS_DEBUG_FSEVENTS") != "" {
		for _, e := range out {
			fmt.Fprintf(os.Stderr, "DBG %s ev %s %s dir=%v cookie=%d\n", time.Now().Format("15:04:05.000000"), e.Op, e.Path, e.Dir, e.Cookie)
		}
	}
	return w.inScope(out)
}

// answered returns the OpSync events that the record of the sync file name
// answers, and removes their files: that sync and the earlier ones, whose
// records were dropped. Their changes came before its record too.
func (w *Watcher) answered(name string) []Event {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, asked := w.syncs[name]; !asked {
		return nil
	}
	last, _ := strconv.ParseUint(name, 10, 64)
	var names []uint64
	for other := range w.syncs {
		if n, _ := strconv.ParseUint(other, 10, 64); n <= last {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	out := make([]Event, 0, len(names))
	for _, n := range names {
		other := strconv.FormatUint(n, 10)
		out = append(out, Event{Op: OpSync, Cookie: w.syncs[other]})
		delete(w.syncs, other)
		_ = os.Remove(filepath.Join(w.syncDir, other))
	}
	return out
}

// inScope drops the events of what lies in an excluded folder, as the
// inotify watcher has no watch there. The excluded folder itself stays.
func (w *Watcher) inScope(events []Event) []Event {
	scope := w.currentScope()
	kept := events[:0]
	for _, e := range events {
		if e.Path == "" || scope.Decide(path.Dir(e.Path), true).Class == InScope {
			kept = append(kept, e)
		}
	}
	return kept
}

// folderNames caches, for one delivery, the names in the folders listed.
type folderNames map[string]map[string]bool

// lstat is the lstat of the record's exact path: on a case-insensitive
// volume a name that the folder lists in another case or Unicode form does
// not exist (fsStat). A folder is listed only for a record that a rename or
// a removal can have left at another name.
func (w *Watcher) lstat(r fsRecord, names folderNames) fsStat {
	var st unix.Stat_t
	var err error
	if r.Path == "." {
		err = unix.Lstat(w.root, &st)
	} else {
		err = beneath(w.root, r.Path, func(dirFD int, name string) error {
			return unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		})
	}
	switch {
	case denied(err):
		// It cannot be told, which is no delete: the read of the path finds
		// out that it is denied.
		return fsStat{Exists: true, Dir: r.Flags&fsIsDir != 0, Inode: r.Inode}
	case err != nil:
		return fsStat{}
	}
	now := fsStat{Exists: true, Dir: st.Mode&unix.S_IFMT == unix.S_IFDIR, Inode: st.Ino}
	moved := r.Flags&(fsRenamed|fsRemoved) != 0 || r.Inode != 0 && r.Inode != st.Ino
	if r.Path != "." && moved && !w.listed(r.Path, names) {
		return fsStat{}
	}
	return now
}

// listed reports whether every name of rel is in its folder as it stands. A
// folder that cannot be listed counts as holding it.
func (w *Watcher) listed(rel string, names folderNames) bool {
	dir := "."
	for name := range strings.SplitSeq(rel, "/") {
		in, ok := names[dir]
		if !ok {
			entries, err := fs.ReadDir(w.rootDir, dir)
			if err == nil {
				in = make(map[string]bool, len(entries))
				for _, e := range entries {
					in[e.Name()] = true
				}
			}
			names[dir] = in
		}
		if in != nil && !in[name] {
			return false
		}
		dir = path.Join(dir, name)
	}
	return true
}
