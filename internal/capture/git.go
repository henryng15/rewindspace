//go:build linux

// This file holds the Git operation detector (T1.3.3, phase 1 section
// 5.6): it finds the runs of changes to the workspace root's .git/ in the
// watcher's events and labels each with the newest line of .git/logs/HEAD,
// for the git_op actions of the grouper (store.Group).

package capture

import (
	"bytes"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/store"
)

// gitTail is how long a git_op window lasts after its last .git change
// (section 5.6). A change within it extends the operation.
const gitTail = time.Second

// gitLockMax is how long a .git/index.lock that Git is still writing
// keeps a run open across gaps longer than gitTail, counted from the
// lock's creation. A checkout or reset creates the lock, writes the
// worktree, which can take long (a large tree, a slow disk, a Git LFS
// smudge filter), and only then writes and closes the lock. The bound
// keeps a lock left by a git that crashed from holding every later run
// open.
const gitLockMax = 10 * time.Minute

// reflogTail is how much of the end of .git/logs/HEAD is read for a label.
// A last line longer than that gives no label.
const reflogTail = 4096

// reflogPath is the reflog of HEAD, whose newest line labels an operation.
const reflogPath = ".git/logs/HEAD"

// gitChange is what a path of the root .git/ means to the detector.
type gitChange int

const (
	gitNone   gitChange = iota // not a change the detector counts
	gitIndex                   // .git/index or its lock
	gitRef                     // HEAD, packed-refs, a ref under refs/, or a lock of one
	gitReflog                  // .git/logs/HEAD
)

// classifyGit says what a change of rel, relative to the workspace root,
// means for git_op. Only the root .git/ counts: the Git directories of
// submodules and linked worktrees under it, and the .git/ of a nested
// repository, do not. Git writes these files as a .lock that it renames
// into place, so the lock counts as the file: the index lock is taken
// before a checkout writes the worktree, and the index comes after.
func classifyGit(rel string) gitChange {
	rest, ok := strings.CutPrefix(rel, ".git/")
	if !ok {
		return gitNone
	}
	if rest == "logs/HEAD" {
		return gitReflog
	}
	rest = strings.TrimSuffix(rest, ".lock")
	switch {
	case rest == "index":
		return gitIndex
	case rest == "HEAD", rest == "packed-refs", strings.HasPrefix(rest, "refs/"):
		return gitRef
	}
	return gitNone
}

// GitDetector finds the Git operations of one workspace in its watcher's
// events (section 5.6). A run of changes to .git/HEAD, .git/index,
// .git/packed-refs, the refs under .git/refs/ and .git/logs/HEAD, each at
// most 1 s after the one before, is one operation from its first change
// to its last. From the creation of .git/index.lock until Git closes it
// after writing (IN_CLOSE_WRITE), for at most gitLockMax, a longer gap
// does not end the run: a checkout writes the worktree first and writes
// the lock only at the end. A lock that is written and closed does not
// hold the run open, though Git may keep it: git commit -a and git commit
// <paths> keep it closed while the message editor is open, and git
// commit -p while it asks about each hunk, and changes made meanwhile are
// not the commit's. Nor does a lock renamed into place, which is written
// already (git commit -p refreshes its temporary index that way). A queue
// overflow, which may have dropped the lock's close, ends this hold too.
// A run that changes nothing but the index is not an operation: git
// status refreshes the index and does not change the worktree. Nor is a
// run whose ref changes are all deletes: Git creates a ref's lock before
// it deletes the ref, so only the removal of the repository (rm -rf
// .git) deletes refs alone, and its deletes then stay in one action of
// the other sources instead of being split at the first ref. The label
// is the message of the newest .git/logs/HEAD line, read when a line is
// appended to that file during the run, so a run that appends none, such
// as a rewrite of the reflog by git gc, has no label. The line is read
// when the event is handled: if the event queue is behind and a later
// operation has appended its line already, the earlier run gets that
// line.
//
// The watcher keeps .git/ watched also when protectGitDir is false (spec
// 1.5), so operations are found either way. Events lost to a queue
// overflow are not recovered: an operation may then be missed or cut.
// A workspace whose .git is a file (a linked worktree or a submodule),
// or that is a folder below the root of its repository, has its Git
// directory elsewhere, which is not watched.
//
// A GitDetector is not safe for concurrent use.
type GitDetector struct {
	root string
	// The open run: open says there is one, moved that it changed more
	// than the index, so it is an operation.
	open, moved bool
	first, last time.Time
	label       string
	done        []store.GitOp
	// writing says .git/index.lock was created at lockedAt and Git has
	// not closed it after writing yet.
	writing  bool
	lockedAt time.Time
}

// NewGitDetector returns a detector for the workspace at root.
func NewGitDetector(root string) *GitDetector {
	return &GitDetector{root: root}
}

// Event takes one watcher event, received at at. Events come in the
// order received.
func (d *GitDetector) Event(e Event, at time.Time) {
	if e.Op == OpOverflow {
		d.writing = false // the close of the lock may be among the lost events
		return
	}
	c := classifyGit(e.Path)
	if c == gitNone {
		return
	}
	// Only O_APPEND writes add a reflog line; a rename into place is a
	// rewrite (git reflog expire) and a create comes before the write.
	appended := c == gitReflog && (e.Op == OpModify || e.Op == OpCloseWrite)
	if c == gitReflog && !appended {
		return
	}
	// With the lock state from before this event: a new lock does not
	// keep a run open that has ended already.
	if d.ended(at) {
		d.close()
	}
	// Git closes the lock after writing it, then renames it to the index
	// or deletes it.
	switch {
	// A lock renamed into place (git commit -p refreshes its temporary
	// index that way) is written and closed already.
	case e.Path == ".git/index.lock" && e.Op == OpCreate:
		d.writing, d.lockedAt = true, at
	case e.Path == ".git/index.lock" && (e.Op == OpCloseWrite || e.Op == OpDelete || e.Op == OpMovedFrom),
		e.Path == ".git/index" && e.Op == OpMovedTo:
		d.writing = false
	}
	if !d.open {
		if c == gitReflog {
			return // a reflog line without an operation
		}
		d.open, d.moved, d.first, d.last, d.label = true, false, at, at, ""
	}
	if at.After(d.last) {
		d.last = at
	}
	switch c {
	case gitRef:
		// Git deletes a ref only after creating its lock, so a run of
		// ref deletes alone is the repository being removed (rm -rf
		// .git), not an operation, and its deletes stay one action.
		if e.Op != OpDelete {
			d.moved = true
		}
	case gitReflog:
		d.moved = true
		if msg, ok := reflogMessage(d.root); ok {
			d.label = msg
		}
	}
}

// Ops returns the operations whose windows ended by now, 1 s after their
// last change and once Git has closed the index lock it was writing (or
// gitLockMax after its creation), in order, and forgets them.
func (d *GitDetector) Ops(now time.Time) []store.GitOp {
	if d.ended(now) {
		d.close()
	}
	ops := d.done
	d.done = nil
	return ops
}

// Pending returns the time of the first change of the open run, which may
// still become an operation and then claims the changes made from that
// time. ok is false when no run is open. Call it after Ops, which ends a
// run that is over.
func (d *GitDetector) Pending() (first time.Time, ok bool) {
	return d.first, d.open
}

// ended reports whether the open run has ended at now.
func (d *GitDetector) ended(now time.Time) bool {
	if !d.open || now.Sub(d.last) <= gitTail {
		return false
	}
	return !d.writing || now.Sub(d.lockedAt) > gitLockMax
}

// close ends the open run, keeping it when it is an operation.
func (d *GitDetector) close() {
	if d.moved {
		d.done = append(d.done, store.GitOp{FirstMS: d.first.UnixMilli(), LastMS: d.last.UnixMilli(), Label: d.label})
	}
	d.open = false
}

// reflogMessage returns the message of the last line of .git/logs/HEAD
// under root: what follows the tab ("checkout: moving from main to fix").
// It reads at most the last reflogTail bytes. As for ReadFile, no link is
// followed and only a regular file is opened. ok is false when there is no
// such file or line.
func reflogMessage(root string) (string, bool) {
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", false
	}
	defer unix.Close(rootFD)
	if st, err := statBeneath(rootFD, reflogPath); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return "", false
	}
	fd, err := unix.Openat2(rootFD, reflogPath, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return "", false
	}
	f := os.NewFile(uintptr(fd), reflogPath)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	off := max(0, fi.Size()-reflogTail)
	buf := make([]byte, fi.Size()-off)
	n, _ := f.ReadAt(buf, off) // a file that shrank meanwhile gives fewer bytes
	buf = bytes.TrimSuffix(buf[:n], []byte("\n"))
	i := bytes.LastIndexByte(buf, '\n')
	if i < 0 && off > 0 {
		return "", false // the line starts before the part read
	}
	_, msg, ok := bytes.Cut(buf[i+1:], []byte("\t"))
	if !ok {
		return "", false
	}
	return strings.ToValidUTF8(string(msg), "\uFFFD"), true
}
