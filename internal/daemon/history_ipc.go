package daemon

// This file is file.history and object.read (T1.4.7, docs/phases/
// phase-1-workspace-protection.md section 6). Both only read, so they work
// while paused and on a workspace unregistered with its history kept
// (T1.2.17, group A).
//
// object.read streams the content of a version from the store
// (ObjectStore.GetWriter), so it never holds more than one chunk of a
// large object and the range it returns: a range of at most
// proto.ObjectReadInlineMax bytes inline, a larger one in a 0600 temp file
// under r.tmpDir ($STATE_DIR/tmp), which the client deletes. The daemon
// deletes a temp file left after objectTempTTL, and every file left in
// r.tmpDir at its start. It uses the object store of the running capture,
// paused or not, counted in its barriers so a stop waits for it and
// cancels it; with no capture (kept history) it opens one that only reads.

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// objectTempTTL is how long a temp file of object.read is kept when the
// client does not remove it (a variable for tests).
var objectTempTTL = 10 * time.Minute

// objectTempMaxFiles and objectTempMaxBytes bound the temp files of
// object.read waiting in the temp folder (variables for tests).
var (
	objectTempMaxFiles       = 16
	objectTempMaxBytes int64 = 512 << 20
)

// objectTempPattern names the temp files of object.read.
const objectTempPattern = "object-*"

// versionKinds names the versions.kind values in the protocol.
var versionKinds = map[int64]string{
	store.VersionContent:   proto.VersionKindContent,
	store.VersionSymlink:   proto.VersionKindSymlink,
	store.VersionTombstone: proto.VersionKindTombstone,
	store.VersionMissed:    proto.VersionKindMissed,
}

// validRel reports whether rel is a workspace-relative path that
// file.history accepts: slash-separated, not absolute, with no "." or ".."
// element and not the root itself.
func validRel(rel string) bool { return fs.ValidPath(rel) && rel != "." }

// fileHistory is file.history.
func (r *registry) fileHistory(ctx context.Context, p proto.FileHistoryParams) (proto.FileHistoryResult, *rpcError) {
	var none proto.FileHistoryResult
	if p.Limit < 1 || p.Limit > proto.FileHistoryMaxLimit {
		return none, invalidParams(fmt.Errorf("limit %d is not between 1 and %d", p.Limit, proto.FileHistoryMaxLimit))
	}
	if !validRel(p.Path) {
		return none, invalidParams(fmt.Errorf("path %q is not relative to the workspace root", p.Path))
	}
	before := int64(1<<63 - 1)
	if p.BeforeSeq != nil {
		before = *p.BeforeSeq
	}
	// The registry lock covers the check that the workspace is registered,
	// or unregistered with its history kept, not the read.
	r.mu.Lock()
	meta, rerr := r.openReadable(ctx, p.WorkspaceID)
	c := r.captures[p.WorkspaceID]
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	fail := func(err error) (proto.FileHistoryResult, *rpcError) {
		r.log.Error("file.history failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	s, err := meta.Settings(ctx)
	if err != nil {
		return fail(err)
	}
	page, next, more, err := meta.FileHistory(ctx, p.Path, before, p.Limit)
	if err != nil {
		return fail(err)
	}
	// The secret patterns of spec 1.4, whatever the user answered: a
	// secret file captured once keeps its history.
	scope, err := capture.NewScope(nil, nil, true, true)
	if err != nil {
		return fail(err)
	}
	cut := restore.RetentionCutoff(s)
	res := proto.FileHistoryResult{Secret: scope.Decide(p.Path, false).Secret, Versions: make([]proto.FileVersion, 0, len(page))}
	for i, v := range page {
		after := next // the version after v: the page is newest first
		if i > 0 {
			after = &page[i-1]
		}
		reason := restore.VersionReason(v.HistoryRow, rowOf(after), cut)
		fv := proto.FileVersion{VersionID: v.ID, Seq: v.Seq, Kind: kindName(v.Kind), CapturedAtMS: v.CapturedAtMS,
			ActionID: v.ActionID, Restorable: reason == "", Reason: string(reason)}
		if v.Kind == store.VersionContent || v.Kind == store.VersionSymlink {
			fv.Size, fv.Mode, fv.MtimeMS = v.Size, v.Mode, v.MtimeNS/int64(time.Millisecond)
			fv.ObjectID = hex.EncodeToString(v.Object[:])
		}
		res.Versions = append(res.Versions, fv)
	}
	// Unlike Secret, this asks the scope in force, which knows whether the
	// user opted secret files in (T1.7.10).
	if c != nil && c.currentScope().Decide(p.Path, false).Class == capture.ExcludedSecret {
		res.NotProtected = proto.NotProtectedSecretFile
	}
	if more {
		last := page[len(page)-1].Seq
		res.NextBeforeSeq = &last
	}
	return res, nil
}

// kindName is the protocol name of a versions.kind value.
func kindName(kind int64) string {
	if name, ok := versionKinds[kind]; ok {
		return name
	}
	return fmt.Sprintf("kind_%d", kind)
}

// rowOf is the row of v, nil when v is nil.
func rowOf(v *store.FileVersion) *store.HistoryRow {
	if v == nil {
		return nil
	}
	return &v.HistoryRow
}

// objectRead is object.read.
func (r *registry) objectRead(ctx context.Context, p proto.ObjectReadParams) (proto.ObjectReadResult, *rpcError) {
	var none proto.ObjectReadResult
	if p.Offset < 0 || p.Length < 1 {
		return none, invalidParams(fmt.Errorf("offset %d and length %d: want an offset of 0 or more and a length of 1 or more",
			p.Offset, p.Length))
	}
	fail := func(err error) (proto.ObjectReadResult, *rpcError) {
		r.log.Error("object.read failed", "workspace_id", p.WorkspaceID, "version_id", p.VersionID, "err", err)
		return none, internalError(err)
	}
	r.mu.Lock()
	meta, rerr := r.openReadable(ctx, p.WorkspaceID)
	var objs *store.ObjectStore
	tmpDir, hold := r.tmpDir, r.holdRead
	if rerr == nil {
		if c := r.captures[p.WorkspaceID]; c != nil {
			c.barriers.Add(1) // stop waits for it before it closes the store
			defer c.barriers.Done()
			objs = c.objs
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(c.ctx, cancel) // a stop of the capture ends the read
			defer stop()
		} else {
			var err error
			if objs, err = r.readObjects(meta, p.WorkspaceID); err != nil {
				meta.Close()
				r.mu.Unlock()
				return fail(err)
			}
			defer objs.Close()
		}
	}
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	if hold != nil {
		hold(ctx)
	}

	v, next, ok, err := meta.FileVersionByID(ctx, p.VersionID)
	if err != nil {
		return fail(err)
	}
	if !ok {
		return none, invalidParams(fmt.Errorf("no version %d", p.VersionID))
	}
	if v.Kind != store.VersionContent && v.Kind != store.VersionSymlink {
		return none, invalidParams(fmt.Errorf("version %d is a %s: it has no content", p.VersionID, kindName(v.Kind)))
	}
	s, err := meta.Settings(ctx)
	if err != nil {
		return fail(err)
	}
	if why := restore.VersionReason(v.HistoryRow, rowOf(next), restore.RetentionCutoff(s)); why != "" {
		return none, invalidParams(fmt.Errorf("version %d cannot be read: %s", p.VersionID, why))
	}

	size := v.PlainLen
	n := max(0, min(p.Length, size-p.Offset))
	res := proto.ObjectReadResult{EOF: p.Offset+n >= size, Size: size}
	// A range that reaches the end of the content is read to its end, so
	// the whole content is checked against its id too.
	rw := &rangeWriter{skip: p.Offset, left: n, toEnd: res.EOF}
	readErr := func(err error) (proto.ObjectReadResult, *rpcError) {
		if errors.Is(err, store.ErrObjectCorrupt) || errors.Is(err, store.ErrObjectNotFound) {
			r.log.Warn("object.read: the stored copy is corrupt", "workspace_id", p.WorkspaceID, "version_id", p.VersionID, "err", err)
			return none, invalidParams(fmt.Errorf("version %d cannot be read: %s", p.VersionID, restore.Corrupt))
		}
		return fail(err)
	}
	if n <= proto.ObjectReadInlineMax {
		buf := make([]byte, 0, n)
		rw.w = writerFunc(func(b []byte) (int, error) {
			buf = append(buf, b...)
			return len(b), nil
		})
		if n > 0 {
			if err := rw.copyFrom(ctx, objs, v.Object); err != nil {
				return readErr(err)
			}
		}
		data := base64.StdEncoding.EncodeToString(buf)
		res.DataB64 = &data
		return res, nil
	}
	if tmpDir == "" {
		return fail(errors.New("no runtime directory for temp files"))
	}
	r.tempMu.Lock() // the cap counts what waits, so one read at a time adds to it
	path, err := writeTemp(ctx, tmpDir, objs, v.Object, rw)
	r.tempMu.Unlock()
	if errors.Is(err, errTempFull) {
		r.log.Warn("object.read: too many temp files waiting", "dir", tmpDir, "err", err)
		return none, internalError(err)
	}
	if err != nil {
		return readErr(err)
	}
	time.AfterFunc(objectTempTTL, func() { os.Remove(path) })
	res.TempPath = path
	return res, nil
}

// readObjects opens an object store that only reads over meta, the
// database of workspace id, which no capture runs for. r.mu must be held.
func (r *registry) readObjects(meta *store.Meta, id string) (*store.ObjectStore, error) {
	storeID, reason, err := CheckStore(r.dataDir)
	switch {
	case err != nil:
		return nil, err
	case reason != "":
		return nil, fmt.Errorf("store damaged: %s", reason)
	case storeID == "":
		return nil, errors.New("no store")
	}
	var sid [16]byte
	if _, err := hex.Decode(sid[:], []byte(storeID)); err != nil || len(storeID) != 2*len(sid) {
		return nil, fmt.Errorf("store id %q is not 32 hex digits", storeID)
	}
	master, _, err := store.OpenMasterKey(r.dataDir, storeID, r.kc)
	if err != nil {
		return nil, err
	}
	return store.OpenReadObjectStore(meta, store.PackDir(filepath.Join(r.dataDir, workspacesDir, id)), sid, store.DeriveKeys(master))
}

// errTempFull refuses a temp file of object.read beyond the cap.
var errTempFull = errors.New("too many temp files of object.read wait to be read: delete them once read")

// writeTemp writes the range of rw of object obj to a new temp file of
// mode 0600 in dir, which it makes (0700) when missing, and returns its
// path. A file not complete is removed. It refuses with errTempFull a
// file that would make more than objectTempMaxFiles files, or more than
// objectTempMaxBytes bytes, wait in dir.
func writeTemp(ctx context.Context, dir string, objs *store.ObjectStore, obj [32]byte, rw *rangeWriter) (path string, err error) {
	if err := privateDir(dir); err != nil {
		return "", err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	waiting := rw.left
	for _, e := range ents {
		if fi, err := e.Info(); err == nil {
			waiting += fi.Size()
		}
	}
	if len(ents) >= objectTempMaxFiles || waiting > objectTempMaxBytes {
		return "", fmt.Errorf("%w (%d files, %d bytes with this read; at most %d files and %d bytes)",
			errTempFull, len(ents), waiting, objectTempMaxFiles, objectTempMaxBytes)
	}
	f, err := os.CreateTemp(dir, objectTempPattern) // mode 0600
	if err != nil {
		return "", err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(f.Name())
		}
	}()
	bw := bufio.NewWriterSize(f, 1<<20)
	rw.w = bw
	if err := rw.copyFrom(ctx, objs, obj); err != nil {
		return "", err
	}
	return f.Name(), bw.Flush()
}

// cleanObjectTemps removes every file left in dir, the temp directory of
// object.read, at daemon start: no client can still be reading one. It
// makes dir (0700) when missing and refuses one that is a symlink or
// another user's (privateDir), so it never empties a folder elsewhere.
func cleanObjectTemps(dir string) error {
	if err := privateDir(dir); err != nil {
		return err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range ents {
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// errRangeDone stops the read of an object once its range is written.
var errRangeDone = errors.New("range written")

// rangeWriter passes to w the bytes of a stream from skip on, left of
// them. Then it stops the stream with errRangeDone, unless toEnd says the
// range reaches the end of the stream.
type rangeWriter struct {
	skip, left int64
	toEnd      bool
	w          io.Writer
}

func (rw *rangeWriter) Write(b []byte) (int, error) {
	n := len(b)
	if rw.skip >= int64(n) {
		rw.skip -= int64(n)
		return n, nil
	}
	b = b[rw.skip:]
	rw.skip = 0
	if int64(len(b)) > rw.left {
		b = b[:rw.left]
	}
	if len(b) > 0 {
		if _, err := rw.w.Write(b); err != nil {
			return 0, err
		}
	}
	rw.left -= int64(len(b))
	if rw.left == 0 && !rw.toEnd {
		return n, errRangeDone
	}
	return n, nil
}

// copyFrom writes the range of object obj, read and checked as
// ObjectStore.GetWriter checks it: each chunk it passes through is
// checked, and the whole content against its id when the range reaches
// its end.
func (rw *rangeWriter) copyFrom(ctx context.Context, objs *store.ObjectStore, obj [32]byte) error {
	err := objs.GetWriter(ctx, obj, rw)
	switch {
	case errors.Is(err, errRangeDone):
		return nil
	case err != nil:
		return err
	case rw.left != 0:
		return fmt.Errorf("%w: object %x ends %d bytes before its length", store.ErrObjectCorrupt, obj, rw.left)
	}
	return nil
}

// writerFunc is an io.Writer made of a function.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
