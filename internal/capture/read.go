// This file holds the reader (T1.2.7, spec section 8): it reads the
// content of one file for the write path and detects a torn read, a
// change to the file while it is read, by comparing its stat before and
// after the read.

package capture

import (
	"errors"
	"fmt"
	"io"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// ReadStatus says how ReadFile ended.
type ReadStatus uint8

const (
	// ReadDone is content read whole with an unchanged stat and stored:
	// ReadResult.Stat is the stat it was read with and ReadResult.ID
	// the object put returned. The scheduler's OutcomeDurable follows
	// once its version commits.
	ReadDone ReadStatus = iota + 1
	// ReadChanged is a read during which the file changed: its size,
	// mtime, ctime or mode, or more or fewer bytes than its size (a torn
	// read). It is the scheduler's OutcomeChanged.
	ReadChanged
	// ReadVanished is a read that found the file gone or replaced by
	// another file, at the start or at the end. It is the scheduler's
	// OutcomeVanished.
	ReadVanished
	// ReadDenied is a read refused with EACCES or EPERM, of the file or
	// of a directory above it; ReadResult.Err is that error. Spec section
	// 2.2 keeps such a file pending, never clean, and lists it in every
	// barrier's gaps until a read succeeds (T1.2.9 adds that outcome to
	// the scheduler). So is a file that is not downloaded (ErrDataless),
	// which is not opened.
	ReadDenied
	// ReadRacy is a read not done because the file changed in the
	// current tick of the coarse clock (spec section 8, racy
	// timestamps): a later write in the same tick could leave its stat
	// equal, so no stat comparison could see it. Nothing is read or
	// stored; the read is tried again later and counts as a torn try,
	// so the wiring maps it to the scheduler's OutcomeChanged.
	ReadRacy
	// ReadNotRegular is a path that is there but is not a regular file:
	// ReadResult.Stat is its stat, taken without following a link, so
	// the caller can tell a symlink, which ReadLink reads, from a FIFO, a
	// socket, a device or a directory, which are not files in scope
	// (spec 1.1). Nothing is opened for reading.
	ReadNotRegular
	// ReadHidden is a path that is now on a mount the scope does not know
	// (Scope.ReadFile): nothing is stored, and the file it names in the
	// workspace is hidden, not deleted (spec 6.3).
	ReadHidden
)

// ReadResult is what ReadFile reports.
type ReadResult struct {
	Status ReadStatus
	Stat   Stat     // ReadDone: the stat before the read, equal to the one after
	ID     [32]byte // ReadDone: the id put returned
	Err    error    // ReadDenied: the permission error, or ErrDataless
}

// The ends of a read that are not errors of ReadFile.
var (
	errChanged  = errors.New("capture: file changed during the read")
	errVanished = errors.New("capture: file gone or replaced during the read")
)

// ReadFile reads the regular file rel, relative to root, and hands its
// content to put, which stores it and returns its object id
// (store.ObjectStore.PutReader). No link is followed, at rel or above it,
// and rel never resolves outside root (osfs.OpenBeneath); a path that is
// not a regular file is not opened for reading, so a FIFO or a device is
// never waited on: it ends ReadNotRegular with its stat.
//
// The stat of the open file before the read is compared, when the read
// reaches the end, with the stat of rel at that moment and with the stat
// of the open file (spec section 8). Only when all three match, and
// exactly the size's bytes were read, does put's reader end with io.EOF.
// Otherwise its Read returns an error, and put returns before it commits
// anything (PutReader commits only after io.EOF), so a torn read stores
// no object. A file that grows is noticed at the first byte past its size,
// so an appender cannot keep the read going.
//
// Whatever put returns after the reader failed, the reader's end decides
// the status: ReadChanged, ReadVanished, or ReadDenied for EACCES or EPERM
// on the file. Any other error of the file, an error of put, and a put
// that returns without reading to the end are errors.
func ReadFile(root, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	dir, err := openRoot(root)
	if err != nil {
		return ReadResult{}, err
	}
	defer unix.Close(dir)
	return ReadFileAt(dir, rel, put)
}

// openRoot opens the folder root that ReadFile and ReadLink read below.
func openRoot(root string) (int, error) {
	fd, err := unix.Open(root, osfs.DirFlags, 0)
	if err != nil {
		return -1, fmt.Errorf("open root %s: %w", root, err)
	}
	return fd, nil
}

// ReadFileAt is ReadFile below the open folder dir (osfs.DirFlags or any
// other descriptor of a folder): rel is relative to it and never resolves
// outside it. An escaping rel is an error (osfs.ErrEscape). It does not
// check for unknown mounts (Scope.ReadFile).
func ReadFileAt(dir int, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	return readFileAt(dir, rel, put, nil)
}

// readFileAt is ReadFileAt. hidden, if not nil, says that the open file is
// on a mount the scope does not know: the read ends ReadHidden.
func readFileAt(dir int, rel string, put func(io.Reader) ([32]byte, error), hidden func(fd int, rel string) bool) (ReadResult, error) {
	// The type comes first, from a stat that opens nothing, so a FIFO or a
	// device is not opened for reading.
	ust, err := osfs.StatBeneath(dir, rel)
	if err == nil {
		if st := readStat(&ust); st.Mode&unix.S_IFMT != unix.S_IFREG {
			return ReadResult{Status: ReadNotRegular, Stat: st}, nil
		}
		if dataless(&ust) {
			err = ErrDataless
		}
	}
	fd := -1
	if err == nil {
		fd, err = osfs.OpenBeneath(dir, rel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC)
	}
	if res, ok := fileEnd(err); ok {
		return res, nil
	}
	if err != nil {
		return ReadResult{}, fmt.Errorf("open %s: %w", rel, err)
	}
	defer unix.Close(fd)
	if hidden != nil && hidden(fd, rel) {
		return ReadResult{Status: ReadHidden}, nil
	}
	// The clock is read before the stat: a write after the stat gets a
	// ctime at or after the sample (spec section 8, racy timestamps).
	sample := coarseNow()
	if err := unix.Fstat(fd, &ust); err != nil {
		return ReadResult{}, fmt.Errorf("stat %s: %w", rel, err)
	}
	before := readStat(&ust)
	if before.Mode&unix.S_IFMT != unix.S_IFREG {
		// Replaced since the first stat by what O_NOFOLLOW opens: a FIFO,
		// a socket, a device or a directory.
		return ReadResult{Status: ReadNotRegular, Stat: before}, nil
	}
	if dataless(&ust) { // evicted since the first stat
		return ReadResult{Status: ReadDenied, Err: ErrDataless}, nil
	}
	if racy(before.CtimeNs, sample) {
		return ReadResult{Status: ReadRacy}, nil
	}

	r := &tornReader{fd: fd, dir: dir, rel: rel, before: before, left: before.Size}
	id, err := put(r)
	if r.failed != nil {
		if res, ok := fileEnd(r.failed); ok {
			return res, nil
		}
		return ReadResult{}, fmt.Errorf("read %s: %w", rel, r.failed)
	}
	if err != nil {
		return ReadResult{}, err
	}
	if !r.done {
		return ReadResult{}, fmt.Errorf("capture: put returned before it read %s to the end", rel)
	}
	return ReadResult{Status: ReadDone, Stat: before, ID: id}, nil
}

// ReadLink reads the target of the symlink rel, relative to root, which
// a version records instead of following the link (spec 1.1, P1-FR-21).
// No link above rel is followed and rel never resolves outside root, as
// for ReadFile. It ends ReadDone with the target and the link's stat
// when the stat of rel is the same after readlink as before; ReadChanged
// when it is not (the link was replaced meanwhile); ReadVanished when rel
// is gone or not a symlink; ReadDenied for EACCES or EPERM. Other errors
// are errors.
func ReadLink(root, rel string) (string, ReadResult, error) {
	dir, err := openRoot(root)
	if err != nil {
		return "", ReadResult{}, err
	}
	defer unix.Close(dir)
	return ReadLinkAt(dir, rel)
}

// ReadLinkAt is ReadLink below the open folder dir, as ReadFileAt is
// ReadFile below it.
func ReadLinkAt(dir int, rel string) (string, ReadResult, error) {
	return readLinkAt(dir, rel, nil)
}

// readLinkAt is ReadLinkAt with the hidden check of readFileAt.
func readLinkAt(dir int, rel string, hidden func(fd int, rel string) bool) (string, ReadResult, error) {
	fd, name, ust, err := openLink(dir, rel)
	if res, ok := fileEnd(err); ok {
		return "", res, nil
	}
	if err != nil {
		return "", ReadResult{}, fmt.Errorf("open %s: %w", rel, err)
	}
	defer unix.Close(fd)
	if hidden != nil && hidden(fd, rel) {
		return "", ReadResult{Status: ReadHidden}, nil
	}
	before := readStat(&ust)
	if before.Mode&unix.S_IFMT != unix.S_IFLNK {
		return "", ReadResult{Status: ReadVanished}, nil
	}
	// One byte more than the size: a target that fills the buffer is
	// longer than the stat said, so the link changed.
	buf := make([]byte, before.Size+1)
	n, err := unix.Readlinkat(fd, name, buf)
	if res, ok := fileEnd(err); ok {
		return "", res, nil
	}
	if err != nil {
		return "", ReadResult{}, fmt.Errorf("readlink %s: %w", rel, err)
	}
	after, err := statBeneath(dir, rel)
	if res, ok := fileEnd(err); ok {
		return "", res, nil
	}
	if err != nil {
		return "", ReadResult{}, fmt.Errorf("stat %s: %w", rel, err)
	}
	if after != before || int64(n) != before.Size {
		return "", ReadResult{Status: ReadChanged}, nil
	}
	return string(buf[:n]), ReadResult{Status: ReadDone, Stat: before}, nil
}

// CoarseNow is the clock of the racy rule (coarseNow) in nanoseconds,
// which Begin takes.
func CoarseNow() int64 { return coarseNow() }

// readStatHook, when set by a test, changes every stat the reader takes,
// to simulate coarse timestamps. It is nil outside tests.
var readStatHook func(*Stat)

// racyFuture is how far a ctime may lie after the clock sample and still
// count as racy; beyond it the wall clock stepped back (spec section 8).
const racyFuture = int64(1e9)

// racy reports whether a file whose stat has ctime, taken just after the
// coarse clock read sample, changed in the current tick (spec section 8).
func racy(ctime, sample int64) bool {
	return ctime >= sample && ctime-sample < racyFuture
}

// readStat is statOf with readStatHook applied.
func readStat(st *unix.Stat_t) Stat {
	s := statOf(st)
	if readStatHook != nil {
		readStatHook(&s)
	}
	return s
}

// fileEnd maps an error of the file to the status it ends a read with.
func fileEnd(err error) (ReadResult, bool) {
	switch {
	case err == nil:
		return ReadResult{}, false
	case errors.Is(err, errChanged):
		return ReadResult{Status: ReadChanged}, true
	case errors.Is(err, errVanished), gone(err):
		return ReadResult{Status: ReadVanished}, true
	case denied(err), errors.Is(err, ErrDataless):
		return ReadResult{Status: ReadDenied, Err: err}, true
	case refused(err):
		return ReadResult{Status: ReadDenied, Err: fmt.Errorf("%w: %w", ErrDataless, err)}, true
	}
	return ReadResult{}, false
}

// statBeneath returns the stat of rel below the folder dir without
// following a link (lstat): a link at rel is returned as a link, and a
// link above it is ELOOP.
func statBeneath(dir int, rel string) (Stat, error) {
	st, err := osfs.StatBeneath(dir, rel)
	if err != nil {
		return Stat{}, err
	}
	return readStat(&st), nil
}

// tornReader reads the open file fd for put and ends with io.EOF only
// when the read was not torn (ReadFile). Once it fails it keeps failing
// with the same error, kept in failed.
type tornReader struct {
	fd, dir int
	rel     string
	before  Stat
	left    int64 // bytes of the size not read yet
	done    bool  // reached the end, stat unchanged
	failed  error
}

func (r *tornReader) Read(p []byte) (int, error) {
	switch {
	case r.failed != nil:
		return 0, r.failed
	case r.done:
		return 0, io.EOF
	case len(p) == 0:
		return 0, nil
	}
	// At most one byte past the size: that byte means the file grew.
	if int64(len(p)) > r.left+1 {
		p = p[:r.left+1]
	}
	n, err := readFD(r.fd, p)
	for errors.Is(err, unix.EINTR) {
		n, err = readFD(r.fd, p)
	}
	switch {
	case err != nil:
		return 0, r.fail(err)
	case int64(n) > r.left:
		return 0, r.fail(errChanged) // grew
	case n > 0:
		r.left -= int64(n)
		return n, nil
	case r.left > 0:
		return 0, r.fail(errChanged) // shrank
	}
	if err := r.check(); err != nil {
		return 0, r.fail(err)
	}
	r.done = true
	return 0, io.EOF
}

func (r *tornReader) fail(err error) error {
	r.failed = err
	return err
}

// check compares the stat of rel and of the open file with the stat
// before the read. rel comes first: a file deleted or renamed over also
// changes the open file's ctime, but it vanished.
func (r *tornReader) check() error {
	now, err := statBeneath(r.dir, r.rel)
	switch {
	case err != nil:
		return err
	case now.Inode != r.before.Inode || now.Mode&unix.S_IFMT != unix.S_IFREG:
		return errVanished
	case now != r.before:
		return errChanged
	}
	var st unix.Stat_t
	if err := unix.Fstat(r.fd, &st); err != nil {
		return err
	}
	if readStat(&st) != r.before {
		return errChanged
	}
	return nil
}
