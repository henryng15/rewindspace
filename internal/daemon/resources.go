package daemon

// This file holds the daemon's resource limits (T1.5.4, spec section 5):
// the low CPU and IO priority and the read rate limit of the initial
// ingest and of compaction (P1-FR-72), and the RSS ceiling (P1-FR-73).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/store"
)

// defaultCeiling is the RSS ceiling (P1-FR-73). A var so tests can raise
// it: they run many registries in one process, whose RSS is not one
// daemon's.
var defaultCeiling int64 = 256 << 20

const (
	// shrinkPercent is the share of the ceiling from which the daemon
	// shrinks its caches, and under which the ingest goes on again
	// (provisional).
	shrinkPercent = 90
	// readRate is the read rate limit of the initial ingest and of
	// compaction, in bytes per second, for the whole daemon (spec
	// section 5).
	readRate = 50 << 20
	// readBurst is how far the limiter lets reads run ahead of the rate
	// after a quiet time.
	readBurst = 100 * time.Millisecond
	// lowWorkers is how many threads run low-priority work.
	lowWorkers = 2
	// shrinkEvery is how often at most the caches are shrunk: each shrink
	// is a full collection (provisional).
	shrinkEvery = 10 * time.Second
	// lowNice is the nice value of the low-priority threads (spec 5).
	lowNice = 10
)

// memoryLimit is the soft limit of the Go runtime for the RSS ceiling.
// Three quarters of it leaves room for what the runtime does not count:
// the binary's own pages and SQLite's allocations (provisional).
func memoryLimit(ceiling int64) int64 {
	return ceiling / 4 * 3
}

// resources are the limits the captures of the daemon share.
type resources struct {
	log *slog.Logger
	// ceiling is the RSS ceiling in bytes; a var so tests can lower it.
	ceiling atomic.Int64
	// rss returns the RSS of the daemon, shrink makes the caches give
	// memory back. Seams for tests.
	rss    func() (int64, error)
	shrink func()
	// now is the clock of the shrink back-off, a seam for tests, and
	// shrunk the time of the last shrink (watchMemory's goroutine only).
	now    func() time.Time
	shrunk time.Time
	// over says the RSS is over the ceiling after the caches shrank: the
	// ingest waits and the status is Degraded (memory_ceiling).
	over atomic.Bool
	// limit paces the reads of the ingest and of compaction, and pace is
	// how compaction calls it (a seam for tests).
	limit *rateLimiter
	pace  func(context.Context, int64) error
	low   *lowPool
	// normal runs the parts of an ingest read that hold a store lock at
	// the normal priority (runNormal); a seam for tests.
	normal func(func())

	started  atomic.Bool // watchMemory runs
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

func newResources(log *slog.Logger) *resources {
	rs := &resources{
		log:    log,
		rss:    readRSS,
		shrink: debug.FreeOSMemory,
		now:    time.Now,
		limit:  newRateLimiter(readRate),
		low:    newLowPool(log),
		normal: runNormal,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	rs.ceiling.Store(defaultCeiling)
	rs.pace = func(ctx context.Context, n int64) error { return rs.limit.wait(ctx, n, nil) }
	return rs
}

// runNormal runs f on a new goroutine and waits for it. Called from a
// pool thread, f runs on a thread at the normal priority: the pool's
// threads run only their own goroutine (LockOSThread). f always ends
// before runNormal returns, so a lock it takes and releases stays paired.
func runNormal(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	<-done
}

// watchMemory checks the RSS now and then every statusTick, applying the
// result to the captures of r, until stopMemory.
func (r *registry) watchMemory() {
	defer close(r.res.done)
	tick := time.NewTicker(statusTick)
	defer tick.Stop()
	for {
		r.checkMemory()
		select {
		case <-r.res.stop:
			return
		case <-tick.C:
		}
	}
}

// checkMemory takes the RSS, shrinks the caches from 90% of the ceiling
// (at most once in shrinkEvery), and holds the ingest while the RSS is
// still over the ceiling after that, until it is under 90% of it. An RSS
// that cannot be read releases the hold.
func (r *registry) checkMemory() {
	rs := r.res
	ceiling := rs.ceiling.Load()
	rss, err := rs.rss()
	if err == nil && rss >= ceiling/100*shrinkPercent && rs.now().Sub(rs.shrunk) >= shrinkEvery {
		rs.shrink()
		rs.shrunk = rs.now()
		rss, err = rs.rss()
	}
	var hold bool
	switch over := rs.over.Load(); {
	case err != nil && over:
		// Not held on a figure the daemon cannot see.
		hold = false
		rs.log.Warn("cannot read the RSS: the initial ingest goes on, the memory ceiling is not checked", "err", err)
	case err != nil:
		rs.log.Warn("cannot read the RSS: the memory ceiling is not checked", "err", err)
		return
	case !over && rss >= ceiling:
		hold = true
		rs.log.Warn("memory ceiling reached: the initial ingest is paused", "rss", rss, "rss_ceiling", ceiling)
	case over && rss < ceiling/100*shrinkPercent:
		hold = false
		rs.log.Info("back under the memory ceiling: the initial ingest goes on", "rss", rss, "rss_ceiling", ceiling)
	default:
		return
	}
	rs.over.Store(hold)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.captures {
		if c.sched != nil {
			c.sched.HoldIngest(hold)
		}
	}
}

// readRSS returns the resident set size of the process.
func readRSS() (int64, error) {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0, fmt.Errorf("/proc/self/statm: %q", b)
	}
	pages, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("/proc/self/statm: %w", err)
	}
	return pages * int64(os.Getpagesize()), nil
}

// stopMemory ends watchMemory and the low-priority threads.
func (rs *resources) stopMemory() {
	rs.stopOnce.Do(func() {
		close(rs.stop)
		if rs.started.Load() {
			<-rs.done
		}
		close(rs.low.stop)
		rs.low.wg.Wait()
	})
}

// compact compacts objs with its reads paced. It runs on the caller's
// thread at normal priority: compaction holds the store lock that the
// capture's writes wait for, and a low-priority thread holding it would
// hold them up whenever other work keeps the CPU or the disk busy
// (review of T1.5.4, finding 3).
func (rs *resources) compact(ctx context.Context, objs *store.ObjectStore) (store.CompactReport, error) {
	return objs.CompactPaced(ctx, rs.pace)
}

// paced returns r with its reads paced by the limiter until ctx ends. A
// read is not paced, and a wait ends, while the channel hurry returns is
// closed.
func (rs *resources) paced(ctx context.Context, r io.Reader, hurry func() <-chan struct{}) io.Reader {
	return &pacedReader{ctx: ctx, r: r, l: rs.limit, hurry: hurry}
}

type pacedReader struct {
	ctx   context.Context
	r     io.Reader
	l     *rateLimiter
	hurry func() <-chan struct{}
}

func (p *pacedReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n <= 0 {
		return n, err
	}
	wake := p.hurry()
	select {
	case <-wake:
		return n, err
	default:
	}
	if werr := p.l.wait(p.ctx, int64(n), wake); werr != nil && err == nil {
		err = werr
	}
	return n, err
}

// rateLimiter paces reads to a rate in bytes per second.
type rateLimiter struct {
	rate float64
	// paced counts the bytes that went through wait.
	paced atomic.Int64

	mu sync.Mutex
	at time.Time // when the bytes taken so far are paid for
}

func newRateLimiter(rate float64) *rateLimiter { return &rateLimiter{rate: rate} }

// wait waits until n more bytes fit in the rate, or ctx ends.
// Reads that come after a quiet time may run ahead of the rate by
// readBurst.
// A closed wake ends the wait early (a barrier hurries the ingest).
func (l *rateLimiter) wait(ctx context.Context, n int64, wake <-chan struct{}) error {
	l.paced.Add(n)
	l.mu.Lock()
	now := time.Now()
	if early := now.Add(-readBurst); l.at.Before(early) {
		l.at = early
	}
	cost := time.Duration(float64(n) / l.rate * float64(time.Second))
	l.at = l.at.Add(cost)
	d := l.at.Sub(now)
	l.mu.Unlock()
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-wake:
		return nil
	case <-ctx.Done():
		// The reader gives up: the others do not wait for these bytes.
		l.mu.Lock()
		l.at = l.at.Add(-cost)
		l.mu.Unlock()
		return ctx.Err()
	}
}

// lowPool runs functions on threads at low CPU and IO priority. Handing
// work to it never waits (take): a capture worker never waits for it
// (review of T1.5.4, finding 1).
type lowPool struct {
	log *slog.Logger
	// slots holds a token for each thread that is free, jobs the
	// functions handed over.
	slots chan struct{}
	jobs  chan func()
	stop  chan struct{}
	once  sync.Once
	wg    sync.WaitGroup
	// mu guards queue and the queued mark of its users. queue holds the
	// users refused a thread, oldest first (takeOrWait): a thread that
	// frees is offered to them in turn (kickWaiting), so no workspace
	// takes every thread back while another one's ingest waits (review
	// of the ingest fix, should-fix 1).
	mu    sync.Mutex
	queue []*lowWaiter
}

func newLowPool(log *slog.Logger) *lowPool {
	p := &lowPool{log: log, slots: make(chan struct{}, lowWorkers), jobs: make(chan func(), lowWorkers), stop: make(chan struct{})}
	for range lowWorkers {
		p.slots <- struct{}{}
	}
	return p
}

// take takes a free thread of the pool without waiting, and reports
// whether there was one. The caller hands it a function with give.
func (p *lowPool) take() bool {
	select {
	case <-p.stop:
		return false
	default:
	}
	p.once.Do(func() {
		p.wg.Add(lowWorkers)
		for range lowWorkers {
			go p.worker()
		}
	})
	select {
	case <-p.slots:
		return true
	default:
		return false
	}
}

// lowWaiter is a user of the pool, such as the ingest of one workspace:
// kick offers the work it was refused a thread for again.
type lowWaiter struct {
	kick   func()
	queued bool // in lowPool.queue, under lowPool.mu
}

// takeOrWait takes a free thread like take. With none free it queues w,
// unless w waits already, and reports false: once a thread frees and the
// users refused before w had their turn, w.kick runs.
func (p *lowPool) takeOrWait(w *lowWaiter) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.take() {
		return true
	}
	if !w.queued {
		w.queued = true
		p.queue = append(p.queue, w)
	}
	return false
}

// forget takes w out of the queue: its user stops.
func (p *lowPool) forget(w *lowWaiter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w.queued {
		w.queued = false
		p.queue = slices.DeleteFunc(p.queue, func(q *lowWaiter) bool { return q == w })
	}
}

// waiting returns how many users wait for a thread.
func (p *lowPool) waiting() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.queue)
}

// kickWaiting offers the free threads to the users waiting, oldest
// first: each is kicked once, until none waits or no thread is free (a
// user kicked took it, or one that was not waiting did).
func (p *lowPool) kickWaiting() {
	for {
		p.mu.Lock()
		if len(p.queue) == 0 || len(p.slots) == 0 {
			p.mu.Unlock()
			return
		}
		w := p.queue[0]
		p.queue = p.queue[1:]
		w.queued = false
		p.mu.Unlock()
		w.kick()
	}
}

// give runs fn on the thread take took, and returns at once. The thread
// is free again when fn returns, and is then offered to the users
// waiting for one (kickWaiting).
func (p *lowPool) give(fn func()) {
	p.jobs <- fn // never waits: a slot was taken for it
}

// worker runs the jobs of the pool on its own thread at low priority. The
// thread is never handed back to the runtime: it ends with the goroutine,
// so no other goroutine runs at its priority. Threads the runtime makes
// while it is locked come from a thread of normal priority.
func (p *lowPool) worker() {
	defer p.wg.Done()
	runtime.LockOSThread()
	if err := lowerPriority(); err != nil {
		p.log.Warn("cannot lower the priority of a background thread", "err", err)
	}
	for {
		select {
		case fn := <-p.jobs:
			fn()
			p.slots <- struct{}{}
			p.kickWaiting()
		case <-p.stop:
			return
		}
	}
}

// ioprioIdle is ioprio_set's value for the idle class, IOPRIO_CLASS_IDLE
// shifted by IOPRIO_CLASS_SHIFT.
const ioprioIdle = 3 << 13

// lowerPriority sets the calling thread to nice lowNice, unless it is
// lower already, and to the idle IO class.
func lowerPriority() error {
	tid := unix.Gettid()
	var errs []error
	// Raising the priority needs a privilege: a thread already nicer
	// than lowNice keeps its value.
	if err := unix.Setpriority(unix.PRIO_PROCESS, tid, lowNice); err != nil && !errors.Is(err, unix.EACCES) {
		errs = append(errs, fmt.Errorf("setpriority: %w", err))
	}
	// ioprio_set(IOPRIO_WHO_PROCESS, tid, idle): on Linux it sets the
	// thread, not the process.
	if _, _, errno := unix.Syscall(unix.SYS_IOPRIO_SET, 1, uintptr(tid), ioprioIdle); errno != 0 {
		errs = append(errs, fmt.Errorf("ioprio_set: %w", errno))
	}
	return errors.Join(errs...)
}
