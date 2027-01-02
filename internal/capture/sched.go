//go:build linux

// This file holds the capture scheduler (T1.2.6, phase 1 sections 5.2,
// 5.4 and 5.5, spec sections 2.1 and 5): it turns watcher events, scan
// candidates and ingest paths into work items for the reader and the
// write path, drives the Path State Table through the states of section
// 5.2, pairs renames and applies back-pressure.

package capture

import (
	"cmp"
	"container/heap"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// WorkKind is the kind of a Work item.
type WorkKind uint8

const (
	// WorkRead asks for the content of Path to be read and stored as a
	// new version (T1.2.7). It is reported back with Complete.
	WorkRead WorkKind = iota + 1
	// WorkTombstone records that Path was deleted: a tombstone version
	// that points back to Version, the last durable version (P1-FR-14).
	WorkTombstone
	// WorkRename records the rename of From to Path (P1-FR-16): Path
	// gets a content version with the object of Version, the last
	// durable version of From. Nothing is read. It is reported back with
	// Complete, with the id of the new version of Path. From gets its
	// tombstone as a WorkTombstone after that, unless a file was made at
	// From again by then (phase 1 section 5.4, "Rename away").
	WorkRename
	// WorkMissed records a missed-version marker for Path (P1-FR-15): a
	// change seen at LastEvent was not captured.
	WorkMissed
	// WorkScan asks for a reconcile scan of the subtree Path ("." for
	// the whole workspace), whose result comes back with Scanned. Every
	// scan the worker takes must be reported, with its error if it
	// failed: the next scan of a folder in scan mode waits for it.
	WorkScan
)

// String returns a stable id for the kind.
func (k WorkKind) String() string {
	switch k {
	case WorkRead:
		return "read"
	case WorkTombstone:
		return "tombstone"
	case WorkRename:
		return "rename"
	case WorkMissed:
		return "missed"
	case WorkScan:
		return "scan"
	}
	return fmt.Sprintf("work(%d)", int(k))
}

// Work is one item of work for the reader, the write path or the
// scanner.
type Work struct {
	Kind WorkKind
	// Path is the path to read, the deleted path, the new path of a
	// rename, the path of a missed marker or the directory to scan.
	Path string
	// From is the old path of a WorkRename.
	From string
	// Version is the last durable version a WorkTombstone points back
	// to, or whose object a WorkRename reuses. It is always the last
	// version of the path it names when the item is offered: work on a
	// path goes out in event order and waits for the uncommitted renames
	// on that path (see note).
	Version int64
	// LastEvent is the wall time of the last event seen on the path of
	// a WorkMissed. For a WorkRead of a change an event reported, it is
	// the time of the last event on the path, when the file changed, for
	// the timeline (T1.3.7), and for a change the scan a folder event
	// asked for found (a folder created, deleted, moved or chmodded, or in
	// scan mode), when the scan found it; it is zero for the read of a
	// change any other scan or the ingest found, and for a second read
	// (Recheck). For a WorkRename it is when the event that completed the
	// rename was received. For a WorkTombstone it is when the event that
	// took the file away was received (a delete, or a rename out of the
	// workspace or of the scope), when such a folder scan found the file
	// gone, or the time of the stored rename that took the file away
	// (Result.At), else zero (issue #167).
	LastEvent time.Time
	// Reconcile says that a scan found the change, not an event: the
	// version's source is reconcile (P1-FR-19).
	Reconcile bool
	// Recheck marks the second read of a young file (issue #74, see
	// RecheckDelay). Version is then the version the first read made: the
	// worker stores a new version only if the content it reads now has
	// another object id, and otherwise reports Version back as durable.
	// The worker never asks for a second read of a second read.
	Recheck bool
	// Ingest marks a read of the initial ingest (phase 1 section 5.3),
	// which the worker may keep few of queued, so a live change does not
	// wait behind them.
	Ingest bool
	// Scan identifies a scan whose result the scheduler waits for, so
	// that Scanned knows which one reports.
	Scan int64
}

// Worker carries out work items.
type Worker interface {
	// Offer hands w over. It returns false when the worker cannot take
	// more work now: the scheduler keeps w and offers it again on a
	// later call, at the latest at NextDeadline. Offer runs with the
	// scheduler locked, so it must not block or call the scheduler.
	Offer(w Work) bool
}

// IngestClass is the priority class of a path of the initial ingest
// (phase 1 section 5.3).
type IngestClass uint8

const (
	// IngestUntracked is an untracked or ignored in-scope file.
	IngestUntracked IngestClass = iota + 1
	// IngestModified is a modified tracked file.
	IngestModified
	// IngestClean is a clean tracked file.
	IngestClean
)

// Outcome says how a WorkRead or WorkRename ended.
type Outcome uint8

const (
	// OutcomeDurable is content committed: Result.Version is the new
	// versions row and, for a read, Result.Stat the stat it was read
	// with.
	OutcomeDurable Outcome = iota + 1
	// OutcomeChanged is a read during which the stat changed (a torn
	// read, spec section 8).
	OutcomeChanged
	// OutcomeVanished is a read that found the file gone or replaced.
	OutcomeVanished
	// OutcomeNotFile is a read that found the path is not a file in
	// scope: a FIFO, a socket, a device or a directory (spec 1.1). No
	// version of an in-scope file was lost, so it records no missed
	// marker (spec 2.1).
	OutcomeNotFile
	// OutcomeStoreFailed is content read but not stored: a write to the
	// store failed. The path is read again every storeRetry, without
	// using up tries, and counts in Stats.StoreFailed until it is stored,
	// deleted, moved (the new path takes it over) or out of scope. A
	// WorkRename with this outcome counts its target.
	OutcomeStoreFailed
	// OutcomeOverSize is a read that found a regular file over the
	// per-file limit (P1-FR-05, spec 1.1): it is out of scope and nothing
	// was stored. The path is clean again with its last durable stat, or
	// forgotten if it has none, as when the scope takes it out; it is
	// read again at its next change. It records no missed marker, unless
	// another file took the place of the one the read was for during the
	// read (the read may have found that one).
	OutcomeOverSize
	// OutcomeHidden is a read that found no file where a mount hides the
	// path (Scope.HidesKnown): the path is clean again with its last
	// durable stat, as when the scope takes it out, and it gets no
	// tombstone and no missed marker (spec 6.3). One whose delete came
	// during the read was deleted, and ends as OutcomeVanished does.
	OutcomeHidden
	// OutcomeReplaced is a second read (Work.Recheck) that read another
	// file than the one its first read stored: another inode, or that
	// inode born after the first read's ctime. Nothing was stored
	// (T1.2.26).
	OutcomeReplaced
)

// Result is what Complete reports.
type Result struct {
	Outcome Outcome
	Stat    Stat
	Version int64
	// Recheck, on a durable read, says the file is young: its ctime is
	// less than RecheckDelay before the read started. The scheduler then
	// reads it once more RecheckDelay after this read (issue #74).
	Recheck bool
	// DiskFull, with OutcomeStoreFailed, says the store's disk is full.
	DiskFull bool
	// Quota, with OutcomeStoreFailed, says the quota policy refused the
	// content (spec section 5): nothing was written. The path leaves the
	// queue and keeps its table entry (owner decision Q2 of 2026-12-26),
	// less the stat of the ingest walk when no version of it is stored:
	// it is not retried, QuotaRefused lists it and Stats.StoreFailedQuota
	// counts it until it is stored, deleted, moved (the new path carries
	// it) or out of scope. A new change of it reads it again, and the
	// reconcile scan that the end of the refusal starts finds it changed.
	// A refused change counts as missed at a stop and when its file is
	// deleted or replaced.
	Quota bool
	// Denied, with OutcomeChanged, says the read was refused: the file
	// is unreadable and adds no lag sample (Stats.Slow). The path stays
	// pending until a read succeeds, or it is deleted or leaves scope
	// (spec 2.2), and Denied lists it.
	Denied bool
	// Racy, with OutcomeChanged, says nothing was read because the file
	// changed in the current tick (spec section 8).
	Racy bool
	// At, on a durable WorkRename, is the time its version was stamped
	// with. The source's tombstone takes it as its LastEvent, so the two
	// rows of the rename have one time and fall in one action (phase 1
	// section 5.6; review of the rename-away fix, should-fix 2).
	At time.Time
}

// storeFail is why a path is not stored (Scheduler.unstored).
type storeFail uint8

const (
	failWrite    storeFail = iota // a write to the store failed
	failDiskFull                  // the store's disk is full
)

// failOf returns why the content of r, an OutcomeStoreFailed, is not
// stored.
func failOf(r Result) storeFail {
	if r.DiskFull {
		return failDiskFull
	}
	return failWrite
}

// RecheckDelay is N of the young-file second read (issue #74 option (b),
// owner decision of 2026-12-25; provisional, the owner can override it).
// A read whose file changed less than N before the read started is read
// once more N after that read, in every mode, and a changed object id
// becomes a new version: a same-size write in place that spans the first
// read and ends within N is so captured in its final form, also where no
// event or scan would see it. A write that lasts longer than N is still
// missed (spec section 8).
const RecheckDelay = 2 * time.Second

// The timing of section 5.2 and 5.4 and the bounds of section 5.5.
const (
	// settleDelay is the wait after the last event on a path before it
	// is read (spec 2.1).
	settleDelay = 150 * time.Millisecond
	// closeWriteSettle is the settle delay after IN_CLOSE_WRITE.
	closeWriteSettle = 50 * time.Millisecond
	// deleteGrace is the wait after a directory delete before its
	// subtree is scanned for files without their own delete event.
	deleteGrace = 200 * time.Millisecond
	// quietDelay is how long an unstable path must see no event before
	// it is read again.
	quietDelay = 2 * time.Second
	// storeRetry is how soon a path whose write to the store failed is
	// read again.
	storeRetry = 2 * time.Second
	// tornReads is the number of reads with a changing stat after which
	// a path is unstable.
	tornReads = 3
	// lowPaths and maxPendingBytes are the low bound of the live queue:
	// above either, low-priority work (the initial ingest) pauses and
	// folders in scan mode wait for their scan.
	lowPaths        = 10_000
	maxPendingBytes = 256 << 20
	// highPaths is the high bound: above it, the folders with the most
	// pending paths switch to scan mode. Scan candidates do not count.
	highPaths = 50_000
	// coarseTick is at least one tick of the coarse clock, the wait
	// before a racy read that a barrier waits for is tried again.
	coarseTick = 10 * time.Millisecond
	// retryDelay is how soon NextDeadline asks to offer refused work
	// again, so it comes back without a new event and without a busy
	// loop while the worker is full.
	retryDelay = 10 * time.Millisecond
	// scanRetryMin and scanRetryMax bound the wait before a failed scan
	// of a folder in scan mode is offered again: 1 s after the first
	// failure, doubling, at most 30 s, the period of the reconcile scan
	// (spec 6.2). There is no timeout: a scan is offered again only
	// after the one out reported, so a slow scan walks once.
	scanRetryMin = time.Second
	scanRetryMax = 30 * time.Second
)

// prio is a read queue, in the order the queues are served.
type prio uint8

const (
	// prioBarrier holds the changes a barrier waits for (spec 2.2): they
	// go ahead of the queue and do not count toward its bounds.
	prioBarrier prio = iota
	// prioLive holds the changes of steady-state capture: watcher
	// events and scan candidates.
	prioLive
	prioUntracked
	prioModified
	prioClean
	numPrio
)

// item is a path with a change waiting to be read: dirty, or unstable
// and waiting to be quiet.
type item struct {
	path  string
	prio  prio
	state PathState // PathDirty or PathUnstable
	// due is the settle deadline (or the end of the quiet period) on the
	// scheduler's clock.
	due time.Duration
	// last is the wall time of the last event on the path, or the time
	// a scan or the ingest queued it: the time of a missed marker.
	last      time.Time
	tries     int   // reads in a row whose stat changed
	size      int64 // last known size, for the pending bytes
	reconcile bool
	// tried says the reads of the change ran out of tries (tornReads):
	// it is still retried, and no longer counts as reconciling.
	tried bool
	// since is the time of the first event that no durable version
	// covers, zero when no event waits: the age of the path's waiting
	// lag sample (Stats.Slow). denied says the last read was refused: an
	// unreadable file adds no sample.
	since  time.Time
	denied bool
	// subtree says the scan of a folder below the root found the change:
	// a scan that an event on the folder asked for (created, deleted,
	// moved, its mode changed) or a scan-mode scan, not the reconcile
	// scan of the whole root nor a scan the caller runs (a scope change,
	// a folder with no watch, a barrier). Its read takes last as when the
	// file changed (Work.LastEvent).
	subtree bool
	ready   bool // in the ready queue of its prio, else in the timer heap
	index   int
	// base is the queue a prioBarrier item goes back to once no barrier
	// waits for it.
	base prio
	// stored says the item reads again for a second read of a young file
	// that ended changed (racy or torn) on a trusted path (finish): the
	// first read stored the content, so its file deleted or renamed over
	// before an event or a scan finds a change loses nothing (lostUnread,
	// T1.2.26).
	stored bool
	// kept says the item counts in Scheduler.kept.
	kept bool
}

// itemHeap orders items by due time, then by path.
type itemHeap []*item

func (h itemHeap) Len() int { return len(h) }
func (h itemHeap) Less(i, j int) bool {
	if h[i].due != h[j].due {
		return h[i].due < h[j].due
	}
	return h[i].path < h[j].path
}
func (h itemHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *itemHeap) Push(x any) {
	it := x.(*item)
	it.index = len(*h)
	*h = append(*h, it)
}
func (h *itemHeap) Pop() any {
	old := *h
	it := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return it
}

// flight is a path being read.
type flight struct {
	version   int64 // the last durable version when the read started
	last      time.Time
	tries     int
	reconcile bool
	tried     bool // as item.tried
	// event is the last event the read covers, zero when no event caused
	// it, since and denied are as
	// item.since and item.denied when it started, and next is the first
	// event after it started.
	event, since, next time.Time
	denied             bool
	// dirtied says a change came during the read, gone that the path
	// was deleted or moved away after its last change. moved says it was
	// renamed to an in-scope path, which is read: its content is not
	// lost, so it gets no missed marker.
	dirtied, gone, moved bool
	// byScan says a scan, not an event, dirtied the path or found it
	// gone: the re-read or the tombstone is reconcile work (P1-FR-19).
	byScan bool
	// scanned says that only scans dirtied the path, each finding the file
	// with the stat seen, which lstat still gave when the scan reported: a
	// read that ends durable with seen read what they found (covered).
	scanned bool
	seen    Stat
	// subtree is item.subtree when the read started; a read tried again
	// keeps it. goneFound is the found time of deleted, or when the file
	// was moved away: the LastEvent of its tombstone.
	subtree   bool
	goneFound time.Time
	// recheck marks the second read of a young file, and young is the
	// change that read is for (debt.young).
	recheck bool
	young   int64
	// stored is item.stored of the read again of such a second read: it
	// counts as that second read for what it finds (finish, T1.2.26).
	stored bool
	// lost is the time of the change the read was for, set when the file
	// was deleted or renamed over during the read: if the read then finds
	// no file in scope (OutcomeNotFile), or reads a file that took the
	// place of its own (over), that change was never read and gets a
	// missed marker. missed are the times of the changes that came during
	// the read, each of a file that was then deleted, renamed over or
	// moved away: each is a content lost and gets a marker of its own
	// (T1.2.20).
	lost   time.Time
	missed []time.Time
	// over and overCtime are the inode and ctime that lstat found at the
	// path once its file was gone, when a rename over it was first handled
	// during the read (T1.2.18) or, after a delete, when a file was made
	// there (T1.2.20); over is 0 if none. A durable read of that inode
	// with a ctime not before overCtime read a file that took the place of
	// its own, so the change it was for was never read. The ctime tells a
	// new file that ext4 gave the old inode number; with an equal ctime
	// the read counts as one of the new file.
	over      uint64
	overCtime int64
	// from is the moved-from, still waiting for its moved-to, that took the
	// file away while the read was out (detachMoved), nil if none or once
	// it ended: a read reported before it ends is judged when it ends
	// (half.finished).
	from *half
	// d is the record of the file being read (barrier.go), nil once the
	// read pays nothing: the scope took the file out, or its debts moved
	// to its new name. took is what the read went out for, and goneGen the
	// generation of a deletion or move away, which its tombstone inherits.
	d             *debt
	took, goneGen int64
}

// held is a known path taken out of the table when it was deleted or
// moved away, with its pending change if it had one.
type held struct {
	path  string
	entry Entry
	item  *item
	// raced is the Entry.Event of a version that a read stored of the
	// file made at path since (racedRead), 0 if none.
	raced int64
}

// half is one half of a rename waiting for the other.
type half struct {
	op      Op
	path    string
	dir     bool
	inScope bool
	at      time.Time
	expire  time.Duration
	// held are the known paths at or below a moved-from path; flown
	// the paths being read there, which the reader finishes; unstored
	// the paths there whose write failed (Scheduler.unstored), and
	// quotaRefused those whose content the quota refused
	// (Scheduler.quotaRefused).
	// clocks are the item.since of the paths there with a waiting sample.
	clocks       map[string]time.Time
	held         []held
	flown        []string
	unstored     map[string]storeFail
	quotaRefused map[string]time.Time
	// ingest holds the files of the initial ingest there that have no
	// durable version yet, with their classes (Scheduler.ingest).
	ingest map[string]IngestClass
	// denied are the paths there whose read was refused (Scheduler.denied),
	// and gen the oldest generation of the changes the half carries.
	denied map[string]bool
	gen    int64
	// recs are the debt records of the files there, which move with them.
	recs map[string]*debt
	// covered says, for a moved-to file, that a read of it went out for
	// an event after it, so ending it adds no change (pump).
	covered bool
	// finished are the reads of files there reported before the half ended
	// whose markers and tombstone wait for its end (settleFinished).
	finished []finished
}

// finished is a durable read of a file that a moved-from still waiting
// for its moved-to took away, whose file was not made again at its path
// as far as the scheduler heard (flight.over), reported before the half
// ended (review of T1.2.22). here says it read the file at its path
// (readHere), checked when it was reported, since that file may be gone
// by the time the half ends; whether that loses the change it went out
// for is told when the half ends: a rename inside the workspace takes the
// change to the new name, where it is read. missed are the markers finish
// found besides that one, gen their generation, and version, byScan and
// found the tombstone's.
type finished struct {
	path    string
	here    bool
	lost    time.Time
	missed  []time.Time
	gen     int64
	version int64
	byScan  bool
	found   time.Time
}

// scanReq is a scan waiting to be offered.
type scanReq struct {
	dir string
	due time.Duration
	// mode marks the scan of a folder in scan mode: it waits until the
	// live queue is at its low bound and until the folder has no scan
	// out, and carries a scan id. A folder in scan mode has at most one;
	// it has none only while its scan is out.
	mode bool
	// gen is the barrier generation that asked for the scan, and overflow
	// says an IN_Q_OVERFLOW did.
	gen      int64
	overflow bool
	// event says an event on the folder asked for the scan (created,
	// deleted, moved in, a moved-in pair): what it finds counts as that
	// event's change for the timeline (item.subtree).
	event bool
}

// outScan is a scan that was offered, or that its caller runs, and has
// not reported.
type outScan struct {
	id, gen  int64
	overflow bool
	event    bool // as scanReq.event
	// barrier marks the scan of a barrier, whose candidates are queued in
	// scan mode too.
	barrier bool
}

// modeDir is a folder in scan mode (spec 5): changes in its subtree may
// have been dropped by back-pressure, or missed by a scan that failed or
// could not read it. Its gap stays open until a scan of the folder that
// was offered after the folder last lost its reads reports the whole
// subtree without an error.
type modeDir struct {
	// valid is the lowest scan id that can end scan mode: the scans
	// offered before the folder last lost its reads, or before a scan
	// of it last failed outside scan mode, have lower ids.
	valid int64
	// scanning says a scan with a valid id was offered. Events in the
	// folder queue reads again from then on: any valid scan, run after
	// the offer, finds the changes dropped before it.
	scanning bool
	// fails counts the failed valid scans, for the retry wait.
	fails int
	// out is the id of the scan of the folder offered and not reported
	// yet, or 0: the next scan of the folder waits for its result, so
	// one walk of the folder runs at a time (issue #62).
	out int64
	// from is when the folder entered scan mode.
	from time.Time
	// gen is the oldest barrier generation of what the folder's scan has
	// to find.
	gen int64
}

// Scheduler schedules the capture of one workspace (phase 1 sections 5.2,
// 5.4 and 5.5). It takes watcher events (Event), scan results (Scanned)
// and ingest paths (Ingest), drives every path of the Path State Table
// through the states of section 5.2 and offers work items to a Worker in
// priority order: pending deletions (tombstones, renames and missed
// markers, which read nothing), then scans, then live changes, then the
// ingest classes (architecture section 3.1). The worker reports reads
// and renames back with Complete.
//
// The scheduler is the only writer of the states in the table. It
// stores dirty, unstable, reading and clean; durable and missed are
// passed through within one call (a committed read is clean at once, a
// missed path is clean or gone once its marker is queued).
//
// Time comes from an injected clock. Settle deadlines, the 100 ms rename
// pairing window, the 200 ms delete grace and the 2 s quiet period are
// acted on by Advance, which the caller runs at NextDeadline. The caller
// must hand every event it has already received to Event before it calls
// Advance, as the watcher drains the kernel queue before it gives up on
// a rename pair: otherwise a rename half could expire while its pair
// waits in the channel.
//
// A Scheduler is safe for use by several goroutines. Its methods hold
// its lock while they offer work, so Offer must not call it.
type Scheduler struct {
	root   string
	scope  *Scope
	table  *Table
	worker Worker
	now    func() time.Time
	// epoch is a moment before the scheduler was made: times on the
	// scheduler's clock are durations since it, so a deadline is never
	// zero, which the table reads as none.
	epoch time.Time
	lstat func(rel string) (Stat, error)
	// born is lstat with the birth time of rel in ns (statx
	// STATX_BTIME), 0 when the filesystem does not give one.
	born func(rel string) (Stat, int64, error)

	lowPaths, highPaths int
	maxBytes            int64

	mu sync.Mutex
	// ingestHeld says the initial ingest reads are not offered
	// (HoldIngest).
	ingestHeld bool
	pending    map[string]*item
	timers     itemHeap
	ready      [numPrio]itemHeap
	live       int // items of prioLive
	liveBytes  int64
	flights    map[string]*flight
	notes      []note
	scans      []scanReq
	halves     map[uint32]*half
	// aways holds, by source path, the tombstone of a stored rename that
	// waits renameAwayGrace for a new file there (renamedAway).
	aways map[string]away
	// reconciling counts the items of prioLive that are scan candidates.
	reconciling int
	// kept counts the items of prioLive that back-pressure keeps: not
	// scan candidates, of a path that is unstored or refused (mustKeep).
	kept  int
	modes map[string]*modeDir
	// scanID is the last id given to the scan of a folder in scan mode.
	scanID int64
	// committing maps each rename offered and not completed to the
	// placeholder version it gave its target, and busy counts those
	// renames per path, source and target.
	committing map[Work]committingRename
	busy       map[string]int
	// placeholder is the last placeholder version handed out.
	placeholder int64
	// rechecks are the second reads of young files (issue #74) not
	// offered yet, in due order: each is due RecheckDelay after the read
	// it checks, and reads end in clock order.
	rechecks []*recheckReq
	// pumped is the time of the last pump, which acted on all that was due
	// then, except the rename halves.
	pumped time.Duration
	// refused says the worker refused work in the last pump.
	refused bool
	closed  bool
	// lags are the times from the last event to the durable end of the
	// event reads of the last minute, oldest first (Stats).
	lags []lagSample
	// ended are the periods of scan mode not reported yet
	// (ScanModePeriods).
	ended []ScanModePeriod
	// unstored are the paths whose write to the store failed, with
	// why. Each has a pending read or one out, or
	// is the target of a rename to be offered.
	unstored map[string]storeFail
	// quotaRefused are the paths whose content the quota policy refused
	// (Result.Quota), with the last event of the change refused (zero for
	// one a scan found). They have no pending read for it.
	quotaRefused map[string]time.Time
	// ingest holds the paths handed to Ingest that have no durable
	// version yet, and ingestGone counts those that left the table before
	// they got one (Stats).
	ingest     map[string]IngestClass
	ingestGone int

	// The barrier state (barrier.go). gen is the generation of the
	// changes that come now, debts the records of the current files and
	// runs the barriers that run, by mark. stamp, when not 0, is the
	// generation of the work that is being handled, which what it makes
	// inherits.
	gen, stamp int64
	debts      map[string]*debt
	runs       map[int64]*run
	// past are the debts paid for files that are gone since.
	past      []paid
	outScans  []outScan
	scanToken int64
	// denied are the files whose last content read was refused, with the
	// time each was first refused.
	denied map[string]time.Time
	// watched says whether a folder has a live watch; nil for all.
	watched func(dir string) bool
}

// lagSample is the lag of one read, which ended at at.
type lagSample struct {
	at, lag time.Duration
}

// recheckReq is a second read waiting for its time. It goes out only if
// path is still clean at version: any later change makes a read of its
// own, which supersedes it.
type recheckReq struct {
	path    string
	version int64
	due     time.Duration
}

// note is a work item that reads nothing: a tombstone, a rename or a
// missed marker. Notes go out in event order per path: a note waits
// while an earlier note on one of its paths waits, or while a rename on
// one of them is offered and not committed (see pump).
//
// Until a rename commits, its target's entry holds a placeholder: a
// negative version that the rename's Complete replaces everywhere with
// the rename's own version. Since a note on the target waits for the
// rename, its version is real when it is offered.
type note struct {
	w Work
	// placeholder is the version a rename gave its target.
	placeholder int64
	gen         int64
}

// committingRename is what the scheduler keeps of an offered rename.
type committingRename struct {
	placeholder, gen int64
	// at is its Work.LastEvent, which the key of committing leaves out.
	at time.Time
}

// commitKey is the key of the rename w in committing.
func commitKey(w Work) Work {
	w.LastEvent = time.Time{}
	return w
}

// NewScheduler returns the scheduler of the workspace at root (an
// absolute path) with its scope and Path State Table. Work goes to
// worker.
func NewScheduler(root string, scope *Scope, table *Table, worker Worker) *Scheduler {
	return newScheduler(root, scope, table, worker, time.Now)
}

func newScheduler(root string, scope *Scope, table *Table, worker Worker, now func() time.Time) *Scheduler {
	s := &Scheduler{
		root: root, scope: scope, table: table, worker: worker, now: now,
		epoch:    now().Add(-time.Second),
		lowPaths: lowPaths, highPaths: highPaths, maxBytes: maxPendingBytes,
		pending:      map[string]*item{},
		flights:      map[string]*flight{},
		halves:       map[uint32]*half{},
		aways:        map[string]away{},
		modes:        map[string]*modeDir{},
		unstored:     map[string]storeFail{},
		quotaRefused: map[string]time.Time{},
		ingest:       map[string]IngestClass{},

		committing: map[Work]committingRename{},
		busy:       map[string]int{},
		gen:        1,
		debts:      map[string]*debt{},
		runs:       map[int64]*run{},
		denied:     map[string]time.Time{},
	}
	s.lstat = s.lstatBeneath
	s.born = s.lstatBorn
	return s
}

func (s *Scheduler) clock(t time.Time) time.Duration { return t.Sub(s.epoch) }

func (s *Scheduler) inScope(p string, dir bool) bool {
	return s.scope.Decide(p, dir).Class == InScope
}

// Event handles one watcher event, following the table of section 5.4.
// Events on paths out of scope are dropped.
func (s *Scheduler) Event(e Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	now := s.now()
	held, made := s.aways[e.Path]
	made = made && !e.Dir && e.Op == OpCreate
	if made {
		delete(s.aways, e.Path)
	}
	switch {
	case len(s.aways) == 0:
	case e.Path == "" || e.Op == OpOverflow || e.Op == OpRootGone:
		s.awayEnds(all)
	case e.Dir:
		s.awayEnds(func(p string) bool { return inSubtree(p, e.Path) })
	default:
		if a, ok := s.aways[e.Path]; ok {
			delete(s.aways, e.Path)
			s.notes = slices.Insert(s.notes, 0, a.n)
		}
	}
	switch {
	case e.Op == OpOverflow:
		// The gap is the status engine's (T1.2.12).
		s.overflowed()
		// The second reads that wait and the reads out may cover a write
		// whose end event was lost (spec 2.2 step 3).
		s.expose(".")
		s.scan(".", s.clock(now), false)
		for i := range s.scans {
			if !s.scans[i].mode && s.scans[i].dir == "." {
				s.scans[i].overflow = true
			}
		}
	case e.Op == OpRootGone:
		// The daemon stops the workspace.
	case e.Op == OpMovedFrom || e.Op == OpMovedTo:
		s.moved(e, now)
	case e.Dir:
		if !s.inScope(e.Path, true) {
			break
		}
		switch e.Op {
		case OpCreate, OpAttrib:
			if e.Op == OpCreate {
				s.unpairedAt(e.Path, true, 0)
				// Folders moved into it before it had a watch have no
				// event of their own.
				s.swapped(e.Path, false)
			}
			// A chmod may have made the folder unreadable, which only a
			// scan finds.
			s.scan(e.Path, s.clock(now), true)
		case OpDelete:
			s.scan(e.Path, s.clock(now)+deleteGrace, true)
		}
	case s.inScope(e.Path, false):
		switch e.Op {
		case OpCreate:
			s.unpairedAt(e.Path, false, 0)
			s.dirty(e.Path, now, settleDelay)
		case OpDelete:
			s.movedInEnds(e.Path, 0)
			s.deleted(e.Path, false, now)
		case OpAttrib:
			st, err := s.lstat(e.Path)
			if err != nil {
				break // gone: its delete event follows
			}
			// The table holds the last durable stat, not the one of a
			// read in progress, which may have seen the mode before
			// this change: that read hears of it.
			if old, ok := s.table.Lookup(e.Path); ok && old.Stat.Mode == st.Mode && s.flights[e.Path] == nil {
				break
			}
			s.dirty(e.Path, now, settleDelay)
		case OpCloseWrite:
			s.dirty(e.Path, now, closeWriteSettle)
		default:
			s.dirty(e.Path, now, settleDelay)
		}
	}
	if made {
		s.awayMade(e.Path, held)
	}
	s.pump(now)
}

// Scanned handles the result of a reconcile scan (T1.2.4) that the
// scheduler asked for or the caller ran. The scan read the live table
// after its walk, so a candidate can be stale (issue #56): a file created
// and recorded after its directory was listed comes out deleted, one
// deleted after it was stat'ed comes out created. So a deleted candidate
// gets its tombstone only if lstat no longer finds the path or finds
// something that is neither a regular file nor a symlink there, and a
// created or modified one is read only if the path is still there and
// the table holds nothing newer: not an equal tuple, and not a later
// ctime unless the file is still as the scan saw it (the wall clock
// stepped back). A
// candidate on a path being read makes that read end in a tombstone
// (deleted) or in another read (created or modified). A deleted
// candidate the scope takes out is skipped, and a created or modified
// one is not queued (see enqueue): the scan may have started under an
// older scope.
//
// w is the scan work item the result is for, as offered, or a WorkScan
// of the scanned directory for a scan the caller ran; err is the error
// Scan returned. Only the result of a scan-mode scan can end scan mode,
// and any scan that failed or left a directory unreadable keeps a gap
// open (see modeScanned). Every scan offered must be reported.
func (s *Scheduler) Scanned(w Work, res ScanResult, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.awayEnds(all) // a scan may find the new file: its read comes after
	now := s.now()
	// subtree: the scan of a folder below the root that an event on it
	// asked for, or a scan-mode scan, whose finds count as events'
	// changes, at the time found (item.subtree).
	var subtree bool
	if i := slices.IndexFunc(s.outScans, func(o outScan) bool { return o.id == w.Scan }); w.Scan != 0 && i >= 0 {
		o := s.outScans[i]
		s.outScans = slices.Delete(s.outScans, i, i+1)
		s.stamp = o.gen
		defer func() { s.stamp = 0 }()
		subtree = o.event
	} else if md := s.modes[w.Path]; md != nil && w.Version != 0 {
		// What the scan of a folder in scan mode finds is what the folder
		// has to find.
		s.stamp = md.gen
		defer func() { s.stamp = 0 }()
		subtree = true
	}
	subtree = subtree && w.Path != "."
	var found time.Time
	if subtree {
		found = now
	}
	s.modeScanned(w, res, err, now)
	for _, c := range res.Changes {
		if c.Kind == ChangeDeleted {
			// A scan that started under an older scope may report a path
			// the scope now takes out: like its delete event, it gets no
			// tombstone, and a read in progress ends as its outcome says
			// (issue #103).
			if !s.inScope(c.Path, false) {
				continue
			}
			// A directory, a FIFO or a socket at the path is not the file.
			st, err := s.lstat(c.Path)
			if t := st.Mode & unix.S_IFMT; gone(err) || err == nil && t != unix.S_IFREG && t != unix.S_IFLNK {
				s.deleted(c.Path, true, found) // a read in progress ends in a tombstone
			}
			continue
		}
		if f := s.flights[c.Path]; f != nil {
			// The read in progress may have taken its last stat before
			// this change, whose event may be lost (an overflow): read
			// the path again after it. A file the scan found that is
			// gone or another one by now was never read.
			cur, err := s.lstat(c.Path)
			if len(s.runs) > 0 && (err != nil || cur.Inode != c.Stat.Inode) && s.inScope(c.Path, false) {
				s.loseLeft(s.cur(), s.leftAt(c.Path, cur, err), s.gen)
			}
			if err == nil {
				if !f.dirtied {
					f.scanned, f.seen = cur == c.Stat, c.Stat
				} else if cur != c.Stat || c.Stat != f.seen {
					f.scanned = false
				}
				f.dirtied, f.gone, f.last, f.byScan = true, false, now, true
				// The file the walk saw, if another one, was lost above:
				// the read owes the file there now.
				s.found(c.Path, cur.Inode)
			}
			continue
		}
		old, known := s.table.Lookup(c.Path)
		if known && old.Stat == c.Stat {
			continue
		}
		cur, err := s.lstat(c.Path)
		// A later ctime in the table is a newer read, unless the file is
		// still as the scan saw it: then the clock stepped back.
		if known && old.Stat.CtimeNs > c.Stat.CtimeNs && (err != nil || cur != c.Stat) {
			continue
		}
		if len(s.runs) > 0 && (err != nil || cur.Inode != c.Stat.Inode) && s.inScope(c.Path, false) {
			s.loseLeft(s.cur(), s.leftAt(c.Path, cur, err), s.gen) // gone or replaced since the walk
		}
		if err != nil {
			continue // its delete event follows, if it has one
		}
		// The file there now, not the one the walk saw, which if another
		// one was lost above: a read of it loses nothing more.
		s.candidate(c.Path, cur, now, subtree)
	}
	s.pump(now)
}

// leftAt returns a time no earlier than when the file a scan saw at p,
// gone or another one by now, left p (issue #205), from the ctimes of what
// the path goes through now: cur, the file there now, was made or moved
// there after, and a folder changes its ctime when a file or folder is
// made, deleted or moved in it. With no file there (err), the folder that
// held p changed; with one, only the folders above it need a look, for a
// folder that came to a path above p. It is math.MaxInt64 when one cannot
// be read.
func (s *Scheduler) leftAt(p string, cur Stat, err error) int64 {
	var last int64
	dir := path.Dir(p)
	switch {
	case err == nil && dir == ".":
		return cur.CtimeNs
	case err == nil:
		last, dir = cur.CtimeNs, path.Dir(dir)
	case !gone(err):
		return math.MaxInt64
	}
	for ; ; dir = path.Dir(dir) {
		st, err := s.lstat(dir)
		if err != nil {
			return math.MaxInt64
		}
		last = max(last, st.CtimeNs)
		if dir == "." {
			return last
		}
	}
}

// modeScanned handles the outcome of a scan for scan mode (spec 5).
//
// A valid scan of a folder in scan mode (one offered since the folder
// last lost its reads) that reports the whole subtree, with no error and
// no unreadable directory at or above the folder, ends scan mode. If it
// failed, the folder stays and the scan is offered again after a wait of
// 1 s, doubling up to 30 s.
//
// Any other scan that failed (after an overflow, a directory create,
// delete or move, an old scan id, or the caller's) keeps the gap of its
// folder open (issue #62, see rescan): the folder is in scan mode until a
// scan offered after this result succeeds. A folder not yet in scan mode
// is scanning at once: its events still queue reads, since nothing was
// dropped, but the changes the scan missed are found only by a retry.
// Each unreadable directory below the folder of a scan that did not fail
// is handled the same way. Anything else (a scan that succeeded and is
// not a valid scan of a folder in scan mode) changes nothing.
func (s *Scheduler) modeScanned(w Work, res ScanResult, err error, now time.Time) {
	if w.Kind != WorkScan {
		return
	}
	t := s.clock(now)
	md := s.modes[w.Path]
	if md != nil && w.Version != 0 && w.Version == md.out {
		md.out = 0
	}
	var below []string
	failed := err != nil
	for _, u := range res.Unreadable {
		if u != w.Path && inSubtree(u, w.Path) {
			below = append(below, u)
		} else {
			failed = true
		}
	}
	valid := md != nil && w.Version >= md.valid
	switch {
	case failed && valid:
		md.fails++
		s.modeScan(w.Path, t+retryWait(md.fails))
		return
	case failed:
		s.rescan(w.Path, now)
		return
	case valid:
		delete(s.modes, w.Path)
		s.ended = append(s.ended, ScanModePeriod{Dir: w.Path, From: md.from, To: now})
		s.scans = slices.DeleteFunc(s.scans, func(r scanReq) bool { return r.mode && r.dir == w.Path })
	}
	for _, u := range below {
		s.rescan(u, now)
	}
}

// rescan keeps the gap of dir open after a scan of it failed: dir is in
// scan mode, scanning if it was not in scan mode yet, and only a scan
// offered from now on can end it, since the scans offered so far may
// have walked before the changes the failed scan missed. Its scan is due
// after the first retry wait unless one is queued already.
func (s *Scheduler) rescan(dir string, now time.Time) {
	t := s.clock(now)
	md := s.modes[dir]
	if md == nil {
		md = &modeDir{scanning: true, fails: 1, from: now}
		s.modes[dir] = md
		md.gen = s.cur()
	}
	md.gen = min(md.gen, s.cur())
	s.expose(dir)
	md.valid = s.scanID + 1
	if !slices.ContainsFunc(s.scans, func(r scanReq) bool { return r.mode && r.dir == dir }) {
		s.scans = append(s.scans, scanReq{dir: dir, due: t + retryWait(1), mode: true})
	}
}

// retryWait is the wait before a scan that failed n times in a row is
// offered again.
func retryWait(n int) time.Duration {
	if n > 6 {
		return scanRetryMax
	}
	return min(scanRetryMin<<(n-1), scanRetryMax)
}

// modeScan replaces the scan request of dir, a folder in scan mode, with
// one due at the given time.
func (s *Scheduler) modeScan(dir string, due time.Duration) {
	s.scans = slices.DeleteFunc(s.scans, func(r scanReq) bool { return r.mode && r.dir == dir })
	s.scans = append(s.scans, scanReq{dir: dir, due: due, mode: true})
}

// Ingest queues path, an in-scope file of the initial ingest (phase 1
// section 5.3), in its class. st is its stat from the walk. A path the
// table knows already, waiting, being read or captured, is left alone,
// but counts as part of the ingest (Stats). Until the path is read, the
// table holds st, so a scan reports it only if it changed since. The
// caller queues the classes in priority order, as each call offers work.
// It reports whether the path is part of the ingest: false for one that
// the scope took out since the walk, or after Close.
func (s *Scheduler) Ingest(path string, class IngestClass, st Stat) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.awayEnds(func(p string) bool { return p == path }) // its read comes after
	now := s.now()
	_, known := s.table.Lookup(path)
	if !known && s.flights[path] == nil && s.inScope(path, false) {
		p := prioClean
		switch class {
		case IngestUntracked:
			p = prioUntracked
		case IngestModified:
			p = prioModified
		}
		// The file was there at the start, before any barrier.
		s.stamp = 1
		s.enqueue(path, p, PathDirty, s.clock(now), now, st.Size, false, 0)
		s.stamp = 0
		_ = s.table.Upsert(path, func(e *Entry) {
			if e.State != 0 {
				e.Stat = st
			}
		})
	}
	_, taken := s.table.Lookup(path)
	if taken {
		s.ingest[path] = class
	}
	s.pump(now)
	return taken
}

// ingestStats fills the ingest counts of st and forgets the paths that
// are done. A read that ran out of tries no longer holds the ingest up.
// A path that back-pressure took out of the table is left to the scan of
// its folder: it is not gone while that folder is in scan mode.
func (s *Scheduler) ingestStats(st *Stats) {
	for p, class := range s.ingest {
		e, ok := s.table.Lookup(p)
		switch {
		case !ok && s.flights[p] == nil && !s.inScanMode(p):
			s.ingestGone++
			delete(s.ingest, p)
			continue
		case ok && e.Version != 0:
			delete(s.ingest, p)
			continue
		}
		st.IngestLeft++
		st.IngestUntracked = st.IngestUntracked || class == IngestUntracked
		if it, f := s.pending[p], s.flights[p]; it != nil && it.tried || f != nil && f.tried {
			continue
		}
		st.IngestHolding++
	}
	// Between the two halves of a rename.
	for _, h := range s.halves {
		for _, class := range h.ingest {
			st.IngestLeft++
			st.IngestHolding++
			st.IngestUntracked = st.IngestUntracked || class == IngestUntracked
		}
	}
	st.IngestGone = s.ingestGone
}

// Complete reports how w, a WorkRead or a WorkRename the worker took,
// ended. Other work needs no report.
//
// For a read: OutcomeDurable makes the path clean with r.Stat and
// r.Version, or dirty again if a change came during the read, or gives
// it a tombstone if it was deleted meanwhile. OutcomeChanged retries the
// read after the settle delay, and after 3 such reads the path is
// unstable until it is quiet for 2 s. OutcomeVanished records a missed
// marker, and a tombstone if the path had a durable version.
// OutcomeOverSize ends the capture of the path as a scope change that
// takes it out does (release): its versions stay, with no tombstone, and
// a new change reads it again; one deleted during the read gets its
// tombstone. OutcomeNotFile forgets the path, and gives it a tombstone if
// it had a durable version: the file it held was replaced. The non-file gets no
// missed marker, but a change of the file it replaced does when the file
// was deleted or renamed over during the read, as that change was never
// read.
//
// For a rename, OutcomeDurable says the version of w.Path was stored: it
// gives w.Path its version r.Version, in the table and in every waiting
// item that took the placeholder, queues the tombstone of w.From
// (renamedAway), and lets the work on w.From and w.Path that waited for
// it go. Every WorkRename must be reported, or that work waits for good.
// Any other outcome says the rename was not stored: w.Path has no
// version of its own (0 in place of the placeholder, and a tombstone of
// it waiting for the rename is dropped), it is read again as new content
// if the table still knows it (in a folder in scan mode it is forgotten,
// so the folder's scan finds it as new), and w.From gets its tombstone,
// ahead of the later work on w.From. A rename waiting to copy the
// version of w.Path has nothing to copy: it is not offered, and its
// target is handled the same way. A version that was stored after all
// is then stored a second time, a duplicate row but never a wrong latest
// version.
//
// After Close, Complete still records the outcome, and the tombstones
// and missed markers it makes are offered (see Close).
func (s *Scheduler) Complete(w Work, r Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	switch w.Kind {
	case WorkRename:
		cr, ok := s.committing[commitKey(w)]
		if !ok {
			break
		}
		ph := cr.placeholder
		s.stamp = cr.gen
		delete(s.committing, commitKey(w))
		for _, p := range []string{w.From, w.Path} {
			if s.busy[p]--; s.busy[p] == 0 {
				delete(s.busy, p)
			}
		}
		if r.Outcome == OutcomeDurable {
			if s.pending[w.Path] == nil && s.flights[w.Path] == nil {
				s.delUnstored(w.Path)
			}
			s.resolve(w.Path, ph, r.Version)
			s.renamedAway(w, cr.gen, r.At)
			break
		}
		s.renameLost(w, ph, now, r)
	case WorkRead:
		if f := s.flights[w.Path]; f != nil {
			delete(s.flights, w.Path)
			if r.Outcome == OutcomeDurable && !f.event.IsZero() && !f.reconcile && !f.recheck {
				s.addLag(now, now.Sub(f.event))
			}
			s.finish(w.Path, f, r, now)
			s.gc(w.Path)
		}
	}
	s.stamp = 0
	s.pump(now)
}

// renameAwayGrace is how long the source of a rename waits for a new file
// before its tombstone goes out (issue #218, phase 1 section 5.4, "Rename
// away"; provisional).
const renameAwayGrace = 100 * time.Millisecond

// renamedAway ends the history of the source of the rename w, stored
// with the generation gen: its tombstone, unless a file was made at the
// source again since (an editor that renames the file away to a backup
// and writes a new one, phase 1 section 5.4, "Rename away") and no
// barrier began in between. That file then goes on with the source's
// history: it is read as a modify, and its entry takes the source's
// version, marked Earlier, so it gets the tombstone of that version if it
// goes before it is read. Its oldest unread change must be of gen: a
// barrier that began after the rename and before the new file saw the
// path absent and waits for the tombstone, which has gen (review of the
// rename-away fix, should-fix 1, spec 2.2). Reads and work on the source
// wait for the rename, so nothing at the source is stored yet, and the
// work waiting on it came after the rename. With such work (a file
// renamed onto the source, a missed marker), the file there now is not
// the next one after the rename. In every other case the source gets its
// tombstone, ahead of that work, as in renameLost, with the time at of
// the rename's version.
//
// With nothing heard of at the source yet, the tombstone waits
// renameAwayGrace for the IN_CREATE of a new file there (issue #218): the
// rename may commit before the editor makes the file, or before its event
// is handled. It goes out when the time is up, at a barrier's Begin, at
// Close, or at any other event, scan or scope change that may concern
// the path (awayEnds); an IN_CREATE in time goes on as above (awayMade).
func (s *Scheduler) renamedAway(w Work, gen int64, at time.Time) {
	later := slices.ContainsFunc(s.notes, func(n note) bool { return n.w.Path == w.From || n.w.From == w.From })
	e, known := s.table.Lookup(w.From)
	if d := s.debts[w.From]; known && !later && e.Version == 0 && d != nil && d.unread != 0 && d.unread <= gen {
		_ = s.table.Upsert(w.From, func(e *Entry) { e.Version, e.Earlier = w.Version, true })
		return
	}
	n := note{w: Work{Kind: WorkTombstone, Path: w.From, Version: w.Version, LastEvent: at}, gen: gen}
	if !later && !known && s.debts[w.From] == nil && !s.closed && !s.owed(gen) {
		s.aways[w.From] = away{n: n, due: s.clock(s.now()) + renameAwayGrace}
		return
	}
	s.notes = slices.Insert(s.notes, 0, n)
}

// away is the tombstone n of the source of a stored rename, held until
// the clock reaches due (renamedAway).
type away struct {
	n   note
	due time.Duration
}

// awayEnds sends out the held tombstones whose paths match, ahead of
// the later work on them.
func (s *Scheduler) awayEnds(match func(p string) bool) {
	var ps []string
	for p := range s.aways {
		if match(p) {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		return
	}
	slices.Sort(ps)
	out := make([]note, 0, len(ps)+len(s.notes))
	for _, p := range ps {
		out = append(out, s.aways[p].n)
		delete(s.aways, p)
	}
	s.notes = append(out, s.notes...)
}

func all(string) bool { return true }

// awayMade handles the IN_CREATE of the file p, handled by now, whose
// tombstone was held: the new file goes on with the history of p, as in
// renamedAway, if it owes a change of the rename's generation or older.
// Otherwise the tombstone goes out.
func (s *Scheduler) awayMade(p string, a away) {
	if d := s.debts[p]; d != nil && d.unread != 0 && d.unread <= a.n.gen {
		if _, known := s.table.Lookup(p); known {
			_ = s.table.Upsert(p, func(e *Entry) { e.Version, e.Earlier = a.n.w.Version, true })
			return
		}
	}
	s.notes = slices.Insert(s.notes, 0, a.n)
}

// renameLost handles the rename w with the placeholder ph that was not
// stored (see Complete).
func (s *Scheduler) renameLost(w Work, ph int64, now time.Time, r Result) {
	var chained []note
	s.notes = slices.DeleteFunc(s.notes, func(n note) bool {
		switch {
		case n.w.Version != ph:
			return false
		case n.w.Kind == WorkRename:
			chained = append(chained, n)
			return true
		}
		return n.w.Kind == WorkTombstone && n.w.Path == w.Path
	})
	s.resolve(w.Path, ph, 0)
	// The re-read of the target takes the time of the rename, as the
	// tombstone of the source does (phase 1 section 5.6).
	at := w.LastEvent
	if at.IsZero() {
		at = now
	}
	if _, known := s.table.Lookup(w.Path); !known {
		s.lose(s.cur(), s.gen) // gone before its content was stored
	}
	if w.Version != 0 {
		s.notes = slices.Insert(s.notes, 0, note{w: Work{Kind: WorkTombstone, Path: w.From, Version: w.Version, LastEvent: w.LastEvent}, gen: s.cur()})
	}
	if _, known := s.table.Lookup(w.Path); known {
		if s.leftToScan(w.Path) {
			// No event queues a read in scan mode, and the entry has the
			// stat on disk: the folder's scan finds an unknown path new.
			s.table.Delete(w.Path)
		} else {
			s.dirtyFrom(w.Path, at, now, settleDelay)
		}
		if r.Outcome == OutcomeStoreFailed {
			// Also in scan mode: a scan may not find it.
			s.keepUnstored(w.Path, failOf(r), at, now)
			// In scan mode no event queued the read, and only a read of
			// an event carries its time.
			if it := s.pending[w.Path]; it != nil && it.since.IsZero() {
				it.since = w.LastEvent
			}
		}
	}
	for _, n := range chained {
		// The source of n has no version: there is nothing to copy and
		// no tombstone to give.
		x := n.w
		x.Version = 0
		s.renameLost(x, n.placeholder, now, r)
	}
}

// keepUnstored counts p as unstored for why and sees that it is read
// again, for a change at the wall time at.
func (s *Scheduler) keepUnstored(p string, why storeFail, at, now time.Time) {
	s.setUnstored(p, why)
	s.requeue(p, s.clock(now)+storeRetry, at)
}

func (s *Scheduler) setUnstored(p string, why storeFail) {
	s.unstored[p] = why
	s.rekeep(p)
}

func (s *Scheduler) delUnstored(p string) {
	delete(s.unstored, p)
	s.rekeep(p) // defensive: each caller has no item queued or drops it next
}

func (s *Scheduler) setDenied(p string, at time.Time) {
	s.denied[p] = at
	s.rekeep(p)
}

func (s *Scheduler) delDenied(p string) {
	delete(s.denied, p)
	s.rekeep(p) // defensive: each caller has no item queued or drops it next
}

// keeps reports whether it counts in s.kept.
func (s *Scheduler) keeps(it *item) bool {
	return it.prio == prioLive && !it.reconcile && s.mustKeep(it.path)
}

// rekeep counts the item of p again after p entered or left unstored or
// denied.
func (s *Scheduler) rekeep(p string) {
	it := s.pending[p]
	if it == nil || it.kept == s.keeps(it) {
		return
	}
	it.kept = !it.kept
	if it.kept {
		s.kept++
	} else {
		s.kept--
	}
}

// requeue sees that p, which is not stored, is read again: after the read
// out, or at due. at is the time of the change.
func (s *Scheduler) requeue(p string, due time.Duration, at time.Time) {
	if f := s.flights[p]; f != nil {
		f.dirtied, f.last, f.scanned = true, later(f.last, at), false
		s.owe(p)
		return
	}
	if s.pending[p] == nil {
		s.enqueue(p, prioLive, PathDirty, due, at, -1, false, 0)
	}
}

// resolve replaces the placeholder version ph of the target p of a
// rename with v wherever it is: the table entry of p (no other entry
// gets it: a path renamed on gets a placeholder of its own), and the
// notes, rename halves and reads that copied it.
func (s *Scheduler) resolve(p string, ph, v int64) {
	s.setVersion(p, ph, v)
	for i := range s.notes {
		if s.notes[i].w.Version == ph {
			s.notes[i].w.Version = v
		}
	}
	for _, h := range s.halves {
		for i := range h.held {
			if h.held[i].entry.Version == ph {
				h.held[i].entry.Version = v
			}
		}
	}
	for _, f := range s.flights {
		if f.version == ph {
			f.version = v
		}
	}
}

// setVersion sets the version of p to v if it is still old.
func (s *Scheduler) setVersion(p string, old, v int64) {
	_ = s.table.Upsert(p, func(e *Entry) {
		if e.State != 0 && e.Version == old {
			e.Version = v
		}
	})
}

// covered reports whether the read f of p, which ended with r, read what
// the scans that dirtied it found: only scans did, each found the stat the
// read ended with and lstat still gave it when the scan reported, and the
// file stayed at p. Any change after the scan reported has an event or a
// later scan of its own, as for a clean path whose stat a scan finds equal.
func (s *Scheduler) covered(p string, f *flight, r Result) bool {
	d := f.d
	return f.dirtied && f.scanned && r.Outcome == OutcomeDurable && r.Stat == f.seen &&
		!f.gone && !f.moved && f.lost.IsZero() && len(f.missed) == 0 && f.over == 0 &&
		d != nil && s.debts[p] == d && !d.moving && !d.over && d.struck == 0
}

// redirty queues p again after a change that came during its read f; a
// change a scan found keeps its reconcile source. since is the first
// event that no durable version covers (item.since).
func (s *Scheduler) redirty(p string, f *flight, since time.Time) {
	if s.leftToScan(p) {
		return
	}
	s.queueRead(p, f.last, f.last, settleDelay)
	it := s.pending[p]
	if it == nil {
		return
	}
	it.since = since
	if f.byScan {
		s.unqueue(it)
		it.reconcile = true
		s.queue(it)
	}
}

// earliest returns the earlier of a and b, a zero time meaning none.
func earliest(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// finish ends the read of p.
func (s *Scheduler) finish(p string, f *flight, r Result, now time.Time) {
	exposed := s.settle(p, f, r)
	// trusted: a second read of a path not exposed from the first read on
	// (no unwatched subtree, scan mode or overflow gap; not s.exposedNow,
	// see T1.2.25 below), with no event since the first read: on such a
	// path a later change has events of its own (T1.2.25, T1.2.26).
	trusted := (f.recheck || f.stored) && !f.dirtied && !exposed && !s.inScanMode(p) && !s.overflowOpen()
	// A second read of a young file is for content the first read stored:
	// a rename over its path loses nothing, unless a write may have ended
	// with no event. A change since has its own marker (f.missed). So is
	// its read again (flight.stored, T1.2.26).
	stored := (f.recheck || f.stored) && !f.gone && !exposed && !s.exposedNow(p)
	if stored {
		f.lost = time.Time{}
	}
	if s.covered(p, f, r) {
		// The scans that dirtied p found the file this read read: it is
		// not read again, which would store the same content once more.
		f.dirtied = false
		if d := f.d; d.unread != 0 {
			s.pay(d, paid{path: p, gen: d.unread, ctime: r.Stat.CtimeNs})
			d.unread = 0
		}
	}
	// What a read that stored nothing was for is still not covered.
	uncovered := earliest(f.since, f.next)
	// The tombstone and marker of this read are of the oldest change.
	gen := older(f.took, f.goneGen)
	if gen == 0 {
		gen = s.gen
	}
	// One marker per content lost (T1.2.20): those of the files that left
	// during the read, and the one that this read's outcome tells. Two
	// equal times are the same change.
	missed := slices.Clone(f.missed)
	// Reported while the moved-from that took its file away still waits,
	// with nothing else telling the marker of its outcome: whether it read
	// the file at p now is judged when that half ends.
	wait := r.Outcome == OutcomeDurable && f.gone && f.from != nil && f.over == 0 && !f.lost.IsZero() && !f.moved && !f.dirtied
	switch {
	case f.moved:
	case stored && r.Outcome == OutcomeVanished && (f.over != 0 || !f.dirtied): // replaced by another file
	case trusted &&
		(r.Outcome == OutcomeVanished || f.gone && (r.Outcome == OutcomeChanged || r.Outcome == OutcomeStoreFailed || r.Outcome == OutcomeHidden || r.Outcome == OutcomeReplaced)):
		// Deleted while its second read was out (T1.2.25), whether the
		// delete reached the scheduler before this read ended or not: the
		// first read stored the content and no event came after it, so
		// nothing was lost; the delete's tombstone ends it. Not
		// s.exposedNow(p): a deleted folder leaves p unwatched (its
		// IN_IGNORED can come before the files' deletes), which is no gap
		// before the delete. Scan mode and the overflow gap still are.
	case r.Outcome == OutcomeVanished || f.gone && (r.Outcome == OutcomeChanged || r.Outcome == OutcomeStoreFailed || r.Outcome == OutcomeHidden || r.Outcome == OutcomeReplaced):
		missed = append(missed, f.last)
	case r.Outcome == OutcomeNotFile && !f.lost.IsZero():
		missed = append(missed, f.lost)
	case r.Outcome == OutcomeOverSize && !f.lost.IsZero() && f.over != 0:
		missed = append(missed, f.lost) // it may have found the file that took the place of its own
	case r.Outcome == OutcomeDurable && f.gone && f.dirtied:
		missed = append(missed, f.last) // a change after the read, gone with the file
	case r.Outcome == OutcomeDurable && !f.lost.IsZero() && f.over != 0 && r.Stat.Inode == f.over && r.Stat.CtimeNs >= f.overCtime:
		missed = append(missed, f.lost) // it read a file that took the place of its own
	case r.Outcome == OutcomeDurable && !f.lost.IsZero() && f.over == 0 && f.gone && !wait && s.readHere(p, r.Stat):
		missed = append(missed, f.lost) // it read a file of a folder that took the place of its own
	}
	slices.SortFunc(missed, time.Time.Compare)
	missed = slices.CompactFunc(missed, time.Time.Equal)
	mark := func() {
		for _, at := range missed {
			s.noteAt(gen, Work{Kind: WorkMissed, Path: p, LastEvent: at})
		}
	}
	tombstone := func(version int64) {
		if version != 0 {
			s.noteAt(gen, Work{Kind: WorkTombstone, Path: p, Version: version, Reconcile: f.byScan, LastEvent: f.goneFound})
		}
	}
	if trusted && !f.gone && (r.Outcome == OutcomeVanished || r.Outcome == OutcomeReplaced) {
		// It found another file than its first read stored, gone or
		// replaced, before an event of p reached the scheduler: it records
		// nothing, and p stays clean at the first read's version. The
		// delete, create and rename events that follow record the change,
		// dated when they are handled. What this read would record is
		// dated when it ran, ahead of those events: before the Git
		// operation that made the change, in another action (T1.2.26,
		// issue #197). One that ends changed is read again (below).
		mark()
		if _, ok := s.table.Lookup(p); ok {
			_ = s.table.Upsert(p, func(e *Entry) { e.State, e.Deadline = PathClean, 0 })
		}
		return
	}
	if r.Outcome != OutcomeChanged || f.gone {
		if r.Outcome != OutcomeStoreFailed || f.gone {
			s.delDenied(p)
		}
	}
	if r.Outcome == OutcomeStoreFailed && r.Quota && !f.gone {
		// It leaves the queue with its table entry (Result.Quota). An
		// entry with no stored version holds the stat of the ingest walk
		// (Ingest), which no file differs from: it is cleared, so the
		// reconcile scan of the lift reads the file (review of T1.5.3
		// round 2, finding 2). A restart reads it anyway, as no version
		// of it is stored.
		if e, ok := s.table.Lookup(p); ok && e.Version == 0 {
			_ = s.table.Upsert(p, func(e *Entry) { e.Stat = Stat{} })
		}
		mark()
		s.delUnstored(p)
		s.delDenied(p)
		s.quotaRefused[p] = f.last
		if f.dirtied {
			s.redirty(p, f, uncovered)
		}
		return
	}
	if r.Outcome == OutcomeStoreFailed && !f.gone {
		mark()
		s.setUnstored(p, failOf(r))
		if f.dirtied {
			s.redirty(p, f, uncovered)
			return
		}
		s.enqueue(p, prioLive, PathDirty, s.clock(now)+storeRetry, f.last, -1, f.reconcile, f.tries)
		if it := s.pending[p]; it != nil {
			it.tried, it.since, it.subtree = f.tried, uncovered, f.subtree
		}
		return
	}
	if f.gone || r.Outcome != OutcomeChanged {
		s.delUnstored(p) // stored, or nothing left to store
		delete(s.quotaRefused, p)
	}
	switch r.Outcome {
	case OutcomeDurable:
		if wait {
			f.from.finished = append(f.from.finished, finished{path: p, here: s.readHere(p, r.Stat), lost: f.lost, missed: missed, gen: gen, version: r.Version, byScan: f.byScan, found: f.goneFound})
			s.table.Delete(p)
			return
		}
		mark()
		if f.gone {
			s.table.Delete(p)
			tombstone(r.Version)
			return
		}
		var event int64
		if !f.event.IsZero() {
			event = f.event.UnixNano()
		}
		_ = s.table.Upsert(p, func(e *Entry) { *e = Entry{Stat: r.Stat, Version: r.Version, State: PathClean, Event: event} })
		switch {
		case f.dirtied:
			s.redirty(p, f, f.next)
		case r.Recheck:
			d := s.debtOf(p)
			d.young, d.youngVer = f.took, r.Version
			if d.young == 0 {
				d.young = s.gen
			}
			d.exposed = exposed || s.exposedNow(p)
			d.ino = r.Stat.Inode
			// A read that found the version an earlier read stored
			// reports it again: its second read is N after this read.
			s.rechecks = slices.DeleteFunc(s.rechecks, func(q *recheckReq) bool { return q.path == p })
			s.rechecks = append(s.rechecks, &recheckReq{path: p, version: r.Version, due: s.clock(now) + RecheckDelay})
		}
	case OutcomeOverSize:
		mark()
		switch {
		case f.gone:
			s.table.Delete(p)
			tombstone(f.version)
		case f.dirtied:
			s.redirty(p, f, f.next) // it may fit the limit now
		default:
			s.release(p)
		}
	case OutcomeHidden:
		mark()
		switch {
		case f.gone:
			s.table.Delete(p)
			tombstone(f.version)
		case f.dirtied:
			s.redirty(p, f, f.next) // the mount holds a file there now
		default:
			s.release(p)
		}
	case OutcomeReplaced:
		// Exposed, or an event came: the file found is read as a change.
		mark()
		if f.gone {
			s.table.Delete(p)
			tombstone(f.version)
			return
		}
		s.redirty(p, f, f.next)
	case OutcomeNotFile, OutcomeVanished:
		mark()
		if f.dirtied && !f.gone {
			// Created again since: read the new file.
			s.redirty(p, f, f.next)
			return
		}
		s.table.Delete(p)
		tombstone(f.version)
	default: // OutcomeChanged
		mark()
		if f.gone {
			s.table.Delete(p)
			tombstone(f.version)
			return
		}
		tried := f.tried
		if r.Denied {
			if _, ok := s.denied[p]; !ok {
				s.setDenied(p, now) // the file stays pending
			}
		}
		delay := time.Duration(settleDelay)
		tries, state := f.tries+1, PathDirty
		switch {
		case r.Racy && s.owed(f.took) && tries < tornReads:
			delay = coarseTick
		case tries >= tornReads:
			tried, tries, state = true, 0, PathUnstable
			if !s.owed(f.took) {
				delay = quietDelay // a barrier waits, within its timeout
			}
		}
		s.enqueue(p, prioLive, state, s.clock(now)+delay, f.last, -1, f.reconcile, tries)
		if it := s.pending[p]; it != nil {
			it.tried, it.since, it.denied, it.subtree = tried, uncovered, r.Denied, f.subtree
			it.stored = trusted
		}
	}
}

// lostUnread says whether the change that it waits to read is lost when
// its file is deleted or renamed over: a missed marker. The read again of
// a second read (item.stored) loses nothing while no event or scan found
// a change and the path is not exposed, as for the second read itself
// (T1.2.26): its marker would be dated when the second read went out, not
// when the file changed (issue #197).
func (s *Scheduler) lostUnread(it *item) bool {
	return !it.stored || !it.since.IsZero() || s.exposedNow(it.path) || s.inScanMode(it.path) || s.overflowOpen()
}

// Advance ends the rename halves whose pairing window passed and offers
// the work that is due. The caller runs it at NextDeadline, after it has
// handed every event it received to Event.
//
// After Close, Advance only offers the tombstones, renames and missed
// markers still waiting.
func (s *Scheduler) Advance() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var expired []*half
	for c, h := range s.halves {
		if h.expire <= s.clock(now) {
			delete(s.halves, c)
			expired = append(expired, h)
		}
	}
	slices.SortFunc(expired, func(a, b *half) int {
		if c := cmp.Compare(a.expire, b.expire); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})
	for _, h := range expired {
		s.unpaired(h)
	}
	s.awayEnds(func(p string) bool { return s.aways[p].due <= s.clock(now) })
	s.pump(now)
}

// Kick offers the work the worker refused in the last pump again at
// once: the worker calls it when it can take work again.
func (s *Scheduler) Kick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refused && !s.closed {
		s.pump(s.now())
	}
}

// NextDeadline returns the next time Advance has something to do: a
// settle deadline, the end of a pairing window, quiet period or delete
// grace, the end of a rename's wait for a new file at its source, or the
// retry of a failed scan. It is in the past when that fell
// due and no call has acted on it yet. ok is false when nothing waits
// for a time. While work that is due waits because the worker refused
// it, the deadline is at most 10 ms away, so the work is offered again
// without a new event. After Close, ok is true only while tombstones,
// renames or missed markers wait to be offered, 10 ms from now.
func (s *Scheduler) NextDeadline() (t time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		if len(s.notes) == 0 {
			return time.Time{}, false
		}
		return s.now().Add(retryDelay), true
	}
	now := s.clock(s.now())
	var next time.Duration
	earliest := func(d time.Duration) {
		if !ok || d < next {
			next, ok = d, true
		}
	}
	// What was due at the last pump and is still here waits for an event,
	// not for a time.
	consider := func(d time.Duration) {
		if d > s.pumped {
			earliest(d)
		}
	}
	if len(s.timers) > 0 {
		consider(s.timers[0].due)
	}
	if s.refused {
		consider(now + retryDelay)
	}
	// Only Advance ends a half: pump leaves it, due or not.
	for _, h := range s.halves {
		earliest(h.expire)
	}
	for _, a := range s.aways {
		earliest(a.due)
	}
	for _, r := range s.scans {
		consider(r.due)
	}
	for _, r := range s.rechecks {
		if r.due > s.pumped {
			consider(r.due)
			break
		}
	}
	if !ok {
		return time.Time{}, false
	}
	return s.epoch.Add(next), true
}

// SetScope replaces the scope of the scheduler, after a settings change
// or a re-register (T1.2.12). Events from now on are judged by it. A
// pending read of a path that the new scope takes out is dropped: the
// path is clean again with its last durable stat, or forgotten if it has
// none, and its earlier versions are kept. A read in progress finishes,
// and no read the new scope takes out is queued after it: not the retry
// or the read again of a read in progress, nor a candidate of a scan that
// started under the old scope, whose deletes of such a path get no
// tombstone either (issue #103). The caller scans what the new scope
// brings in.
func (s *Scheduler) SetScope(scope *Scope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.awayEnds(all)
	s.scope = scope
	for p, it := range s.pending {
		if s.inScope(p, false) {
			continue
		}
		s.drop(it)
		s.release(p)
	}
	for p, fl := range s.flights {
		if !s.inScope(p, false) {
			fl.since, fl.next = time.Time{}, time.Time{}
			s.forgive(p)
		}
	}
	for p := range s.debts {
		if !s.inScope(p, false) {
			s.forgive(p)
		}
	}
	for _, h := range s.halves {
		maps.DeleteFunc(h.recs, func(p string, _ *debt) bool { return !s.inScope(p, false) })
	}
	s.past = slices.DeleteFunc(s.past, func(l paid) bool { return !s.inScope(l.path, false) })
	for p := range s.unstored {
		if !s.inScope(p, false) {
			s.delUnstored(p)
		}
	}
	for p := range s.quotaRefused {
		if !s.inScope(p, false) {
			delete(s.quotaRefused, p)
		}
	}
	for p := range s.denied {
		if !s.inScope(p, false) {
			s.delDenied(p)
		}
	}
	if !s.closed {
		s.pump(s.now())
	}
}

// release ends the capture of p, which the scope takes out: p is clean
// again with its last durable stat, or forgotten if it has none, and its
// earlier versions are kept.
func (s *Scheduler) release(p string) {
	s.forgive(p)
	s.delUnstored(p)
	delete(s.quotaRefused, p)
	s.delDenied(p)
	if e, ok := s.table.Lookup(p); ok && e.Version != 0 {
		_ = s.table.Upsert(p, func(e *Entry) { e.State, e.Deadline = PathClean, 0 })
	} else {
		s.table.Delete(p)
	}
}

// BackpressureDirs returns, sorted, the folders in scan mode (spec 5):
// changes in them may have been dropped by back-pressure or missed by a
// scan that failed or could not read them, and are left to a scan, which
// the status shows as `backpressure` (EXPERIENCE), the gap still open. A
// folder leaves scan mode only when a valid scan of it succeeds (see
// modeScanned), never because the queue drained.
func (s *Scheduler) BackpressureDirs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.modes))
}

// Close stops the scheduler, at daemon stop or a pause. The events, scan
// results and ingest paths that follow are ignored, and no read or scan is
// offered after it, so a scan that ends after Close ends no scan mode. The
// changes that are then left unread are the ones Missed lists. The
// tombstones, renames and missed markers are still offered (issue #62):
// those queued, those a later Complete makes and those of the rename
// halves still waiting for their pair, which end at Close (a moved-from
// as a delete of what it held, a moved-to as nothing: the file is on
// disk). A queued missed marker is the only record of a lost version.
//
// The caller stops in this order: Close; wait until every read and
// rename it took is reported with Complete; call Advance at NextDeadline
// until NextDeadline returns ok false, when every note has been offered.
//
// Close returns, sorted, the folders still in scan mode: their gaps stay
// open, and the reconcile scan of the next start (T1.2.4, T1.2.8) finds
// their changes, as it finds the changes not read yet.
func (s *Scheduler) Close() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.awayEnds(all)
		halves := slices.SortedFunc(maps.Values(s.halves), func(a, b *half) int {
			if c := cmp.Compare(a.expire, b.expire); c != 0 {
				return c
			}
			return strings.Compare(a.path, b.path)
		})
		clear(s.halves)
		for _, h := range halves {
			if h.op == OpMovedFrom {
				s.unpaired(h)
			}
		}
		s.pump(s.now())
	}
	return slices.Sorted(maps.Keys(s.modes))
}

// MissedChange is a change seen by an event and not read.
type MissedChange struct {
	Path string
	At   time.Time // the last event
}

// Missed returns, after Close and once the reads that were out have
// reported, the changes seen by an event that no read stored, sorted by
// path, and how many changes found only by a scan were not read. A file
// whose read was refused is in neither.
func (s *Scheduler) Missed() (events []MissedChange, scanned int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p, it := range s.pending {
		switch {
		case it.denied || !s.denied[p].IsZero():
		case !it.since.IsZero():
			events = append(events, MissedChange{Path: p, At: it.last})
		case it.reconcile:
			scanned++
		}
	}
	for p, at := range s.quotaRefused {
		switch {
		case s.pending[p] != nil:
		case at.IsZero():
			scanned++
		default:
			events = append(events, MissedChange{Path: p, At: at})
		}
	}
	slices.SortFunc(events, func(a, b MissedChange) int { return strings.Compare(a.Path, b.Path) })
	return events, scanned
}

// Unread reports whether a change seen so far is still to be read or
// looked for: a pending or running read of it, a rename half that waits
// for its pair or a scan. A file whose read was refused does not count.
func (s *Scheduler) Unread() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.halves) > 0 || len(s.outScans) > 0 || slices.ContainsFunc(s.scans, func(r scanReq) bool { return !r.mode }) {
		return true
	}
	for _, it := range s.pending {
		if !it.denied && (!it.since.IsZero() || it.reconcile) {
			return true
		}
	}
	for _, f := range s.flights {
		if f.dirtied || !f.since.IsZero() || f.reconcile {
			return true
		}
	}
	return false
}

// dirty marks p dirty after an event seen at the wall time at: its
// settle deadline is at+delay, or the quiet period starts again when it
// is unstable.
func (s *Scheduler) dirty(p string, at time.Time, delay time.Duration) {
	s.dirtyFrom(p, at, at, delay)
}

// dirtyFrom is dirty with the settle delay, or the quiet period, counted
// from the wall time from instead of at.
func (s *Scheduler) dirtyFrom(p string, at, from time.Time, delay time.Duration) {
	// A read in progress hears of the change even in scan mode: the
	// folder's scan does not find a change that the read's stat missed.
	if f := s.flights[p]; f != nil {
		// at is in the past for a moved-in file whose window ended: a
		// later event keeps its time.
		f.dirtied, f.gone, f.last, f.byScan, f.scanned = true, false, later(f.last, at), false, false
		if !f.lost.IsZero() {
			s.newFile(p, f) // a file made after the delete
		}
		s.owe(p)
		if f.next.IsZero() {
			f.next = at
		}
		return
	}
	if s.leftToScan(p) {
		return
	}
	s.owe(p)
	s.queueRead(p, at, from, delay)
}

// queueRead queues the read of p, which has no read out, for a change at
// the wall time at, due delay after from.
func (s *Scheduler) queueRead(p string, at, from time.Time, delay time.Duration) {
	due := s.clock(from) + delay
	it := s.pending[p]
	if it == nil {
		s.enqueue(p, prioLive, PathDirty, due, at, -1, false, 0)
		if it := s.pending[p]; it != nil {
			it.since = at
		}
		return
	}
	it.since = earliest(it.since, at)
	if it.state == PathUnstable {
		due = s.clock(from) + quietDelay
	}
	pr := prioLive
	if s.owedRead(s.debts[p]) {
		pr, due = prioBarrier, it.due // a barrier waits: later events do not delay it
	}
	s.unqueue(it)
	it.prio, it.base, it.due, it.last, it.reconcile = pr, prioLive, due, later(it.last, at), false
	s.queue(it)
	_ = s.table.Upsert(p, func(e *Entry) { e.Deadline = int64(due) })
	s.backpressure()
}

// found owes the change that a scan found at p, with ino the inode of
// the file at p when the scan is reported (Scanned), which can differ
// from the one the walk saw: the loss of that one is already counted.
// A file found or read earlier there that is not this one is gone: what of
// it was not read, or waits for its second read, is lost.
func (s *Scheduler) found(p string, ino uint64) {
	if d := s.debts[p]; d != nil {
		if seen := cmp.Or(d.nextIno, d.ino); seen != 0 && seen != ino {
			s.lose(d.unread, s.gen)
			if d.exposed {
				s.lose(d.young, s.gen)
				d.young = 0
			}
		}
	}
	if d := s.owe(p); d.out == 0 {
		d.ino = ino
	} else {
		d.nextIno = ino
	}
}

// candidate queues the read of p, a change a scan found, at once. st is
// the file at p when the scan is reported, not the one the walk saw.
func (s *Scheduler) candidate(p string, st Stat, now time.Time, subtree bool) {
	if s.leftToScan(p) {
		return
	}
	s.found(p, st.Inode)
	if it := s.pending[p]; it != nil {
		it.base, it.stored = prioLive, false
		switch {
		case s.owedRead(s.debts[p]):
			s.hurry(it, s.clock(now))
		case it.prio > prioLive:
			s.unqueue(it)
			it.prio = prioLive
			s.queue(it)
		}
		return
	}
	s.enqueue(p, prioLive, PathDirty, s.clock(now), now, st.Size, true, 0)
	if it := s.pending[p]; it != nil {
		it.subtree = subtree
	}
}

// enqueue adds an item for p, which has none, and sets its state in the
// table. size < 0 takes the size the table knows. A path out of scope is
// not queued but released: a read in progress, a scan or the ingest may
// have started under an older scope (issue #103). The file owes the
// change the item is for, a new one unless it owes one already.
func (s *Scheduler) enqueue(p string, pr prio, state PathState, due time.Duration, last time.Time, size int64, reconcile bool, tries int) {
	if !s.inScope(p, false) {
		s.release(p)
		return
	}
	err := s.table.Upsert(p, func(e *Entry) {
		if size < 0 {
			size = e.Stat.Size
		}
		e.State, e.Deadline = state, int64(due)
	})
	if err != nil {
		return
	}
	d := s.debtOf(p)
	if d.unread == 0 {
		d = s.owe(p)
	}
	it := &item{path: p, prio: pr, state: state, due: due, last: last, tries: tries, size: size, reconcile: reconcile, base: pr}
	if s.owedRead(d) {
		it.prio = prioBarrier
	}
	s.pending[p] = it
	s.queue(it)
	s.backpressure()
}

// queue puts it in the timer heap.
func (s *Scheduler) queue(it *item) {
	it.ready = false
	heap.Push(&s.timers, it)
	if it.kept = s.keeps(it); it.kept {
		s.kept++
	}
	if it.prio == prioLive {
		s.live++
		s.liveBytes += it.size
		if it.reconcile {
			s.reconciling++
		}
	}
}

// unqueue takes it out of its heap.
func (s *Scheduler) unqueue(it *item) {
	if it.ready {
		heap.Remove(&s.ready[it.prio], it.index)
	} else {
		heap.Remove(&s.timers, it.index)
	}
	if it.kept {
		it.kept = false
		s.kept--
	}
	if it.prio == prioLive {
		s.live--
		s.liveBytes -= it.size
		if it.reconcile {
			s.reconciling--
		}
	}
}

// drop forgets the item it.
func (s *Scheduler) drop(it *item) {
	s.unqueue(it)
	delete(s.pending, it.path)
}

func (s *Scheduler) note(w Work) { s.noteAt(s.cur(), w) }

func (s *Scheduler) noteAt(gen int64, w Work) { s.notes = append(s.notes, note{w: w, gen: gen}) }

// scan queues a scan of dir, due at the given time, unless a queued scan
// of dir or of a directory above it runs no earlier. A scan-mode scan
// does not count: it waits for the low bound.
func (s *Scheduler) scan(dir string, due time.Duration, event bool) {
	for i := range s.scans {
		if r := &s.scans[i]; !r.mode && r.due >= due && inSubtree(dir, r.dir) {
			r.gen = min(r.gen, s.cur())
			r.event = r.event || event
			return
		}
	}
	s.scans = append(s.scans, scanReq{dir: dir, due: due, gen: s.cur(), event: event})
}

// deleted handles the deletion of the file p (IN_DELETE, or a scan that
// no longer finds it): a missed marker if it had a change not read yet,
// and a tombstone if it had a durable version. found is when its
// IN_DELETE was received, or when the scan of a folder below the root
// found it gone (outScan.event), zero otherwise: the tombstone's
// Work.LastEvent.
func (s *Scheduler) deleted(p string, reconcile bool, found time.Time) {
	s.delUnstored(p)
	s.delDenied(p)
	s.refusedLost(p)
	raced := s.racedRead(p)
	unread := s.closeFile(p)
	if f := s.flights[p]; f != nil {
		if unread != 0 {
			f.missed = append(f.missed, f.last)
		}
		f.gone, f.byScan, f.goneFound = true, reconcile, found
		f.goneGen = older(f.goneGen, s.cur())
		f.since, f.next = time.Time{}, time.Time{}
		f.keepLost()
		return
	}
	if h, ok := s.detach(p); ok {
		h.raced = raced
		s.gone(h, reconcile, found)
	}
}

// detach takes p out of the table and the queue.
func (s *Scheduler) detach(p string) (held, bool) {
	e, ok := s.table.Delete(p)
	if !ok {
		return held{}, false
	}
	h := held{path: p, entry: e, item: s.pending[p]}
	if h.item != nil {
		s.drop(h.item)
	}
	return h, true
}

// gone records the end of a path taken out of the table.
func (s *Scheduler) gone(h held, reconcile bool, found time.Time) {
	if h.raced != 0 {
		s.lostRaced(h.path, h.raced)
	}
	if h.item != nil && s.lostUnread(h.item) {
		s.note(Work{Kind: WorkMissed, Path: h.path, LastEvent: h.item.last})
	}
	if h.entry.Version != 0 {
		s.note(Work{Kind: WorkTombstone, Path: h.path, Version: h.entry.Version, Reconcile: reconcile, LastEvent: found})
	}
}

// moved handles one half of a rename. The first half waits for the
// second, with the same cookie, for 100 ms; a moved-from takes its paths
// out of the table at once, so events on a new file at the old path are
// not mixed up with the old one.
func (s *Scheduler) moved(e Event, now time.Time) {
	in := s.inScope(e.Path, e.Dir)
	if e.Op == OpMovedTo && e.Dir {
		s.swapped(e.Path, true)
	}
	if e.Op == OpMovedTo && in {
		s.unpairedAt(e.Path, e.Dir, e.Cookie)
	}
	if in && !e.Dir {
		s.movedInEnds(e.Path, e.Cookie)
	}
	if other := s.halves[e.Cookie]; other != nil && other.op != e.Op {
		delete(s.halves, e.Cookie)
		defer s.stamped(other.gen)()
		if e.Op == OpMovedTo {
			s.land(other, e.Path, in, now)
			return
		}
		from := &half{op: OpMovedFrom, path: e.Path, dir: e.Dir, inScope: in, gen: s.cur()}
		s.detachMoved(from)
		s.land(from, other.path, other.inScope, now)
		return
	} else if other != nil {
		s.unpaired(other) // a second half of the same kind: the first has no pair
	}
	if e.Op == OpMovedTo && in && !e.Dir {
		// The file there is replaced now, also when no moved-from follows:
		// a rename from outside the workspace.
		s.replaced(e.Path)
	}
	h := &half{op: e.Op, path: e.Path, dir: e.Dir, inScope: in, at: now, expire: s.clock(now) + movePairWindow, gen: s.cur()}
	if e.Op == OpMovedFrom {
		s.detachMoved(h)
	}
	s.halves[e.Cookie] = h
}

// unpairedAt ends the moved-from halves, other than that of cookie (0
// for none), of the path to, of a folder above it or, when to is a
// folder, of a path below it, as Advance would: their pairs no longer
// come. to is the target of an in-scope moved-to or an IN_CREATE (a file,
// folder, symlink or hard link made there). The rename that took such a
// file away held the lock of a folder that making or renaming onto to
// needs too, and queued its moved-to under that lock, so that moved-to
// came before this event if it came at all. Their tombstones and missed
// markers so go out before the new file's work, and the new file is the
// latest version there. IN_MODIFY and IN_CLOSE_WRITE take no folder lock
// and can race a rename under the old name, so they end nothing.
func (s *Scheduler) unpairedAt(to string, dir bool, cookie uint32) {
	var ended []*half
	for c, h := range s.halves {
		if c != cookie && h.op == OpMovedFrom && h.inScope &&
			(h.path == to || h.dir && inSubtree(to, h.path) || dir && inSubtree(h.path, to)) {
			delete(s.halves, c)
			ended = append(ended, h)
		}
	}
	slices.SortFunc(ended, func(a, b *half) int {
		if c := cmp.Compare(a.expire, b.expire); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})
	for _, h := range ended {
		s.unpaired(h)
	}
}

// movedInEnds ends the moved-to halves of files at p, other than that of
// cookie (0 for none), as Advance would, before an event that ends the
// file at p: a delete, a moved-from or a moved-to onto p. Such a file came
// from outside the workspace, or from a folder with no watch, and was not
// read yet, as its read waits for the end of the pairing window. Ended,
// its change is pending at p, so the event finds it: a delete or a rename
// over p gives it a missed marker (P1-FR-15), and a rename inside the
// workspace takes it to its new name.
func (s *Scheduler) movedInEnds(p string, cookie uint32) {
	var ended []*half
	for c, h := range s.halves {
		if c != cookie && h.op == OpMovedTo && !h.dir && h.path == p {
			delete(s.halves, c)
			ended = append(ended, h)
		}
	}
	slices.SortFunc(ended, func(a, b *half) int { return cmp.Compare(a.expire, b.expire) })
	for _, h := range ended {
		s.unpaired(h)
	}
}

// detachMoved takes the known paths at or below a moved-from path out
// of the table and the queue into h. Paths being read are marked gone:
// their reads end in a tombstone.
func (s *Scheduler) detachMoved(h *half) {
	if !h.inScope {
		return
	}
	h.unstored = map[string]storeFail{}
	h.quotaRefused = map[string]time.Time{}
	h.denied = map[string]bool{}
	h.clocks = map[string]time.Time{}
	under := func(p string) bool { return p == h.path || h.dir && inSubtree(p, h.path) }
	for p := range s.denied {
		if under(p) {
			h.denied[p] = true
			s.delDenied(p)
		}
	}
	raced := s.racedMoved(h)
	h.recs = map[string]*debt{}
	for p, d := range s.debts {
		if !under(p) {
			continue
		}
		h.recs[p] = d
		delete(s.debts, p)
		// What does not prove that the file that moves was read goes with
		// it, to be read under its new name.
		d.late = slices.DeleteFunc(d.late, func(l paid) bool {
			if !d.over && s.proven(l.gen, l.ctime) {
				return false
			}
			d.unread = older(d.unread, l.gen)
			return true
		})
		s.strike(d)
		d.moving = true
		h.gen = older(h.gen, older(d.unread, d.out))
		if d.exposed {
			h.gen = older(h.gen, d.young)
		}
	}
	s.detachIngest(h)
	keep := func(p string, at time.Time, denied bool) {
		if !denied && !at.IsZero() {
			h.clocks[p] = at
		}
	}
	for p, why := range s.unstored {
		if p == h.path || h.dir && inSubtree(p, h.path) {
			h.unstored[p] = why
			s.delUnstored(p)
		}
	}
	for p, at := range s.quotaRefused {
		if under(p) {
			h.quotaRefused[p] = at
			delete(s.quotaRefused, p)
		}
	}
	if !h.dir {
		if f := s.flights[h.path]; f != nil {
			if !f.gone {
				f.from, f.goneFound = h, s.now()
			}
			f.gone = true
			f.goneGen = older(f.goneGen, s.gen)
			f.keepLost()
			h.flown = []string{h.path}
			keep(h.path, earliest(f.since, f.next), f.denied)
			f.since, f.next = time.Time{}, time.Time{}
		} else if x, ok := s.detach(h.path); ok {
			x.raced = raced[h.path]
			h.held = []held{x}
			if x.item != nil {
				keep(h.path, x.item.since, x.item.denied)
			}
		}
		return
	}
	for p, f := range s.flights {
		if inSubtree(p, h.path) {
			if !f.gone {
				f.from, f.goneFound = h, s.now()
			}
			f.gone = true
			f.goneGen = older(f.goneGen, s.gen)
			f.keepLost()
			h.flown = append(h.flown, p)
			keep(p, earliest(f.since, f.next), f.denied)
			f.since, f.next = time.Time{}, time.Time{}
		}
	}
	s.table.DeleteSubtree(h.path, func(p string, e Entry) {
		if s.flights[p] == nil {
			h.held = append(h.held, held{path: p, entry: e, raced: raced[p]})
		}
	})
	for i := range h.held {
		if it := s.pending[h.held[i].path]; it != nil {
			h.held[i].item = it
			keep(it.path, it.since, it.denied)
			s.drop(it)
		}
	}
	slices.SortFunc(h.held, func(a, b held) int { return strings.Compare(a.path, b.path) })
}

// detachIngest takes the ingest entries at or below a moved-from path into
// h, before its paths leave the table, so they move with their files.
func (s *Scheduler) detachIngest(h *half) {
	h.ingest = map[string]IngestClass{}
	take := func(p string) {
		class, ok := s.ingest[p]
		if !ok {
			return
		}
		e, known := s.table.Lookup(p)
		if !known && !s.inScanMode(p) {
			return // deleted already: ingestStats counts it
		}
		delete(s.ingest, p)
		if e.Version == 0 {
			h.ingest[p] = class
		}
	}
	if !h.dir {
		take(h.path)
		return
	}
	for p := range s.ingest {
		if inSubtree(p, h.path) {
			take(p)
		}
	}
}

// landIngest gives the ingest entries of from to the new names of their
// files below to.
func (s *Scheduler) landIngest(from *half, to string) {
	for p, class := range from.ingest {
		q := to + p[len(from.path):]
		if !s.inScope(q, false) {
			s.ingestGone++
			continue
		}
		if _, replaced := s.ingest[q]; replaced {
			s.ingestGone++
		}
		s.ingest[q] = class
		// A file that back-pressure dropped is not among the paths that
		// moved: the folder's new name takes over its scan mode, also
		// inside one, as a scan offered before the rename may have
		// passed that name.
		if _, known := s.table.Lookup(q); from.dir && !known && s.flights[q] == nil {
			s.rescan(to, s.now())
		}
	}
}

// land completes the rename of from to the path to.
func (s *Scheduler) land(from *half, to string, toInScope bool, now time.Time) {
	s.settleFinished(from, func(p string) bool { return toInScope && s.inScope(to+p[len(from.path):], false) })
	if !toInScope {
		// Moved to an excluded name: out of scope, as a delete.
		for p, d := range from.recs {
			s.loseMoved(p, d)
		}
		for _, h := range from.held {
			s.gone(h, false, now)
		}
		s.ingestGone += len(from.ingest)
		return
	}
	defer s.landIngest(from, to)
	// A refused file is still not read under its new name.
	defer func() {
		for p := range from.denied {
			if q := to + p[len(from.path):]; s.inScope(q, false) {
				s.setDenied(q, now)
				s.requeue(q, s.clock(now)+settleDelay, now)
			}
		}
	}()
	// The waiting samples move with their files, once the reads of the new
	// names are queued.
	defer func() {
		for p, at := range from.clocks {
			s.carry(to+p[len(from.path):], at)
		}
	}()
	// What was not stored under the old name is not under the new one.
	defer func() {
		for p, why := range from.unstored {
			if q := to + p[len(from.path):]; s.inScope(q, false) {
				s.keepUnstored(q, why, now, now)
			}
		}
		for p, at := range from.quotaRefused {
			if q := to + p[len(from.path):]; s.inScope(q, false) {
				s.quotaRefused[q] = at
			}
		}
	}()
	// What is owed at names that neither a known file nor a read covers.
	defer func() {
		for p, d := range from.recs {
			q := to + p[len(from.path):]
			if !s.inScope(q, false) {
				s.loseMoved(p, d)
				continue
			}
			s.landDebt(from, p, q)
			if n := s.debts[q]; n != nil && n.unread != 0 && s.pending[q] == nil && s.flights[q] == nil {
				s.dirty(q, now, settleDelay)
			}
		}
	}()
	if !from.dir {
		if len(from.held) == 0 {
			// Nothing known moved (or it is being read): a create.
			for _, p := range from.flown {
				if f := s.flights[p]; f != nil {
					f.moved = true
				}
			}
			s.replaced(to)
			s.landDebt(from, from.path, to)
			s.dirty(to, now, settleDelay)
			return
		}
		s.landFile(from, from.held[0], to, now, true)
		return
	}
	for _, h := range from.held {
		q := to + h.path[len(from.path):]
		if !s.inScope(q, false) {
			if d := from.recs[h.path]; d != nil {
				s.loseMoved(h.path, d)
				delete(from.recs, h.path)
			}
			s.gone(h, false, now)
			continue
		}
		s.landFile(from, h, q, now, false)
	}
	for _, p := range from.flown {
		q := to + p[len(from.path):]
		if !s.inScope(q, false) {
			continue // the read ends in a tombstone of p
		}
		if f := s.flights[p]; f != nil {
			f.moved = true
		}
		s.landDebt(from, p, q)
		s.dirty(q, now, settleDelay)
	}
	s.scan(to, s.clock(now), true)
}

// landFile moves the known path h to q. The rename gives q a version
// with the object of h's last durable version; if h had a change not
// read yet, or the file on disk is not the one h knew, q is read after
// that. A change of q that was not read yet is lost: it gets a missed
// marker. With nothing durable at h, q is new content: a modify of q,
// as for an atomic save. checkStat says to lstat q (a file rename keeps
// the inode, size and mtime but changes the ctime); a directory move
// keeps the tuple of the files below it.
func (s *Scheduler) landFile(from *half, h held, q string, now time.Time, checkStat bool) {
	// The new name is read for what the old one still owes, and instead of
	// a second read that no event may replace.
	d := from.recs[h.path]
	owes := d != nil && (d.unread != 0 || d.young != 0 && d.exposed)
	s.replaced(q)
	s.landDebt(from, h.path, q)
	if f := s.flights[q]; f != nil {
		// q is being read: its reader sees a new file. h ends here.
		f.dirtied, f.gone, f.last, f.scanned = true, false, now, false
		s.owe(q)
		f.next = now // replaced cleared the clocks; carry may move it back
		if h.entry.Version != 0 {
			s.note(Work{Kind: WorkTombstone, Path: h.path, Version: h.entry.Version, LastEvent: now})
		}
		return
	}
	if h.raced != 0 || h.entry.Earlier {
		// The version stored for h is of the file made at h since
		// (racedRead), or of the file there before (Earlier), not of the
		// file moved to q: q gets no version of it, and is read for the
		// change h owes (T1.2.22).
		s.note(Work{Kind: WorkTombstone, Path: h.path, Version: h.entry.Version, LastEvent: now})
		s.dirty(q, now, settleDelay)
		return
	}
	if h.entry.Version == 0 {
		s.dirty(q, now, settleDelay)
		return
	}
	st, changed := h.entry.Stat, h.item != nil || owes
	if checkStat {
		cur, err := s.lstat(q)
		if err == nil && cur.Mode == st.Mode && cur.Size == st.Size && cur.MtimeNs == st.MtimeNs && cur.Inode == st.Inode {
			st = cur
		} else {
			changed = true
		}
	}
	s.placeholder--
	ph := s.placeholder
	if err := s.table.Upsert(q, func(e *Entry) { *e = Entry{Stat: st, Version: ph, State: PathClean} }); err != nil {
		return
	}
	s.notes = append(s.notes, note{w: Work{Kind: WorkRename, Path: q, From: h.path, Version: h.entry.Version, LastEvent: now}, placeholder: ph, gen: s.cur()})
	if changed {
		s.dirty(q, now, settleDelay)
	}
}

// replaced records that a rename replaced what was at p, the target. A
// change of p not read yet is lost: a pending one gets its missed marker
// at once, and a read in progress keeps the time of its change for the
// marker it gets if it finds no file in scope, or reads the file that
// replaced its own (finish): the inode at p now tells that file.
func (s *Scheduler) replaced(p string) {
	raced := s.racedRead(p)
	unread := s.closeFile(p)
	if f := s.flights[p]; f != nil {
		if unread != 0 {
			f.missed = append(f.missed, f.last)
		}
		s.newFile(p, f)
		f.since, f.next, f.denied = time.Time{}, time.Time{}, false
		f.keepLost()
		return
	}
	s.delUnstored(p) // the content that was not stored is gone
	s.delDenied(p)
	s.refusedLost(p)
	if it := s.pending[p]; it != nil {
		if s.lostUnread(it) {
			s.note(Work{Kind: WorkMissed, Path: p, LastEvent: it.last})
		}
		s.drop(it)
		return
	}
	if raced != 0 {
		s.lostRaced(p, raced)
	}
}

// racedRead tells a read reported before the scheduler handled the event
// that replaced, deleted or moved away the file it went out for, which
// read the file made at p since (T1.2.20): p has no read queued or out,
// and the version stored for p is of the file at p now. The change the
// read went out for was never read. It returns the time of that change
// (Entry.Event), 0 if the read did not race.
//
// The inode tells the file the read read; the filesystem may have given
// its number again to a file made after the read (ext4 does). A file read
// before the event was last changed no later than the ctime it was read
// with, and the file at p now was made after that, since the read saw no
// change: a birth time after that ctime is a newer file, one not after it
// the file read, also when it was written in place since. With no birth
// time, a ctime after that ctime counts as a newer file.
//
// What the read paid goes back to the debt of p: it is no proof that the
// file the read went out for was read, so the delete, the replacement or
// the move out loses it for every barrier that waits for it (closeFile,
// loseMoved), and a move inside the workspace has the new name read for
// it.
func (s *Scheduler) racedRead(p string) int64 {
	if s.flights[p] != nil || s.pending[p] != nil {
		return 0
	}
	e, ok := s.table.Lookup(p)
	if !ok || e.State != PathClean || e.Version <= 0 || e.Event == 0 {
		return 0
	}
	if !s.readHere(p, e.Stat) {
		return 0
	}
	_ = s.table.Upsert(p, func(e *Entry) { e.Event = 0 })
	if d := s.debts[p]; d != nil {
		for _, l := range d.late {
			d.unread = older(d.unread, l.gen)
		}
		d.late = nil
	}
	return e.Event
}

// readHere tells that a read with the stat st read the file at p now: p
// holds the inode read, and that file was not born after the ctime read
// (with no birth time, its ctime is not after it), the rule of racedRead.
// finish asks it for a read whose file was deleted or moved away while it
// was out, with no file made at p since that the scheduler heard of
// (flight.over): a file of a folder moved in or made above p gives no
// event of its own (T1.2.22).
func (s *Scheduler) readHere(p string, st Stat) bool {
	cur, birth, err := s.born(p)
	if err != nil || cur.Inode != st.Inode {
		return false
	}
	return !(birth != 0 && birth > st.CtimeNs || birth == 0 && cur.CtimeNs > st.CtimeNs)
}

// racedMoved runs racedRead for the paths that the moved-from h takes
// away: its file, or the files of its folder that are clean with an event
// time, the only ones racedRead can tell. It returns the times of the
// changes lost by path. A folder with no folder left at its old path has
// no file there for racedRead to find: one lstat tells it, not one per
// file (T1.2.22).
func (s *Scheduler) racedMoved(h *half) map[string]int64 {
	var raced map[string]int64
	check := func(p string) {
		if ev := s.racedRead(p); ev != 0 {
			if raced == nil {
				raced = map[string]int64{}
			}
			raced[p] = ev
		}
	}
	if !h.dir {
		check(h.path)
		return raced
	}
	if st, err := s.lstat(h.path); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil
	}
	var paths []string
	for p, e := range s.table.Subtree(h.path) {
		if e.State == PathClean && e.Version > 0 && e.Event != 0 {
			paths = append(paths, p)
		}
	}
	for _, p := range paths {
		check(p)
	}
	return raced
}

// lostRaced records the loss of the change of p at event (wall ns) that
// a read that raced the events of p never read (racedRead): its missed
// marker, and a loss for every barrier that runs and began after it. A
// barrier that began after the read was reported did not wait for the
// change, as it was paid. Its since is on the coarse clock, which lags
// the wall clock by up to a tick: a since in the tick of the event counts
// as after it, so the worst case is an extra loss, never a barrier that
// says ok while a change from before it was lost.
func (s *Scheduler) lostRaced(p string, event int64) {
	s.note(Work{Kind: WorkMissed, Path: p, LastEvent: time.Unix(0, event).UTC()})
	for _, r := range s.runs {
		if r.since > event-int64(coarseTick) {
			r.lost = true
		}
	}
}

// carry gives the waiting sample that started at at to p, the new name of
// its file, if a read of p is queued or out.
func (s *Scheduler) carry(p string, at time.Time) {
	if f := s.flights[p]; f != nil {
		f.next = earliest(f.next, at)
	} else if it := s.pending[p]; it != nil {
		it.since = earliest(it.since, at)
	}
}

// refusedLost ends the refusal of p, whose file is deleted or replaced:
// a refused change with no read pending or out for p is missed.
func (s *Scheduler) refusedLost(p string) {
	at, ok := s.quotaRefused[p]
	delete(s.quotaRefused, p)
	if ok && !at.IsZero() && s.pending[p] == nil && s.flights[p] == nil {
		s.note(Work{Kind: WorkMissed, Path: p, LastEvent: at})
	}
}

// newFile records in f the first file found at p once the file that the
// read f is for was renamed over or deleted (over).
func (s *Scheduler) newFile(p string, f *flight) {
	if f.over != 0 {
		return
	}
	if st, err := s.lstat(p); err == nil {
		f.over, f.overCtime = st.Inode, st.CtimeNs
	}
}

// settleFinished ends the moved-from h for the reads it kept (finished)
// and for those still out: moved tells whether the file at p went to a
// name in scope. There the change a read went out for is read under the
// new name, and only the markers of the files that left during the read
// are noted, as finish does for a moved read; elsewhere the read gets the
// marker of that change too if it read the file at p (finished.here). The
// markers come before the tombstone.
func (s *Scheduler) settleFinished(h *half, moved func(p string) bool) {
	for _, p := range h.flown {
		if f := s.flights[p]; f != nil && f.from == h {
			f.from = nil
		}
	}
	for _, r := range h.finished {
		missed := r.missed
		if !moved(r.path) && r.here {
			missed = append(slices.Clone(missed), r.lost)
			slices.SortFunc(missed, time.Time.Compare)
			missed = slices.CompactFunc(missed, time.Time.Equal)
		}
		for _, at := range missed {
			s.noteAt(r.gen, Work{Kind: WorkMissed, Path: r.path, LastEvent: at})
		}
		if r.version != 0 {
			s.noteAt(r.gen, Work{Kind: WorkTombstone, Path: r.path, Version: r.version, Reconcile: r.byScan, LastEvent: r.found})
		}
	}
	h.finished = nil
}

// keepLost keeps the time of the change the read f is for as lost, when
// the file it reads is deleted or replaced, unless an earlier one was
// kept.
func (f *flight) keepLost() {
	if f.lost.IsZero() {
		f.lost = f.last
	}
}

// unpaired ends a rename half whose pair did not come: a moved-from is a
// delete of what it held, a moved-to a create (read after the settle
// delay from its event, or a scan for a directory).
func (s *Scheduler) unpaired(h *half) {
	defer s.stamped(h.gen)()
	if h.op == OpMovedFrom {
		s.settleFinished(h, func(string) bool { return false })
		for p, d := range h.recs {
			s.loseMoved(p, d)
		}
		for _, x := range h.held {
			s.gone(x, false, h.at)
		}
		for p, at := range h.quotaRefused {
			if !at.IsZero() {
				s.note(Work{Kind: WorkMissed, Path: p, LastEvent: at})
			}
		}
		s.ingestGone += len(h.ingest)
		return
	}
	if !h.inScope {
		return
	}
	if h.dir {
		s.scan(h.path, s.clock(h.at), true)
		return
	}
	if h.covered {
		return
	}
	s.dirty(h.path, h.at, settleDelay)
}

// backpressure switches folders to scan mode when the live queue holds
// more than the high bound (section 5.5, spec 5). It takes the folders
// (the parent directory of each pending path) with the most pending
// paths, most first, until the queue is back at the low bound. A folder
// in scan mode loses its pending reads: its paths are clean again with
// the stat of their last durable version (or forgotten if they have
// none), its events no longer queue reads (deletes and renames still
// count) until its scan is offered once the live queue is at the low
// bound, and that scan finds its changes. The gap is the status
// engine's (T1.2.12), from BackpressureDirs; modeScanned ends it.
//
// Scan candidates do not count toward the high bound and are never
// dropped: a scan that finds more changes than the bound would otherwise
// put its folder back in scan mode, and its next scan would find the
// same changes, forever.
func (s *Scheduler) backpressure() {
	if s.live-s.reconciling <= s.highPaths {
		return
	}
	// The reads of unstored paths stay, as a scan may not find them.
	if s.live-s.reconciling-s.kept <= s.highPaths {
		return
	}
	groups := map[string][]*item{}
	for _, it := range s.pending {
		if it.prio == prioLive && !it.reconcile && !s.mustKeep(it.path) && !s.owedRead(s.debts[it.path]) {
			d := path.Dir(it.path)
			groups[d] = append(groups[d], it)
		}
	}
	dirs := slices.Sorted(maps.Keys(groups))
	byCount := slices.Clone(dirs)
	slices.SortStableFunc(byCount, func(a, b string) int { return len(groups[b]) - len(groups[a]) })
	counted := map[string]bool{}
	remaining := s.live - s.reconciling - s.kept
	var chosen []string
	for _, d := range byCount {
		if remaining <= s.lowPaths {
			break
		}
		if counted[d] {
			continue // below a folder chosen already
		}
		chosen = append(chosen, d)
		// The groups at or below d: d itself and the sorted run of
		// those with the prefix d/.
		sub := []string{d}
		if d == "." {
			sub = dirs
		} else {
			i, _ := slices.BinarySearch(dirs, d+"/")
			for ; i < len(dirs) && strings.HasPrefix(dirs[i], d+"/"); i++ {
				sub = append(sub, dirs[i])
			}
		}
		for _, g := range sub {
			if !counted[g] {
				counted[g] = true
				remaining -= len(groups[g])
			}
		}
	}
	for _, d := range chosen {
		md := s.modes[d]
		if md == nil {
			md = &modeDir{from: s.now(), gen: s.cur()}
			s.modes[d] = md
		}
		md.gen = min(md.gen, s.cur())
		s.expose(d)
		// The scans offered so far may have run before the reads were
		// dropped: only a later one counts.
		md.valid, md.scanning = s.scanID+1, false
		s.modeScan(d, 0)
	}
	for g := range counted {
		for _, it := range groups[g] {
			s.drop(it)
			if e, ok := s.table.Lookup(it.path); ok && e.Version != 0 {
				_ = s.table.Upsert(it.path, func(e *Entry) { e.State, e.Deadline = PathClean, 0 })
			} else {
				s.table.Delete(it.path)
			}
			s.leaveToScan(it.path, s.cur())
		}
	}
}

// leaveToScan hands the change of p, which no barrier waits for, to the
// scans of the folders in scan mode above it.
func (s *Scheduler) leaveToScan(p string, gen int64) {
	if d := s.debts[p]; d != nil {
		gen = older(gen, d.unread)
		d.unread = 0
		s.gc(p)
	}
	for d := p; d != "."; {
		d = path.Dir(d)
		if md := s.modes[d]; md != nil {
			md.gen = min(md.gen, gen)
		}
	}
}

// dropping reports whether p is at or below a folder in scan mode whose
// scan was not offered since it lost its reads: a change there is left
// to that scan.
func (s *Scheduler) dropping(p string) bool {
	if len(s.modes) == 0 {
		return false
	}
	for d := p; d != "."; {
		d = path.Dir(d)
		if md := s.modes[d]; md != nil && !md.scanning {
			return true
		}
	}
	return false
}

// leftToScan reports whether a change of p is dropped, for the scan of
// its folder to find: not one a barrier waits for, which a scan from
// before its mark may have passed, and not one of a path that is not
// stored or was refused.
func (s *Scheduler) leftToScan(p string) bool {
	if !s.dropping(p) || s.mustKeep(p) {
		return false
	}
	gen := s.cur()
	if d := s.debts[p]; d != nil {
		gen = older(gen, d.unread)
	}
	if s.owed(gen) {
		return false
	}
	if s.pending[p] != nil {
		return true // its read still goes out, and covers the change
	}
	s.leaveToScan(p, gen)
	return true
}

// inScanMode reports whether p is at or below a folder in scan mode,
// whether or not its scan is out.
func (s *Scheduler) inScanMode(p string) bool {
	if len(s.modes) == 0 {
		return false
	}
	for d := p; ; d = path.Dir(d) {
		if s.modes[d] != nil {
			return true
		}
		if d == "." {
			return false
		}
	}
}

// HoldIngest stops the offers of initial ingest reads while hold is true,
// and starts them again when it is false (the daemon's memory ceiling,
// P1-FR-73, T1.5.4). A read already offered goes on. Live changes, scans,
// renames, tombstones and barriers are not held.
func (s *Scheduler) HoldIngest(hold bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ingestHeld == hold {
		return
	}
	s.ingestHeld = hold
	if !hold && !s.closed {
		s.pump(s.now())
	}
}

// paused reports whether low-priority work waits: the live queue holds
// more than the low bound of paths or pending bytes.
func (s *Scheduler) paused() bool {
	return s.live > s.lowPaths || s.liveBytes > s.maxBytes
}

// pump offers due work in priority order until the worker refuses or
// nothing is left. After Close only notes go out.
func (s *Scheduler) pump(now time.Time) {
	t := s.clock(now)
	s.pumped = t
	s.refused = true // until the loop below ends without a refusal
	for len(s.timers) > 0 && s.timers[0].due <= t {
		it := heap.Pop(&s.timers).(*item)
		it.ready = true
		heap.Push(&s.ready[it.prio], it)
	}
	var blocked map[string]bool
	// A read of a path that a moved-from half holds, at it or below its
	// folder, waits until the half ends, so a new file there gets a later
	// version than the tombstone or missed marker of the file that left.
	// An event that makes a file there ends the half first (unpairedAt):
	// this holds a file that a scan found with no event of its own.
	var pairing map[string]bool // the paths of those halves: a folder?
	awaits := func(p string) bool {
		if len(s.halves) == 0 {
			return false
		}
		if pairing == nil {
			pairing = map[string]bool{}
			for _, h := range s.halves {
				if h.op == OpMovedFrom && h.inScope {
					pairing[h.path] = pairing[h.path] || h.dir
				}
			}
		}
		if _, ok := pairing[p]; ok {
			return true
		}
		for q := path.Dir(p); q != "." && q != "/"; q = path.Dir(q) {
			if pairing[q] {
				return true
			}
		}
		return false
	}
	// A read that goes out for an event after a file was moved in, while
	// the moved-to half still waits, reads the moved-in file: nothing
	// replaced or deleted it since, as such an event ends the half
	// (movedInEnds). The read takes the half's change, which a barrier
	// then waits for, and the half adds none when it ends (unpaired). At
	// an equal time the read may have gone out first: the half then ends
	// as a change of its own.
	var movedIn map[string][]*half
	cover := func(p string, f *flight) {
		if len(s.halves) == 0 {
			return
		}
		if movedIn == nil {
			movedIn = map[string][]*half{}
			for _, h := range s.halves {
				if h.op == OpMovedTo && !h.dir && h.inScope {
					movedIn[h.path] = append(movedIn[h.path], h)
				}
			}
		}
		for _, h := range movedIn[p] {
			if f.event.After(h.at) {
				h.covered = true
				f.took = older(f.took, h.gen)
				f.d.out = older(f.d.out, h.gen)
			}
		}
	}
	for progress := true; progress; {
		progress = false
		// Notes in order, each after the earlier notes on its paths and
		// the uncommitted renames on them; blocked collects the paths
		// with a note still waiting, which reads wait for too.
		blocked = map[string]bool{}
		var waiting []note
		for i, n := range s.notes {
			paths := []string{n.w.Path}
			if n.w.Kind == WorkRename {
				paths = append(paths, n.w.From)
			}
			if slices.ContainsFunc(paths, func(p string) bool { return blocked[p] || s.busy[p] > 0 }) {
				for _, p := range paths {
					blocked[p] = true
				}
				waiting = append(waiting, n)
				continue
			}
			if !s.worker.Offer(n.w) {
				s.notes = append(waiting, s.notes[i:]...)
				return
			}
			if n.w.Kind == WorkRename {
				s.committing[commitKey(n.w)] = committingRename{n.placeholder, n.gen, n.w.LastEvent}
				s.busy[n.w.From]++
				s.busy[n.w.Path]++
			}
			progress = true
		}
		s.notes = waiting
		if s.closed {
			break
		}
		for i := 0; i < len(s.scans); {
			r := s.scans[i]
			if r.due > t || r.mode && s.paused() {
				i++
				continue
			}
			if !r.mode {
				w := Work{Kind: WorkScan, Path: r.dir, Scan: s.scanToken + 1}
				if !s.worker.Offer(w) {
					return
				}
				s.scanToken++
				s.outScans = append(s.outScans, outScan{id: w.Scan, gen: r.gen, overflow: r.overflow, event: r.event})
				s.scans = slices.Delete(s.scans, i, i+1)
				progress = true
				continue
			}
			md := s.modes[r.dir]
			if md == nil { // cannot happen: a request goes with its folder
				s.scans = slices.Delete(s.scans, i, i+1)
				continue
			}
			if md.out != 0 {
				i++ // one walk at a time: wait for the result of the scan out
				continue
			}
			id := s.scanID + 1
			if !s.worker.Offer(Work{Kind: WorkScan, Path: r.dir, Version: id}) {
				return
			}
			// Events from now on queue reads again, since this scan
			// runs after them. The folder stays in scan mode until a
			// valid scan succeeds, and is not offered again before
			// this one reports.
			s.scanID, md.scanning, md.out = id, true, id
			s.scans = slices.Delete(s.scans, i, i+1)
			progress = true
		}
		// Second reads go out in every mode: neither the low bound nor
		// scan mode holds them.
		// An exposed one whose path has a read or rename waiting stays, as
		// a barrier waits for it, until that stores a new version.
		var stay []*recheckReq
		for len(s.rechecks) > 0 && s.rechecks[0].due <= t {
			r := s.rechecks[0]
			d := s.debts[r.path]
			if d == nil || d.young == 0 || d.youngVer != r.version {
				s.rechecks = s.rechecks[1:] // read, moved or gone since
				continue
			}
			e, known := s.table.Lookup(r.path)
			current := known && e.Version == r.version && s.inScope(r.path, false)
			waiting := s.pending[r.path] != nil || s.flights[r.path] != nil
			if !current || waiting && !d.exposed {
				d.young = 0 // superseded by a later change
				s.gc(r.path)
				s.rechecks = s.rechecks[1:]
				continue
			}
			if waiting || e.State != PathClean || s.busy[r.path] > 0 || blocked[r.path] {
				stay = append(stay, r)
				s.rechecks = s.rechecks[1:]
				continue
			}
			if !s.worker.Offer(Work{Kind: WorkRead, Path: r.path, Recheck: true, Version: r.version}) {
				s.rechecks = append(stay, s.rechecks...)
				return
			}
			s.rechecks = s.rechecks[1:]
			_ = s.table.Upsert(r.path, func(e *Entry) { e.State, e.Deadline = PathReading, 0 })
			young := d.young
			d = s.take(r.path)
			s.flights[r.path] = &flight{version: r.version, last: now, recheck: true, young: young, d: d, took: d.out}
			progress = true
		}
		s.rechecks = append(stay, s.rechecks...)
		for p := range numPrio {
			if p > prioLive && (s.paused() || s.ingestHeld) {
				break
			}
			q := &s.ready[p]
			// A read waits for the renames on its path, so its version
			// comes after theirs.
			var later []*item
			for len(*q) > 0 {
				it := (*q)[0]
				if s.busy[it.path] > 0 || blocked[it.path] || awaits(it.path) {
					heap.Pop(q)
					later = append(later, it)
					continue
				}
				var changed time.Time
				if !it.since.IsZero() || it.subtree {
					changed = it.last
				}
				w := Work{Kind: WorkRead, Path: it.path, LastEvent: changed, Reconcile: it.reconcile, Ingest: it.prio > prioLive}
				// The read again of a second read goes out as one, with
				// the first read's version, so the worker can tell a file
				// that replaced it (T1.2.26).
				stored := it.stored && it.since.IsZero()
				if e, ok := s.table.Lookup(it.path); stored && ok && e.Version != 0 {
					w.Recheck, w.Version = true, e.Version
				}
				if !s.worker.Offer(w) {
					for _, x := range later {
						heap.Push(q, x)
					}
					return
				}
				s.drop(it)
				d := s.take(it.path)
				f := &flight{
					last: it.last, tries: it.tries, reconcile: it.reconcile, tried: it.tried,
					since: it.since, denied: it.denied, subtree: it.subtree, d: d, took: d.out,
					stored: stored,
				}
				if !it.since.IsZero() {
					f.event = it.last
					cover(it.path, f)
				}
				_ = s.table.Upsert(it.path, func(e *Entry) {
					f.version = e.Version
					e.State, e.Deadline = PathReading, 0
				})
				s.flights[it.path] = f
				progress = true
			}
			for _, x := range later {
				heap.Push(q, x)
			}
		}
	}
	s.refused = false
}

// lstatBeneath returns the tuple of rel, a path relative to the root,
// without following a link anywhere below the root, as Scan does: a path
// whose ancestor is a link is gone (ELOOP). A root that cannot be opened
// is not the absence of rel: its error is not one that gone accepts.
//
// It costs an open, an openat2, an fstatat and two closes, under the
// scheduler lock, per scan candidate and per IN_ATTRIB. That is small
// for the candidates of an overflow or a subtree scan. A scan where
// every file is a candidate (the rebuild of issue #54) would hold the
// lock for one such batch per file: keeping the root open for the
// scheduler's life, or checking the candidates outside the lock, is the
// fix if a measurement asks for it. Neither is done yet, since a cached
// root descriptor would keep pointing at a root that was moved away.
func (s *Scheduler) lstatBeneath(rel string) (Stat, error) {
	var st Stat
	err := s.beneath(rel, func(dirFD int, name string) error {
		var x unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &x, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		st = statOf(&x)
		return nil
	})
	return st, err
}

// beneath calls stat with the folder of rel, opened beneath the root
// without following a link, and the name of rel in it (lstatBeneath).
func (s *Scheduler) beneath(rel string, stat func(dirFD int, name string) error) error {
	return beneath(s.root, rel, stat)
}

// beneath is Scheduler.beneath for the workspace root.
func beneath(root, rel string, stat func(dirFD int, name string) error) error {
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open root %s: %v", root, err)
	}
	defer unix.Close(rootFD)
	dirFD := rootFD
	if dir := path.Dir(rel); dir != "." {
		dirFD, err = unix.Openat2(rootFD, dir, &unix.OpenHow{
			Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH,
		})
		if err != nil {
			return err
		}
		defer unix.Close(dirFD)
	}
	return stat(dirFD, path.Base(rel))
}

// lstatBorn is lstatBeneath with the birth time of rel in ns, 0 when the
// filesystem does not give one. It costs what lstatBeneath does, and is
// called only for a clean path with a stored version and an event time
// when its file is deleted, replaced or moved away, or a folder above it
// is moved away (racedRead, racedMoved).
func (s *Scheduler) lstatBorn(rel string) (Stat, int64, error) {
	return LstatBorn(s.root, rel)
}

// LstatBorn is the lstat of rel beneath root, with no link followed, and
// its birth time in ns, 0 when the filesystem does not give one. The
// worker asks it for a second read that found another content, to tell
// another file from the same one written (T1.2.26).
func LstatBorn(root, rel string) (Stat, int64, error) {
	var st Stat
	var birth int64
	err := beneath(root, rel, func(dirFD int, name string) error {
		var x unix.Statx_t
		if err := unix.Statx(dirFD, name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &x); err != nil {
			return err
		}
		st = Stat{
			Mode:    uint32(x.Mode),
			Size:    int64(x.Size),
			MtimeNs: x.Mtime.Sec*1e9 + int64(x.Mtime.Nsec),
			CtimeNs: x.Ctime.Sec*1e9 + int64(x.Ctime.Nsec),
			Inode:   x.Ino,
		}
		if x.Mask&unix.STATX_BTIME != 0 {
			birth = x.Btime.Sec*1e9 + int64(x.Btime.Nsec)
		}
		return nil
	})
	return st, birth, err
}

// Stats is a snapshot of the scheduler for the status engine (T1.2.12).
type Stats struct {
	// Pending counts the paths with a change waiting to be read or being
	// read, and Reconciling those of them that a scan found and whose
	// reads have not run out of tries.
	Pending, Reconciling int
	// StoreFailed counts the paths whose write to the store failed and
	// that are not stored, deleted, moved or out of scope since.
	// StoreFailedDiskFull counts those of them that found the disk full.
	// StoreFailedQuota counts, apart, the paths whose content the quota
	// policy refused (Result.Quota).
	StoreFailed, StoreFailedDiskFull, StoreFailedQuota int
	// LagP99 is the p99 of the time from the last event a read covers to
	// its durable end, over the reads of events (not those of a scan, nor
	// initial ingest reads, nor second reads) that ended in the last
	// minute; 0 when there are none.
	LagP99 time.Duration
	// Slow says capture is running behind (`capture_slow`, spec 7).
	Slow bool
	// The paths handed to Ingest: IngestLeft of them have no durable
	// version yet, IngestHolding of those are still to be tried, and
	// IngestUntracked says one of the IngestLeft is untracked. IngestGone
	// counts those that were deleted, moved or taken out of scope before
	// they were read, in all.
	IngestLeft, IngestHolding, IngestGone int
	IngestUntracked                       bool
}

// QuotaRefused returns, sorted, the paths not stored because the quota
// policy refused their content (Result.Quota).
func (s *Scheduler) QuotaRefused() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.quotaRefused))
}

// Stats returns a snapshot of the scheduler.
func (s *Scheduler) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{Pending: len(s.pending), StoreFailed: len(s.unstored)}
	for _, why := range s.unstored {
		if why == failDiskFull {
			st.StoreFailedDiskFull++
		}
	}
	st.StoreFailedQuota = len(s.quotaRefused)
	for _, it := range s.pending {
		if it.reconcile && !it.tried {
			st.Reconciling++
		}
	}
	for _, f := range s.flights {
		if f.recheck && !f.dirtied {
			continue // the content is stored: the second read only checks it
		}
		st.Pending++
		if f.reconcile && !f.tried || f.byScan {
			st.Reconciling++
		}
	}
	now := s.now()
	s.expireLags(s.clock(now))
	lags := make([]time.Duration, len(s.lags))
	for i, l := range s.lags {
		lags[i] = l.lag
	}
	st.LagP99 = p99(lags)
	st.Slow = s.slow(now, lags)
	s.ingestStats(&st)
	s.releaseMaps()
	return st
}

// releaseMaps replaces the maps that hold the ingest and its debts once
// they are empty: a map keeps the size of its peak (T1.5.11). The status
// refresh calls it through Stats.
func (s *Scheduler) releaseMaps() {
	release(&s.pending)
	release(&s.ingest)
	release(&s.debts)
}

// release gives back the memory of an empty map.
func release[V any](m *map[string]V) {
	if len(*m) == 0 {
		*m = map[string]V{}
	}
}

// OldestUnread returns the time of the oldest event that no durable
// version covers yet, over the files waiting to be read or being read,
// leaving out those whose last read was refused, as the waiting samples of
// the lag warning do (slow); over the files taken away while being read,
// by the time they were; and over the notes not handed over yet and the
// renames not reported with Complete, by their Work.LastEvent, and the
// source tombstones of stored renames that wait for a new file (issue
// #167, #218). ok is false when there is none.
func (s *Scheduler) OldestUnread() (at time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.pending {
		if !it.denied && !it.since.IsZero() {
			at = earliest(at, it.since)
		}
	}
	for _, f := range s.flights {
		if !f.denied {
			at = earliest(at, earliest(f.since, f.next))
		}
		if f.gone {
			at = earliest(at, f.goneFound) // its tombstone is to come
		}
	}
	for _, n := range s.notes {
		at = earliest(at, n.w.LastEvent)
	}
	for _, r := range s.committing {
		at = earliest(at, r.at)
	}
	for _, a := range s.aways {
		at = earliest(at, a.n.w.LastEvent) // a rename's source tombstone, held
	}
	return at, !at.IsZero()
}

// slow says capture is running behind (spec 7, `capture_slow`): the p99 of
// the finished samples lags and the waiting samples is over lagTarget and
// at least lagSamples of them are, or a file has waited over lagStuck.
func (s *Scheduler) slow(now time.Time, lags []time.Duration) bool {
	var waiting []time.Duration
	for _, it := range s.pending {
		if !it.denied && !it.since.IsZero() {
			waiting = append(waiting, now.Sub(it.since))
		}
	}
	for _, f := range s.flights {
		if at := earliest(f.since, f.next); !f.denied && !at.IsZero() {
			waiting = append(waiting, now.Sub(at))
		}
	}
	if len(waiting) > 0 && slices.Max(waiting) > lagStuck {
		return true
	}
	all := append(waiting, lags...)
	over := 0
	for _, d := range all {
		if d > lagTarget {
			over++
		}
	}
	return over >= lagSamples && p99(all) > lagTarget
}

// p99 sorts d and returns its p99 by nearest rank, 0 when d is empty.
func p99(d []time.Duration) time.Duration {
	n := len(d)
	if n == 0 {
		return 0
	}
	slices.Sort(d)
	return d[(99*n+99)/100-1]
}

const (
	// lagWindow is how long a finished read counts toward Stats.LagP99
	// and Stats.Slow.
	lagWindow = time.Minute
	// lagTarget is the lag target of spec 2.1. lagSamples and lagStuck
	// are provisional (issue #106).
	lagTarget  = time.Second
	lagSamples = 3
	lagStuck   = 10 * time.Second
)

func (s *Scheduler) addLag(now time.Time, lag time.Duration) {
	t := s.clock(now)
	s.expireLags(t)
	s.lags = append(s.lags, lagSample{at: t, lag: lag})
}

// expireLags drops the lags of reads that ended lagWindow or more before t.
func (s *Scheduler) expireLags(t time.Duration) {
	i := 0
	for i < len(s.lags) && t-s.lags[i].at >= lagWindow {
		i++
	}
	s.lags = s.lags[i:]
}

// ScanModePeriod is a period a folder spent in scan mode: From is when it
// entered, To when it left, zero while it is still in scan mode.
type ScanModePeriod struct {
	Dir      string
	From, To time.Time
}

// ScanModePeriods returns the folders in scan mode now, sorted, each with
// the time it entered, and the periods of scan mode that ended since the
// last call, in the order they ended, so the status engine records a gap
// for every period, also one that began and ended between two calls.
func (s *Scheduler) ScanModePeriods() (open, ended []ScanModePeriod) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range slices.Sorted(maps.Keys(s.modes)) {
		open = append(open, ScanModePeriod{Dir: d, From: s.modes[d].from})
	}
	ended, s.ended = s.ended, nil
	return open, ended
}

// Unfinished returns, sorted and once each, the paths of the work not
// done: the tombstones, renames and missed markers not offered yet, and
// the reads and renames offered and not reported with Complete. After
// Close it is empty once the shutdown drain is over; what it still holds
// when the drain's bound runs out is what the daemon records a gap for.
// Work handed to the worker that needs no report (a tombstone, a missed
// marker) is the worker's to account for.
func (s *Scheduler) Unfinished() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	paths := map[string]bool{}
	add := func(w Work) {
		paths[w.Path] = true
		if w.Kind == WorkRename {
			paths[w.From] = true
		}
	}
	for _, n := range s.notes {
		add(n.w)
	}
	for w := range s.committing {
		add(w)
	}
	for p := range s.flights {
		paths[p] = true
	}
	return slices.Sorted(maps.Keys(paths))
}
