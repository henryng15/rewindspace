// This file turns FSEvents records of macOS into the events the inotify
// watcher emits (T1.9.10, phase 1 macOS section 2.2). It does no I/O and
// has no build tag, so the traces of spike S7 test it on Linux.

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
// records of the stream go through one translator, in delivery order.
type fsTranslator struct {
	rootInode uint64
	rootGone  bool
	cookie    uint32
	// half is a renamed record whose path no longer holds its file: the
	// old name of a rename whose other record has not come yet.
	half    fsRecord
	waiting bool // half is set
	expires time.Time
	// landed is the last renamed record whose path holds its file.
	landed fsRecord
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
	out = t.expire(now)
	for _, r := range recs {
		switch {
		case r.Flags&(fsMustScanSubDirs|fsUserDropped|fsKernelDropped) != 0:
			// A waiting half stays: its other record can still come.
			out = append(out, Event{Op: OpOverflow})
		case r.Flags&fsRootChanged != 0:
			if !t.rootGone && (!r.Now.Dir || r.Now.Inode != t.rootInode) {
				t.rootGone = true
				out = append(out, Event{Op: OpRootGone})
			}
		case r.Flags&(fsMount|fsUnmount) != 0:
			mounts = true
		case r.Path != ".":
			out = t.file(r, now, out)
		}
	}
	return out, mounts
}

// file translates a record of an entry below the root.
func (t *fsTranslator) file(r fsRecord, now time.Time, out []Event) []Event {
	holds := r.holds()
	renamed := r.Flags&fsRenamed != 0
	// The two records of a rename follow each other, old name first, with
	// the same inode.
	if t.waiting && renamed && r.Inode == t.half.Inode && r.ID > t.half.ID && r.ID-t.half.ID <= pairIDGap {
		t.waiting = false
		t.cookie++
		dir := r.dir()
		out = append(out,
			Event{Op: OpMovedFrom, Path: t.half.Path, Dir: dir, Cookie: t.cookie},
			Event{Op: OpMovedTo, Path: r.Path, Dir: dir, Cookie: t.cookie})
		t.landed = r
		if !r.Now.Exists && r.Flags&fsRemoved != 0 {
			out = append(out, Event{Op: OpDelete, Path: r.Path, Dir: dir})
		}
		return out
	}
	out = t.flush(out)
	// A rename over a file also reports the replaced file at the new name,
	// right after the moved one. It is gone, and the rename said so.
	if r.Path == t.landed.Path && r.ID == t.landed.ID+1 && r.Inode != t.landed.Inode {
		return out
	}
	if renamed && !holds {
		t.half, t.waiting, t.expires = r, true, now.Add(movePairWindow)
		return out
	}
	if !r.Now.Exists {
		return append(out, Event{Op: OpDelete, Path: r.Path, Dir: r.dir()})
	}
	if !holds && r.Flags&fsRemoved != 0 {
		out = append(out, Event{Op: OpDelete, Path: r.Path, Dir: r.dir()})
		return append(out, Event{Op: OpCreate, Path: r.Path, Dir: r.Now.Dir})
	}
	if renamed {
		t.landed = r
	}
	e := Event{Op: OpAttrib, Path: r.Path, Dir: r.Now.Dir}
	switch {
	case e.Dir && renamed:
		// Moved in, as far as the records tell.
		t.cookie++
		e.Op, e.Cookie = OpMovedTo, t.cookie
	case !e.Dir && (renamed || r.Flags&fsModified != 0):
		// A renamed file is read too: it may have been moved in, and
		// reading an unchanged file stores nothing.
		e.Op = OpCloseWrite
	case r.Flags&fsCreated != 0:
		e.Op = OpCreate
	}
	return append(out, e)
}

// flush ends the waiting half, if any, as a rename with no other record:
// the file left its name.
func (t *fsTranslator) flush(out []Event) []Event {
	if !t.waiting {
		return out
	}
	t.waiting = false
	r := t.half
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

// expire ends the rename half whose pair did not come within
// movePairWindow. The caller hands over every delivery already received
// before it calls this.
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
