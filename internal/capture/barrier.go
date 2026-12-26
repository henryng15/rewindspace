// This file is the scheduler's part of the barrier (T1.2.9, spec section
// 2.2). Every change the scheduler holds has a generation: Mark starts a
// new one, and a barrier waits for the work of the older ones only, so
// changes that come while it runs do not hold it.

package capture

import (
	"maps"
	"slices"
	"time"
)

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
	if old != 0 {
		gen = min(gen, old)
	}
	s.stamp = gen
	return func() { s.stamp = old }
}

// owed reports whether a barrier that runs waits for work of gen.
func (s *Scheduler) owed(gen int64) bool {
	for g := range s.barriers {
		if gen < g {
			return true
		}
	}
	return false
}

// Watch starts to track the losses of the changes made until now, before
// the mark is taken. Lost(w) reports them and Unmark(w) ends it.
func (s *Scheduler) Watch() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	s.barriers[s.gen] = false
	return s.gen
}

// Lost says that a change from before g, a watch or a mark, was deleted
// or replaced before it was read, and that this was handled after g.
func (s *Scheduler) Lost(g int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.barriers[g]
}

// Generation returns the generation of the changes that come now.
func (s *Scheduler) Generation() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// TrackScanAt is TrackScan for a scan asked for at generation gen, which
// what it finds inherits.
func (s *Scheduler) TrackScanAt(dir string, gen int64) Work {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scanToken++
	s.outScans = append(s.outScans, outScan{id: s.scanToken, gen: gen})
	return Work{Kind: WorkScan, Path: dir, Scan: s.scanToken}
}

// lose records a loss: a change of generation gen was deleted or replaced
// before it was read, handled when the generation was at. Every watch and
// mark newer than the change and no newer than at hears of it.
func (s *Scheduler) lose(gen, at int64) {
	for g := range s.barriers {
		if gen < g && g <= at {
			s.barriers[g] = true
		}
	}
}

// loseFlight is lose for the changes the read f was for.
func (s *Scheduler) loseFlight(f *flight) {
	if !f.recheck || f.exposed {
		s.lose(f.gen, s.handled(f.lostAt))
	}
	if f.nextGen != 0 {
		s.lose(f.nextGen, s.handled(f.goneAt))
	}
}

// handled returns at, or the generation now for a loss that no event
// announced.
func (s *Scheduler) handled(at int64) int64 {
	if at == 0 {
		return s.gen
	}
	return at
}

// loseDenied is lose for the content of p, whose read was refused, to
// every barrier that runs: it reported p as pending.
func (s *Scheduler) loseDenied(p string) {
	if s.denied[p] {
		s.lose(0, s.gen)
	}
}

// awaited says whether a barrier waits for the second read r: it is
// exposed, and no read of the path was refused since.
func (s *Scheduler) awaited(r *recheckReq) bool { return r.exposed && !s.denied[r.path] }

// youngGen returns the generation of an awaited second read of version of
// p, or 0.
func (s *Scheduler) youngGen(p string, version int64) int64 {
	for _, r := range s.recheckBy[p] {
		if r.version == version && s.awaited(r) {
			return r.gen
		}
	}
	return 0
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

// Mark starts a barrier: the changes the scheduler was told of until now
// are owed to it. Their reads and scans are due at once and go ahead of
// the queue; second reads keep their time. It returns the mark for Owed,
// BarrierScan and Unmark, and the folders in scan mode, which the barrier
// scans.
func (s *Scheduler) Mark() (mark int64, modes []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	t := s.clock(now)
	s.gen++
	s.barriers[s.gen] = false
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

// Unmark ends the barrier of mark: what no other barrier waits for goes
// back to its queue, so an ingest it hurried does not stay ahead of live
// changes.
func (s *Scheduler) Unmark(mark int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.barriers, mark)
	for _, it := range s.pending {
		if it.prio == prioBarrier && !s.owed(it.gen) {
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

// BarrierScan returns the work of the scan of dir that the barrier of
// mark runs itself and reports with Scanned. Its candidates are owed to
// the barrier and are queued in scan mode too. Of a folder in scan mode
// it is a scan that can end scan mode.
func (s *Scheduler) BarrierScan(mark int64, dir string) Work {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scanToken++
	s.outScans = append(s.outScans, outScan{id: s.scanToken, gen: mark - 1, barrier: true})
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
	for _, it := range s.pending {
		o.Work = o.Work || it.gen < mark
	}
	for p, f := range s.flights {
		dirtied := f.nextGen != 0 && f.nextGen < mark
		switch {
		case f.recheck && !dirtied:
			if f.gen < mark && f.exposed {
				o.Young = append(o.Young, p)
			}
		default:
			o.Work = o.Work || f.gen < mark || dirtied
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
	for _, r := range s.rechecks {
		if e, ok := s.table.Lookup(r.path); r.gen < mark && s.awaited(r) && ok && e.Version == r.version && s.inScope(r.path, false) {
			o.Young = append(o.Young, r.path)
		}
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
	for p, f := range s.flights {
		if inSubtree(p, dir) {
			f.exposed = true
		}
	}
	for i := range s.rechecks {
		if inSubtree(s.rechecks[i].path, dir) {
			s.rechecks[i].exposed = true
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
	return unstored || s.denied[p]
}

// Denied returns, sorted, the files in scope whose last content read was
// refused. They stay pending (spec 2.2).
func (s *Scheduler) Denied() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.denied))
}

// SetBounds sets the low and high bounds of the live queue (section
// 5.5), in paths. Tests use it to reach scan mode with a few files.
func (s *Scheduler) SetBounds(low, high int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lowPaths, s.highPaths = low, high
}

// Begin starts a barrier. since is the coarse clock before the call.
func (s *Scheduler) Begin(since int64) (mark int64, modes []string) { return s.Mark() }

// End ends the barrier of mark.
func (s *Scheduler) End(mark int64) { s.Unmark(mark) }
