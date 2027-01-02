// This file turns FSEvents records of macOS into the events the inotify
// watcher emits (T1.9.10, phase 1 macOS section 2.2). It does no I/O, so
// the traces of spike S7 test it on Linux.

package capture

import "time"

// The FSEventStreamEventFlags the translator reads.
const (
	fsMustScanSubDirs = 0x00000001
	fsUserDropped     = 0x00000002
	fsKernelDropped   = 0x00000004
	fsRootChanged     = 0x00000020
	fsMount           = 0x00000040
	fsUnmount         = 0x00000080
	fsCreated         = 0x00000100
	fsRemoved         = 0x00000200
	fsRenamed         = 0x00000800
	fsModified        = 0x00001000
	fsIsDir           = 0x00020000
)

// fsStat is the lstat result of a record's path. It is of the exact name:
// a name that the folder lists with another case or Unicode form does not
// exist.
type fsStat struct {
	Exists bool
	Dir    bool
	Inode  uint64
}

// fsRecord is one FSEvents record with the lstat result of its path,
// taken after the record was delivered.
type fsRecord struct {
	Path  string // relative to the root, slash-separated; "." is the root
	Flags uint32
	ID    uint64
	Inode uint64
	Now   fsStat
}

// pairIDGap is how far apart the event ids of the two records of one
// rename are at most: 1 in spike S7, 2 in its case-only rename trace.
const pairIDGap = 2

// fsTranslator keeps what one stream's records leave for later ones. The
// records of the workspace go through one translator, in delivery order.
//
// The stream also watches the daemon's private sync folder (section 2.2).
// The watcher takes the records of that folder out before translate, and
// reports OpOverflow itself for a drop flag on one of them: their paths are
// not below the root, and RootChanged is checked for the workspace root
// only.
type fsTranslator struct {
	rootInode uint64
	rootGone  bool
	cookie    uint32
	// held is a renamed record that the next record decides. Its path
	// either no longer holds its file, so it is the old name of a rename
	// whose other record has not come yet, or holds it, so it is a file
	// that a rename brought there, possibly over another one.
	held    fsRecord
	waiting bool // held is set
	expires time.Time
	// landed is the last pair or folder record whose path holds its file.
	landed fsRecord
	// left is the old name of the last pair. inotify reports a file made
	// there with IN_CREATE, which a rename-away save needs (S-07).
	left fsRecord
	// paired holds the ids of the records of the delivery that are the
	// new names of renames already reported (partner).
	paired map[uint64]bool
}

// newFSTranslator returns a translator for the stream of the root
// directory with inode rootInode.
func newFSTranslator(rootInode uint64) *fsTranslator {
	return &fsTranslator{rootInode: rootInode}
}

// translate returns the events of one delivery of records, handled at now.
// mounts says that something was mounted or unmounted below the root: the
// caller reads the mount table. Excluded paths are the caller's to filter,
// after this call, as a rename needs both of its records.
//
// The flags of a record add up over the life of a file, so they only say
// where to look; the lstat result and the inode say what is there.
func (t *fsTranslator) translate(recs []fsRecord, now time.Time) (out []Event, mounts bool) {
	defer clear(t.paired)
	for i, r := range recs {
		switch {
		case r.Flags&(fsMustScanSubDirs|fsUserDropped|fsKernelDropped) != 0:
			// A held record stays: the one that decides it can still come.
			out = append(out, Event{Op: OpOverflow})
		case r.Flags&fsRootChanged != 0:
			if !t.rootGone && (!r.Now.Dir || r.Now.Inode != t.rootInode) {
				t.rootGone = true
				out = append(out, Event{Op: OpRootGone})
			}
		case r.Flags&(fsMount|fsUnmount) != 0:
			mounts = true
		case r.Path != ".":
			out = t.file(r, recs[i+1:], now, out)
		}
	}
	return out, mounts
}

// file translates a record of an entry below the root, with rest the
// records of the delivery after it. A held record is paired or decided by r
// however long ago it came: the ids are stronger than the time r is handled
// at.
func (t *fsTranslator) file(r fsRecord, rest []fsRecord, now time.Time, out []Event) []Event {
	holds := r.holds()
	renamed := r.Flags&fsRenamed != 0
	// The two records of a rename follow each other, old name first, with
	// the same inode.
	if t.waiting && !t.held.holds() && renamed && r.Inode == t.held.Inode && r.ID > t.held.ID && r.ID-t.held.ID <= pairIDGap {
		t.waiting = false
		t.cookie++
		dir := r.dir()
		out = append(out,
			Event{Op: OpMovedFrom, Path: t.held.Path, Dir: dir, Cookie: t.cookie},
			Event{Op: OpMovedTo, Path: r.Path, Dir: dir, Cookie: t.cookie})
		t.landed, t.left = r, t.held
		if !r.Now.Exists && r.Flags&fsRemoved != 0 {
			out = append(out, Event{Op: OpDelete, Path: r.Path, Dir: dir})
		}
		return out
	}
	// A rename over a file also reports the replaced file at the new name,
	// right after the moved one.
	if t.waiting && t.held.holds() && r.replacedBy(t.held) {
		// The moved file has no old name here, and the scheduler has to
		// hear of the replacement: an unread change of the old file is lost.
		t.waiting = false
		t.cookie++
		return append(out, Event{Op: OpMovedTo, Path: t.held.Path, Cookie: t.cookie})
	}
	out = t.flush(out)
	if t.paired[r.ID] {
		// The new name of a rename reported at its old name.
		delete(t.paired, r.ID)
		t.landed = r
		switch {
		case !holds:
			out = append(out, Event{Op: OpDelete, Path: r.Path, Dir: r.dir()})
			if r.Now.Exists {
				out = append(out, Event{Op: OpCreate, Path: r.Path, Dir: r.Now.Dir})
			}
		case !r.Now.Dir && r.Flags&fsModified != 0:
			// Its flags may tell of a write after the rename.
			out = append(out, Event{Op: OpCloseWrite, Path: r.Path})
		}
		return out
	}
	if r.replacedBy(t.landed) {
		return out // the move to its name said so
	}
	// A file at the old name of the last pair that is not the moved one
	// was made there after the rename.
	made := false
	if r.Path == t.left.Path {
		made = r.Now.Exists && r.Now.Inode != t.left.Inode
		t.left = fsRecord{}
	}
	if made {
		out = append(out, Event{Op: OpCreate, Path: r.Path, Dir: r.Now.Dir})
	}
	if renamed && !holds {
		if p, ok := partner(r, rest); ok {
			t.cookie++
			dir := p.dir()
			if t.paired == nil {
				t.paired = map[uint64]bool{}
			}
			t.paired[p.ID], t.left = true, r
			return append(out,
				Event{Op: OpMovedFrom, Path: r.Path, Dir: dir, Cookie: t.cookie},
				Event{Op: OpMovedTo, Path: p.Path, Dir: dir, Cookie: t.cookie})
		}
		t.hold(r, now)
		return out
	}
	if !r.Now.Exists {
		return append(out, Event{Op: OpDelete, Path: r.Path, Dir: r.dir()})
	}
	if !holds && r.Flags&fsRemoved != 0 {
		out = append(out, Event{Op: OpDelete, Path: r.Path, Dir: r.dir()})
		return append(out, Event{Op: OpCreate, Path: r.Path, Dir: r.Now.Dir})
	}
	e := Event{Op: OpAttrib, Path: r.Path, Dir: r.Now.Dir}
	switch {
	case renamed && !e.Dir:
		t.hold(r, now)
		return out
	case renamed:
		// Moved in, as far as the records tell.
		t.landed = r
		t.cookie++
		e.Op, e.Cookie = OpMovedTo, t.cookie
	case !e.Dir && r.Flags&fsModified != 0:
		e.Op = OpCloseWrite
	case r.Flags&fsCreated != 0:
		if made {
			return out
		}
		e.Op = OpCreate
	}
	return append(out, e)
}

// partner returns the record of rest that is the new name of the rename
// whose old name r is, when it does not follow r as the two records of a
// rename do. FSEvents then reports the new name only in a later record of
// that path, with the changes after the rename: vim's backup, renamed and
// then removed, comes 16 ids after the old name (S-07 on macos-15). It is
// the first record of another path with the Renamed flag and r's inode.
func partner(r fsRecord, rest []fsRecord) (fsRecord, bool) {
	if r.Inode == 0 {
		return fsRecord{}, false
	}
	for i, p := range rest {
		if p.Flags&fsRenamed == 0 || p.Inode != r.Inode || p.ID <= r.ID || p.Path == r.Path || p.Path == "" || p.Path == "." {
			continue
		}
		if i == 0 && p.ID-r.ID <= pairIDGap {
			return fsRecord{}, false // the next record pairs it
		}
		return p, true
	}
	return fsRecord{}, false
}

// hold keeps r until the next record or movePairWindow.
func (t *fsTranslator) hold(r fsRecord, now time.Time) {
	t.held, t.waiting, t.expires = r, true, now.Add(movePairWindow)
}

// flush decides the held record, if any, with no record that goes with it.
func (t *fsTranslator) flush(out []Event) []Event {
	if !t.waiting {
		return out
	}
	t.waiting = false
	r := t.held
	if r.holds() {
		// A renamed file is read: it may have been moved in, and reading
		// an unchanged file stores nothing.
		return append(out, Event{Op: OpCloseWrite, Path: r.Path})
	}
	// The file left its name.
	e := Event{Op: OpDelete, Path: r.Path, Dir: r.dir()}
	if r.Flags&fsRemoved == 0 {
		t.cookie++
		e.Op, e.Cookie = OpMovedFrom, t.cookie
	}
	out = append(out, e)
	if r.Now.Exists {
		// Another file has the name now.
		out = append(out, Event{Op: OpCreate, Path: r.Path, Dir: r.Now.Dir})
	}
	return out
}

// expire decides the held record once movePairWindow has passed. The
// caller hands over every delivery already received before it calls this,
// and waits for it before it answers a barrier.
func (t *fsTranslator) expire(now time.Time) []Event {
	if !t.waiting || now.Before(t.expires) {
		return nil
	}
	return t.flush(nil)
}

// deadline is when expire has work, zero for never.
func (t *fsTranslator) deadline() time.Time {
	if !t.waiting {
		return time.Time{}
	}
	return t.expires
}

// replacedBy reports that r is the record of the file that the rename of
// moved replaced.
func (r fsRecord) replacedBy(moved fsRecord) bool {
	return r.Path == moved.Path && r.ID == moved.ID+1 && r.Inode != moved.Inode
}

// holds reports that the record's file is at its path.
func (r fsRecord) holds() bool {
	return r.Now.Exists && (r.Inode == 0 || r.Now.Inode == r.Inode)
}

// dir reports that the record is of a directory.
func (r fsRecord) dir() bool {
	if r.holds() {
		return r.Now.Dir
	}
	return r.Flags&fsIsDir != 0
}
