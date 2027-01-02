// This file is the scheduler's part of the barrier (T1.2.9, spec section
// 2.2). Every change the scheduler learns of is owed by the debt record
// of the file that holds it, and a debt ends in only four ways: it is
// paid by a durable read of that file, it moves with the file to its new
// name, it is forgiven because the scope excludes the path, or it is lost,
// which every barrier that began after the change and no later than the
// deletion or replacement of the file is told. A path that drops an item,
// a read or a second read cannot clear a debt, so a forgotten path makes
// a barrier time out and never lets it say ok.
//
// Changes are ordered by generation: Begin starts a new one, and a barrier
// waits for the debts of the older ones only, so changes that come while
// it runs do not hold it. 0 is no generation.

package capture

import (
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"slices"
	"time"
)

// debt is what the current file at a path owes.
type debt struct {
	unread int64 // the oldest change that no read out covers
	out    int64 // what the read out is for
	young  int64 // the change whose second read is pending
	// youngVer is the version that second read checks.
	youngVer int64
	// late are the debts that reads of p paid and a barrier waits for: an
	// event not handled yet may say that they read another file.
	late []paid
	// struck is the generation when the file was deleted, replaced or
	// moved away, and refused when its last read was refused or its
	// content refused by the quota.
	struck, refused int64
	// ino is the inode a scan or first read found, 0 if none, and nextIno
	// that of a file found while a read is out.
	ino, nextIno uint64
	// exposed says that no event may have ended a write of the file at
	// some time since the oldest unpaid read of it (spec 2.2 step 3), and
	// moving that the file is between the two halves of a rename, and over
	// that a folder came to a path above it, with files of its own.
	exposed, moving, over bool
}

// paid is one debt of gen that a read of path paid with content of ctime.
// at is the generation when the file that owed it was deleted, replaced or
// moved away, 0 while it is there.
type paid struct {
	path           string
	gen, ctime, at int64
}

// run is one barrier that runs.
type run struct {
	since int64 // the coarse clock before the call
	// marked is the coarse clock at the mark: a change with an older
	// ctime came before it.
	marked int64
	lost   bool
	late   bool // a read paid a debt since the last call of Late
}

// older returns the older of two generations.
func older(a, b int64) int64 {
	if a == 0 || b != 0 && b < a {
		return b
	}
	return a
}

// cur is the generation of what is being made now.
func (s *Scheduler) cur() int64 {
	if s.stamp != 0 {
		return s.stamp
	}
	return s.gen
}

// stamped makes what follows, until the returned function runs, inherit
// gen, or the older generation in force.
func (s *Scheduler) stamped(gen int64) func() {
	old := s.stamp
	s.stamp = older(gen, old)
	return func() { s.stamp = old }
}

// owed reports whether a barrier that runs waits for work of gen.
func (s *Scheduler) owed(gen int64) bool {
	for g := range s.runs {
		if gen != 0 && gen < g {
			return true
		}
	}
	return false
}

// owedRead reports whether a barrier that runs waits for the read of d: a
// read refused since its mark is its answer.
func (s *Scheduler) owedRead(d *debt) bool {
	if d == nil || d.unread == 0 {
		return false
	}
	for g := range s.runs {
		if d.unread < g && d.refused < g {
			return true
		}
	}
	return false
}

// debtOf returns the record of the file at p, making one.
func (s *Scheduler) debtOf(p string) *debt {
	d := s.debts[p]
	if d == nil {
		d = &debt{}
		s.debts[p] = d
	}
	return d
}

// owe records a change of p that no read covers.
func (s *Scheduler) owe(p string) *debt {
	d := s.debtOf(p)
	d.unread, d.refused = older(d.unread, s.cur()), 0
	return d
}

// take moves what the file at p owes into the read that goes out now.
func (s *Scheduler) take(p string) *debt {
	d := s.debtOf(p)
	d.exposed = d.exposed || s.inScanMode(p) || s.overflowOpen()
	d.out = d.unread
	if d.exposed {
		d.out = older(d.out, d.young)
	}
	d.unread, d.young = 0, 0
	return d
}

// gc forgets the record of p once it owes nothing.
func (s *Scheduler) gc(p string) {
	d := s.debts[p]
	if d != nil && d.unread == 0 && d.out == 0 && d.young == 0 && len(d.late) == 0 && s.flights[p] == nil {
		delete(s.debts, p)
	}
}

// exposedNow reports whether a write of p may end with no event: on macOS
// any path, since a file that stays open sends none (SilentWrites), on
// Linux one in scan mode, in an unwatched folder or under an open overflow.
func (s *Scheduler) exposedNow(p string) bool {
	return s.allExposed || s.inScanMode(p) || s.overflowOpen() || s.watched != nil && !s.watched(path.Dir(p))
}

// SetSilentWrites sets whether a write of any path may end with no event.
// NewScheduler sets SilentWrites; the daemon and the tests set it to run
// the rule of the other system.
func (s *Scheduler) SetSilentWrites(silent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allExposed = silent
}

// youngGone records the missed marker of the file at p, whose record is d,
// as it is deleted, replaced or moved away before its pending second read,
// where every path counts as exposed (spec 2.1, macOS): it may have been
// written while open with no event. A change that was seen (d.unread) and a
// second read that is out get their marker elsewhere.
func (s *Scheduler) youngGone(p string, d *debt) {
	if f := s.flights[p]; !s.allExposed || d.young == 0 || d.unread != 0 || f != nil && f.d == d {
		return
	}
	s.note(Work{Kind: WorkMissed, Path: p, LastEvent: s.now()})
}

// lose records a loss: a change of generation gen was deleted or replaced
// before it was read, handled when the generation was at. Every barrier
// newer than the change and no newer than at hears of it.
func (s *Scheduler) lose(gen, at int64) {
	for g, r := range s.runs {
		if gen != 0 && gen < g && g <= at {
			r.lost = true
		}
	}
}

// losePaid is lose for content of generation gen that was read with ctime:
// for a barrier that began before that ctime it is no proof that the old
// file was read.
func (s *Scheduler) losePaid(gen, ctime, at int64) {
	for g, r := range s.runs {
		if gen < g && g <= at && ctime >= r.since {
			r.lost = true
		}
	}
}

// loseLeft is lose for a file that a scan saw at gen and that left its
// path by the time left (leftAt), found when the generation was at: a
// barrier whose mark came after that time does not hear of it, as a file
// deleted or replaced while step 1 drains the events is not reported
// (spec 2.2).
func (s *Scheduler) loseLeft(gen, left, at int64) {
	for g, r := range s.runs {
		if gen != 0 && gen < g && g <= at && left >= r.marked {
			r.lost = true
		}
	}
}

// proven reports whether content read with ctime is that of the file that
// owed gen, for every barrier that waits for gen. Only a folder that came
// to a path above it can still say otherwise (swapped).
func (s *Scheduler) proven(gen, ctime int64) bool {
	for g, r := range s.runs {
		if gen < g && ctime >= r.since {
			return false
		}
	}
	return true
}

// swapped handles a folder that came to the path to. Its files keep their
// old ctimes, so a read below to may have paid with one of them for a file
// that was there before: what was paid for a file that is gone is lost,
// also when the read or the end of the file is handled later.
func (s *Scheduler) swapped(to string, moved bool) {
	if len(s.runs) == 0 {
		return
	}
	below := func(p string) bool { return p != to && inSubtree(p, to) }
	s.past = slices.DeleteFunc(s.past, func(l paid) bool {
		if !below(l.path) {
			return false
		}
		s.lose(l.gen, l.at)
		return true
	})
	for p, f := range s.flights {
		if f.d != nil && below(p) {
			f.d.over = true
		}
	}
	if !moved {
		return // a new folder: no file was there
	}
	// Two folders that change places: the old one leaves after this.
	for p, d := range s.debts {
		if below(p) {
			d.over = true
		}
	}
}

// overflowed handles an IN_Q_OVERFLOW. The events it dropped may have said
// that another file took the place of any file that owes or owed a change,
// which no read can tell: all that a barrier waits for or was paid is lost.
// Only a pending second read is kept, as it knows the inode of its file.
func (s *Scheduler) overflowed() {
	for _, l := range s.past {
		s.lose(l.gen, l.at)
	}
	for _, d := range s.debts {
		s.lose(d.unread, s.gen)
		for _, l := range d.late {
			s.lose(l.gen, s.gen)
		}
	}
	for _, h := range s.halves {
		for _, d := range h.recs {
			s.lose(d.unread, s.gen)
		}
	}
	for _, f := range s.flights {
		if f.d != nil && !f.recheck {
			s.lose(f.d.out, older(f.d.struck, s.gen))
		}
	}
}

// loseDebt loses everything d owes but the read out, which settle decides.
func (s *Scheduler) loseDebt(d *debt, at int64) {
	s.lose(d.unread, at)
	if d.exposed {
		s.lose(d.young, at)
	}
	d.unread, d.young = 0, 0
}

// strike ends what reads of p paid for d, whose file is gone from p now. A
// folder that comes to a path above p can still lose it (swapped).
func (s *Scheduler) strike(d *debt) {
	d.struck = s.gen
	for _, l := range d.late {
		if d.over {
			s.lose(l.gen, s.gen)
			continue
		}
		s.losePaid(l.gen, l.ctime, s.gen)
		l.at = s.gen
		s.past = append(s.past, l)
	}
	d.late = nil
}

// closeFile ends the file at p, which was deleted or replaced: what it
// owes is lost, and a new file there gets a new record. It returns the
// change that no read covered.
func (s *Scheduler) closeFile(p string) int64 {
	d := s.debts[p]
	if d == nil {
		return 0
	}
	unread := d.unread
	s.youngGone(p, d)
	s.loseDebt(d, s.gen)
	s.strike(d)
	delete(s.debts, p)
	return unread
}

// forgive forgets what the file at p owes: the scope excludes it.
func (s *Scheduler) forgive(p string) {
	delete(s.debts, p)
	if f := s.flights[p]; f != nil {
		f.d = nil
	}
}

// loseMoved ends the record d of the path p, whose file left the workspace
// or the scope with the rename handled when it was struck. A read still
// out decides what it was for.
func (s *Scheduler) loseMoved(p string, d *debt) {
	if f := s.flights[p]; f != nil && f.d == d && f.dirtied {
		f.missed = append(f.missed, f.last)
	}
	s.youngGone(p, d)
	s.loseDebt(d, d.struck)
	d.moving = false
}

// landDebt gives what the file moved from p owes to its new name q. A read
// of p still out no longer pays it: q is read.
func (s *Scheduler) landDebt(from *half, p, q string) {
	d := from.recs[p]
	if d == nil {
		return
	}
	delete(from.recs, p)
	if f := s.flights[p]; f != nil && f.d == d {
		d.unread, d.out, f.d = older(d.unread, d.out), 0, nil
	}
	if d.exposed {
		d.unread = older(d.unread, d.young)
	}
	d.young = 0
	if d.unread == 0 {
		return
	}
	n := s.debtOf(q)
	n.unread = older(n.unread, d.unread)
	n.refused, n.exposed = max(n.refused, d.refused), n.exposed || d.exposed
	if n.ino == 0 {
		n.ino = d.ino
	}
}

// settle pays, keeps or loses what the read f of p was for, first thing
// when it ends. It reports whether the file was exposed, which the second
// read of it inherits.
func (s *Scheduler) settle(p string, f *flight, r Result) (exposed bool) {
	d := f.d
	if d == nil {
		return false
	}
	exposed = d.exposed
	out, at := d.out, d.struck
	d.out = 0
	if at == 0 {
		at = s.gen
	}
	defer func() {
		if d.nextIno != 0 {
			d.ino, d.nextIno = d.nextIno, 0
		}
	}()
	switch {
	case d.moving:
		// What does not prove that the file that moved was read goes with
		// it.
		if r.Outcome == OutcomeDurable && !d.over && s.proven(out, r.Stat.CtimeNs) {
			s.pay(d, paid{p, out, r.Stat.CtimeNs, at})
		} else {
			d.unread = older(d.unread, out)
		}
	case out == 0:
	case r.Outcome == OutcomeDurable:
		d.exposed = false
		ino := d.ino
		d.ino = 0
		switch {
		case ino != 0 && r.Stat.Inode != 0 && ino != r.Stat.Inode:
			s.lose(out, at) // another file was read
		case d.struck == 0:
			s.pay(d, paid{path: p, gen: out, ctime: r.Stat.CtimeNs})
		case d.over:
			s.lose(out, at)
		default:
			s.losePaid(out, r.Stat.CtimeNs, at)
			s.pay(d, paid{p, out, r.Stat.CtimeNs, at})
		}
	case r.Outcome == OutcomeVanished, r.Outcome == OutcomeReplaced:
		// The read again of a second read (T1.2.26) found another file:
		// what it was for is lost, as when the file is gone.
		s.lose(out, at)
	case r.Outcome == OutcomeNotFile:
		// With no event to come, nothing will say what replaced it.
		if d.struck != 0 || s.exposedNow(p) {
			s.lose(out, at)
		} else {
			s.pay(d, paid{path: p, gen: out, ctime: math.MaxInt64})
		}
	case r.Outcome == OutcomeOverSize:
		// Out of scope (spec 1.1): nothing is owed for it, unless
		// another file took the place of the one the read was for.
		if d.struck != 0 && (d.over || f.over != 0) {
			s.lose(out, at)
		}
	case d.struck != 0:
		s.lose(out, at)
	case r.Quota:
		// The change leaves the queue: a barrier does not wait for it, and
		// the refusal makes its answer not OK (Result.Quota).
	default: // OutcomeChanged, OutcomeStoreFailed
		d.unread = older(d.unread, out)
	}
	if r.Denied || r.Quota {
		d.refused = s.gen
	}
	return exposed
}

// pay keeps the debt l that a read paid for the events handled later, while
// a barrier that waits for it runs.
func (s *Scheduler) pay(d *debt, l paid) {
	if !s.owed(l.gen) {
		return
	}
	for g, r := range s.runs {
		r.late = r.late || l.gen < g
	}
	if l.at != 0 {
		s.past = append(s.past, l)
	} else {
		d.late = append(d.late, l)
	}
}

// Begin starts a barrier: the changes the scheduler was told of until now
// are owed to it. Their reads and scans are due at once and go ahead of
// the queue; second reads keep their time. since is the coarse clock
// before the call (CoarseNow). It returns the mark for Owed, Lost, Late
// and End, and the folders in scan mode, which the barrier scans. A caller
// that reads Lost calls Begin only once CoarseNow() != since, so a file a
// scan saw that left before the call is not told as lost (issue #205).
func (s *Scheduler) Begin(since int64) (mark int64, modes []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	t := s.clock(now)
	if os.Getenv("RWS_DEBUG_FSEVENTS") != "" {
		fmt.Fprintf(os.Stderr, "DBG %s Begin aways=%d\n", time.Now().Format("15:04:05.000000"), len(s.aways))
	}
	s.awayEnds(all) // the barrier saw the path absent: it waits for them
	s.gen++
	s.runs[s.gen] = &run{since: since, marked: coarseNow()}
	for _, it := range s.pending {
		s.hurry(it, t)
	}
	for i := range s.scans {
		if !s.scans[i].mode {
			s.scans[i].due = min(s.scans[i].due, t)
		}
	}
	s.pump(now)
	return s.gen, slices.Sorted(maps.Keys(s.modes))
}

// End ends the barrier of mark: what no other barrier waits for goes back
// to its queue, so an ingest it hurried does not stay ahead of live
// changes.
func (s *Scheduler) End(mark int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, mark)
	done := func(l paid) bool { return !s.owed(l.gen) }
	s.past = slices.DeleteFunc(s.past, done)
	for p, d := range s.debts {
		d.late = slices.DeleteFunc(d.late, done)
		s.gc(p)
	}
	for _, it := range s.pending {
		if it.prio == prioBarrier && !s.owedRead(s.debts[it.path]) {
			s.unqueue(it)
			it.prio = it.base
			s.queue(it)
		}
	}
	s.backpressure()
	if !s.closed {
		s.pump(s.now())
	}
}

// Lost says that a change from before mark was deleted or replaced before
// it was read, and that this was handled after mark.
func (s *Scheduler) Lost(mark int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[mark]
	return r != nil && r.lost
}

// Late says that a read paid a change from before mark since the last call:
// the events delivered by now, which may say that it read another file,
// must be handled before Lost is final.
func (s *Scheduler) Late(mark int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[mark]
	if r == nil || !r.late {
		return false
	}
	r.late = false
	return true
}

// Generation returns the generation of the changes that come now.
func (s *Scheduler) Generation() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// TrackScanAt is TrackScan for a scan asked for at generation gen, which
// what it finds inherits. Generation 1 is for a folder with no watch,
// whose changes are of any age.
func (s *Scheduler) TrackScanAt(dir string, gen int64) Work {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scanToken++
	s.outScans = append(s.outScans, outScan{id: s.scanToken, gen: gen})
	return Work{Kind: WorkScan, Path: dir, Scan: s.scanToken}
}

// hurry moves it ahead of the queue, due now.
func (s *Scheduler) hurry(it *item, now time.Duration) {
	s.unqueue(it)
	if it.prio != prioBarrier {
		it.base = it.prio
	}
	it.prio, it.due = prioBarrier, min(it.due, now)
	s.queue(it)
}

// modesOwed returns the folders in scan mode whose scan has to find
// changes from before mark.
func (s *Scheduler) modesOwed(mark int64) []string {
	var out []string
	for d, md := range s.modes {
		if md.gen < mark {
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return out
}

// TrackScan returns the work of a scan of dir that the caller runs and
// reports with Scanned. A barrier waits for it.
func (s *Scheduler) TrackScan(dir string) Work {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scanToken++
	s.outScans = append(s.outScans, outScan{id: s.scanToken, gen: s.cur()})
	return Work{Kind: WorkScan, Path: dir, Scan: s.scanToken}
}

// BarrierScan returns the work of the scan of dir that a barrier runs
// itself and reports with Scanned. It looks for changes of any age, so
// what it finds has generation 1, and is queued in scan mode too. Of a
// folder in scan mode it is a scan that can end scan mode.
func (s *Scheduler) BarrierScan(dir string) Work {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scanToken++
	s.outScans = append(s.outScans, outScan{id: s.scanToken, gen: 1, barrier: true})
	w := Work{Kind: WorkScan, Path: dir, Scan: s.scanToken}
	if md := s.modes[dir]; md != nil {
		s.scanID++
		w.Version, md.out, md.scanning = s.scanID, s.scanID, true
		s.scans = slices.DeleteFunc(s.scans, func(r scanReq) bool { return r.mode && r.dir == dir })
	}
	return w
}

// Owed is what a barrier still waits for.
type Owed struct {
	// Work says that reads, scans, renames or markers of changes from
	// before the mark are not done.
	Work bool
	// Young lists, sorted, the files whose second read the barrier waits
	// for and that is pending (spec 2.2 step 3).
	Young []string
	// Modes lists, sorted, the folders in scan mode whose scan has to
	// find changes from before the mark, of the same moment as Work.
	Modes []string
}

// Owed returns what the barrier of mark still waits for. The tombstones
// and missed markers that the worker has taken are the worker's to wait
// for. A closed scheduler always owes work.
func (s *Scheduler) Owed(mark int64) Owed {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := Owed{Work: s.closed, Modes: s.modesOwed(mark)}
	before := func(gen int64) bool { return gen != 0 && gen < mark }
	for p, d := range s.debts {
		o.Work = o.Work || before(d.unread) && d.refused < mark
		if d.exposed && before(d.young) && d.refused < mark && s.inScope(p, false) {
			o.Young = append(o.Young, p)
		}
	}
	for p, f := range s.flights {
		o.Work = o.Work || before(f.goneGen) // its tombstone
		switch {
		case f.d == nil || !before(f.d.out):
		case f.recheck:
			o.Young = append(o.Young, p)
		default:
			o.Work = true
		}
	}
	for _, n := range s.notes {
		o.Work = o.Work || n.gen < mark
	}
	for _, c := range s.committing {
		o.Work = o.Work || c.gen < mark
	}
	for _, h := range s.halves {
		o.Work = o.Work || h.gen < mark
	}
	for _, r := range s.scans {
		o.Work = o.Work || !r.mode && r.gen < mark
	}
	for _, sc := range s.outScans {
		o.Work = o.Work || !sc.barrier && sc.gen < mark
	}
	slices.Sort(o.Young)
	o.Young = slices.Compact(o.Young)
	return o
}

// Expose records that no event may end a write of the files at or below
// dir: the second reads pending and the reads out there are waited for by
// a barrier (spec 2.2 step 3).
func (s *Scheduler) Expose(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expose(dir)
}

func (s *Scheduler) expose(dir string) {
	// The read again of a second read is trusted no longer (lostUnread).
	for p, it := range s.pending {
		if inSubtree(p, dir) {
			it.stored = false
		}
	}
	for p, d := range s.debts {
		if inSubtree(p, dir) && (d.young != 0 || d.out != 0) {
			d.exposed = true
		}
	}
	for p, f := range s.flights {
		if inSubtree(p, dir) && f.d != nil {
			f.d.exposed = true
			if f.recheck && f.d.out == 0 {
				f.d.out = f.young
			}
		}
	}
}

// overflowOpen reports whether the scan of an IN_Q_OVERFLOW has not
// reported. One that failed leaves the root in scan mode.
func (s *Scheduler) overflowOpen() bool {
	return slices.ContainsFunc(s.scans, func(r scanReq) bool { return r.overflow }) ||
		slices.ContainsFunc(s.outScans, func(o outScan) bool { return o.overflow })
}

// mustKeep reports whether back-pressure may not drop the read of p: the
// content was not stored, or the last read was refused, and a scan may
// not find it.
func (s *Scheduler) mustKeep(p string) bool {
	_, unstored := s.unstored[p]
	return unstored || !s.denied[p].IsZero()
}

// Denied returns, sorted, the files in scope whose last content read was
// refused. They stay pending (spec 2.2).
func (s *Scheduler) Denied() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.denied))
}

// DeniedSince returns the files of Denied, with the time each was first
// refused.
func (s *Scheduler) DeniedSince() map[string]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.denied)
}

// SetBounds sets the low and high bounds of the live queue (section
// 5.5), in paths. Tests use it to reach scan mode with a few files.
func (s *Scheduler) SetBounds(low, high int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lowPaths, s.highPaths = low, high
}
