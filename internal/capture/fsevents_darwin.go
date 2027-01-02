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

	// tr belongs to run.
	tr *fsTranslator

	mu     sync.Mutex
	closed bool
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
// the state folder of the daemon (the StateDir of its DefaultPaths), which
// macOS does not clean up as it does $TMPDIR. A workspace that holds the
// state folder, such as a home folder, gets it in $TMPDIR.
func newSyncDir(root string) (string, error) {
	var state string
	if d := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(d) {
		state = filepath.Join(d, "rewindspace")
	} else if home := os.Getenv("HOME"); filepath.IsAbs(home) {
		state = filepath.Join(home, ".local", "state", "rewindspace", "run")
	}
	var errs error
	for _, parent := range []string{state, os.TempDir()} {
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
		return os.MkdirTemp(real, "sync-*")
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
// writes a sync file, whose record FSEvents delivers after them. No answer
// comes when the file cannot be written or its record is dropped, which an
// OpOverflow reports: the barrier times out.
func (w *Watcher) Sync(id uint32) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.syncN++
	name := strconv.FormatUint(w.syncN, 10)
	w.syncs[name] = id
	w.mu.Unlock()
	// Registered first: the record can come before WriteFile returns.
	_ = os.WriteFile(filepath.Join(w.syncDir, name), []byte{'\n'}, 0o600)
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

// Err returns nil: the stream ends only with Close.
func (w *Watcher) Err() error { return nil }

// Close stops the stream and removes the sync folder. It waits for the
// events channel to be closed. Calling it again returns the first result.
func (w *Watcher) Close() error {
	var err error
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
		close(w.done)
		_ = w.stream.Close()
		<-w.exited
		err = os.RemoveAll(w.syncDir)
	})
	return err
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
			if !w.send(w.inScope(w.tr.expire(time.Now()))) {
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
			w.mu.Lock()
			id, asked := w.syncs[name]
			delete(w.syncs, name)
			w.mu.Unlock()
			if asked {
				// Every record of a change made before Sync came before this
				// one, so a held record has no partner still to come.
				translate()
				out = w.tr.flush(out)
				out = append(out, Event{Op: OpSync, Cookie: id})
				_ = os.Remove(m.Path)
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
			continue
		}
		r.Now = w.lstat(r, names)
		batch = append(batch, r)
	}
	translate()
	return w.inScope(out)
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
