package daemon

// This file is storage.usage and storage.gc (T1.5.9, P1-FR-74): what the
// history of a workspace uses on disk, and Free space now. storage.usage
// only reads, so it works while paused and on kept history (T1.2.17 group
// A). storage.gc starts a run of GC at the set retention, never a shorter
// one, then compaction at the read rate limit (T1.5.4), and returns at
// once, as the daemon answers the requests of a connection in order;
// storage.gc.finished says how the run ended. It works while paused, as
// retention is about time and not about what is captured, and on kept
// history (T1.2.17 group C), and is refused while a restore applies or a
// run for the workspace goes on.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// storeSizes are the parts of a workspace store on disk.
type storeSizes struct {
	total, packs, metadata, gitLinks int64
}

// measureParts is the size of the workspace store in dir and of its parts,
// each file counted as dirBytes counts it: a file under gitlinks/ once,
// and only when every name of it is there.
func measureParts(dir string) storeSizes {
	var s storeSizes
	packs := filepath.Join(dir, "packs") + string(filepath.Separator)
	links := filepath.Join(dir, gitlinksDir) + string(filepath.Separator)
	meta := filepath.Join(dir, store.MetaFileName)
	seen := map[uint64]uint64{} // names found under gitlinks/, by inode
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // what cannot be read is not counted
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		inLinks := strings.HasPrefix(p, links)
		if st, ok := info.Sys().(*syscall.Stat_t); ok && inLinks && st.Nlink > 1 {
			seen[st.Ino]++
			if seen[st.Ino] != uint64(st.Nlink) {
				return nil
			}
		}
		n := info.Size()
		s.total += n
		switch {
		case strings.HasPrefix(p, packs):
			s.packs += n
		case inLinks:
			s.gitLinks += n
		case p == meta || p == meta+"-wal" || p == meta+"-shm" || p == meta+"-journal":
			s.metadata += n
		}
		return nil
	})
	return s
}

// storageUsage is storage.usage.
func (r *registry) storageUsage(ctx context.Context, p proto.StorageUsageParams) (proto.StorageUsageResult, *rpcError) {
	var none proto.StorageUsageResult
	r.mu.Lock()
	meta, rerr := r.openReadable(ctx, p.WorkspaceID)
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	ob, err := meta.ObjectBytes(ctx)
	if err != nil {
		r.log.Error("storage.usage failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	top, err := meta.TopPaths(ctx, proto.UsageMaxPaths)
	if err != nil {
		r.log.Error("storage.usage failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	s := measureParts(filepath.Join(r.dataDir, workspacesDir, p.WorkspaceID))
	res := proto.StorageUsageResult{
		TotalBytes: s.total, PackBytes: s.packs,
		ContentBytes: ob.Content, ChunkBytes: ob.Chunk, ManifestBytes: ob.Manifest,
		UnreferencedBytes: max(0, s.packs-ob.Content-ob.Chunk-ob.Manifest),
		MetadataBytes:     s.metadata, GitLinkBytes: s.gitLinks,
		OtherBytes: s.total - s.packs - s.metadata - s.gitLinks,
		TopPaths:   make([]proto.UsagePath, 0, len(top)),
	}
	for _, u := range top {
		res.TopPaths = append(res.TopPaths, proto.UsagePath{Path: u.Path, Bytes: u.Bytes, Versions: u.Versions})
	}
	return res, nil
}

// packBytes is the size of the pack files of the workspace store in dir.
func packBytes(dir string) int64 {
	return measureParts(dir).packs
}

// storageRun is a run of storage.gc on the store of a workspace.
type storageRun struct {
	// cancel stops a run on kept history; nil for a run on the store of a
	// running capture, which the stop of the capture ends.
	cancel context.CancelFunc
	done   chan struct{} // closed once the run no longer uses the store
}

// stopGC stops the storage.gc run on the store of workspace id, if one
// runs, and waits until it no longer uses the store, so a purge removes a
// store nothing uses. A run on the store of a capture ends with the
// capture, which the caller stopped first. r.mu must be held; a run takes
// it only after done is closed.
func (r *registry) stopGC(id string) {
	if run := r.gcRuns[id]; run != nil {
		if run.cancel != nil {
			run.cancel()
		}
		<-run.done
		delete(r.gcRuns, id)
	}
}

// gcJob is what one storage.gc run works on.
type gcJob struct {
	objs       *store.ObjectStore
	dir        string
	now        time.Time     // the trusted time (section 5.8 step 3)
	retention  time.Duration // the set retention
	suspect    bool          // the clock looks wrong: no GC
	aggressive bool
}

// gcOutcome is how a storage.gc run ended.
type gcOutcome struct {
	freed int64 // how much the pack files shrank
	busy  bool  // a failed restore held GC back
	err   error
}

// freeSpace runs GC at the job's retention, unless the clock looks wrong,
// then compaction, every sealed pack that is not all live included when
// aggressive, at the read rate limit. It returns how much the pack files
// shrank over the run. A removed version or a lost stored copy drops the
// protection summaries (T1.4.6). A pack that cannot be compacted is kept
// and logged, as the quota policy does.
func (r *registry) freeSpace(ctx context.Context, id string, j gcJob) gcOutcome {
	before := packBytes(j.dir)
	var out gcOutcome
	if j.suspect {
		r.log.Warn("storage.gc: the clock looks wrong: no history is removed", "workspace_id", id)
	} else {
		rep, err := runGC(j.objs, ctx, j.now, j.retention)
		if rep.Versions > 0 {
			r.summaries.drop(id) // also after an error: earlier batches removed versions
		}
		if err != nil {
			return gcOutcome{err: err}
		}
		out.busy = rep.Busy
	}
	var crep store.CompactReport
	var err error
	if j.aggressive {
		crep, err = j.objs.CompactAllPaced(ctx, r.res.pace)
	} else {
		crep, err = runCompact(r.res, ctx, j.objs)
	}
	if crep.Lost > 0 {
		r.summaries.drop(id)
	}
	if ctx.Err() != nil {
		return gcOutcome{err: ctx.Err()}
	}
	if err != nil {
		r.log.Warn("storage.gc: compaction failed", "workspace_id", id, "err", err)
	}
	out.freed = max(0, before-packBytes(j.dir))
	return out
}

// storageGC is storage.gc. It checks that a run can start, starts it and
// returns at once; storage.gc.finished says how the run ended. One run at
// a time on the store of a workspace.
func (r *registry) storageGC(ctx context.Context, p proto.StorageGCParams) (proto.StorageGCResult, *rpcError) {
	var none proto.StorageGCResult
	id := p.WorkspaceID
	r.mu.Lock()
	defer r.mu.Unlock()
	meta, rerr := r.openReadable(ctx, id)
	if rerr != nil {
		return none, rerr
	}
	restoreID, applying, err := meta.ApplyingRestore(ctx)
	switch {
	case err != nil:
		rerr = internalError(err)
	case applying:
		rerr = &rpcError{Code: proto.CodeRestoreApplying, Message: "restore_applying",
			Data: proto.RestoreApplyingData{WorkspaceID: id, RestoreID: restoreID}}
	case r.gcRuns[id] != nil:
		rerr = &rpcError{Code: proto.CodeGCInProgress, Message: "gc_in_progress", Data: proto.GCInProgressData{WorkspaceID: id}}
	default:
		rerr = r.restoreRunning(id)
	}
	if rerr != nil {
		meta.Close()
		return none, rerr
	}
	if c := r.captures[id]; c != nil {
		meta.Close()
		c.barriers.Add(1) // stop waits for it before it closes the store
		run := r.startGC(id, nil)
		go func() {
			out := r.captureGC(c, p.Aggressive)
			c.barriers.Done()
			r.endGC(id, run, out)
		}()
		return proto.StorageGCResult{}, nil
	}
	if _, kept := r.unregistered[id]; !kept {
		meta.Close()
		return none, &rpcError{Code: proto.CodeCaptureNotRunning, Message: "capture_not_running",
			Data: proto.CaptureNotRunningData{WorkspaceID: id}}
	}
	dir := filepath.Join(r.dataDir, workspacesDir, id)
	objs, rerr := r.openKept(ctx, meta, dir)
	if rerr != nil {
		meta.Close()
		return none, rerr
	}
	runCtx, cancel := context.WithCancel(r.fillCtx) // the daemon stop cancels it
	run := r.startGC(id, cancel)
	r.fills.Add(1) // the daemon stop waits for it
	go func() {
		out := r.keptHistoryGC(runCtx, id, meta, objs, dir, p.Aggressive)
		cancel()
		r.fills.Done()
		r.endGC(id, run, out)
	}()
	return proto.StorageGCResult{}, nil
}

// startGC lists a run of storage.gc on the store of workspace id, which
// cancel stops when not nil. r.mu must be held.
func (r *registry) startGC(id string, cancel context.CancelFunc) *storageRun {
	run := &storageRun{cancel: cancel, done: make(chan struct{})}
	if r.gcRuns == nil {
		r.gcRuns = map[string]*storageRun{}
	}
	r.gcRuns[id] = run
	return run
}

// endGC ends run, which no longer uses the store: it leaves the list, so
// a new run can start, and then storage.gc.finished says how it ended.
func (r *registry) endGC(id string, run *storageRun, out gcOutcome) {
	close(run.done)
	r.mu.Lock()
	if r.gcRuns[id] == run {
		delete(r.gcRuns, id)
	}
	r.mu.Unlock()
	fin := proto.StorageGCFinishedParams{WorkspaceID: id, FreedBytes: out.freed, Busy: out.busy}
	if out.err != nil {
		fin.Error = r.gcError(id, out.err)
	}
	if notify := r.notifyGC.Load(); notify != nil {
		(*notify)(fin)
	}
}

// captureGC runs storage.gc on the store of the running capture c, paused
// or not, one run at a time with the quota policy. It ends when the
// capture stops: a pause, a resume, a purge, an unregister or the daemon
// stop.
func (r *registry) captureGC(c *wsCapture, aggressive bool) gcOutcome {
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	if c.quotaCtx != nil { // stop cancels it first
		defer context.AfterFunc(c.quotaCtx, cancel)()
	}
	c.gcMu.Lock()
	defer c.gcMu.Unlock()
	c.mu.Lock()
	days := c.retentionDays
	c.mu.Unlock()
	wall := wallClock()
	j := gcJob{objs: c.objs, dir: c.dir, now: c.trustedNow(wall, bootClock()),
		retention: time.Duration(days) * 24 * time.Hour, suspect: c.clockSuspect(ctx, wall), aggressive: aggressive}
	out := r.freeSpace(ctx, c.id, j)
	c.stale.Store(true) // store_bytes is measured again at the next refresh
	return out
}

// keptHistoryGC runs storage.gc on the kept history of workspace id
// (T1.2.17 group C) in dir, whose database meta and object store objs
// are open, and closes both.
func (r *registry) keptHistoryGC(ctx context.Context, id string, meta *store.Meta, objs *store.ObjectStore, dir string, aggressive bool) gcOutcome {
	defer func() {
		if err := objs.Close(); err != nil {
			r.log.Warn("storage.gc: closing the object store", "workspace_id", id, "err", err)
		}
		meta.Close()
	}()
	settings, err := meta.Settings(ctx)
	if err != nil {
		return gcOutcome{err: err}
	}
	_, newest, err := meta.NewestCaptureSince(ctx, 0)
	if err != nil {
		return gcOutcome{err: err}
	}
	wall := wallClock()
	return r.freeSpace(ctx, id, gcJob{objs: objs, dir: dir, now: r.clock.now(wall, bootClock()),
		retention: time.Duration(settings.RetentionDays) * 24 * time.Hour, suspect: clockSuspect(wall, newest),
		aggressive: aggressive})
}

// openKept opens the object store of the kept history in dir on meta.
// r.mu must be held.
func (r *registry) openKept(ctx context.Context, meta *store.Meta, dir string) (*store.ObjectStore, *rpcError) {
	storeID, reason, err := CheckStore(r.dataDir)
	switch {
	case err != nil:
		return nil, internalError(err)
	case reason != "":
		return nil, &rpcError{Code: proto.CodeStoreDamaged, Message: "store_damaged", Data: proto.StoreDamagedData{Reason: reason}}
	case storeID == "":
		return nil, internalError(errors.New("no store"))
	}
	var sid [16]byte
	if _, err := hex.Decode(sid[:], []byte(storeID)); err != nil {
		return nil, internalError(fmt.Errorf("store id %q: %w", storeID, err))
	}
	master, _, err := store.OpenMasterKey(r.dataDir, storeID, r.kc)
	if err != nil {
		return nil, internalError(err)
	}
	objs, err := store.OpenObjectStore(ctx, meta, store.PackDir(dir), sid, store.DeriveKeys(master))
	if err != nil {
		return nil, internalError(err)
	}
	return objs, nil
}

// gcError is what storage.gc.finished says of a run that failed with err
// or was stopped.
func (r *registry) gcError(id string, err error) string {
	if errors.Is(err, context.Canceled) {
		return "storage.gc stopped: the capture of the workspace stopped, its history was purged or the daemon stopped; what it removed stays removed"
	}
	r.log.Error("storage.gc failed", "workspace_id", id, "err", err)
	return err.Error()
}
