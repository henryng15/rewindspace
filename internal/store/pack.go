package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/zeebo/blake3"

	"github.com/henryng15/rewindspace/internal/failpoint"
)

// Pack file format constants (docs/02-architecture.md section 4.1).
const (
	PackVersion = 1
	// PackHeaderSize is magic, version, store_id and sequence.
	PackHeaderSize = 4 + 1 + 16 + 8
	// PackFooterSize is magic, record count and the BLAKE3 of the file.
	PackFooterSize = 4 + 8 + 32

	// OpenPackExt names a pack that still takes appends; SealedPackExt
	// names a sealed, read-only pack.
	OpenPackExt   = ".pack.open"
	SealedPackExt = ".pack"
	// DamagedPackExt names an open pack set aside because it has a hole
	// in the middle (T1.1.9) or a record that fails authentication (issue
	// #88): read-only, never appended to again.
	DamagedPackExt = ".pack.damaged"

	packMagic   = "RWSP"
	footerMagic = "RWSF"
	// footerHashed is the part of the footer the hash covers.
	footerHashed = 4 + 8
	sealedMode   = 0o400
)

// MaxPackSize is the size at which a pack is sealed (P1-FR-31), footer
// included. It is a variable only so tests can lower it.
var MaxPackSize int64 = 64 << 20

// Pack errors, matched with errors.Is. A torn or malformed record inside a
// pack is reported with the record errors of pack_record.go.
var (
	// ErrPackHeader: bad magic or version, a sequence that differs from the
	// file name, or a file name that is not a pack name.
	ErrPackHeader = errors.New("pack: bad header")
	// ErrPackStoreID: the pack belongs to another store.
	ErrPackStoreID = errors.New("pack: store id mismatch")
	// ErrPackFull: the record does not fit; Append sealed the pack.
	ErrPackFull = errors.New("pack: full")
	// ErrPackSealed: the pack is sealed and takes no appends.
	ErrPackSealed = errors.New("pack: sealed")
	// ErrPackCorrupt: a sealed pack whose footer, hash or records do not
	// verify, or an open pack with a bad record that is not a torn tail
	// (a record header follows it), or a damaged pack opened for appends.
	// Such a pack is reported, never truncated.
	ErrPackCorrupt = errors.New("pack: corrupt")

	// errPackHole: OpenPackWriter found a hole in the middle of an open
	// pack (it also matches ErrPackCorrupt), which the object store sets
	// aside as damaged (T1.1.9).
	errPackHole = errors.New("pack: hole in an open pack")
)

// PackFileName is the file name of pack seq: seq as at least 10 decimal
// digits, then OpenPackExt or SealedPackExt.
func PackFileName(seq uint64, sealed bool) string {
	if sealed {
		return packName(seq, SealedPackExt)
	}
	return packName(seq, OpenPackExt)
}

// packName is the file name of pack seq with extension ext (OpenPackExt,
// SealedPackExt or DamagedPackExt).
func packName(seq uint64, ext string) string { return fmt.Sprintf("%010d%s", seq, ext) }

// parsePackFileName returns the sequence and the extension of a pack file
// name, which must be exactly packName(seq, ext).
func parsePackFileName(path string) (uint64, string, error) {
	base := filepath.Base(path)
	for _, ext := range []string{OpenPackExt, DamagedPackExt, SealedPackExt} {
		stem, ok := strings.CutSuffix(base, ext)
		if !ok {
			continue
		}
		// Exactly one name of each kind per sequence: no other spelling of
		// the same number, so no two files can stand for one pack.
		seq, err := strconv.ParseUint(stem, 10, 64)
		if err != nil || base != packName(seq, ext) {
			break
		}
		return seq, ext, nil
	}
	return 0, "", fmt.Errorf("%w: %q is not a pack file name", ErrPackHeader, base)
}

func packHeader(storeID [16]byte, seq uint64) []byte {
	b := make([]byte, 0, PackHeaderSize)
	b = append(b, packMagic...)
	b = append(b, PackVersion)
	b = append(b, storeID[:]...)
	return binary.LittleEndian.AppendUint64(b, seq)
}

// checkHeader checks a whole pack header against the store and the
// sequence of the file name.
func checkHeader(b []byte, storeID [16]byte, seq uint64) error {
	switch {
	case string(b[0:4]) != packMagic:
		return fmt.Errorf("%w: magic %q", ErrPackHeader, b[0:4])
	case b[4] != PackVersion:
		return fmt.Errorf("%w: unsupported version %d", ErrPackHeader, b[4])
	case !bytes.Equal(b[5:21], storeID[:]):
		return fmt.Errorf("%w: pack has %x", ErrPackStoreID, b[5:21])
	case binary.LittleEndian.Uint64(b[21:29]) != seq:
		return fmt.Errorf("%w: sequence %d, file name says %d", ErrPackHeader, binary.LittleEndian.Uint64(b[21:29]), seq)
	}
	return nil
}

// readRecordAt reads the whole record at off, which must end at or before
// end. Errors are the record errors.
func readRecordAt(f io.ReaderAt, off, end int64) (RecordHeader, []byte, error) {
	if end-off < RecordHeaderSize {
		if end-off >= 4 {
			// Report a foreign tail (a footer, garbage) as such.
			var m [4]byte
			if _, err := f.ReadAt(m[:], off); err == nil && string(m[:]) != recordMagic {
				return RecordHeader{}, nil, fmt.Errorf("%w at offset %d: %q", ErrRecordMagic, off, m[:])
			}
		}
		return RecordHeader{}, nil, fmt.Errorf("%w at offset %d: %d of %d header bytes", ErrRecordTruncated, off, max(end-off, 0), RecordHeaderSize)
	}
	var hb [RecordHeaderSize]byte
	if _, err := f.ReadAt(hb[:], off); err != nil {
		return RecordHeader{}, nil, fmt.Errorf("read record at offset %d: %w", off, err)
	}
	h, err := ParseRecordHeader(hb[:])
	if err != nil {
		return RecordHeader{}, nil, fmt.Errorf("at offset %d: %w", off, err)
	}
	size := int64(h.Size())
	if end-off < size {
		return RecordHeader{}, nil, fmt.Errorf("%w at offset %d: %d of %d bytes", ErrRecordTruncated, off, end-off, size)
	}
	rec := make([]byte, size)
	if _, err := f.ReadAt(rec, off); err != nil {
		return RecordHeader{}, nil, fmt.Errorf("read record at offset %d: %w", off, err)
	}
	return h, rec, nil
}

// scanRecords reads the records in [PackHeaderSize, end) in order and
// feeds them to hash. It stops at the first truncated or malformed record
// and returns the offset after the last good one, the number of good
// records and the error that stopped it, if any.
func scanRecords(f io.ReaderAt, end int64, hash io.Writer) (int64, uint64, error) {
	off, n := int64(PackHeaderSize), uint64(0)
	for off < end {
		_, rec, err := readRecordAt(f, off, end)
		if err != nil {
			return off, n, err
		}
		hash.Write(rec)
		off += int64(len(rec))
		n++
	}
	return off, n, nil
}

// syncDir fsyncs a directory so entries created or renamed in it are
// durable (docs/01-protection-guarantees.md section 3, step 2).
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("sync directory: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync directory %s: %w", dir, err)
	}
	return nil
}

// syncFile fsyncs f, unless failpoint fp fails the step first.
func syncFile(f *os.File, fp string) error {
	if err := failpoint.Inject(fp); err != nil {
		return err
	}
	return f.Sync()
}

// syncDirAt is syncDir behind failpoint fp.
func syncDirAt(dir, fp string) error {
	if err := failpoint.Inject(fp); err != nil {
		return fmt.Errorf("sync directory %s: %w", dir, err)
	}
	return syncDir(dir)
}

// mkdirAllSync creates dir and its missing parents with mode 0700 and
// syncs the parent of every directory it creates. It syncs the parent of
// dir even when dir exists, and so the parent of the deepest existing
// ancestor of a missing dir: that directory may come from an earlier call
// whose parent sync failed, and nothing else would sync its entry again
// (issue #42).
func mkdirAllSync(dir string) error {
	parent := filepath.Dir(dir)
	if fi, err := os.Stat(dir); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("pack directory %s: not a directory", dir)
		}
		if parent == dir {
			return nil
		}
		return syncDirAt(parent, "pack-mkdir-syncdir")
	}
	if parent != dir {
		if err := mkdirAllSync(parent); err != nil {
			return err
		}
	}
	err := failpoint.Inject("pack-mkdir")
	if err == nil {
		err = os.Mkdir(dir, 0o700)
	}
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return fmt.Errorf("create pack directory: %w", err)
	}
	return syncDirAt(parent, "pack-mkdir-syncdir")
}

// PackWriter appends records to one pack. It is not safe for concurrent
// use; a PackReader may read the same file at the same time.
//
// Append writes but does not fsync: the caller orders durability with
// Sync before it commits metadata that references the records (spec
// section 3). After a failed write that cannot be undone, or a failed
// fsync, every later call returns that error; reopen the pack with
// OpenPackWriter to recover it.
type PackWriter struct {
	f      *os.File
	path   string
	seq    uint64
	size   int64
	count  uint64
	hash   *blake3.Hasher // header and records written so far
	sealed bool
	err    error
	torn   int64 // bytes recovery cut
}

// CreatePack creates the open pack dir/PackFileName(seq, false) with mode
// 0600, creating dir with mode 0700 if needed. The header is fsynced and
// so is the directory, and so is the parent of dir, also when dir exists
// (mkdirAllSync), so the new pack survives a crash before any record is
// appended. An existing open or sealed pack of the same sequence is an
// error matching fs.ErrExist.
func CreatePack(dir string, storeID [16]byte, seq uint64) (*PackWriter, error) {
	if err := mkdirAllSync(dir); err != nil {
		return nil, err
	}
	return createPack(dir, storeID, seq)
}

// createPack is CreatePack in a directory whose entry, and its parents',
// the caller has made durable (mkdirAllSync).
func createPack(dir string, storeID [16]byte, seq uint64) (*PackWriter, error) {
	if err := refuseSealed(filepath.Join(dir, PackFileName(seq, true))); err != nil {
		return nil, fmt.Errorf("create pack: %w", err)
	}
	path := filepath.Join(dir, PackFileName(seq, false))
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create pack: %w", err)
	}
	hdr := packHeader(storeID, seq)
	err = failpoint.Inject("pack-create-header")
	if err == nil {
		_, err = f.WriteAt(hdr, 0)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("write pack header: %w", err)
	}
	if err := syncFile(f, "pack-create-sync"); err != nil {
		f.Close()
		return nil, fmt.Errorf("sync pack: %w", err)
	}
	if err := syncDirAt(dir, "pack-create-syncdir"); err != nil {
		f.Close()
		return nil, err
	}
	w := &PackWriter{f: f, path: path, seq: seq, size: PackHeaderSize, hash: blake3.New()}
	w.hash.Write(hdr)
	return w, nil
}

// OpenPackWriter reopens the open pack at path after a restart and
// recovers it: it scans the records from the start and stops at the first
// truncated or malformed record. If no record header starts anywhere after
// that point, the rest is a torn tail: the file is truncated to the valid
// prefix and fsynced, and TornBytes says how much was cut. Otherwise the
// bad record is corruption, not a torn write: OpenPackWriter returns
// ErrPackCorrupt and changes nothing; the caller may set the pack aside
// with setAsideDamaged. A header cut short by a crash during CreatePack is
// rewritten. A damaged pack (DamagedPackExt) is refused with
// ErrPackCorrupt. A header of the wrong format or store is an
// error and the file is left as it is. The directory is fsynced, since
// the crash may have come before CreatePack synced it.
//
// A read-only open pack is one whose seal stopped before the rename; its
// footer is verified and the seal is finished, so the returned writer is
// sealed. If that footer does not verify, OpenPackWriter returns
// ErrPackCorrupt and changes nothing; if another file holds the sealed
// name, it returns an error matching fs.ErrExist. A sealed path returns
// ErrPackSealed.
//
// Recovery checks record structure, not authenticity: it needs no key, so
// a wrong key can never truncate a pack. The object store authenticates
// the records after OpenPackWriter returns (issue #88). A SIGKILL leaves at most a torn
// last record; power-loss reordering is covered by the fault tests.
func OpenPackWriter(path string, storeID [16]byte) (*PackWriter, error) {
	seq, ext, err := parsePackFileName(path)
	switch {
	case err != nil:
		return nil, err
	case ext == SealedPackExt:
		return nil, fmt.Errorf("%w: %s", ErrPackSealed, path)
	case ext == DamagedPackExt:
		return nil, fmt.Errorf("%w: %s is damaged and takes no appends", ErrPackCorrupt, path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("open pack: %w", err)
	}
	if fi.Mode().Perm()&0o200 == 0 {
		return finishSeal(path, storeID, seq)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open pack: %w", err)
	}
	w, err := recoverPack(f, path, storeID, seq)
	if err != nil {
		f.Close()
		return nil, err
	}
	return w, nil
}

func recoverPack(f *os.File, path string, storeID [16]byte, seq uint64) (*PackWriter, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("open pack: %w", err)
	}
	size := fi.Size()
	want := packHeader(storeID, seq)
	if size < PackHeaderSize {
		// CreatePack died before its header was durable. Rewrite the
		// header only if what is there is a prefix of it.
		got := make([]byte, size)
		if _, err := f.ReadAt(got, 0); err != nil {
			return nil, fmt.Errorf("read pack header: %w", err)
		}
		if !bytes.Equal(got, want[:size]) {
			return nil, fmt.Errorf("%w: %d-byte file is not a header of this pack", ErrPackHeader, size)
		}
		err := failpoint.Inject("pack-recover-header")
		if err == nil {
			_, err = f.WriteAt(want, 0)
		}
		if err != nil {
			return nil, fmt.Errorf("rewrite pack header: %w", err)
		}
		if err := syncFile(f, "pack-recover-header-sync"); err != nil {
			return nil, fmt.Errorf("sync pack: %w", err)
		}
		size = PackHeaderSize
	}
	hdr := make([]byte, PackHeaderSize)
	if _, err := f.ReadAt(hdr, 0); err != nil {
		return nil, fmt.Errorf("read pack header: %w", err)
	}
	if err := checkHeader(hdr, storeID, seq); err != nil {
		return nil, err
	}
	hash := blake3.New()
	hash.Write(hdr)
	end, count, scanErr := scanRecords(f, size, hash)
	if scanErr != nil && !isRecordError(scanErr) {
		return nil, scanErr // an I/O error, not a torn tail
	}
	if end < size {
		// A torn write leaves only part of the last record. A record
		// header after the bad one means records were damaged in the
		// middle: report it and keep every byte.
		at, err := findRecordHeader(f, end+1, size)
		if err != nil {
			return nil, err
		}
		if at >= 0 {
			return nil, fmt.Errorf("%w: %w: open pack %s: %v, but a record header follows at offset %d", ErrPackCorrupt, errPackHole, path, scanErr, at)
		}
		err = failpoint.Inject("pack-recover-truncate")
		if err == nil {
			err = f.Truncate(end)
		}
		if err != nil {
			return nil, fmt.Errorf("truncate torn pack tail: %w", err)
		}
		if err := syncFile(f, "pack-recover-sync"); err != nil {
			return nil, fmt.Errorf("sync pack: %w", err)
		}
	}
	if err := syncDirAt(filepath.Dir(path), "pack-recover-syncdir"); err != nil {
		return nil, err
	}
	return &PackWriter{f: f, path: path, seq: seq, size: end, count: count, hash: hash, torn: size - end}, nil
}

// findRecordHeader returns the offset of the first structurally valid
// record header that starts in [from, end) and fits before end, or -1. It
// reads in 1 MiB windows.
func findRecordHeader(f io.ReaderAt, from, end int64) (int64, error) {
	const window = 1 << 20
	buf := make([]byte, window+RecordHeaderSize)
	for off := from; end-off >= RecordHeaderSize; off += window {
		b := buf[:min(int64(len(buf)), end-off)]
		if _, err := f.ReadAt(b, off); err != nil {
			return 0, fmt.Errorf("read pack: %w", err)
		}
		// Start positions [0, window) belong to this window; the extra
		// bytes only complete headers that start near its end.
		for i := 0; i < window; i++ {
			j := bytes.Index(b[i:], []byte(recordMagic))
			if j < 0 || i+j >= window || len(b)-(i+j) < RecordHeaderSize {
				break
			}
			i += j
			if _, err := ParseRecordHeader(b[i:]); err == nil {
				return off + int64(i), nil
			}
		}
	}
	return -1, nil
}

// refuseSealed returns an error matching fs.ErrExist if a file has the
// sealed name, so a sealed pack is never replaced.
func refuseSealed(sealedPath string) error {
	_, err := os.Lstat(sealedPath)
	switch {
	case err == nil:
		return fmt.Errorf("%w: sealed pack %s", fs.ErrExist, sealedPath)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
}

func isRecordError(err error) bool {
	for _, e := range []error{ErrRecordTruncated, ErrRecordMagic, ErrRecordVersion, ErrRecordMalformed} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// finishSeal completes a seal that made the open pack read-only but did
// not rename it.
func finishSeal(path string, storeID [16]byte, seq uint64) (*PackWriter, error) {
	r, err := openReader(path, storeID, seq, true)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if err := r.Verify(); err != nil {
		return nil, err
	}
	sealedPath := filepath.Join(filepath.Dir(path), PackFileName(seq, true))
	if err := finishRename(path, sealedPath); err != nil {
		return nil, err
	}
	if err := syncDirAt(filepath.Dir(path), "pack-finish-seal-syncdir"); err != nil {
		return nil, err
	}
	return &PackWriter{path: sealedPath, seq: seq, size: r.size, count: r.count, sealed: true}, nil
}

// finishRename moves the open pack at path to sealedPath. If sealedPath
// is already the same file, a seal died between link and unlink and only
// the open name is removed; any other file there is never replaced.
func finishRename(path, sealedPath string) error {
	linked := false
	if sfi, err := os.Lstat(sealedPath); err == nil {
		ofi, err := os.Lstat(path)
		linked = err == nil && os.SameFile(sfi, ofi)
	}
	if !linked {
		// Link, then unlink: a rename that never replaces sealedPath
		// (link fails with fs.ErrExist if it exists).
		err := failpoint.Inject("pack-finish-seal-rename")
		if err == nil {
			err = os.Link(path, sealedPath)
		}
		if err != nil {
			return fmt.Errorf("finish pack seal: %w", err)
		}
	}
	err := failpoint.Inject("pack-finish-seal-unlink")
	if err == nil {
		err = os.Remove(path)
	}
	if err != nil {
		return fmt.Errorf("finish pack seal: %w", err)
	}
	return nil
}

// setAsideDamaged sets aside the open pack at path, which has a hole in
// the middle (OpenPackWriter reported errPackHole) or a record that fails
// authentication (the object store found it, issue #88), and returns its
// new path: it fsyncs the file once, so its bytes are durable as they are,
// renames it to its damaged name and fsyncs the directory (T1.1.9, issue
// #35). It never replaces an existing file and never changes a byte.
func setAsideDamaged(path string) (string, error) {
	seq, ext, err := parsePackFileName(path)
	if err != nil {
		return "", err
	}
	if ext != OpenPackExt {
		return "", fmt.Errorf("set aside pack %s: not an open pack", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("set aside pack: %w", err)
	}
	err = syncFile(f, "pack-damage-sync")
	f.Close()
	if err != nil {
		return "", fmt.Errorf("set aside pack %s: sync: %w", path, err)
	}
	dir := filepath.Dir(path)
	damaged := filepath.Join(dir, packName(seq, DamagedPackExt))
	if _, err := os.Lstat(damaged); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fs.ErrExist
		}
		return "", fmt.Errorf("set aside pack %s: %s: %w", path, damaged, err)
	}
	err = failpoint.Inject("pack-damage-rename")
	if err == nil {
		err = os.Rename(path, damaged)
	}
	if err != nil {
		return "", fmt.Errorf("set aside pack %s: %w", path, err)
	}
	if err := syncDirAt(dir, "pack-damage-syncdir"); err != nil {
		return "", err
	}
	return damaged, nil
}

// Append writes one encoded record (RecordCodec.Encode) at the end of the
// pack and returns its offset and length. rec must be exactly one record;
// anything else is refused with a record error and nothing is written.
//
// A record that would take the pack, footer included, past MaxPackSize
// seals the pack and returns ErrPackFull without writing; the caller
// appends it to a new pack. An empty pack takes a record of any size.
func (w *PackWriter) Append(rec []byte) (int64, int, error) {
	if w.err != nil {
		return 0, 0, w.err
	}
	if w.sealed {
		return 0, 0, fmt.Errorf("%w: %s", ErrPackSealed, w.path)
	}
	h, err := ParseRecordHeader(rec)
	if err != nil {
		return 0, 0, err
	}
	if len(rec) != h.Size() {
		return 0, 0, fmt.Errorf("%w: %d bytes given for a %d-byte record", ErrRecordMalformed, len(rec), h.Size())
	}
	if w.count > 0 && w.size+int64(len(rec))+PackFooterSize > MaxPackSize {
		if err := w.Seal(); err != nil {
			return 0, 0, err
		}
		return 0, 0, fmt.Errorf("%w: sealed %s", ErrPackFull, w.path)
	}
	off := w.size
	if err := failpoint.Inject("pack-append"); err != nil {
		return 0, 0, fmt.Errorf("write pack %s: %w", w.path, err)
	}
	if err := w.writeAt(rec, off); err != nil {
		return 0, 0, err
	}
	w.hash.Write(rec)
	w.size += int64(len(rec))
	w.count++
	return off, len(rec), nil
}

// writeAt writes b at off. After a short or failed write it truncates the
// partial bytes away; if that fails too, the writer is broken.
func (w *PackWriter) writeAt(b []byte, off int64) error {
	if _, err := w.f.WriteAt(b, off); err != nil {
		err = fmt.Errorf("write pack %s: %w", w.path, err)
		if terr := w.f.Truncate(off); terr != nil {
			w.err = fmt.Errorf("%w; truncate back: %v", err, terr)
			return w.err
		}
		return err
	}
	return nil
}

// Sync fsyncs the pack so every appended record is durable (spec section
// 3, step 1). A sealed pack is already durable.
func (w *PackWriter) Sync() error {
	if w.err != nil {
		return w.err
	}
	if w.sealed {
		return nil
	}
	if err := syncFile(w.f, "pack-sync"); err != nil {
		// After a failed fsync the page cache state is unknown: stop.
		w.err = fmt.Errorf("sync pack %s: %w", w.path, err)
		return w.err
	}
	return nil
}

// Seal writes the footer (record count and BLAKE3 of every file byte
// before the hash), fsyncs, makes the file read-only (0400) and fsyncs
// again, renames it to its sealed name and fsyncs the directory. Sealing
// a sealed pack does nothing. If a file already has the sealed name, Seal
// returns an error matching fs.ErrExist and never replaces it; when that
// is found before the footer is written, the pack is left unchanged.
func (w *PackWriter) Seal() error {
	if w.err != nil {
		return w.err
	}
	if w.sealed {
		return nil
	}
	dir := filepath.Dir(w.path)
	sealedPath := filepath.Join(dir, PackFileName(w.seq, true))
	if err := refuseSealed(sealedPath); err != nil {
		return fmt.Errorf("seal pack %s: %w", w.path, err)
	}
	footer := make([]byte, footerHashed, PackFooterSize)
	copy(footer, footerMagic)
	binary.LittleEndian.PutUint64(footer[4:], w.count)
	w.hash.Write(footer)
	footer = w.hash.Sum(footer)
	err := failpoint.Inject("pack-seal-footer")
	if err == nil {
		err = w.writeAt(footer, w.size)
	}
	if err != nil {
		w.err = err // the running hash now includes the footer
		return err
	}
	openPath := w.path
	steps := []struct {
		what, fp string
		do       func() error
	}{
		{"sync", "pack-seal-sync", w.f.Sync},
		{"make read-only", "pack-seal-chmod", func() error { return w.f.Chmod(sealedMode) }},
		{"sync", "pack-seal-sync-readonly", w.f.Sync},
		{"link sealed name", "pack-seal-link", func() error { return os.Link(openPath, sealedPath) }},
		{"remove open name", "pack-seal-unlink", func() error { return os.Remove(openPath) }},
		{"sync directory", "pack-seal-syncdir", func() error { return syncDir(dir) }},
	}
	for _, s := range steps {
		err := failpoint.Inject(s.fp)
		if err == nil {
			err = s.do()
		}
		if err != nil {
			w.err = fmt.Errorf("seal pack %s: %s: %w", w.path, s.what, err)
			return w.err
		}
		if s.what == "link sealed name" {
			// From here on the sealed name is the one that stays, even if a
			// later step fails.
			w.path = sealedPath
		}
	}
	w.size += PackFooterSize
	w.sealed = true
	w.hash = nil
	err = w.f.Close()
	w.f = nil
	if err != nil {
		return fmt.Errorf("close sealed pack: %w", err)
	}
	return nil
}

// Sealed reports whether the pack is sealed.
func (w *PackWriter) Sealed() bool { return w.sealed }

// Path is the current path of the pack file; it changes on Seal.
func (w *PackWriter) Path() string { return w.path }

// Seq is the pack sequence.
func (w *PackWriter) Seq() uint64 { return w.seq }

// Size is the file size: header, records and, once sealed, the footer.
func (w *PackWriter) Size() int64 { return w.size }

// Count is the number of records in the pack.
func (w *PackWriter) Count() uint64 { return w.count }

// TornBytes is how many bytes recovery cut from a torn tail when
// OpenPackWriter opened the pack, for the daemon log.
func (w *PackWriter) TornBytes() int64 { return w.torn }

// Close closes the file without sealing or syncing it.
func (w *PackWriter) Close() error {
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	if w.err == nil {
		w.err = errors.New("pack: writer closed")
	}
	return err
}

// PackEntry is one record found by PackReader.Records.
type PackEntry struct {
	Offset int64
	Header RecordHeader
	Raw    []byte // the whole record, for RecordCodec.Decode
}

// PackReader reads records from an open or sealed pack. It is safe for
// concurrent use.
type PackReader struct {
	f      *os.File
	path   string
	seq    uint64
	sealed bool
	size   int64  // sealed: file size
	end    int64  // sealed: offset of the footer
	count  uint64 // sealed: record count from the footer
}

// OpenPackReader opens a pack for reading and checks its header against
// the store and its file name (ErrPackHeader, ErrPackStoreID). A sealed
// pack (SealedPackExt) must also end in a footer; a missing or bad footer
// is ErrPackCorrupt. Open and damaged packs have no footer and are read up
// to their size at the time of each call.
func OpenPackReader(path string, storeID [16]byte) (*PackReader, error) {
	seq, ext, err := parsePackFileName(path)
	if err != nil {
		return nil, err
	}
	return openReader(path, storeID, seq, ext == SealedPackExt)
}

func openReader(path string, storeID [16]byte, seq uint64, sealed bool) (*PackReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open pack: %w", err)
	}
	r := &PackReader{f: f, path: path, seq: seq, sealed: sealed}
	if err := r.init(storeID); err != nil {
		f.Close()
		return nil, err
	}
	return r, nil
}

func (r *PackReader) init(storeID [16]byte) error {
	fi, err := r.f.Stat()
	if err != nil {
		return fmt.Errorf("open pack: %w", err)
	}
	size := fi.Size()
	hdr := make([]byte, PackHeaderSize)
	if n, err := r.f.ReadAt(hdr, 0); n < PackHeaderSize {
		return fmt.Errorf("%w: %d-byte file: %w", ErrPackHeader, n, err)
	}
	if err := checkHeader(hdr, storeID, r.seq); err != nil {
		return err
	}
	if !r.sealed {
		return nil
	}
	if size < PackHeaderSize+PackFooterSize {
		return fmt.Errorf("%w: %d bytes, no room for a footer", ErrPackCorrupt, size)
	}
	var footer [footerHashed]byte
	if _, err := r.f.ReadAt(footer[:], size-PackFooterSize); err != nil {
		return fmt.Errorf("read pack footer: %w", err)
	}
	if string(footer[:4]) != footerMagic {
		return fmt.Errorf("%w: footer magic %q", ErrPackCorrupt, footer[:4])
	}
	r.size = size
	r.end = size - PackFooterSize
	r.count = binary.LittleEndian.Uint64(footer[4:])
	return nil
}

// Seq is the pack sequence.
func (r *PackReader) Seq() uint64 { return r.seq }

// Sealed reports whether the pack is sealed.
func (r *PackReader) Sealed() bool { return r.sealed }

// Count is the record count in the footer of a sealed pack, 0 for an open
// pack.
func (r *PackReader) Count() uint64 { return r.count }

// recordsEnd is where records stop: the footer of a sealed pack, the
// current size of an open one.
func (r *PackReader) recordsEnd() (int64, error) {
	if r.sealed {
		return r.end, nil
	}
	fi, err := r.f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat pack: %w", err)
	}
	return fi.Size(), nil
}

// ReadRecord reads the whole record at off, for RecordCodec.Decode. An
// offset that is not the start of a complete record returns a record
// error.
func (r *PackReader) ReadRecord(off int64) ([]byte, error) {
	end, err := r.recordsEnd()
	if err != nil {
		return nil, err
	}
	if off < PackHeaderSize || off >= end {
		return nil, fmt.Errorf("pack %s: offset %d outside the records [%d, %d)", r.path, off, PackHeaderSize, end)
	}
	_, rec, err := readRecordAt(r.f, off, end)
	return rec, err
}

// Records yields every record in file order. It stops after the first
// error: a torn tail of an open pack is a record error, any bad record in
// a sealed pack also matches ErrPackCorrupt.
func (r *PackReader) Records() iter.Seq2[PackEntry, error] {
	return func(yield func(PackEntry, error) bool) {
		end, err := r.recordsEnd()
		if err != nil {
			yield(PackEntry{}, err)
			return
		}
		for off := int64(PackHeaderSize); off < end; {
			h, rec, err := readRecordAt(r.f, off, end)
			if err != nil {
				if r.sealed {
					err = fmt.Errorf("%w: %w", ErrPackCorrupt, err)
				}
				yield(PackEntry{}, err)
				return
			}
			if !yield(PackEntry{Offset: off, Header: h, Raw: rec}, nil) {
				return
			}
			off += int64(len(rec))
		}
	}
}

// BadRegion is the error Scan yields for the bytes [Start, End) of a pack
// that hold no valid record. Tail is set when no record header follows,
// which in an open pack is a torn write. Err is the record error at Start.
type BadRegion struct {
	Start, End int64
	Tail       bool
	Err        error
}

func (e *BadRegion) Error() string {
	tail := ""
	if e.Tail {
		tail = ", to the end"
	}
	return fmt.Sprintf("bytes [%d, %d) hold no valid record%s: %v", e.Start, e.End, tail, e.Err)
}

func (e *BadRegion) Unwrap() error { return e.Err }

// Scan yields every record in file order, like Records, but it does not
// stop at a bad record: it yields a *BadRegion for the bytes up to the
// next structurally valid record header and goes on from there, so the
// records after a hole are found too (issue #35, rws fsck --reindex). A
// region with a record header after it is corruption, not a torn write,
// and also matches ErrPackCorrupt, as does every region of a sealed pack;
// a torn tail of an open pack (Tail) does not. An I/O error is yielded as
// it is and ends the scan.
func (r *PackReader) Scan() iter.Seq2[PackEntry, error] { return r.scan(nil) }

// scan is Scan. A non-nil check judges each structurally valid record; a
// record it rejects is yielded as check's error instead, and the scan
// resumes at the next record header after the record's start, not after
// its claimed length: a damaged length that still parses can span intact
// records, and those are found (PR #38 review).
func (r *PackReader) scan(check func(PackEntry) error) iter.Seq2[PackEntry, error] {
	return func(yield func(PackEntry, error) bool) {
		end, err := r.recordsEnd()
		if err != nil {
			yield(PackEntry{}, err)
			return
		}
		for off := int64(PackHeaderSize); off < end; {
			h, rec, err := readRecordAt(r.f, off, end)
			if err == nil {
				e := PackEntry{Offset: off, Header: h, Raw: rec}
				if check == nil {
					if !yield(e, nil) {
						return
					}
					off += int64(len(rec))
					continue
				}
				if cerr := check(e); cerr != nil {
					if !yield(PackEntry{}, cerr) {
						return
					}
					next, ferr := findRecordHeader(r.f, off+1, end)
					if ferr != nil {
						yield(PackEntry{}, ferr)
						return
					}
					if next < 0 {
						return
					}
					off = next
					continue
				}
				if !yield(e, nil) {
					return
				}
				off += int64(len(rec))
				continue
			}
			if !isRecordError(err) {
				yield(PackEntry{}, err)
				return
			}
			next, ferr := findRecordHeader(r.f, off+1, end)
			if ferr != nil {
				yield(PackEntry{}, ferr)
				return
			}
			region := &BadRegion{Start: off, End: next, Err: err}
			if next < 0 {
				region.End, region.Tail = end, true
			}
			var yerr error = region
			if r.sealed || !region.Tail {
				yerr = fmt.Errorf("%w: pack %s: %w", ErrPackCorrupt, r.path, region)
			}
			if !yield(PackEntry{}, yerr) || region.Tail {
				return
			}
			off = next
		}
	}
}

// sync fsyncs the pack file through the read descriptor, so records found
// by a scan are durable before rows reference them (spec section 3).
func (r *PackReader) sync() error {
	if err := r.f.Sync(); err != nil {
		return fmt.Errorf("sync pack %s: %w", r.path, err)
	}
	return nil
}

// Verify checks a sealed pack: its records fill the space up to the
// footer exactly, their number matches the footer count, and the BLAKE3
// of the file matches the footer hash. It reads the whole file and does
// not decrypt records. Any mismatch is ErrPackCorrupt.
func (r *PackReader) Verify() error {
	if !r.sealed {
		return fmt.Errorf("pack %s: not sealed", r.path)
	}
	hash := blake3.New()
	if _, err := io.Copy(hash, io.NewSectionReader(r.f, 0, PackHeaderSize)); err != nil {
		return fmt.Errorf("read pack: %w", err)
	}
	end, count, err := scanRecords(r.f, r.end, hash)
	switch {
	case err != nil && isRecordError(err):
		return fmt.Errorf("%w: %w", ErrPackCorrupt, err)
	case err != nil:
		return err
	case end != r.end || count != r.count:
		return fmt.Errorf("%w: %d records end at %d, footer says %d records ending at %d", ErrPackCorrupt, count, end, r.count, r.end)
	}
	footer := make([]byte, PackFooterSize)
	if _, err := r.f.ReadAt(footer, r.end); err != nil {
		return fmt.Errorf("read pack footer: %w", err)
	}
	hash.Write(footer[:footerHashed])
	if !bytes.Equal(hash.Sum(nil), footer[footerHashed:]) {
		return fmt.Errorf("%w: BLAKE3 mismatch", ErrPackCorrupt)
	}
	return nil
}

// Close closes the file.
func (r *PackReader) Close() error { return r.f.Close() }
