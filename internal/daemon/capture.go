package daemon

// This file wires capture into the daemon (T1.2.12 part 1): per registered
// workspace it runs the watcher (T1.2.3), the scheduler (T1.2.6), the
// unwatched loop (T1.2.4) and the reader (T1.2.7), and writes the versions
// the scheduler's work items ask for to the workspace store (T1.1.6). Git
// object files are hard-linked instead (gitlink.go).

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

const (
	// captureWorkers is how many goroutines of one workspace carry out its
	// work items: reads, scans, and the writes of tombstones, renames and
	// missed markers. A read waits for its fsyncs in its worker, and a
	// third one keeps up with 100 writes/s through a slow one (T1.2.24).
	captureWorkers = 3
	// captureQueue is how many work items wait for a worker. The
	// scheduler keeps what does not fit and offers it again (Offer).
	captureQueue = 64
	// marksInFlight bounds the tombstones and missed markers that are
	// submitted and not handled yet. It is one full commit group.
	marksInFlight = 256
	// missedBatch is how many missed markers one transaction of a stop
	// adds, and maxLostGaps how many paths left at a stop get a gap each.
	missedBatch = 1000
	maxLostGaps = 100
)

// ingestedName is the file in the workspace store that says the initial
// ingest of the workspace is done.
const ingestedName = "ingested"

// youngAge is how recent a file's ctime makes its read young (issue
// #74). A var so tests can raise it.
var youngAge = capture.RecheckDelay

// wsCapture runs the capture of one registered workspace.
type wsCapture struct {
	id, root string
	log      *slog.Logger

	meta    *store.Meta
	objs    *store.ObjectStore
	commit  *store.Committer
	table   *capture.Table
	sched   *capture.Scheduler
	watcher *capture.Watcher
	loop    *capture.UnwatchedLoop
	links   *linker
	// labels encrypts the labels of the workspace's actions, and timeline
	// writes them (timeline_writer.go); timeline is nil while paused.
	labels   *store.LabelCipher
	timeline *timelineWriter
	// ownWrites knows the restores' own writes (restorewrites.go).
	ownWrites restoreWrites

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // every goroutine of the capture
	// barriers are the barriers that run, and their scans, and the
	// events.ingest calls that write (events.go).
	barriers sync.WaitGroup
	// barrierMu orders the catch-ups after a restore (restorewrites.go),
	// which add to barriers from inside the capture, with stop: one that
	// starts after stop cancelled ctx does not run.
	barrierMu sync.Mutex
	// pooled counts the ingest reads handed to the low-priority threads
	// and not done (offerIngest); poolClosed, under poolMu, says no more
	// are handed over, as the capture stops.
	pooled     sync.WaitGroup
	poolMu     sync.Mutex
	poolClosed bool
	// waiter is the capture's place in the pool's queue when an ingest
	// read was refused a thread: a thread that frees, in turn with the
	// other workspaces, kicks the scheduler, so the read is offered at
	// once and not at its retry 10 ms later (P1-NFR-02).
	waiter *lowWaiter
	// hurryMu guards hurryN, the barriers running, and hurryCh, which is
	// closed while one runs: the ingest reads in progress are not paced
	// then, since a barrier waits for them (spec 2.2).
	hurryMu sync.Mutex
	hurryN  int
	hurryCh chan struct{}
	// markFailed counts the tombstones and missed markers not stored.
	markFailed atomic.Int64
	// markReported is markFailed as the last barrier reported it.
	markReported atomic.Int64

	work chan job      // work items the scheduler handed over
	wake chan struct{} // the scheduler's next deadline may have moved
	// rescan wakes the goroutine that applies scope changes and runs the
	// scans they call for (rescanner).
	rescan chan struct{}
	// marks holds a slot for each mark submitted and not handled yet.
	marks chan struct{}

	// seq is the last workspace sequence number given out (versions.seq,
	// events.seq).
	seq atomic.Int64
	// payload seals the events rows of the workspace (events.go).
	payload *store.PayloadCipher

	// protectSecrets is the protect_secrets of the scope asked for last.
	// The registry reads and writes it with its lock held.
	protectSecrets bool

	// watched is the scope the watcher has, which only the rescanner
	// goroutine reads and writes after the start.
	watched *capture.Scope

	// pausedAt is when the workspace was paused, 0 while it is not
	// (P1-FR-93). It is set on a running capture as the pause takes
	// effect. idle says the capture started paused or disabled: it only
	// watches. disabled says the setting enabled is false (T1.2.23):
	// nothing is recorded, not even the actions of a paused capture, and
	// disabledAt is the start of its gap.
	pausedAt   atomic.Int64
	idle       bool
	disabled   bool
	disabledAt int64

	// The status engine (status.go).
	reg          *registry
	dir          string // the workspace directory in the store
	keyInFile    bool
	defaultQuota int64
	status       wsStatus
	statusStop   chan struct{}
	statusDone   chan struct{}
	stale        atomic.Bool // the slow status inputs are to be taken again
	diskFull     atomic.Bool
	writeFailed  atomic.Bool // a mark could not be stored, the disk not full
	rootGone     atomic.Bool
	// ingesting says the initial ingest of the workspace is not done.
	ingesting atomic.Bool
	// denied says the daemon may not read the root any more (T1.10.5).
	denied atomic.Bool
	// watcherFailed says the watcher stopped while the capture runs.
	watcherFailed atomic.Bool
	// The quota policy (quota.go): refuseAt is the content size from
	// which it refuses to store content, quotaOff while it refuses
	// nothing; shortened is the retention in days its last run used, 0
	// when that was the set one; largeFiles counts the files of the table
	// at or over refuseAt at that run. pressure asks quotaLoop for a run;
	// it is nil while paused.
	refuseAt, shortened, largeFiles atomic.Int64
	pressure                        chan struct{}
	// maxBytes is the per-file limit (maxFileSizeMiB), and oversize the
	// files found over it (oversize.go, T1.2.23).
	maxBytes atomic.Int64
	oversize overSize
	// quotaCtx is the context of quotaLoop, which stop cancels first.
	quotaCtx    context.Context
	quotaCancel context.CancelFunc
	// scrubCtx is the context of scrubLoop (scrub.go), which stop cancels
	// first.
	scrubCtx    context.Context
	scrubCancel context.CancelFunc
	// complete is the seq when the last reconcile ended with the initial
	// ingest done and the quota refusing nothing, 0 while a reconcile runs
	// or before (completeSince, restore_ipc.go). restoreRun says a restore
	// that restore.apply started runs.
	complete   atomic.Int64
	restoreRun atomic.Bool
	// gcMu makes the runs of the quota policy and of storage.gc (T1.5.9)
	// on the store one at a time.
	gcMu sync.Mutex
	// Read and written under gcMu only: the newest capture time of the
	// rows up to the id newestID (clockSuspect), and the back-off of each
	// step of retention whose last GC removed nothing (gcDue), for the
	// set retention gcDays.
	newestID, newestMS int64
	gcIdle             map[int64]*gcBackoff
	gcDays             int64
	// clock is the daemon's trusted point of the clocks (trustedNow),
	// the registry's.
	clock *trustedClock

	mu sync.Mutex
	// quotaGiB and protectGitDir are the settings the status reads, and
	// retentionDays the one the quota policy reads.
	quotaGiB      *float64
	protectGitDir bool
	retentionDays int64
	// risky holds the thresholds of the risky action detector (risky.go).
	risky riskLimits
	// catchReason and catchFrom are the reason and start of the reconcile
	// in progress, for the status and its gap; rescanPending, rescanBusy
	// and the overflow counts say which of its scans are not done.
	// catchGen counts the reconciles started. resumeScan says the capture
	// started at a resume (countScanDeletes).
	catchReason               string
	catchFrom, catchGen       int64
	resumeScan                bool
	rescanPending, rescanBusy bool
	// quotaScanning says the scan of quotaRescan runs.
	quotaScanning bool
	// askGen is the barrier generation of the oldest request that the
	// rescanner has not taken, which what its scans find inherits.
	askGen int64
	// overflows counts the queue overflows, and overflowDone how many of
	// them a whole-workspace scan that has ended started after.
	overflows, overflowDone int64
	// ingestTotal is the number of files the ingest walk found, once they
	// are all queued, and ingestGone the scheduler's count of those gone
	// (capture.Stats.IngestGone) at that time.
	ingestTotal, ingestGone int
	ingestFed               bool
	// owed holds, by seq, each tombstone and missed marker handed over
	// and not given to the timeline yet.
	owed map[int64]owedMark
	// scope is the scope in force: the scheduler has it and the scans
	// use it. It has the mount points of fence.
	scope *capture.Scope
	// fence holds the mount points inside the workspace, which every
	// scope put in force gets, and tops the mount on top at each of them,
	// from the last mount table read (mounts.go, spec 6.3). extra are the
	// folders whose mount changed, which the rescanner scans next.
	// records are the mount points seen, as kept in mountsFile. shown
	// are the mount points that scans found to hide nothing (show).
	fence   capture.Mounts
	tops    map[string]mounts.Mount
	extra   []string
	records map[string]mountRecord
	shown   []shownMounts
	// want is a scope the watcher does not have yet, or nil; full asks
	// for a scan of the whole workspace once the watcher has it.
	want *capture.Scope
	full bool
	// paths caches the paths row id of each path written.
	paths map[string]int64
	// young holds the versions found young at the start and not
	// confirmed or replaced since.
	young map[string]unconfirmed
	// syncs holds, by id, the drains of the watcher that barriers wait for.
	syncs  map[uint32]chan struct{}
	syncID uint32
}

// job is a work item with the sequence number its versions take. The
// number is given when the scheduler offers the item, so the versions of
// one path are numbered in the order the scheduler hands its work out.
type job struct {
	w   capture.Work
	seq int64
}

// startCapture starts the capture of workspace id with its state st. It
// opens the workspace store, starts the watcher, the scheduler and their
// goroutines. The Path State Table is rebuilt from the store first
// (rebuildTable), and a reconcile scan of the whole workspace compares the
// disk with it. Until the initial ingest is done, the files that scan finds
// new are queued as ingest instead (ingest). Of a paused workspace only the
// watcher and the status run (watchPaused). The caller holds r.mu.
func (r *registry) startCapture(ctx context.Context, id string, st *wsState) (*wsCapture, error) {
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
	if _, err := hex.Decode(sid[:], []byte(storeID)); err != nil {
		return nil, fmt.Errorf("store id %q: %w", storeID, err)
	}
	master, keySrc, err := store.OpenMasterKey(r.dataDir, storeID, r.kc)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(r.dataDir, workspacesDir, id)
	meta, err := store.OpenExistingMeta(ctx, dir)
	if err != nil {
		return nil, err
	}
	c := &wsCapture{
		id: id, root: st.root, log: r.log.With("workspace_id", id),
		meta: meta, table: capture.NewTable(), clock: &r.clock,
		work:   make(chan job, captureQueue),
		wake:   make(chan struct{}, 1),
		rescan: make(chan struct{}, 1),
		marks:  make(chan struct{}, marksInFlight),
		scope:  st.scope, watched: st.scope, protectSecrets: st.protectSecrets,
		paths: map[string]int64{}, owed: map[int64]owedMark{},
		syncs: map[uint32]chan struct{}{}, hurryCh: make(chan struct{}),
		reg: r, dir: dir, keyInFile: keySrc == store.KeyInFile, defaultQuota: quotaFor(dir),
		quotaGiB: st.settings.QuotaGiB, protectGitDir: st.settings.ProtectGitDir,
		retentionDays: st.settings.RetentionDays,
		risky:         riskLimits{minDeleted: st.settings.RiskyMinDeletedFiles, minChangedMiB: st.settings.RiskyMinChangedMiB},
		status:        wsStatus{open: map[gapKey]*openGap{}},
		statusStop:    make(chan struct{}), statusDone: make(chan struct{}),
		ownWrites: restoreWrites{wake: make(chan struct{}, 1)},
	}
	c.refuseAt.Store(quotaOff)
	c.maxBytes.Store(st.settings.MaxFileSizeMiB << 20)
	// The mount points inside the workspace, before anything is scanned
	// or restored (spec 6.3).
	c.readFence()
	c.scope = st.scope.WithMounts(c.fence)
	c.watched = c.scope
	fail := func(err error) (*wsCapture, error) {
		c.closeStore()
		return nil, err
	}
	last, err := meta.LastSeq(ctx)
	if err != nil {
		return fail(err)
	}
	c.seq.Store(last)
	pausedAt, err := meta.PausedAt(ctx)
	if err != nil {
		return fail(err)
	}
	c.pausedAt.Store(pausedAt)
	c.disabled = !st.settings.Enabled
	c.idle = pausedAt > 0 || c.disabled
	c.resumeScan = r.resuming && !c.idle
	keys := store.DeriveKeys(master)
	var wid [16]byte
	if _, err := hex.Decode(wid[:], []byte(id)); err != nil {
		return fail(fmt.Errorf("workspace id %q: %w", id, err))
	}
	if c.payload, err = store.NewPayloadCipher(keys.Payload, wid); err != nil {
		return fail(err)
	}
	if c.objs, err = store.OpenObjectStore(ctx, meta, store.PackDir(dir), sid, keys); err != nil {
		return fail(err)
	}
	c.objs.SetRestoreClaim(c.restoreRun.Load) // GC removes nothing from restore.apply's claim on
	if c.labels, err = newLabelCipher(keys, id); err != nil {
		return fail(err)
	}
	c.commit = store.NewCommitter(c.objs)
	if err := c.recoverGaps(ctx, r.swapping); err != nil {
		return fail(err)
	}
	if c.disabled {
		// Opened here, at each start of a disabled capture, so a crash
		// after settings.set stored the value still records it.
		if c.disabledAt, err = meta.OpenDisabledGap(ctx, time.Now().UnixMilli()); err != nil {
			return fail(err)
		}
	}
	if r.starting || !c.idle {
		r.noteRecovered(id, c.recoverRestores(ctx))
	}
	if !c.idle {
		if c.young, err = rebuildTable(ctx, meta, c.table, c.log); err != nil {
			return fail(err)
		}
		if c.timeline, err = newTimelineWriter(ctx, c.root, meta, c.labels, c.payload, c.log, time.Now()); err != nil {
			return fail(err)
		}
		c.timeline.risky(c.root, c.id, c.sendRisky, c.riskLimits)
		c.timeline.since = c.completeSince
	}
	switch _, err := os.Stat(filepath.Join(dir, ingestedName)); {
	case errors.Is(err, fs.ErrNotExist):
		c.ingesting.Store(true)
	case err != nil:
		return fail(err)
	}
	c.sched = capture.NewScheduler(c.root, c.scope, c.table, c)
	c.sched.SetSilentWrites(r.silentWrites)
	// The kick pumps the scheduler under its lock, which events and
	// barriers wait for: at the normal priority, not on the pool's
	// low-priority thread (review of the ingest fix, nit 1).
	c.waiter = &lowWaiter{kick: func() { r.res.normal(c.sched.Kick) }}
	// Over the memory ceiling, the ingest waits (P1-FR-73). The caller
	// holds r.mu, so checkMemory sees this capture once it is listed.
	c.sched.HoldIngest(r.res.over.Load())
	if c.watcher, err = capture.NewWatcher(c.root, c.scope); err != nil {
		return fail(err)
	}
	c.loop = capture.NewUnwatchedLoop(c.watcher, c.sched)
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.scrubCtx, c.scrubCancel = context.WithCancel(context.Background())
	c.links = newLinker(c.root, filepath.Join(dir, gitlinksDir), c.log, c.currentScope, c.watcher.UnwatchedDirs)
	if hold := r.holdLink; hold != nil {
		c.links.hold = func(rel string) { hold(c.ctx, rel) }
	}
	if c.idle {
		var w *timelineWriter // a disabled capture records no action and sends no risky notification
		if !c.disabled {
			if w, err = newPausedWriter(ctx, c.root, meta, c.labels, c.payload, c.log, time.Now()); err != nil {
				return fail(err)
			}
			w.risky(c.root, c.id, c.sendRisky, c.riskLimits)
			w.inScope(func(rel string) bool { return c.currentScope().Decide(rel, false).Class == capture.InScope })
		}
		c.refresh()
		go c.statusLoop(statusTick)
		c.wg.Add(2)
		go c.watchPaused(w)
		go c.scrubLoop()
		c.log.Info("capture paused or disabled: watching only", "root", c.root, "disabled", c.disabled)
		return c, nil
	}
	// The watcher watches already, so a change after this scan's walk
	// comes as an event. The scan finds what changed while the daemon
	// did not run, or while the workspace was paused.
	c.request(nil, true)
	c.pressure = make(chan struct{}, 1)
	c.quotaCtx, c.quotaCancel = context.WithCancel(context.Background())
	// Over its quota, the store refuses content from the first read, as
	// the last run before the start did; the first run of the policy
	// lifts what GC no longer needs refused (review of T1.5.3 round 2).
	if from := refuseFrom(measureStore(dir), c.quotaBytes(c.quotaGiB)); from != quotaOff {
		c.largeFiles.Store(largeFiles(c.table, from))
		c.refuseAt.Store(from)
	}
	// The gap of a pause that was resumed, or of a disabled capture
	// enabled again (T1.2.23), ends only here, where the gap of
	// the reconcile scan has begun. The first status ends it, and tries
	// again later when it cannot.
	c.status.pauseEnd = time.Now().UnixMilli()
	// The first status comes before the scan can end, so its gap is
	// recorded.
	c.refresh()
	go c.statusLoop(statusTick)
	c.wg.Add(captureWorkers + 8)
	for range captureWorkers {
		go c.worker()
	}
	go c.run()
	go c.quotaLoop()
	go c.scrubLoop()
	go c.timelineLoop()
	go c.restoreEnder()
	go c.rescanner()
	if r.silentWrites {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			loop := capture.NewFullScanLoop(c.fullScan)
			if r.fullScanAfter != nil {
				loop.After = r.fullScanAfter
			}
			loop.Run(c.ctx)
		}()
	}
	go func() {
		defer c.wg.Done()
		c.loop.Run(c.ctx)
	}()
	go func() {
		defer c.wg.Done()
		c.links.run(c.ctx)
	}()
	c.log.Info("capture started", "root", c.root)
	return c, nil
}

// watchPaused takes the events of a paused workspace. Nothing is read or
// stored for them; w groups them, checks them for risk (T1.3.4) and stores
// the actions (T1.3.8), every timelineTick and at the stop.
func (c *wsCapture) watchPaused(w *timelineWriter) {
	defer c.wg.Done()
	t := time.NewTicker(timelineTick)
	defer t.Stop()
	write := func(final bool) error {
		if w == nil {
			return nil
		}
		err := w.write(context.Background(), time.Now(), time.Time{}, false, final)
		if err != nil {
			c.log.Error("checking the actions taken while paused failed", "err", err)
		}
		return err
	}
	defer func() {
		// No round follows the stop, so a failed last write is tried once more.
		if write(true) != nil {
			_ = write(true)
		}
	}()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			write(false)
		case ev, ok := <-c.watcher.Events():
			if !ok {
				c.watcherStopped()
				return
			}
			if ev.Op == capture.OpRootGone {
				c.log.Warn("the workspace root is gone", "root", c.root)
				c.rootGone.Store(true)
			}
			if w != nil {
				w.pausedEvent(ev, time.Now())
			}
		}
	}
}

// riskLimits returns the thresholds of the risky action detector.
func (c *wsCapture) riskLimits() riskLimits {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.risky
}

// sendRisky sends the action.risky notification p to the clients.
func (c *wsCapture) sendRisky(p proto.ActionRiskyParams) {
	if notify := c.reg.notifyRisky.Load(); notify != nil {
		(*notify)(p)
	}
}

// settle waits until the changes seen so far are read, at most drainBound,
// before a pause takes effect. What is still unread then gets a missed
// marker at the stop.
func (c *wsCapture) settle() {
	deadline := time.After(drainBound)
	select {
	case <-c.syncEvents():
	case <-deadline:
		return
	}
	for c.sched.Unread() && !c.stopped() {
		select {
		case <-deadline:
			return
		case <-time.After(barrierPoll):
		}
	}
}

// stop stops the capture. The scheduler offers no more reads or scans;
// the work its notes need is carried out until deadline, and then the
// goroutines end. The changes left unread get missed markers until
// deadline, though the first batch of them always, what is left gets a gap
// record, and the store is closed.
// Changes not read yet are found by the reconcile scan of the next start.
func (c *wsCapture) stop(deadline time.Time) {
	// The drain waits for the reads in progress: ingest reads are not
	// paced from here, so they end within it when they can.
	c.hurry(true)
	if c.quotaCancel != nil {
		c.quotaCancel()
	}
	c.scrubCancel()
	close(c.statusStop)
	<-c.statusDone
	c.refresh() // records the periods of scan mode that ended
	c.sched.Close()
	lost := c.drainOwed(deadline)
	c.barrierMu.Lock()
	c.cancel() // no catch-up starts from here
	c.barrierMu.Unlock()
	c.barriers.Wait()
	if err := c.watcher.Close(); err != nil {
		c.log.Warn("closing the watcher", "err", err)
	}
	// The ingest reads in progress end at their next read, since the
	// context is cancelled; none starts from here.
	c.poolMu.Lock()
	c.poolClosed = true
	c.poolMu.Unlock()
	c.reg.res.low.forget(c.waiter)
	c.pooled.Wait()
	c.wg.Wait()
	// Every read has reported now.
	c.stopGaps(lost, c.storeMissed(deadline))
	if c.timeline != nil {
		c.writeTimeline(true)
	}
	c.closeStore()
	c.log.Info("capture stopped")
}

// unstored is what a stop could not record path by path.
type unstored struct {
	n      int
	fromMS int64 // the earliest of them
}

// storeMissed records, after Close, a missed marker for each change of an
// event that was not read (spec 2.1), in batches: the first always, the
// others until deadline. It returns the changes without one: those that
// did not fit, and those only a scan found, which get no marker each, as
// the next start finds them again.
func (c *wsCapture) storeMissed(deadline time.Time) unstored {
	events, scanned := c.sched.Missed()
	left := unstored{n: scanned, fromMS: time.Now().UnixMilli()}
	// The first batch is written even past the deadline, which one stuck
	// read can use up (issue #155).
	for first := true; len(events) > 0 && (first || time.Now().Before(deadline)); first = false {
		batch := events[:min(missedBatch, len(events))]
		rows := make([]store.Missed, len(batch))
		for i, m := range batch {
			rows[i] = store.Missed{Path: m.Path, Seq: c.seq.Add(1), AtMS: m.At.UnixMilli()}
		}
		err := c.meta.AddMissed(context.Background(), rows)
		c.noteMark(err)
		if err != nil {
			c.log.Error("storing missed markers failed", "err", err)
			break
		}
		events = events[len(batch):]
	}
	for _, m := range events {
		left.n++
		left.fromMS = min(left.fromMS, m.At.UnixMilli())
	}
	return left
}

// closeStore closes the committer, the object store and the database,
// whichever are open.
func (c *wsCapture) closeStore() {
	if c.commit != nil {
		if err := c.commit.Close(); err != nil {
			c.log.Error("closing the committer", "err", err)
		}
	}
	if c.objs != nil {
		if err := c.objs.Close(); err != nil {
			c.log.Error("closing the object store", "err", err)
		}
	}
	if err := c.meta.Close(); err != nil {
		c.log.Error("closing the workspace database", "err", err)
	}
}

// request puts scope (nil keeps the current one) in force, and asks the
// rescanner to give it to the watcher and, with full, for a scan of the
// whole workspace after it. The scheduler and the scans have the new
// scope when request returns, so a change made after it is judged by
// that scope; the walk of the watcher and the
// scans come later. Requests made before the rescanner took the last one
// are merged: the watcher gets the newest scope, and the scan covers what
// every one of them called for. Two scopes merged ask for a scan of the
// whole workspace, since the scheduler dropped the pending reads of what
// the scope between them took out, which a scan of what the newest one
// brings in compared with the watcher's would miss. The caller holds the
// registry's lock, so requests run one at a time.
func (c *wsCapture) request(scope *capture.Scope, full bool) {
	if scope != nil {
		c.mu.Lock()
		scope = scope.WithMounts(c.fence)
		c.mu.Unlock()
	}
	if c.idle { // no scans while paused: the resume scans everything
		if scope != nil {
			c.mu.Lock()
			c.scope = scope
			c.mu.Unlock()
			c.watcher.SetScope(scope)
		}
		return
	}
	if scope != nil {
		c.sched.SetScope(scope)
	}
	gen := c.sched.Generation() // before c.mu: the scheduler takes it in Offer
	c.mu.Lock()
	if !c.rescanPending {
		c.askGen = gen
	}
	if scope != nil {
		full = full || c.want != nil
		c.scope, c.want = scope, scope
	}
	c.rescanPending = true
	c.startCatchUp(gapReconcile)
	c.full = c.full || full
	c.mu.Unlock()
	select {
	case c.rescan <- struct{}{}:
	default:
	}
}

// startCatchUp marks a reconcile in progress. The caller holds c.mu.
func (c *wsCapture) startCatchUp(reason string) {
	c.complete.Store(0)
	c.catchGen++
	if c.catchReason == "" {
		c.catchReason, c.catchFrom = reason, time.Now().UnixMilli()
	}
}

func (c *wsCapture) currentScope() *capture.Scope {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scope
}

// rescanner gives the watcher the scopes that request put in force, one
// at a time and in order, and runs the scans they call for (P1-FR-04,
// issue #90). The scheduler has the scope already, so the events of the
// folders it brings in are kept; the watcher then watches those folders,
// and a scan of each subtree the new scope brings in finds what is there
// from before its watch. What the new scope takes out needs no scan: its
// watches and pending reads are dropped, and its earlier versions stay.
func (c *wsCapture) rescanner() {
	defer c.wg.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.rescan:
		}
		c.mu.Lock()
		next, full, asked, extra := c.want, c.full, c.askGen, c.extra
		c.want, c.full, c.extra = nil, false, nil
		c.rescanPending, c.rescanBusy = false, true
		c.mu.Unlock()
		var dirs []string
		var unwatched []capture.Work
		if next != nil {
			// The walk may give a folder its watch: what is below it is
			// read by the scan here (spec 2.2 step 3), which a barrier
			// waits for from before the watch, as for the unwatched loop.
			for _, d := range topmost(c.watcher.UnwatchedDirs()) {
				if next.Decide(d, true).Class == capture.InScope {
					c.sched.Expose(d)
					unwatched = append(unwatched, c.sched.TrackScanAt(d, 1))
				}
			}
			c.watcher.SetScope(next)
			if !full {
				dirs = gained(c.root, c.watched, next)
			}
			c.watched = next
		}
		// The objects there before their folders were watched, or before
		// the scope took them in.
		c.links.walk()
		scope := c.currentScope()
		// The folders whose mount changed (mountsChanged).
		for _, d := range extra {
			if scope.Decide(d, true).Class == capture.InScope {
				dirs = append(dirs, d)
			}
		}
		slices.Sort(dirs)
		dirs = topmost(slices.Compact(dirs))
		if full {
			dirs = []string{"."}
		}
		scans := make([]capture.Work, 0, len(dirs)+len(unwatched))
		for _, d := range dirs {
			scans = append(scans, c.sched.TrackScanAt(d, asked))
		}
		for _, w := range append(scans, unwatched...) {
			if c.ctx.Err() != nil {
				return
			}
			res, err := capture.Scan(c.root, scope, w.Path, c.table)
			c.noteShown(scope, res)
			if w.Path == "." && c.ingesting.Load() {
				c.ingest(&res, err)
			}
			c.sched.Scanned(w, res, err)
			c.nudge()
		}
		if len(dirs) > 0 {
			c.log.Info("rescanned", "dirs", len(dirs), "full", full)
		}
		c.mu.Lock()
		c.rescanBusy = false
		c.mu.Unlock()
	}
}

// ingest is the initial ingest (phase 1 section 5.3), from the walk res
// of the whole workspace: it takes the files the walk found new out of res
// and queues them by their Git class, the highest priority first. What
// stays in res, the changes of files stored already, is handled as by any
// scan. A walk that failed ends the ingest without recording it as done,
// and the next start runs it again. The files stored before a restart are
// in the table rebuilt from the store, so they are not new and not read
// again: the versions rows are the cursor of the ingest.
func (c *wsCapture) ingest(res *capture.ScanResult, err error) {
	if err != nil {
		c.ingesting.Store(false)
		return
	}
	class, err := capture.ClassifyIngest(c.ctx, c.root)
	if err != nil && c.ctx.Err() == nil {
		c.log.Warn("cannot ask Git: the initial ingest goes in path order", "err", err)
	}
	type file struct {
		capture.Change
		class capture.IngestClass
	}
	var files []file
	res.Changes = slices.DeleteFunc(res.Changes, func(ch capture.Change) bool {
		if ch.Kind != capture.ChangeCreated {
			return false
		}
		files = append(files, file{ch, class(ch.Path)})
		return true
	})
	// Stable: within a class, the path order of the walk stays.
	slices.SortStableFunc(files, func(a, b file) int { return cmp.Compare(a.class, b.class) })
	total := len(res.State)
	gone := c.sched.Stats().IngestGone
	for _, f := range files {
		if c.ctx.Err() != nil {
			return
		}
		// Deleted since the walk: there is nothing to read.
		if _, err := os.Lstat(filepath.Join(c.root, f.Path)); errors.Is(err, fs.ErrNotExist) {
			total--
			continue
		}
		if !c.sched.Ingest(f.Path, f.class, f.Stat) {
			total-- // the scope took it out since the walk
		}
	}
	c.nudge()
	c.mu.Lock()
	c.ingestTotal, c.ingestGone, c.ingestFed = total, gone, true
	c.mu.Unlock()
	c.log.Info("initial ingest queued", "files", total, "new", len(files))
}

// gained returns the subtrees that hold what next brings into scope and
// old kept out: each folder in scope under next and not under old, and
// each folder in scope under both that directly holds a file or link
// that only next keeps. A subtree below one listed is not listed. It
// walks only the folders in scope under both, without following links;
// a folder it cannot read is left out, as its scan could not read it
// either.
func gained(root string, old, next *capture.Scope) []string {
	fsys := os.DirFS(root)
	var out []string
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := fs.ReadDir(fsys, dir)
		if err != nil {
			return
		}
		var dirs, both []string
		for _, e := range entries {
			rel := path.Join(dir, e.Name())
			isDir := e.IsDir()
			was := old.Decide(rel, isDir).Class == capture.InScope
			is := next.Decide(rel, isDir).Class == capture.InScope
			switch {
			case is && !was && !isDir:
				out = append(out, dir) // its scan covers the folders below
				return
			case is && !was:
				dirs = append(dirs, rel)
			case is && isDir:
				both = append(both, rel)
			}
		}
		out = append(out, dirs...)
		for _, d := range both {
			walk(d)
		}
	}
	walk(".")
	return out
}

// Offer implements capture.Worker. It never blocks: when the queue is
// full the scheduler keeps the item and offers it again.
func (c *wsCapture) Offer(w capture.Work) bool {
	if w.Ingest {
		return c.offerIngest(w)
	}
	j := job{w: w}
	if w.Kind != capture.WorkScan {
		j.seq = c.seq.Add(1) // a refused item leaves a gap: seq is only monotonic
	}
	owed := w.Kind == capture.WorkTombstone || w.Kind == capture.WorkMissed
	if owed {
		c.mu.Lock()
		c.owed[j.seq] = owedMark{path: w.Path, at: w.LastEvent}
		c.mu.Unlock()
	}
	select {
	case c.work <- j:
		return true
	default:
		if owed {
			c.mu.Lock()
			delete(c.owed, j.seq)
			c.mu.Unlock()
		}
		return false
	}
}

// owedMark is a tombstone or missed marker handed over: its path, and the
// time of its change (capture.Work.LastEvent, zero when it gets the time
// it is stored).
type owedMark struct {
	path string
	at   time.Time
}

// oldestOwed returns the oldest change time of the tombstones and missed
// markers handed over and not given to the timeline yet; ok is false when
// there is none. The timeline writer waits for them (issue #167).
func (c *wsCapture) oldestOwed() (at time.Time, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.owed {
		if !m.at.IsZero() && (at.IsZero() || m.at.Before(at)) {
			at = m.at
		}
	}
	return at, !at.IsZero()
}

// offerIngest hands an initial ingest read to a free low-priority thread,
// where it runs at low priority and to the read rate limit (P1-FR-72). It
// never waits: with no thread free it refuses, and the scheduler offers
// the read again later. So ingest reads never take a capture worker, and
// live changes and barriers do not wait behind them (review of T1.5.4,
// finding 1).
func (c *wsCapture) offerIngest(w capture.Work) bool {
	c.poolMu.Lock()
	defer c.poolMu.Unlock()
	if c.poolClosed || !c.reg.res.low.takeOrWait(c.waiter) {
		return false
	}
	j := job{w: w, seq: c.seq.Add(1)}
	c.pooled.Add(1)
	c.reg.res.low.give(func() {
		defer c.pooled.Done()
		c.do(j)
		c.nudge()
	})
	return true
}

// hurry starts (on true) or ends the hurry of a barrier: while one runs,
// ingest reads are not paced.
func (c *wsCapture) hurry(on bool) {
	c.hurryMu.Lock()
	defer c.hurryMu.Unlock()
	switch {
	case on:
		if c.hurryN++; c.hurryN == 1 {
			close(c.hurryCh)
		}
	default:
		if c.hurryN--; c.hurryN == 0 {
			c.hurryCh = make(chan struct{})
		}
	}
}

// hurried returns a channel that is closed while a barrier runs.
func (c *wsCapture) hurried() <-chan struct{} {
	c.hurryMu.Lock()
	defer c.hurryMu.Unlock()
	return c.hurryCh
}

// nudge tells run that the scheduler's next deadline may have moved.
func (c *wsCapture) nudge() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// run hands the watcher's events to the scheduler and calls Advance at
// its deadlines, after every event received so far (Scheduler.Advance).
func (c *wsCapture) run() {
	defer c.wg.Done()
	events := c.watcher.Events()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		if d, ok := c.sched.NextDeadline(); ok {
			timer.Reset(time.Until(d))
		} else {
			timer.Stop()
		}
		select {
		case <-c.ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				events = nil
				c.watcherStopped()
				continue
			}
			c.event(ev)
		case <-timer.C:
			events = c.drain(events)
			c.sched.Advance()
		case <-c.wake:
		}
	}
}

// drain hands every event already in the channel to the scheduler. It
// returns nil once the channel is closed.
func (c *wsCapture) drain(events <-chan capture.Event) <-chan capture.Event {
	for events != nil {
		select {
		case ev, ok := <-events:
			if !ok {
				c.watcherStopped()
				return nil
			}
			c.event(ev)
		default:
			return events
		}
	}
	return nil
}

// watcherStopped handles the end of the event stream. Unless the capture
// stops, changes are no longer reported: the workspace is Unprotected.
func (c *wsCapture) watcherStopped() {
	if c.ctx.Err() != nil {
		return
	}
	c.watcherFailed.Store(true)
	c.endSyncs()
	c.log.Error("the watcher stopped: changes are not reported", "err", c.watcher.Err())
}

func (c *wsCapture) event(ev capture.Event) {
	if !ev.Dir && ev.Path != "" && c.restoreTemp(ev.Path) {
		return // the restore's own temporary file (T1.4.5)
	}
	switch ev.Op {
	case capture.OpSync:
		c.synced(ev.Cookie)
		return
	case capture.OpRootGone:
		c.log.Warn("the workspace root is gone", "root", c.root)
		c.rootGone.Store(true)
	case capture.OpOverflow:
		c.mu.Lock()
		c.overflows++
		c.startCatchUp(gapOverflow)
		c.mu.Unlock()
		c.log.Warn("events were lost (inotify queue overflow or a stale folder rename): the workspace is scanned again")
	}
	c.timeline.event(ev, time.Now())
	c.links.event(ev)
	c.sched.Event(ev)
}

// worker carries out work items until the capture stops.
func (c *wsCapture) worker() {
	defer c.wg.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case j := <-c.work:
			c.do(j)
			c.nudge()
		}
	}
}

func (c *wsCapture) do(j job) {
	w := j.w
	// Taken before the work starts: a scan covers the overflows that came
	// before it.
	c.mu.Lock()
	overflows := c.overflows
	c.mu.Unlock()
	if c.reg.holdWork != nil {
		c.reg.holdWork(c.ctx, w)
	}
	switch w.Kind {
	case capture.WorkScan:
		scope := c.currentScope()
		res, err := capture.Scan(c.root, scope, w.Path, c.table)
		c.noteShown(scope, res)
		c.sched.Scanned(w, res, err)
		if w.Path == "." && w.Version == 0 {
			c.mu.Lock()
			c.overflowDone = max(c.overflowDone, overflows)
			c.mu.Unlock()
		}
	case capture.WorkRead:
		// An ingest read runs here on a low-priority thread (offerIngest).
		c.sched.Complete(w, c.read(j))
	case capture.WorkRename:
		c.sched.Complete(w, c.rename(j))
	case capture.WorkTombstone:
		// Its delete or move away was received then, a folder scan found
		// it gone then, or it is the source of a rename with that time:
		// both rows of the rename get one time.
		at := time.Now()
		if !w.LastEvent.IsZero() {
			at = w.LastEvent
		}
		c.mark(j, store.VersionTombstone, at)
	case capture.WorkMissed:
		c.mark(j, store.VersionMissed, w.LastEvent)
	}
}

// changed is the outcome of a read to try again: the file changed during
// the read, or the read or its commit failed.
var changed = capture.Result{Outcome: capture.OutcomeChanged}

// storeFailed is the outcome of a read or rename whose write to the store
// failed: it is tried again until the path is stored.
func storeFailed(err error) capture.Result {
	return capture.Result{Outcome: capture.OutcomeStoreFailed, DiskFull: diskIsFull(err)}
}

// read reads the file or link of a WorkRead and stores it as a new
// version. A file whose ctime is less than youngAge before the read
// started is young: its version is marked and the result asks for a
// second read (issue #74). A second read stores a new version only if the
// content changed, and clears the mark otherwise. So does the first read
// of a path whose version was found young at the start, if the stat is
// also the stored one (unchanged).
// A path out of the scope in force is not read: the scheduler offered it
// before a scope change took it out (issue #103), and it ends the read as
// one whose stat changed by releasing the path. So does a read that has not
// started when the workspace is paused.
func (c *wsCapture) read(j job) capture.Result {
	w := j.w
	scope := c.currentScope()
	if c.pausedAt.Load() > 0 || scope.Decide(w.Path, false).Class != capture.InScope {
		return changed
	}
	if c.restoreTemp(w.Path) { // a scan found it (T1.4.5)
		return capture.Result{Outcome: capture.OutcomeNotFile}
	}
	// The exact name: os.Lstat ignores case on APFS (issue #243).
	st, _, err := capture.LstatBorn(c.root, w.Path)
	if err != nil {
		st = capture.Stat{}
	}
	// A file on a mount made since the last poll of the mount table is not
	// the one at this path (issue #71): the poll applies the mount, and the
	// read is tried again.
	hidden := func() capture.Result {
		c.reg.pokeMounts()
		return changed
	}
	if scope.OnUnknownMount(c.root, w.Path) { // before its size is judged
		return hidden()
	}
	if c.over(w.Path, st) { // out of scope (spec 1.1): not read
		return capture.Result{Outcome: capture.OutcomeOverSize}
	}
	// Checked from the size before the read: content that grows past the
	// size refused during it is stored.
	if t := st.Mode & syscall.S_IFMT; (t == syscall.S_IFREG || t == syscall.S_IFLNK) && c.quotaRefuses(st.Size) {
		return capture.Result{Outcome: capture.OutcomeStoreFailed, Quota: true}
	}
	start := time.Now()
	var storeErr error
	// The store keeps what put stored from GC until it is released, at the
	// return: by then the version of this read committed, or there is none.
	var held [][32]byte
	defer c.storeLocked(j, func() {
		for _, id := range held {
			c.objs.Release(id)
		}
	})
	ctx := c.ctx
	if w.Ingest {
		ctx = store.WithLockRunner(ctx, c.reg.res.normal)
	}
	res, err := scope.ReadFile(c.root, w.Path, func(r io.Reader) ([32]byte, error) {
		// A file that grows past the limit during the read is not stored
		// whole: the read ends at the limit (review of T1.2.23, nit 6).
		r = &limitReader{r: r, left: c.maxBytes.Load()}
		if w.Ingest {
			r = c.reg.res.paced(c.ctx, r, c.hurried)
		}
		id, err := c.put(ctx, w.Path, r, &storeErr)
		if err == nil {
			held = append(held, id)
		}
		return id, err
	})
	// A mount of the scope may hide the path: a file or link that is not
	// there is then not deleted (spec 6.3).
	gone := func(o capture.Outcome) capture.Result {
		if e, ok := c.table.Lookup(w.Path); ok && scope.HidesKnown(w.Path, e.Version) {
			return capture.Result{Outcome: capture.OutcomeHidden}
		}
		return capture.Result{Outcome: o}
	}
	if err == nil && res.Status == capture.ReadNotRegular {
		// A symlink is recorded as its target (P1-FR-21). Anything else
		// (a FIFO, a socket, a device, a directory) is not a file in
		// scope (spec 1.1): no version of it is missed.
		if res.Stat.Mode&syscall.S_IFMT != syscall.S_IFLNK {
			return gone(capture.OutcomeNotFile)
		}
		var target string
		target, res, err = scope.ReadLink(c.root, w.Path)
		if err == nil && res.Status == capture.ReadDone {
			return c.commitRead(j, store.Write{Content: []byte(target), Version: c.version(store.VersionSymlink, j.seq, res.Stat)}, res.Stat, false)
		}
	}
	if err != nil {
		if c.ctx.Err() != nil { // the capture stops
			return changed
		}
		if errors.Is(err, errOverSize) {
			c.noteOverSize(w.Path, true)
			return capture.Result{Outcome: capture.OutcomeOverSize}
		}
		c.log.Error("read failed", "path", w.Path, "err", err)
		if storeErr != nil {
			c.noteStore(storeErr)
			return storeFailed(storeErr)
		}
		return changed
	}
	if res.Status == capture.ReadHidden { // mounted since the check above
		return hidden()
	}
	switch res.Status {
	case capture.ReadDone:
		if res.Stat.Mode&syscall.S_IFMT == syscall.S_IFREG && res.Stat.Size > c.maxBytes.Load() {
			// It grew over the limit after the lstat above: what put
			// stored is released, with no version.
			c.noteOverSize(w.Path, true)
			return capture.Result{Outcome: capture.OutcomeOverSize}
		}
	case capture.ReadVanished:
		return gone(capture.OutcomeVanished)
	case capture.ReadDenied:
		// The scheduler keeps it pending and lists it for barriers.
		c.log.Debug("read refused", "path", w.Path, "err", res.Err)
		return capture.Result{Outcome: capture.OutcomeChanged, Denied: true}
	case capture.ReadRacy:
		return capture.Result{Outcome: capture.OutcomeChanged, Racy: true}
	default: // ReadChanged
		return changed
	}
	obj := res.ID
	young := !w.Recheck && start.UnixNano()-res.Stat.CtimeNs < int64(youngAge)
	same := capture.Result{Outcome: capture.OutcomeDurable, Stat: res.Stat}
	if w.Recheck {
		v, ok, err := c.meta.Version(c.ctx, w.Version)
		if err == nil && ok && v.HasObject && v.Object == obj {
			c.storeLocked(j, func() { c.confirm(w.Version) })
			same.Version = w.Version
			return same
		}
		if err == nil && ok && c.otherFile(w.Path, v, res.Stat) {
			// The scheduler leaves it to the events of the replacement,
			// or has it read on an exposed path (T1.2.26).
			return capture.Result{Outcome: capture.OutcomeReplaced, Stat: res.Stat}
		}
	} else if prev, ok := c.unconfirmed(w.Path); ok && prev.object == obj && prev.stat == res.Stat {
		// Still young: the mark stays for the second read asked for.
		if !young {
			c.storeLocked(j, func() { c.confirm(prev.version) })
		}
		same.Version, same.Recheck = prev.version, young
		return same
	} else if id, ok := c.stored(w.Path, obj, res.Stat); ok {
		// It read again the file that the last version stored, after an
		// event during that read (issue #206): no version is new.
		if !young {
			c.storeLocked(j, func() { c.confirm(id) })
		}
		same.Version, same.Recheck = id, young
		return same
	}
	v := c.version(store.VersionContent, j.seq, res.Stat)
	v.Young = young
	return c.commitRead(j, store.Write{Object: &obj, Version: v}, res.Stat, young)
}

// otherFile says whether st, the stat of a second read of rel, is of
// another file than v, the version its first read stored: another inode,
// or that inode with a birth time after v's ctime (ext4 gives a freed
// inode number again). With no birth time, a ctime before the birth time
// (the clock stepped back), or when the file at rel is no longer the one
// read, it counts as the same file, stored as before.
func (c *wsCapture) otherFile(rel string, v store.VersionRow, st capture.Stat) bool {
	if !v.Inode.Valid || !v.CtimeNS.Valid {
		return false
	}
	if st.Inode != uint64(v.Inode.Int64) {
		return true
	}
	cur, birth, err := capture.LstatBorn(c.root, rel)
	return err == nil && cur.Inode == st.Inode && birth != 0 && birth > v.CtimeNS.Int64 && cur.CtimeNs >= birth
}

// stored returns the last version of rel when it is of the file a read
// found with content obj and stat st: the same content, inode, mode, size
// and mtime as that version's row, and a ctime the same or later. Only the
// ctime may differ, as after a chmod to the same mode, which is no change
// (phase 1 section 5.4, IN_ATTRIB). The row is compared, not the table,
// whose stat a second read that found the same content moves without a
// new version (review of PR #217: a chmod to another mode). A tombstone or
// missed marker of rel handed over before this read, stored or not, is
// later than that version, so the read stores a version after it.
func (c *wsCapture) stored(rel string, obj [32]byte, st capture.Stat) (int64, bool) {
	e, ok := c.table.Lookup(rel)
	if !ok || e.Version == 0 || e.Earlier {
		return 0, false
	}
	v, ok, err := c.meta.Version(c.ctx, e.Version)
	if err != nil || !ok || v.Kind != store.VersionContent || !v.HasObject || v.Object != obj {
		return 0, false
	}
	same := func(n sql.NullInt64, x int64) bool { return n.Valid && n.Int64 == x }
	if !same(v.Inode, int64(st.Inode)) || !same(v.Mode, int64(st.Mode)) || !same(v.Size, st.Size) ||
		!same(v.MtimeNS, st.MtimeNs) || !v.CtimeNS.Valid || v.CtimeNS.Int64 > st.CtimeNs {
		return 0, false
	}
	// The marks handed over first: one leaves owed only once it is stored.
	c.mu.Lock()
	owed := false
	for _, m := range c.owed {
		owed = owed || m.path == rel
	}
	c.mu.Unlock()
	if owed {
		return 0, false
	}
	if newer, err := c.meta.NewerVersion(c.ctx, e.Version); err != nil || newer {
		return 0, false
	}
	return e.Version, true
}

func (c *wsCapture) unconfirmed(rel string) (unconfirmed, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	u, ok := c.young[rel]
	return u, ok
}

// confirm clears the young mark of the version id with the next group
// commit, which is not waited for: a mark that stays costs one more read
// after the next start.
func (c *wsCapture) confirm(id int64) {
	if _, err := c.commit.Submit(c.ctx, store.Write{Confirm: id}); err != nil {
		c.log.Debug("cannot confirm a version", "version", id, "err", err)
	}
}

// put stores the content r under ctx. It sets storeErr when the store,
// not r, failed.
func (c *wsCapture) put(ctx context.Context, rel string, r io.Reader, storeErr *error) ([32]byte, error) {
	if c.reg.failPut != nil {
		if err := c.reg.failPut(rel); err != nil {
			*storeErr = err
			return [32]byte{}, err
		}
	}
	in := &sourceReader{r: r}
	id, err := c.objs.PutReader(ctx, in)
	if in.err == nil {
		*storeErr = err
	}
	return id, err
}

// sourceReader keeps the error of the content that put reads.
type sourceReader struct {
	r   io.Reader
	err error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

// storeLocked runs f, which takes a store lock, at the normal priority
// when j is an ingest read: those run on a low-priority pool thread
// (offerIngest), and a writer waiting for the lock must not wait for a
// starved thread (review of T1.5.4). The read and encoding of the content
// stay at low priority (put, store.WithLockRunner).
func (c *wsCapture) storeLocked(j job, f func()) {
	if j.w.Ingest {
		c.reg.res.normal(f)
		return
	}
	f()
}

// commitRead stores the version of a read and returns its outcome.
func (c *wsCapture) commitRead(j job, w store.Write, st capture.Stat, young bool) capture.Result {
	if w.Version != nil {
		w.Version.NoEvent = noEvent(j.w)
	}
	restoreID := c.restoreOf(j.w.Path, j.seq, &w)
	var p *store.Pending
	var err error
	c.storeLocked(j, func() {
		p, err = c.submit(j.w.Path, w)
		if err == nil {
			// Few reads wait for a commit at once, so the group window,
			// sized for many writers, would cost each file its whole
			// length (P1-NFR-02, P1-NFR-03). Its error, if any, reaches
			// p.Wait.
			_ = c.commit.Flush()
		}
	})
	var done store.Committed
	if err == nil {
		done, err = p.Wait(context.Background())
		c.knownPath(j.w.Path, done.PathID)
	}
	c.noteStore(err)
	if err != nil {
		c.log.Error("storing a version failed", "path", j.w.Path, "err", err)
		return storeFailed(err)
	}
	c.timeline.add(store.Change{VersionID: done.VersionID, Seq: j.seq, Path: j.w.Path, AtMS: changedAt(j.w, time.Now()),
		RestoreID: restoreID, NoEvent: noEvent(j.w)})
	return capture.Result{Outcome: capture.OutcomeDurable, Stat: st, Version: done.VersionID, Recheck: young}
}

// rename records the rename of w.From to w.Path: w.Path gets a version
// with the object of w.Version, the last durable version of w.From. The
// scheduler queues the tombstone of w.From once this is stored, unless a
// file was made at w.From again by then (phase 1 section 5.4, "Rename
// away"), with the time of this version (Result.At), so both rows fall in
// one action. If the version does not commit, the scheduler reads w.Path
// again and queues the tombstone (Scheduler.Complete).
func (c *wsCapture) rename(j job) capture.Result {
	w := j.w
	src, ok, err := c.meta.Version(c.ctx, w.Version)
	if err == nil && (!ok || !src.HasObject) {
		err = fmt.Errorf("version %d has no object", w.Version)
	}
	if err != nil {
		c.log.Error("rename: cannot read the source version", "from", w.From, "to", w.Path, "err", err)
		return changed
	}
	// The time the rename was received, however late it is handled (issue
	// #167).
	at := changedAt(w, time.Now())
	toW := store.Write{Object: &src.Object, Version: &store.Version{
		Seq: j.seq, Kind: src.Kind, Size: src.Size, Mode: src.Mode, MtimeNS: src.MtimeNS, CapturedAtMS: at}}
	toRestore := c.restoreOf(w.Path, j.seq, &toW)
	to, err := c.submit(w.Path, toW)
	var done store.Committed
	if err == nil {
		done, err = to.Wait(context.Background())
		c.knownPath(w.Path, done.PathID)
	}
	c.noteStore(err)
	if err != nil {
		c.log.Error("rename: storing the new path failed", "from", w.From, "to", w.Path, "err", err)
		return storeFailed(err)
	}
	c.timeline.add(store.Change{VersionID: done.VersionID, Seq: j.seq, Path: w.Path, AtMS: at, RestoreID: toRestore})
	return capture.Result{Outcome: capture.OutcomeDurable, Version: done.VersionID, At: time.UnixMilli(at)}
}

// mark stores a tombstone or a missed marker. It returns once the row is
// submitted, without waiting for its group commit, so that many deletions
// share commits and do not hold the workers (first review of PR #120);
// with marksInFlight of them not handled it waits for one. The path stays
// in owed until marked has handled the outcome. The row's seq, not the
// time of its commit, orders it among the versions of its path.
func (c *wsCapture) mark(j job, kind int64, at time.Time) {
	found := noEvent(j.w)
	scanned := found && kind == store.VersionTombstone && c.countScanDeletes()
	c.marks <- struct{}{}
	mw := store.Write{Version: &store.Version{Seq: j.seq, Kind: kind, CapturedAtMS: at.UnixMilli(), NoEvent: found}}
	restoreID := c.restoreOf(j.w.Path, j.seq, &mw)
	p, err := c.submit(j.w.Path, mw)
	if err != nil {
		c.marked(j, kind, at, err)
		return
	}
	c.wg.Add(1) // the caller is counted in wg, so it cannot be at zero
	go func() {
		defer c.wg.Done()
		done, err := p.Wait(context.Background())
		c.knownPath(j.w.Path, done.PathID)
		if err == nil {
			if scanned {
				c.timeline.scanDelete(done.VersionID)
			}
			c.timeline.add(store.Change{VersionID: done.VersionID, Seq: j.seq, Path: j.w.Path, AtMS: at.UnixMilli(),
				RestoreID: restoreID, NoEvent: found})
		}
		c.marked(j, kind, at, err)
	}()
}

// countScanDeletes reports whether the tombstones a reconcile scan writes
// now count toward the risk of their action (T1.3.4). Those of the first
// reconcile of a capture started by a resume do not: the files went while
// paused, and the paused writer checked their deletes already.
func (c *wsCapture) countScanDeletes() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.resumeScan || c.catchGen != 1 || c.catchReason == ""
}

// marked handles the end of a mark. One that cannot be stored is logged
// and gets a gap record.
func (c *wsCapture) marked(j job, kind int64, at time.Time, err error) {
	c.noteMark(err)
	if err != nil {
		c.markFailed.Add(1)
		c.log.Error("storing a marker failed", "path", j.w.Path, "kind", kind, "err", err)
		c.addGap(store.Gap{FromMS: at.UnixMilli(), ToMS: time.Now().UnixMilli(), Scope: j.w.Path, Reason: gapUnrecorded})
	}
	c.mu.Lock()
	delete(c.owed, j.seq)
	c.mu.Unlock()
	<-c.marks
}

// version is the versions row of content read with the stat st.
func (c *wsCapture) version(kind, seq int64, st capture.Stat) *store.Version {
	n := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	return &store.Version{Seq: seq, Kind: kind, CapturedAtMS: time.Now().UnixMilli(),
		Size: n(st.Size), Mode: n(int64(st.Mode)), MtimeNS: n(st.MtimeNs),
		CtimeNS: n(st.CtimeNs), Inode: n(int64(st.Inode))}
}

// submit gives w's version the paths row of rel and submits it. The row
// of a path not known yet is found or made by the group's transaction, not
// by one of its own: the markers of many temporary files share commits,
// and a barrier does not wait for a transaction per file.
func (c *wsCapture) submit(rel string, w store.Write) (*store.Pending, error) {
	c.mu.Lock()
	if id, ok := c.paths[rel]; ok {
		w.Version.PathID = id
	} else {
		w.Version.Rel = rel
	}
	delete(c.young, rel) // a new version replaces the young one
	c.mu.Unlock()
	return c.commit.Submit(c.ctx, w)
}

// knownPath records the paths row id of rel, from a committed version.
func (c *wsCapture) knownPath(rel string, id int64) {
	if id == 0 {
		return
	}
	c.mu.Lock()
	c.paths[rel] = id
	c.mu.Unlock()
}

// captureRegistered starts the capture of the registered workspace id,
// or, when it runs, applies a changed protect_secrets: the scope is
// rebuilt and the whole workspace scanned again (P1-FR-04). A capture
// that cannot start is logged; the workspace stays registered. The
// caller holds r.mu.
func (r *registry) captureRegistered(ctx context.Context, id string) {
	st, rerr := r.stateLocked(ctx, id)
	if rerr != nil {
		r.log.Error("capture not started: cannot load the workspace state", "workspace_id", id, "err", rerr.Message)
		return
	}
	if c := r.captures[id]; c != nil {
		if c.protectSecrets != st.protectSecrets {
			c.protectSecrets = st.protectSecrets
			c.request(st.scope, true)
		}
		return
	}
	if r.captureErrs == nil {
		r.captureErrs = map[string]error{}
	}
	// A capture of a denied folder would see nothing, or hang on an open.
	limit := listTimeout
	if r.starting {
		limit = startListTimeout
	}
	if r.listRoot != nil && r.access.denied(r.listRoot, st.root, limit) {
		r.captureErrs[id] = errFolderDenied
		r.log.Warn("capture not started: the folder cannot be read", "workspace_id", id, "root", st.root)
		r.awaitAccess(id, st.root)
		return
	}
	c, err := r.startCapture(ctx, id, st)
	r.captureErrs[id] = err
	if err != nil {
		r.log.Error("capture not started", "workspace_id", id, "root", st.root, "err", err)
		return
	}
	if r.captures == nil {
		r.captures = map[string]*wsCapture{}
	}
	r.captures[id] = c
	r.watchMounts()
}

// scopeChanged applies the scope of next to the running capture of
// workspace id when its exclude, protect_secrets or protectGitDir differ
// from cur: the subtrees it brings into scope are scanned (issue #90). A
// higher maxFileSizeMiB scans the whole workspace (T1.2.23). The caller
// holds r.mu.
func (r *registry) scopeChanged(id string, cur, next *wsState) {
	c := r.captures[id]
	if c != nil {
		c.mu.Lock()
		c.quotaGiB, c.protectGitDir = next.settings.QuotaGiB, next.settings.ProtectGitDir
		c.retentionDays = next.settings.RetentionDays
		c.risky = riskLimits{minDeleted: next.settings.RiskyMinDeletedFiles, minChangedMiB: next.settings.RiskyMinChangedMiB}
		c.mu.Unlock()
		// A lower limit applies to the next read; the status takes the
		// stored files now over it at once (checkOverSize).
		c.maxBytes.Store(next.settings.MaxFileSizeMiB << 20)
		c.stale.Store(true)
	}
	// A higher limit brings into scope files that were over the old one:
	// a scan of the whole workspace reads them. Their table entry holds
	// their last durable stat, or none, so the scan finds them changed.
	raised := next.settings.MaxFileSizeMiB > cur.settings.MaxFileSizeMiB
	if c == nil || cur.protectSecrets == next.protectSecrets && cur.settings.ProtectGitDir == next.settings.ProtectGitDir &&
		slices.Equal(cur.settings.Exclude, next.settings.Exclude) {
		if c != nil && raised {
			c.request(nil, true)
		}
		return
	}
	c.protectSecrets = next.protectSecrets
	c.request(next.scope, raised)
}

// stopCapture stops the capture of workspace id, if it runs. The caller
// holds r.mu.
func (r *registry) stopCapture(id string) {
	if c := r.captures[id]; c != nil {
		delete(r.captures, id)
		c.stop(time.Now().Add(drainBound))
	}
}

// stop stops the capture of every workspace, as the daemon stops. They
// stop at once, so one drain bound covers them all.
func (r *registry) stop() {
	r.mu.Lock()
	r.stopping = true
	r.stopMounts()
	r.stopCaptures()
	r.mu.Unlock()
	r.fillCancel()
	r.fills.Wait()
	r.res.stopMemory()
}

// stopCaptures stops every running capture at once, so one drain bound
// covers them all, and returns their workspace ids. The caller holds r.mu.
func (r *registry) stopCaptures() []string {
	deadline := time.Now().Add(drainBound)
	var wg sync.WaitGroup
	var ids []string
	for id, c := range r.captures {
		delete(r.captures, id)
		ids = append(ids, id)
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.stop(deadline)
		}()
	}
	wg.Wait()
	return ids
}

// fullScan is one periodic scan of the whole workspace, which finds what
// was written to files that stay open (T1.10.2). It is no reconcile: the
// state stays Protected. While the walk of the initial ingest is not queued
// yet, the new files are left to it.
func (c *wsCapture) fullScan() {
	if c.stopped() {
		return
	}
	scope := c.currentScope()
	// Read before the walk: once the ingest is queued, the table has its
	// files, and a file new to it was made since the ingest's walk.
	c.mu.Lock()
	queued := c.ingestFed
	c.mu.Unlock()
	w := c.sched.TrackScan(".")
	res, err := capture.Scan(c.root, scope, ".", c.table)
	c.noteShown(scope, res)
	if c.ingesting.Load() && !queued {
		res.Changes = slices.DeleteFunc(res.Changes, func(ch capture.Change) bool { return ch.Kind == capture.ChangeCreated })
	}
	if c.reg.holdFullScan != nil {
		c.reg.holdFullScan()
	}
	c.sched.Scanned(w, res, err)
	c.nudge()
}
