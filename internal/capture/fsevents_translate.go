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

// fsTranslator keeps what one stream's records leave for later ones.
type fsTranslator struct{}

// newFSTranslator returns a translator for the stream of the root
// directory with inode rootInode.
func newFSTranslator(rootInode uint64) *fsTranslator {
	return &fsTranslator{}
}

// translate returns the events of one delivery of records, handled at now.
// mounts says that something was mounted or unmounted below the root.
func (t *fsTranslator) translate(recs []fsRecord, now time.Time) (out []Event, mounts bool) {
	panic("not implemented")
}

// expire ends the rename half whose pair did not come in time.
func (t *fsTranslator) expire(now time.Time) []Event {
	panic("not implemented")
}

// deadline is when expire has work, zero for never.
func (t *fsTranslator) deadline() time.Time {
	panic("not implemented")
}
