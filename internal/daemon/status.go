package daemon

// This file is the status engine (T1.2.12 part 2): the states and gap
// records of spec section 7, workspace.status, status.changed and the
// drain of the capture at shutdown.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

var (
	// statusTick is how often the status of a capture is evaluated, and
	// statusSlow how long the inputs that walk the workspace or scan the
	// database are reused. Vars so tests can shorten them.
	statusTick = time.Second
	statusSlow = 30 * time.Second
	// drainBound is how long the daemon waits at shutdown for the work the
	// scheduler's notes need (provisional 5 s, the owner can override it).
	drainBound = 5 * time.Second
)

// Cause ids of docs/design/EXPERIENCE.md, status reasons.
const (
	causeStorePermissions    = "store_permissions"
	causeStoreDiskFull       = "store_disk_full"
	causeStoreDeleted        = "store_deleted"
	causeStoreDamaged        = "store_damaged"
	causeUnsupportedFS       = "unsupported_fs"
	causeQuotaReached        = "quota_reached"
	causeScrubCorrupt        = "scrub_corrupt"
	causeUnsupportedSubtree  = "unsupported_subtree"
	causeUnwatchedDirs       = "unwatched_dirs"
	causeBackpressure        = "backpressure"
	causeCaptureSlow         = "capture_slow"
	causeQuotaNear           = "quota_near"
	causeMemoryCeiling       = "memory_ceiling"
	causeUserExcluded        = "user_excluded"
	causeRetentionShortened  = "retention_shortened"
	causeKeyFile             = "key_file"
	causeWorkspaceUnreadable = "workspace_unreadable"
	causeUnregistered        = "unregistered" // T1.2.17
	causeDisabled            = "disabled"     // T1.2.23, rewindspace.enabled false
	causeFolderAccess        = "folder_access_denied"
)

// Gap reasons that are not cause ids.
const (
	gapReconcile  = store.GapReconcile     // a reconcile scan was in progress
	gapOverflow   = "overflow"             // inotify queue overflow (P1-FR-18)
	gapStopped    = store.GapDaemonStopped // from a clean stop to the next start
	gapDown       = store.GapDaemonDown    // from the last capture to the start after a crash
	gapUnrecorded = "unrecorded"           // a delete, rename or loss that could not be stored
	gapRootGone   = "root_gone"
	gapWatcher    = "watcher_failed" // the watcher stopped reporting changes
	gapReadDenied = "read_denied"    // a file in scope cannot be read
	gapWrite      = "store_write_failed"
)

const (
	// maxItems is how many folders a status reason names.
	maxItems = 3
	// gapWindow is what gaps_recent covers.
	gapWindow = 24 * time.Hour
	// gapBacklog bounds the closed gaps kept while they cannot be stored.
	gapBacklog = 1000
	// defaultQuota and the tenth of the free space: the smaller is the
	// default disk quota (spec section 5).
	defaultQuota = 5 << 30
	// diskRoom is the free space at which a full store disk counts as
	// having room again (provisional).
	diskRoom = 16 << 20
	// inodeRoom is the same for free inodes (provisional).
	inodeRoom = 1024
	// aliveName is the file in the workspace store whose modification
	// time says when the capture last ran.
	aliveName = "alive"
)

// statusInput is what the state and the reasons of a workspace are
// computed from. A field that nothing sets yet waits for the task that
// produces it.
type statusInput struct {
	pausedAt   int64 // 0 unless paused
	catchingUp bool  // a reconcile scan is in progress

	unwatched, scanMode []string // folders without a watch, and in scan mode
	captureSlow         bool     // capture is running behind
	excludedFolders     int64    // folders excluded by a user rule
	oversize            int64    // in-scope files over the per-file limit (T1.2.23)

	storeBytes, quotaBytes int64
	corrupt                int64 // stored copies that failed verification
	memoryCeiling          bool  // P1-FR-73
	quotaReached           int64 // files not captured for the quota (T1.5.3)
	quotaAll               bool  // no new content is captured for the quota
	retentionDays          int64 // days retention was shortened to (T1.5.3)

	keyFile, gitObjects, storePermissions, diskFull bool
	storeDeleted, storeDamaged, unreadableDB        bool
	rootGone, notCapturing, writeFailed             bool
	unsupported                                     []proto.StatusItem // unsupported subtrees (spec 6.3)
	unsupportedFS                                   bool
	unregistered                                    bool // T1.2.17
	disabled                                        bool // T1.2.23
	folderDenied                                    bool // T1.10.5
}

// quotaCount is the count of quota_reached: none while all content is
// refused, whose copy names no files.
func quotaCount(in statusInput) int64 {
	if in.quotaAll {
		return 0
	}
	return in.quotaReached
}

// onceUnwatched returns the folders without a watch that are not in scan
// mode. A folder that is both (an EACCES folder) is counted once, under
// backpressure: its copy, changes may be missed until a scan succeeds,
// holds for it, and that of unwatched_dirs, checked every 30 s, does not
// (issue #65).
func onceUnwatched(in statusInput) []string {
	return slices.DeleteFunc(slices.Clone(in.unwatched), func(d string) bool {
		return slices.Contains(in.scanMode, d)
	})
}

// evaluate returns the state, the reasons, worst state first, and the
// unprotected counts of in.
func evaluate(in statusInput) (string, []proto.StatusReason, proto.UnprotectedCounts) {
	reasons := []proto.StatusReason{}
	add := func(on bool, cause string, count int64) bool {
		if on {
			reasons = append(reasons, proto.StatusReason{Cause: cause, Count: count})
		}
		return on
	}
	unwatched := onceUnwatched(in)

	unprotected := in.rootGone || in.notCapturing || in.writeFailed
	for _, on := range []bool{
		add(in.storePermissions, causeStorePermissions, 0),
		add(in.diskFull, causeStoreDiskFull, 0),
		add(in.storeDeleted, causeStoreDeleted, 0),
		add(in.storeDamaged, causeStoreDamaged, 0),
		add(in.unsupportedFS, causeUnsupportedFS, 0),
		add(in.folderDenied, causeFolderAccess, 0),
		add(in.quotaReached > 0 || in.quotaAll, causeQuotaReached, quotaCount(in)),
		add(in.unregistered, causeUnregistered, 0),
		add(in.disabled, causeDisabled, 0),
	} {
		unprotected = unprotected || on
	}

	degraded := add(in.corrupt > 0, causeScrubCorrupt, in.corrupt)
	if add(len(in.unsupported) > 0, causeUnsupportedSubtree, int64(len(in.unsupported))) {
		reasons[len(reasons)-1].Items = in.unsupported[:min(maxItems, len(in.unsupported))]
		degraded = true
	}
	for _, on := range []bool{
		add(len(unwatched) > 0, causeUnwatchedDirs, int64(len(unwatched))),
		add(len(in.scanMode) > 0, causeBackpressure, int64(len(in.scanMode))),
		add(in.captureSlow, causeCaptureSlow, 0),
		add(in.quotaBytes > 0 && in.storeBytes*10 >= in.quotaBytes*9, causeQuotaNear, 0),
		add(in.memoryCeiling, causeMemoryCeiling, 0),
	} {
		degraded = degraded || on
	}

	// These do not change the state.
	add(in.excludedFolders > 0, causeUserExcluded, in.excludedFolders)
	add(in.retentionDays > 0, causeRetentionShortened, in.retentionDays)
	add(in.keyFile, causeKeyFile, 0)
	add(in.gitObjects, capture.GitObjectsUnprotected, 0)
	add(in.unreadableDB, causeWorkspaceUnreadable, 0)

	counts := proto.UnprotectedCounts{Excluded: in.excludedFolders, Oversize: in.oversize, UnwatchedDirs: int64(len(unwatched))}
	switch {
	case unprotected:
		return proto.StateUnprotected, reasons, counts
	case in.pausedAt > 0:
		return proto.StatePaused, reasons, counts
	case degraded:
		return proto.StateDegraded, reasons, counts
	case in.catchingUp:
		return proto.StateCatchingUp, reasons, counts
	}
	return proto.StateProtected, reasons, counts
}

type gapKey struct{ scope, reason string }

// openGap is a gap that goes on; id is 0 while it could not be stored.
type openGap struct{ id, from int64 }

// wsStatus is the status of one running capture.
type wsStatus struct {
	mu      sync.Mutex
	open    map[gapKey]*openGap
	backlog []store.Gap // closed gaps not stored yet
	// pauseEnd is the end of the gap of a resumed pause while it is not
	// stored, else 0.
	pauseEnd int64
	sent     *proto.WorkspaceStatusResult

	// The inputs that are slow to take, as of slowAt.
	slowAt             time.Time
	excluded, corrupt  int64
	storeBytes, recent int64
	unsupportedFS      bool
	// resumeAt is a seq above every version of the first reconcile scan of
	// the capture, taken when it ended, 0 before; resumed says it was given
	// to the paused actions that had none (store.Meta.SetResumedSeq).
	resumeAt int64
	resumed  bool
}

// gapScope is the scope of a gap on the folder dir.
func gapScope(dir string) string {
	if dir == "." {
		return ""
	}
	return dir
}

// touchAlive records that the capture runs now.
func (c *wsCapture) touchAlive() {
	p := filepath.Join(c.dir, aliveName)
	now := time.Now()
	err := os.Chtimes(p, now, now)
	if errors.Is(err, fs.ErrNotExist) {
		if err = os.WriteFile(p, nil, 0o600); err == nil {
			err = os.Chtimes(p, now, now)
		}
	}
	if err != nil {
		c.log.Debug("cannot record that the capture runs", "err", err)
	}
}

// recoverGaps ends, at the start of the capture, the gaps left open, and
// records the time the daemon did not run: from a clean stop that gap is
// open already, and after a crash it starts when the capture last ran
// (touchAlive), or at the last captured version in a store without that
// record. With swap, the daemon went on running (a pause or a resume), and
// there is no such time.
func (c *wsCapture) recoverGaps(ctx context.Context, swap bool) error {
	gaps, err := c.meta.Gaps(ctx)
	if err != nil {
		return err
	}
	stopped := slices.ContainsFunc(gaps, func(g store.Gap) bool { return g.ToMS == 0 && g.Reason == gapStopped })
	last, err := c.meta.LastCaptureMS(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if fi, err := os.Stat(filepath.Join(c.dir, aliveName)); err == nil {
		last = fi.ModTime().UnixMilli()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := c.meta.CloseOpenGaps(ctx, now); err != nil {
		return err
	}
	if !swap && !stopped && last > 0 {
		if _, err := c.meta.OpenGap(ctx, min(last, now), now, "", gapDown); err != nil {
			return err
		}
	}
	c.touchAlive()
	return nil
}

// addGap records the closed gap g, now or at a later refresh.
func (c *wsCapture) addGap(g store.Gap) {
	c.status.mu.Lock()
	defer c.status.mu.Unlock()
	c.status.backlog = append(c.status.backlog, g)
	c.flushGaps()
}

// flushGaps stores the closed gaps of the backlog. The caller holds
// status.mu.
func (c *wsCapture) flushGaps() {
	st := &c.status
	if len(st.backlog) == 0 {
		return
	}
	if _, err := c.meta.OpenGaps(context.Background(), st.backlog); err != nil {
		c.log.Warn("cannot record gaps", "gaps", len(st.backlog), "reasons", gapReasons(st.backlog), "err", err)
		st.backlog = st.backlog[max(0, len(st.backlog)-gapBacklog):]
		return
	}
	st.backlog = nil
}

// gapReasons returns the reasons of gaps, sorted, each once.
func gapReasons(gaps []store.Gap) []string {
	reasons := make([]string, len(gaps))
	for i, g := range gaps {
		reasons[i] = g.Reason
	}
	slices.Sort(reasons)
	return slices.Compact(reasons)
}

// openGapAt stores the gap k, open since from, unless it is open already.
// The caller holds status.mu.
func (c *wsCapture) openGapAt(k gapKey, from int64) {
	c.openGaps(map[gapKey]int64{k: from})
}

// openGaps is openGapAt for every gap of want, open since its value, in
// one transaction: there is one per unreadable file (issue #107). The
// caller holds status.mu.
func (c *wsCapture) openGaps(want map[gapKey]int64) {
	var rows []store.Gap
	var add []*openGap
	for k, from := range want {
		g := c.status.open[k]
		if g == nil {
			g = &openGap{from: from}
			c.status.open[k] = g
		}
		if g.id == 0 {
			rows = append(rows, store.Gap{FromMS: g.from, Scope: k.scope, Reason: k.reason})
			add = append(add, g)
		}
	}
	if len(rows) == 0 {
		return
	}
	ids, err := c.meta.OpenGaps(context.Background(), rows)
	if err != nil {
		c.log.Warn("cannot record gaps", "gaps", len(rows), "reasons", gapReasons(rows), "err", err)
		return
	}
	for i, g := range add {
		g.id = ids[i]
	}
}

// closeGaps ends the open gaps keys at to, in one transaction. The caller
// holds status.mu.
func (c *wsCapture) closeGaps(keys []gapKey, to int64) {
	var ids []int64
	for _, k := range keys {
		g := c.status.open[k]
		delete(c.status.open, k)
		if g.id != 0 {
			ids = append(ids, g.id)
		} else {
			c.status.backlog = append(c.status.backlog, store.Gap{FromMS: g.from, ToMS: to, Scope: k.scope, Reason: k.reason})
		}
	}
	if len(ids) == 0 {
		return
	}
	if err := c.meta.CloseGaps(context.Background(), ids, to); err != nil {
		// The next start ends them (recoverGaps).
		c.log.Warn("cannot end gaps", "gaps", len(ids), "err", err)
	}
}

// checkAccess notes whether the daemon may still read the root, without
// waiting for the answer. Once it may again, a scan finds what changed
// meanwhile.
func (c *wsCapture) checkAccess() {
	list := c.reg.listRoot
	if list == nil {
		return
	}
	denied, known := c.reg.access.poll(list, c.root)
	if known && c.denied.Swap(denied) && !denied {
		c.request(nil, true)
	}
}

// refresh evaluates the status of the capture, records the gaps it calls
// for and sends status.changed when the state, the reasons or paused_at
// changed.
func (c *wsCapture) refresh() proto.WorkspaceStatusResult {
	c.checkAccess()
	st := &c.status
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	ms := now.UnixMilli()

	// The flags are read before the scheduler's counts: the candidates of
	// a scan are queued before its flag is cleared.
	c.mu.Lock()
	reason, from, gen := c.catchReason, c.catchFrom, c.catchGen
	scanning := c.rescanPending || c.rescanBusy || c.quotaScanning || c.overflowDone < c.overflows
	total, goneBefore, fed := c.ingestTotal, c.ingestGone, c.ingestFed
	quotaGiB, protectGitDir, scope := c.quotaGiB, c.protectGitDir, c.scope
	c.mu.Unlock()
	stats := c.sched.Stats()
	denied := c.sched.DeniedSince()
	open, ended := c.sched.ScanModePeriods()
	if c.reg.holdRefresh != nil {
		c.reg.holdRefresh()
	}
	// The linker is asked before the scan it goes with is reported done.
	catching := reason != "" && (scanning || stats.Reconciling > 0 || stats.IngestHolding > 0 || c.links.walking())
	var ingest *proto.IngestProgress
	if fed && c.ingesting.Load() {
		if stats.IngestHolding == 0 && !scanning {
			c.endIngest()
		} else {
			total -= stats.IngestGone - goneBefore
			ingest = &proto.IngestProgress{
				FilesTotal:     int64(total),
				FilesProtected: int64(total - stats.IngestLeft),
				UntrackedDone:  !stats.IngestUntracked,
			}
		}
	}
	if reason != "" && !catching {
		c.mu.Lock()
		if c.catchGen == gen {
			c.catchReason = ""
		} else {
			catching = true // another reconcile started meanwhile
		}
		c.mu.Unlock()
		if !catching && st.open[gapKey{reason: reason}] == nil {
			st.backlog = append(st.backlog, store.Gap{FromMS: from, ToMS: ms, Reason: reason})
		}
		if !catching && st.resumeAt == 0 {
			st.resumeAt = c.seq.Add(1)
		}
		if !catching && !c.ingesting.Load() && c.refuseAt.Load() == quotaOff {
			// Every file found by the reconcile is stored (section 5.7.5,
			// Delete). The seq is taken, so it is above every version before
			// and below every one after, and never 0 (unknown). A reconcile
			// started since reset it to 0 under c.mu.
			c.mu.Lock()
			if c.catchGen == gen {
				c.complete.Store(c.seq.Add(1))
			}
			c.mu.Unlock()
		}
	}

	if st.resumeAt > 0 && !st.resumed && !c.marksOwed(st.resumeAt) {
		// The first reconcile scan after a pause has ended and its
		// tombstones are stored: the undo of an action taken while paused
		// expects what it recorded (section 5.7.2).
		if err := c.meta.SetResumedSeq(context.Background(), st.resumeAt); err != nil {
			c.log.Warn("cannot record the end of the reconcile scan for the paused actions", "err", err)
		} else {
			st.resumed = true
		}
	}

	refreshed := false
	if st.slowAt.IsZero() || now.Sub(st.slowAt) >= statusSlow || c.stale.Swap(false) {
		refreshed = true
		st.slowAt = now
		if !c.denied.Load() { // a walk would hang or count nothing
			st.excluded = excludedFolders(c.root, scope, protectGitDir)
			c.checkOverSize(scope)
		}
		st.storeBytes = measureStore(c.dir)
		c.trustedNow(wallClock(), bootClock()) // moves the trusted point of the clocks
		if n, err := c.meta.CorruptObjects(context.Background()); err == nil {
			if n > st.corrupt {
				// A stored copy marked corrupt (store open, scrub)
				// changes what an undo can restore (T1.4.6).
				c.reg.summaries.drop(c.id)
			}
			st.corrupt = n
		}
		m, _, rerr := c.reg.mountFor(c.root)
		st.unsupportedFS = rerr == nil && m.Class().Refused()
		c.touchAlive()
		if free, ok := diskFree(c.dir); ok && free >= diskRoom && inodesFree(c.dir) {
			c.diskFull.Store(false) // a write that fails sets it again
		}
	}

	quota := c.quotaBytes(quotaGiB)
	if refreshed && (st.storeBytes >= quota || c.pressed()) {
		c.pokeQuota()
	}
	in := statusInput{
		pausedAt:        c.pausedAt.Load(),
		disabled:        c.disabled,
		catchingUp:      catching,
		excludedFolders: st.excluded,
		oversize:        c.overSizeCount(),
		storeBytes:      st.storeBytes, quotaBytes: quota, corrupt: st.corrupt,
		keyFile: c.keyInFile,
		gitObjects: protectGitDir &&
			(c.links.failing() || otherDevice(filepath.Join(c.root, ".git", "objects"), c.dir)),
		diskFull:     c.diskFull.Load() || stats.StoreFailedDiskFull > 0,
		unreadableDB: c.reg.unreadableCount.Load() > 0,
		rootGone:     c.rootGone.Load(),
		notCapturing: c.watcherFailed.Load(),
		writeFailed:  c.writeFailed.Load() || stats.StoreFailed > 0,
		quotaReached: c.quotaFiles(), quotaAll: c.refuseAt.Load() == 0, retentionDays: c.shortened.Load(),
		unwatched: c.watcher.UnwatchedDirs(), unsupportedFS: st.unsupportedFS,
		unsupported:   unsupportedSubtrees(c.root, scope, protectGitDir),
		captureSlow:   stats.Slow,
		folderDenied:  c.denied.Load(),
		memoryCeiling: c.reg.res.over.Load() && c.ingesting.Load() && !c.idle && c.pausedAt.Load() == 0,
	}
	for _, p := range open {
		if protectGitDir || p.Dir != ".git" && !strings.HasPrefix(p.Dir, ".git/") {
			in.scanMode = append(in.scanMode, p.Dir)
		}
	}
	c.reg.storeCauses(c.dir, &in)
	state, reasons, counts := evaluate(in)

	// Scan mode: a gap for each period.
	want := map[gapKey]int64{}
	for _, p := range ended {
		k := gapKey{gapScope(p.Dir), causeBackpressure}
		if st.open[k] != nil {
			c.closeGaps([]gapKey{k}, p.To.UnixMilli())
		} else {
			st.backlog = append(st.backlog, store.Gap{FromMS: p.From.UnixMilli(), ToMS: p.To.UnixMilli(), Scope: k.scope, Reason: k.reason})
		}
	}
	for _, p := range open {
		if slices.Contains(in.scanMode, p.Dir) {
			want[gapKey{gapScope(p.Dir), causeBackpressure}] = p.From.UnixMilli()
		}
	}
	if catching {
		want[gapKey{reason: reason}] = from
	}
	if in.rootGone {
		want[gapKey{reason: gapRootGone}] = ms
	}
	if c.watcherFailed.Load() {
		want[gapKey{reason: gapWatcher}] = ms
	}
	if in.writeFailed {
		want[gapKey{reason: gapWrite}] = ms
	}
	for p, at := range denied {
		if scope.Decide(p, false).Class == capture.InScope {
			want[gapKey{p, gapReadDenied}] = at.UnixMilli()
		}
	}
	for _, r := range reasons {
		switch r.Cause {
		case causeUnwatchedDirs:
			for _, d := range topmost(onceUnwatched(in)) {
				want[gapKey{gapScope(d), r.Cause}] = ms
			}
		case causeFolderAccess, causeStorePermissions, causeStoreDiskFull, causeStoreDeleted, causeStoreDamaged, causeUnsupportedFS,
			causeQuotaReached, causeScrubCorrupt, causeQuotaNear, causeMemoryCeiling, causeCaptureSlow:
			want[gapKey{reason: r.Cause}] = ms
		}
	}
	for _, it := range in.unsupported {
		want[gapKey{gapScope(it.Path), causeUnsupportedSubtree}] = ms
	}
	var gone []gapKey
	for k := range st.open {
		if _, ok := want[k]; !ok {
			gone = append(gone, k)
		}
	}
	c.closeGaps(gone, ms)
	c.openGaps(want)
	c.flushGaps()
	if st.pauseEnd != 0 {
		err := c.meta.EndPauseGap(context.Background(), st.pauseEnd)
		if err == nil {
			err = c.meta.EndDisabledGap(context.Background(), st.pauseEnd) // T1.2.23
		}
		if err != nil {
			c.log.Warn("cannot end the gap of the pause or of the disabled capture", "err", err)
		} else {
			st.pauseEnd = 0
		}
	}
	if n, err := c.meta.RecentGaps(context.Background(), now.Add(-gapWindow).UnixMilli()); err == nil {
		st.recent = n
	}

	res := proto.WorkspaceStatusResult{
		State: state, Reasons: reasons,
		LagMSP99: stats.LagP99.Milliseconds(), QueueDepth: int64(stats.Pending), Ingest: ingest,
		StoreBytes: in.storeBytes, QuotaBytes: quota,
		Unprotected: counts, GapsRecent: st.recent + int64(len(st.backlog)),
	}
	if state == proto.StatePaused {
		res.PausedAt = in.pausedAt
	}
	if p := st.sent; p == nil || p.State != res.State || p.PausedAt != res.PausedAt || !reflect.DeepEqual(p.Reasons, res.Reasons) {
		st.sent = &res
		if notify := c.reg.notify.Load(); notify != nil {
			(*notify)(proto.StatusChanged(c.id, res))
		}
	}
	return res
}

// endIngest records that the initial ingest is done. A record that is
// lost costs one more run at a later start, which reads no stored file.
func (c *wsCapture) endIngest() {
	c.ingesting.Store(false)
	if err := os.WriteFile(filepath.Join(c.dir, ingestedName), nil, 0o600); err != nil {
		c.log.Warn("cannot record that the initial ingest is done", "err", err)
		return
	}
	c.log.Info("initial ingest done")
}

// statusLoop refreshes the status until statusStop is closed.
func (c *wsCapture) statusLoop(tick time.Duration) {
	defer close(c.statusDone)
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-c.statusStop:
			return
		case <-t.C:
			c.refresh()
		}
	}
}

// drainOwed waits, until deadline, for the work the closed scheduler still
// owes: its notes, and the reads and renames it offered. It returns the
// paths of what is left (issue #65).
func (c *wsCapture) drainOwed(deadline time.Time) []string {
	for {
		// In this order: Offer adds to owed before the scheduler forgets
		// the note.
		left := c.sched.Unfinished()
		c.mu.Lock()
		for _, m := range c.owed {
			left = append(left, m.path)
		}
		c.mu.Unlock()
		slices.Sort(left)
		left = slices.Compact(left)
		if len(left) == 0 || !time.Now().Before(deadline) {
			return left
		}
		c.nudge()
		time.Sleep(10 * time.Millisecond)
	}
}

// stopGaps records, at a stop, the work that was not stored (one gap for
// the workspace for left, and for the lost paths when they are many) and the gap
// from now to the next start, unless another capture takes over at once
// (registry.swapping). The gaps of folders in scan mode stay open
// until then; the others end here.
func (c *wsCapture) stopGaps(lost []string, left unstored) {
	st := &c.status
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UnixMilli()
	var end []gapKey
	for k := range st.open {
		if k.reason != causeBackpressure {
			end = append(end, k)
		}
	}
	c.closeGaps(end, now)
	if len(lost) > maxLostGaps {
		left.n += len(lost)
		lost = nil
	}
	for _, p := range lost {
		c.log.Warn("not stored before the stop", "path", p)
		st.backlog = append(st.backlog, store.Gap{FromMS: now, ToMS: now, Scope: p, Reason: gapUnrecorded})
	}
	if left.n > 0 {
		c.log.Warn("not stored before the stop", "paths", left.n)
		from := now
		if left.fromMS > 0 {
			from = min(from, left.fromMS)
		}
		st.backlog = append(st.backlog, store.Gap{FromMS: from, ToMS: now, Reason: gapUnrecorded})
	}
	c.flushGaps()
	if !c.reg.swapping {
		c.openGapAt(gapKey{reason: gapStopped}, now)
	}
}

// diskIsFull reports whether a write failed for a full disk.
func diskIsFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || strings.Contains(err.Error(), "database or disk is full")
}

// noteStore keeps how the last writes to the store ended (spec section 8);
// err is from a write, never from reading the workspace. A full disk sets
// diskFull, and a write that succeeds clears it and writeFailed. Free
// space found by refresh clears diskFull. A path that stays unstored
// keeps its causes whatever these say (capture.Stats.StoreFailed), so
// another failure sets nothing here: see noteMark.
func (c *wsCapture) noteStore(err error) {
	switch {
	case err == nil:
		c.diskFull.Store(false)
		c.writeFailed.Store(false)
	case errors.Is(err, context.Canceled): // the capture stops
	case diskIsFull(err):
		c.diskFull.Store(true)
	}
}

// noteMark is noteStore for a tombstone or missed marker. No path stays
// unstored for a failed one, so it sets writeFailed until the next write
// that succeeds.
func (c *wsCapture) noteMark(err error) {
	c.noteStore(err)
	if err != nil && !errors.Is(err, context.Canceled) && !diskIsFull(err) {
		c.writeFailed.Store(true)
	}
}

// status is workspace.status.
func (r *registry) status(ctx context.Context, p proto.WorkspaceStatusParams) (proto.WorkspaceStatusResult, *rpcError) {
	var none proto.WorkspaceStatusResult
	if !ValidHexID(p.WorkspaceID) {
		return none, invalidParams(fmt.Errorf("workspace_id %q is not a workspace id", p.WorkspaceID))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked(p.WorkspaceID)
}

// statusLocked is workspace.status of the workspace id, a valid id. r.mu
// must be held.
func (r *registry) statusLocked(wsID string) (proto.WorkspaceStatusResult, *rpcError) {
	var none proto.WorkspaceStatusResult
	if c := r.captures[wsID]; c != nil {
		return c.refresh(), nil
	}
	// No capture runs: the workspace is Unprotected.
	var root string
	for dir, id := range r.roots {
		if id == wsID {
			root = dir
		}
	}
	in := statusInput{notCapturing: true, unreadableDB: len(r.unreadable) > 0}
	dir := ""
	if _, ok := r.unregistered[wsID]; ok && root == "" {
		// Unregistered with its history kept (T1.2.17): nothing is
		// captured, by choice.
		in.unregistered = true
		dir = filepath.Join(r.dataDir, workspacesDir, wsID)
	} else if root != "" {
		dir = filepath.Join(r.dataDir, workspacesDir, wsID)
		m, _, rerr := r.mountFor(root)
		in.unsupportedFS = rerr == nil && m.Class().Refused()
	}
	if r.dataDir != "" {
		r.storeCauses(dir, &in)
	}
	// A store that was damaged or refused at start was not opened, so its
	// workspaces are not known.
	if root == "" && !in.unregistered && !slices.Contains(r.unreadable, wsID) && !((in.storeDamaged || r.refused != nil) && !r.loaded) {
		return none, invalidParams(fmt.Errorf("workspace_id %s is not registered", wsID))
	}
	err := r.captureErrs[wsID]
	in.storePermissions = r.refused != nil || errors.Is(err, store.ErrKeyPermissions)
	in.diskFull = errors.Is(err, syscall.ENOSPC)
	in.folderDenied = errors.Is(err, errFolderDenied)
	state, reasons, counts := evaluate(in)
	return proto.WorkspaceStatusResult{State: state, Reasons: reasons, Unprotected: counts}, nil
}

// storeCauses sets the causes that the store on disk shows: store.toml,
// and the database of the workspace directory dir, when given.
func (r *registry) storeCauses(dir string, in *statusInput) {
	id, reason, err := CheckStore(r.dataDir)
	switch {
	case err != nil:
		r.log.Warn("cannot check the store", "err", err)
	case reason != "":
		in.storeDamaged = true
	case id == "":
		in.storeDeleted = dir != ""
	case dir != "":
		_, err := os.Stat(filepath.Join(dir, store.MetaFileName))
		in.storeDeleted = errors.Is(err, fs.ErrNotExist)
	}
}

// excludedFolders counts the folders a user rule excludes, the root .git/
// excluded by protectGitDir = false among them (spec 1.5 and 2.2). It
// does not enter an excluded folder, and does not follow links.
func excludedFolders(root string, scope *capture.Scope, protectGitDir bool) int64 {
	fsys := os.DirFS(root)
	var n int64
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := fs.ReadDir(fsys, dir)
		if err != nil {
			return // an unreadable folder is in scan mode
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			rel := path.Join(dir, e.Name())
			if rel == ".git" && !protectGitDir {
				n++
				continue
			}
			switch scope.Decide(rel, true).Class {
			case capture.ExcludedUser:
				n++
			case capture.InScope:
				walk(rel)
			}
		}
	}
	walk(".")
	return n
}

// topmost returns the folders of dirs, which is sorted, that have no
// folder of dirs above them.
func topmost(dirs []string) []string {
	set := map[string]bool{}
	for _, d := range dirs {
		set[d] = true
	}
	var out []string
next:
	for _, d := range dirs {
		for p := d; p != "."; {
			p = path.Dir(p)
			if set[p] {
				continue next
			}
		}
		out = append(out, d)
	}
	return out
}

// dirBytes is the size of the files below dir, the workspace store. A hard
// link to a Git object costs nothing while the object is still in the
// workspace (spec 1.5): a file under gitlinks/ counts once, and only when
// every name of it is there.
func dirBytes(dir string) int64 {
	var n int64
	links := filepath.Join(dir, gitlinksDir) + string(filepath.Separator)
	seen := map[uint64]uint64{} // names found under gitlinks/, by inode
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // what cannot be read is not counted
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && strings.HasPrefix(p, links) && st.Nlink > 1 {
			seen[st.Ino]++
			if seen[st.Ino] != uint64(st.Nlink) {
				return nil
			}
		}
		n += info.Size()
		return nil
	})
	return n
}

// statfs is unix.Statfs. A var so tests can fill the disk or use up its
// inodes.
var statfs = unix.Statfs

// diskFree returns the bytes free for the daemon on the filesystem of
// dir. A var so tests can fill the disk.
var diskFree = func(dir string) (int64, bool) {
	var st unix.Statfs_t
	if err := statfs(dir, &st); err != nil {
		return 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize), true
}

// inodesFree reports whether the filesystem of dir has inodeRoom free
// inodes. One that reports no inode count, such as btrfs, has no limit.
func inodesFree(dir string) bool {
	var st unix.Statfs_t
	return statfs(dir, &st) == nil && (st.Files == 0 || st.Ffree >= inodeRoom)
}

// quotaFor is the default disk quota of the workspace store in dir: 5 GiB
// or a tenth of the space free for it, whichever is smaller.
func quotaFor(dir string) int64 {
	free, ok := diskFree(dir)
	if !ok {
		return defaultQuota
	}
	return min(defaultQuota, (free+dirBytes(dir))/10)
}

// otherDevice reports whether the folders a and b both exist on different
// filesystems.
func otherDevice(a, b string) bool {
	var sa, sb unix.Stat_t
	return unix.Stat(a, &sa) == nil && unix.Stat(b, &sb) == nil && sa.Dev != sb.Dev
}
