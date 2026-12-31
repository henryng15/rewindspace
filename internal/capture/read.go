// This file holds the reader (T1.2.7, spec section 8): it reads the
// content of one file for the write path and detects a torn read, a
// change to the file while it is read, by comparing its stat before and
// after the read.

package capture

import (
	"errors"
	"fmt"
	"io"
	"path"

	"golang.org/x/sys/unix"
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
	// the scheduler).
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
	Err    error    // ReadDenied: the permission error
}

// The ends of a read that are not errors of ReadFile.
var (
	errChanged  = errors.New("capture: file changed during the read")
	errVanished = errors.New("capture: file gone or replaced during the read")
)

// ReadFile reads the regular file rel, relative to root, and hands its
// content to put, which stores it and returns its object id
// (store.ObjectStore.PutReader). No link is followed, at rel or above it,
// and rel never resolves outside root (openat2 with RESOLVE_BENEATH and
// RESOLVE_NO_SYMLINKS); a path that is not a regular file is not opened
// for reading, so a FIFO or a device is never waited on: it ends
// ReadNotRegular with its stat.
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
	return (*Scope)(nil).ReadFile(root, rel, put)
}

// ReadFile is the package's ReadFile, which also ends ReadHidden, with
// nothing handed to put, when rel is on a mount that is not one of
// Mounts.IDs on its path: a mount made since the mount table of s was
// read (issue #71). So does a path that is not read and whose deepest
// part that is there is on such a mount: the file is hidden, not gone.
func (s *Scope) ReadFile(root, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	res, err := s.readFile(root, rel, put)
	if err == nil && res.Status != ReadDone && res.Status != ReadHidden && s.OnUnknownMount(root, rel) {
		return ReadResult{Status: ReadHidden}, nil
	}
	return res, err
}

func (s *Scope) readFile(root, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return ReadResult{}, fmt.Errorf("open root %s: %w", root, err)
	}
	defer unix.Close(rootFD)

	// The type comes first, from a descriptor that opens nothing, so a
	// FIFO or a device is not opened for reading.
	st, err := statBeneath(rootFD, rel)
	if err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
		return ReadResult{Status: ReadNotRegular, Stat: st}, nil
	}
	fd := -1
	if err == nil {
		fd, err = unix.Openat2(rootFD, rel, &unix.OpenHow{
			Flags:   unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
		})
	}
	if res, ok := fileEnd(err); ok {
		return res, nil
	}
	if err != nil {
		return ReadResult{}, fmt.Errorf("open %s: %w", rel, err)
	}
	defer unix.Close(fd)
	if s.unknownMount(fd, rel) {
		return ReadResult{Status: ReadHidden}, nil
	}
	// The clock is read before the stat: a write after the stat gets a
	// ctime at or after the sample (spec section 8, racy timestamps).
	sample := coarseNow()
	var ust unix.Stat_t
	if err := unix.Fstat(fd, &ust); err != nil {
		return ReadResult{}, fmt.Errorf("stat %s: %w", rel, err)
	}
	before := readStat(&ust)
	if before.Mode&unix.S_IFMT != unix.S_IFREG {
		// Replaced since the first stat by what O_NOFOLLOW opens: a FIFO,
		// a socket, a device or a directory.
		return ReadResult{Status: ReadNotRegular, Stat: before}, nil
	}
	if racy(before.CtimeNs, sample) {
		return ReadResult{Status: ReadRacy}, nil
	}

	r := &tornReader{fd: fd, rootFD: rootFD, rel: rel, before: before, left: before.Size}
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
	return (*Scope)(nil).ReadLink(root, rel)
}

// ReadLink is the package's ReadLink with the check of Scope.ReadFile.
func (s *Scope) ReadLink(root, rel string) (string, ReadResult, error) {
	target, res, err := s.readLink(root, rel)
	if err == nil && res.Status != ReadDone && res.Status != ReadHidden && s.OnUnknownMount(root, rel) {
		return "", ReadResult{Status: ReadHidden}, nil
	}
	return target, res, err
}

func (s *Scope) readLink(root, rel string) (string, ReadResult, error) {
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", ReadResult{}, fmt.Errorf("open root %s: %w", root, err)
	}
	defer unix.Close(rootFD)
	fd, err := unix.Openat2(rootFD, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if res, ok := fileEnd(err); ok {
		return "", res, nil
	}
	if err != nil {
		return "", ReadResult{}, fmt.Errorf("open %s: %w", rel, err)
	}
	defer unix.Close(fd)
	if s.unknownMount(fd, rel) {
		return "", ReadResult{Status: ReadHidden}, nil
	}
	var ust unix.Stat_t
	if err := unix.Fstat(fd, &ust); err != nil {
		return "", ReadResult{}, fmt.Errorf("stat %s: %w", rel, err)
	}
	before := readStat(&ust)
	if before.Mode&unix.S_IFMT != unix.S_IFLNK {
		return "", ReadResult{Status: ReadVanished}, nil
	}
	// One byte more than the size: a target that fills the buffer is
	// longer than the stat said, so the link changed.
	buf := make([]byte, before.Size+1)
	n, err := unix.Readlinkat(fd, "", buf)
	if res, ok := fileEnd(err); ok {
		return "", res, nil
	}
	if err != nil {
		return "", ReadResult{}, fmt.Errorf("readlink %s: %w", rel, err)
	}
	after, err := statBeneath(rootFD, rel)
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

// OnUnknownMount reports whether rel, or where it is not there the deepest folder
// above it that is, is on a mount made since the mount table of s was read
// (Mounts.IDs). Links are not followed. A path that cannot be checked is
// not hidden.
func (s *Scope) OnUnknownMount(root, rel string) bool {
	if s == nil || s.mounts.IDs["."] == 0 {
		return false
	}
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(rootFD)
	for ; rel != "."; rel = path.Dir(rel) {
		fd, err := unix.Openat2(rootFD, rel, &unix.OpenHow{
			Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
		})
		if err == nil {
			defer unix.Close(fd)
			return s.unknownMount(fd, rel)
		}
	}
	return s.unknownMount(rootFD, ".")
}

// unknownMount reports whether the mount of fd, open at rel, is not one of
// Mounts.IDs at "." or at a mount point on the way to rel. Any mount on the
// way counts, not only the deepest, since a later mount above may cover
// it. Where statx is refused (ENOSYS, EPERM from a seccomp filter) or
// reports no mount id (Linux before 5.8), nothing is unknown, as for
// mountRoot. st_dev is no substitute: a btrfs subvolume has its own on the
// same mount.
func (s *Scope) unknownMount(fd int, rel string) bool {
	if s == nil || s.mounts.IDs["."] == 0 {
		return false
	}
	var stx unix.Statx_t
	err := statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &stx)
	if err != nil || stx.Mask&unix.STATX_MNT_ID == 0 {
		return false
	}
	for ; ; rel = path.Dir(rel) {
		if id, ok := s.mounts.IDs[rel]; ok && uint64(id) == stx.Mnt_id {
			return false
		}
		if rel == "." {
			return true
		}
	}
}

// coarseNow is CLOCK_REALTIME_COARSE in nanoseconds, the clock that
// file timestamps come from before Linux 6.13. A variable so a test can
// simulate a coarse kernel.
var coarseNow = func() int64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &ts)
	return ts.Nano()
}

// CoarseNow is CLOCK_REALTIME_COARSE in nanoseconds, which Begin takes.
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
	case denied(err):
		return ReadResult{Status: ReadDenied, Err: err}, true
	}
	return ReadResult{}, false
}

// statBeneath returns the stat of rel below the directory rootFD without
// following a link (lstat): a link at rel is returned as a link, and a
// link above it is ELOOP.
func statBeneath(rootFD int, rel string) (Stat, error) {
	fd, err := unix.Openat2(rootFD, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return Stat{}, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return Stat{}, err
	}
	return readStat(&st), nil
}

// tornReader reads the open file fd for put and ends with io.EOF only
// when the read was not torn (ReadFile). Once it fails it keeps failing
// with the same error, kept in failed.
type tornReader struct {
	fd, rootFD int
	rel        string
	before     Stat
	left       int64 // bytes of the size not read yet
	done       bool  // reached the end, stat unchanged
	failed     error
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
	n, err := unix.Read(r.fd, p)
	for errors.Is(err, unix.EINTR) {
		n, err = unix.Read(r.fd, p)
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
	now, err := statBeneath(r.rootFD, r.rel)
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
