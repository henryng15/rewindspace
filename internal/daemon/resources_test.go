package daemon

// Tests of the resource limits (T1.5.4): low priority and the read rate
// limit of the ingest and of compaction (P1-FR-72), and the RSS ceiling
// (P1-FR-73).

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// The registries of these tests share one process, whose RSS (under
// -race above all) can pass 256 MiB: no registry holds its ingest for it
// unless its test lowers the ceiling.
func init() { defaultCeiling = 1 << 50 }

// ioprioClassIdle is IOPRIO_CLASS_IDLE.
const ioprioClassIdle = 3

// prio is the CPU and IO priority of a thread.
type prio struct {
	nice, ioClass int
}

// threadPrio returns the priority of the calling thread. The caller keeps
// its goroutine on the thread while it asks.
func threadPrio(t *testing.T) prio {
	b, err := os.ReadFile("/proc/thread-self/stat")
	if err != nil {
		t.Error(err)
		return prio{}
	}
	// The fields after the command name, which ends with the last ')':
	// state is field 3, nice field 19.
	f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+2:]))
	nice, err := strconv.Atoi(f[19-3])
	if err != nil {
		t.Error(err)
	}
	// ioprio_get(IOPRIO_WHO_PROCESS, 0): the calling thread.
	v, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, 1, 0, 0)
	if errno != 0 {
		t.Error(errno)
	}
	return prio{nice: nice, ioClass: int(v >> 13)}
}

// normalPrio is the priority of a thread that runs ordinary goroutines.
func normalPrio(t *testing.T) prio {
	ch := make(chan prio)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		ch <- threadPrio(t)
	}()
	return <-ch
}

// lowPrio is the priority the low-priority threads must have: nice 10, or
// the process's own when it is lower already, and the idle IO class.
func lowPrio(t *testing.T) prio {
	return prio{nice: max(normalPrio(t).nice, lowNice), ioClass: ioprioClassIdle}
}

func TestMemoryLimit(t *testing.T) {
	if got, want := memoryLimit(256<<20), int64(192<<20); got != want {
		t.Errorf("memoryLimit(256 MiB) = %d, want %d (three quarters of the ceiling)", got, want)
	}
}

// The limiter keeps the rate over a run of reads, and a cancelled wait
// returns at once with the context's error.
func TestRateLimiterPaces(t *testing.T) {
	const rate, total, step = 8 << 20, 4 << 20, 64 << 10
	l := newRateLimiter(rate)
	start := time.Now()
	for range total / step {
		if err := l.wait(context.Background(), step, nil); err != nil {
			t.Fatal(err)
		}
	}
	// 4 MiB at 8 MiB/s is 500 ms, less the burst allowed after a quiet
	// time. A busy machine only makes it slower.
	if got, least := time.Since(start), time.Second*total/rate-readBurst; got < least {
		t.Errorf("%d bytes at %d B/s took %v, want at least %v", total, rate, got, least)
	}
	if got := l.paced.Load(); got != total {
		t.Errorf("paced %d bytes, want %d", got, total)
	}

	slow := newRateLimiter(1)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start = time.Now()
	if err := slow.wait(ctx, 1<<20, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("wait after cancel = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("cancelled wait returned after %v", d)
	}
}

// The low-priority threads run at nice 10 and the idle IO class; the
// threads of the other goroutines keep their priority.
func TestLowPoolPriority(t *testing.T) {
	normal := normalPrio(t)
	rs := newResources(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	t.Cleanup(rs.stopMemory)
	var wg sync.WaitGroup
	got := make([]prio, 8)
	for i := range got {
		wg.Add(1)
		runLow(rs, func() {
			defer wg.Done()
			got[i] = threadPrio(t)
		})
	}
	wg.Wait()
	want := lowPrio(t)
	for i, p := range got {
		if p != want {
			t.Errorf("run %d had %+v, want %+v", i, p, want)
		}
	}
	for range 8 {
		if p := normalPrio(t); p != normal {
			t.Fatalf("an ordinary thread has %+v after the pool ran, want %+v", p, normal)
		}
	}
}

// resRegistry is testRegistry with the resources set up by set before
// the registry starts.
func resRegistry(t *testing.T, set func(*resources)) *registry {
	t.Helper()
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	r := newRegistry(filepath.Join(t.TempDir(), "data"), &memKeychain{items: map[string]string{}}, log)
	r.readMounts = func() ([]mounts.Mount, error) { return rootExt4, nil }
	r.procFS = fstest.MapFS{}
	set(r.res)
	r.start(context.Background())
	t.Cleanup(r.stop)
	return r
}

// prioLog records the priority of the thread of the first content read
// of each path, and the bytes the limiter had paced by then.
type prioLog struct {
	mu    sync.Mutex
	prio  map[string]prio
	paced map[string]int64
}

func logPrio(t *testing.T, r *registry) *prioLog {
	l := &prioLog{prio: map[string]prio{}, paced: map[string]int64{}}
	r.failPut = func(rel string) error {
		p := threadPrio(t) // put runs on the read's goroutine, before PutReader
		l.mu.Lock()
		defer l.mu.Unlock()
		if _, ok := l.prio[rel]; !ok {
			l.prio[rel] = p
			l.paced[rel] = r.res.limit.paced.Load()
		}
		return nil
	}
	return l
}

func (l *prioLog) of(rel string) (prio, int64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	p, ok := l.prio[rel]
	return p, l.paced[rel], ok
}

// P1-FR-72: ingest reads run at low CPU and IO priority and are paced by
// the read rate limit; a live read is not: it keeps the normal priority
// and paces nothing.
func TestIngestLowPriorityPaced(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	log := logPrio(t, r)
	root := realTemp(t)
	big := strings.Repeat("i", 1<<20)
	writeFile(t, filepath.Join(root, "ingest.bin"), big)
	id := register(t, r, root, false)
	waitLatest(t, r, id, "ingest.bin", content(big))
	waitCaughtUp(t, r, id)
	if p, _, _ := log.of("ingest.bin"); p != lowPrio(t) {
		t.Errorf("ingest read at %+v, want %+v", p, lowPrio(t))
	}
	after := r.res.limit.paced.Load()
	if after < int64(len(big)) {
		t.Errorf("the limiter paced %d bytes after the ingest of %d", after, len(big))
	}
	writeFile(t, filepath.Join(root, "live.bin"), big)
	waitLatest(t, r, id, "live.bin", content(big))
	if p, _, _ := log.of("live.bin"); p != normalPrio(t) {
		t.Errorf("live read at %+v, want %+v", p, normalPrio(t))
	}
	if got := r.res.limit.paced.Load(); got != after {
		t.Errorf("the limiter paced %d bytes after the live read, want %d as before it", got, after)
	}
}

// P1-FR-72: the ingest keeps to the read rate limit. A busy machine only
// makes it slower, so only the lower bound is checked.
func TestIngestRateLimited(t *testing.T) {
	const rate, size, files = 4 << 20, 2 << 20, 3
	fastStatus(t)
	r := resRegistry(t, func(rs *resources) { rs.limit = newRateLimiter(rate) })
	root := realTemp(t)
	for i := range files {
		writeFile(t, filepath.Join(root, "f"+strconv.Itoa(i)), strings.Repeat(strconv.Itoa(i), size))
	}
	start := time.Now()
	id := register(t, r, root, false)
	waitCaughtUp(t, r, id)
	least := time.Second*files*size/rate - readBurst
	if got := time.Since(start); got < least {
		t.Errorf("the ingest of %d bytes at %d B/s took %v, want at least %v", files*size, rate, got, least)
	}
	if got := r.res.limit.paced.Load(); got < files*size {
		t.Errorf("the limiter paced %d bytes, want at least %d", got, files*size)
	}
}

// Review of T1.5.4, finding 3: compaction holds the store lock, which
// live writes need, so it runs at normal priority (no priority inversion
// under an IO scheduler that honours the idle class); its reads are still
// paced. Only the pool's threads are at low priority and they run only
// pool work, so the thread of a pace call is the thread compaction runs
// on.
func TestCompactionNormalPriorityPaced(t *testing.T) {
	fastStatus(t)
	old := store.MaxPackSize
	store.MaxPackSize = 1 // a pack for each record, so a swept object leaves a pack to compact
	t.Cleanup(func() { store.MaxPackSize = old })
	var c *wsCapture
	var v1 atomic.Int64
	measureWith(t, func(string) int64 {
		if id := v1.Load(); id != 0 && hasVersion(c, id) {
			return gib
		}
		return 0
	})
	var mu sync.Mutex
	var prios []prio
	var paced int64
	r := resRegistry(t, func(rs *resources) {
		pace := rs.pace
		rs.pace = func(ctx context.Context, n int64) error {
			p := threadPrio(t)
			mu.Lock()
			prios = append(prios, p)
			paced += n
			mu.Unlock()
			return pace(ctx, n)
		}
	})
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	c = captureOf(r, id)
	at := time.Now().Add(-10 * 24 * time.Hour).UnixMilli()
	first := oldVersion(t, c, "old.txt", "one", at)
	oldVersion(t, c, "old.txt", "two", at+1000)
	mustSet(t, r, id, "quotaGiB", "1")
	v1.Store(first)
	waitFor(t, "a paced compaction", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return paced > 0
	})
	mu.Lock()
	defer mu.Unlock()
	for _, p := range prios {
		if p != normalPrio(t) {
			t.Errorf("compaction paced from a thread at %+v, want %+v", p, normalPrio(t))
		}
	}
}

// Review of T1.5.4, second pass, finding 2: an ingest read runs on a
// low-priority pool thread, but the parts of it that hold a store lock
// (the pack append, the pack sync and the commit, the group commit and
// the release of its objects) run at the normal priority, so live writes
// waiting for the lock do not wait for a starved thread. A symlink is
// not stored through PutReader, so its hand-offs are only the daemon's
// own (storeLocked: the submit and the release; third review, finding 2).
func TestIngestStoreLockNormalPriority(t *testing.T) {
	for _, c := range []struct {
		name string
		add  func(t *testing.T, root string) (string, version)
		want int
	}{
		{"file", func(t *testing.T, root string) (string, version) {
			big := strings.Repeat("n", 1<<20)
			writeFile(t, filepath.Join(root, "ingest.bin"), big)
			return "ingest.bin", content(big)
		}, 4},
		{"symlink", func(t *testing.T, root string) (string, version) {
			if err := os.Symlink("missing-target", filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
			return "link", version{kind: store.VersionSymlink, content: "missing-target"}
		}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			fastStatus(t)
			var mu sync.Mutex
			var callers, ran []prio
			r := resRegistry(t, func(rs *resources) {
				normal := rs.normal
				rs.normal = func(f func()) {
					caller := threadPrio(t)
					normal(func() {
						p := threadPrio(t)
						mu.Lock()
						callers, ran = append(callers, caller), append(ran, p)
						mu.Unlock()
						f()
					})
				}
			})
			root := realTemp(t)
			rel, stored := c.add(t, root)
			id := register(t, r, root, false)
			waitLatest(t, r, id, rel, stored)
			waitCaughtUp(t, r, id)
			mu.Lock()
			defer mu.Unlock()
			if len(ran) < c.want {
				t.Fatalf("%d store lock parts of the ingest ran at the normal priority, want at least %d", len(ran), c.want)
			}
			for i := range ran {
				if callers[i] != lowPrio(t) || ran[i] != normalPrio(t) {
					t.Errorf("store lock part %d handed from %+v and run at %+v, want from %+v at %+v", i, callers[i], ran[i], lowPrio(t), normalPrio(t))
				}
			}
		})
	}
}

// P1-FR-73 with a tiny ceiling: the caches shrink first; still over the
// ceiling, the ingest pauses and the status is Degraded (memory_ceiling)
// with a gap, while live changes are still captured; back under it, the
// ingest goes on and ends, and the gap ends.
func TestMemoryCeilingPausesIngest(t *testing.T) {
	fastStatus(t)
	var shrinks atomic.Int64
	r := resRegistry(t, func(rs *resources) {
		rs.ceiling.Store(1)
		shrink := rs.shrink
		rs.shrink = func() {
			shrinks.Add(1)
			shrink()
		}
	})
	waitFor(t, "the ceiling reached", r.res.over.Load)
	if shrinks.Load() == 0 {
		t.Error("over the ceiling with no shrink of the caches first")
	}
	// Review of T1.5.4, nit 5: a workspace with no ingest left is not
	// Degraded for it.
	idle := register(t, r, realTemp(t), false)
	waitCaughtUp(t, r, idle)
	var ingestReads atomic.Int64
	r.holdWork = func(_ context.Context, w capture.Work) {
		if w.Kind == capture.WorkRead && w.Ingest {
			ingestReads.Add(1)
		}
	}
	root := realTemp(t)
	files := []string{"a.txt", "b.txt", "c.txt"}
	for _, p := range files {
		writeFile(t, filepath.Join(root, p), p)
	}
	id := register(t, r, root, false)
	res := waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		_, ok := reasonOf(res, causeMemoryCeiling)
		return ok && res.Ingest != nil && res.Ingest.FilesTotal == int64(len(files))
	})
	if res.State != proto.StateDegraded || res.Ingest.FilesProtected != 0 {
		t.Errorf("status over the ceiling = %+v, want Degraded with nothing ingested", res)
	}
	writeFile(t, filepath.Join(root, "live.txt"), "live")
	waitLatest(t, r, id, "live.txt", content("live"))
	time.Sleep(200 * time.Millisecond)
	if n := ingestReads.Load(); n != 0 {
		t.Fatalf("%d ingest reads over the ceiling, want none", n)
	}
	if !hasGap(gapsOf(t, r, id), causeMemoryCeiling, "", true) {
		t.Error("no open memory_ceiling gap over the ceiling")
	}
	if res := waitStatus(t, r, idle, func(res proto.WorkspaceStatusResult) bool { return res.Ingest == nil }); slices.Contains(causes(res), causeMemoryCeiling) {
		t.Errorf("status of a workspace with no ingest left = %+v, want no memory_ceiling", res)
	}
	if hasGap(gapsOf(t, r, idle), causeMemoryCeiling, "", true) {
		t.Error("a memory_ceiling gap on a workspace with no ingest left")
	}

	r.res.ceiling.Store(1 << 50)
	for _, p := range files {
		waitLatest(t, r, id, p, content(p))
	}
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		_, ok := reasonOf(res, causeMemoryCeiling)
		return !ok && res.Ingest == nil
	})
	if !hasGap(gapsOf(t, r, id), causeMemoryCeiling, "", false) {
		t.Error("no ended memory_ceiling gap after the RSS went back under the ceiling")
	}
}

// The ceiling counts after the caches shrank; the ingest goes on again
// only under 90% of the ceiling. Review of T1.5.4, nits 6 and 7: the
// caches shrink at most once in 10 s, and an RSS that cannot be read
// releases the ingest.
func TestMemoryCeilingCheck(t *testing.T) {
	const mib = 1 << 20
	r := newRegistry("", nil, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	r.res.ceiling.Store(256 * mib)
	var rss []int64 // the RSS each call of rss returns, in order; -1 is an error
	var shrinks int
	clock := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	r.res.now = func() time.Time { return clock }
	r.res.rss = func() (int64, error) {
		if len(rss) == 0 {
			return 0, errors.New("no sample left")
		}
		v := rss[0]
		rss = rss[1:]
		if v < 0 {
			return 0, errors.New("injected statm error")
		}
		return v, nil
	}
	r.res.shrink = func() { shrinks++ }
	for _, step := range []struct {
		name    string
		after   time.Duration
		rss     []int64
		shrinks int
		over    bool
	}{
		{"under 90%", 10 * time.Second, []int64{200 * mib}, 0, false},
		{"over 90%, under after the shrink", 10 * time.Second, []int64{240 * mib, 200 * mib}, 1, false},
		{"over the ceiling, under after the shrink", 10 * time.Second, []int64{300 * mib, 250 * mib}, 1, false},
		{"still over after the shrink", 10 * time.Second, []int64{300 * mib, 260 * mib}, 1, true},
		{"over again 1 s after a shrink: no shrink", time.Second, []int64{300 * mib}, 0, true},
		{"under the ceiling, over 90%", 10 * time.Second, []int64{240 * mib, 240 * mib}, 1, true},
		{"under 90%", 10 * time.Second, []int64{220 * mib}, 0, false},
		{"over 11 s after the last shrink", time.Second, []int64{300 * mib, 300 * mib}, 1, true},
		{"RSS cannot be read", 10 * time.Second, []int64{-1}, 0, false},
	} {
		clock = clock.Add(step.after)
		rss, shrinks = step.rss, 0
		r.checkMemory()
		calls := len(step.rss) - len(rss)
		if shrinks != step.shrinks || r.res.over.Load() != step.over || len(rss) != 0 {
			t.Errorf("%s: %d shrinks, over %v, %d samples taken; want %d, %v, %d", step.name,
				shrinks, r.res.over.Load(), calls, step.shrinks, step.over, len(step.rss))
		}
	}
}

// Review of T1.5.4, nit 7: a cancelled wait gives back the time it
// reserved, so the next reader does not wait for bytes never paced. A
// closed wake ends a wait early.
func TestRateLimiterCancelAndWake(t *testing.T) {
	l := newRateLimiter(1 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if err := l.wait(ctx, 10<<20, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait = %v, want context.Canceled", err)
	}
	bound, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	if err := l.wait(bound, 1<<10, nil); err != nil {
		t.Errorf("a 1 KiB wait after a cancelled 10 MiB wait at 1 MiB/s: %v, want it within 2 s", err)
	}

	wake := make(chan struct{})
	time.AfterFunc(20*time.Millisecond, func() { close(wake) })
	start := time.Now()
	if err := l.wait(context.Background(), 10<<20, wake); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("a woken wait returned after %v", d)
	}
}

// runLow runs fn on a thread of the pool, waiting for a free one.
func runLow(rs *resources, fn func()) {
	for !rs.low.take() {
		time.Sleep(time.Millisecond)
	}
	rs.low.give(fn)
}

// Review of T1.5.4, finding 1: taking a thread of the pool never waits;
// with every thread busy it is refused at once, and a thread is free
// again when its function returns.
func TestLowPoolTakeDoesNotWait(t *testing.T) {
	rs := newResources(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	t.Cleanup(rs.stopMemory)
	release := make(chan struct{})
	ended := make(chan struct{}, lowWorkers)
	for range lowWorkers {
		if !rs.low.take() {
			t.Fatal("a free thread was refused")
		}
		rs.low.give(func() {
			<-release
			ended <- struct{}{}
		})
	}
	start := time.Now()
	if rs.low.take() {
		t.Error("take with every thread busy succeeded")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("take with every thread busy returned after %v", d)
	}
	close(release)
	for range lowWorkers {
		<-ended
	}
	waitFor(t, "a free thread", rs.low.take)
}

// slowIngest is a registry whose read rate limit is 1 MiB/s and a
// workspace with two files of size bytes, returned once its ingest reads
// are paced. No read is young, so a barrier waits for no second read.
func slowIngest(t *testing.T, size int) (*registry, string, string) {
	t.Helper()
	old := youngAge
	youngAge = 0
	t.Cleanup(func() { youngAge = old })
	fastStatus(t)
	r := resRegistry(t, func(rs *resources) { rs.limit = newRateLimiter(1 << 20) })
	root := realTemp(t)
	for _, p := range []string{"a1.bin", "a2.bin"} {
		writeFile(t, filepath.Join(root, p), strings.Repeat(p[:2], size/2))
	}
	id := register(t, r, root, false)
	waitFor(t, "paced ingest reads", func() bool { return r.res.limit.paced.Load() > 0 })
	time.Sleep(300 * time.Millisecond) // both reads under way
	return r, id, root
}

// liveAndBarrier writes a file in root and checks that it is stored, and
// that a barrier then succeeds, each within normal bounds.
func liveAndBarrier(t *testing.T, r *registry, id, root string) {
	t.Helper()
	const bound = 2 * time.Second
	start := time.Now()
	writeFile(t, filepath.Join(root, "live.txt"), "live")
	waitLatest(t, r, id, "live.txt", content("live"))
	if d := time.Since(start); d > bound {
		t.Errorf("live.txt stored %v after its write, want within %v", d, bound)
	}
	start = time.Now()
	res := barrier(t, r, id, 3*time.Second)
	if d := time.Since(start); !res.BarrierOK || d > bound {
		t.Errorf("barrier = %+v after %v, want barrier_ok within %v", res, d, bound)
	}
}

// Review of T1.5.4, finding 1: a live change and a barrier during a paced
// ingest of the same workspace are not held up by it. The barrier hurries
// the paced reads it waits for.
func TestPacedIngestLiveSameWorkspace(t *testing.T) {
	r, id, root := slowIngest(t, 4<<20)
	liveAndBarrier(t, r, id, root)
}

// ingestFed registers root and waits until its ingest is queued.
func ingestFed(t *testing.T, r *registry, root string, files int) string {
	t.Helper()
	id := register(t, r, root, false)
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		return res.Ingest != nil && res.Ingest.FilesTotal == int64(files)
	})
	return id
}

// Review of T1.5.4, finding 1: while the paced ingest of one workspace
// holds every low-priority thread, a live change and a barrier of another
// workspace are not held up. The owner decision of 2026-12-26 lifts the
// pace only for the workspace of the barrier. Each file of the first
// workspace is read in one call (3 MiB, under the largest chunk) and then
// waits for the rate: at 1 MiB/s the second one waits about 6 s, so the
// ingest has not ended a second after the other workspace's barrier
// returns; had that barrier ended the waits, it would have.
func TestPacedIngestLiveOtherWorkspace(t *testing.T) {
	r, a, _ := slowIngest(t, 6<<20)
	other := realTemp(t)
	writeFile(t, filepath.Join(other, "b.txt"), "b")
	id := ingestFed(t, r, other, 1)
	liveAndBarrier(t, r, id, other)
	time.Sleep(time.Second)
	if len(versionsOf(t, r, a, "a1.bin")) > 0 && len(versionsOf(t, r, a, "a2.bin")) > 0 {
		t.Error("the ingest of the first workspace ended during the other workspace's barrier: its pace was lifted")
	}
}

// Review of T1.5.4, finding 2: pausing a workspace while another one's
// paced ingest holds every low-priority thread returns at once, and a
// status call meanwhile is not held up.
func TestPauseDuringOtherPacedIngest(t *testing.T) {
	r, a, _ := slowIngest(t, 6<<20)
	other := realTemp(t)
	writeFile(t, filepath.Join(other, "b.txt"), "b")
	b := ingestFed(t, r, other, 1)
	const bound = 2 * time.Second
	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		if _, rerr := r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: b}); rerr != nil {
			t.Errorf("workspace.pause: %+v", rerr)
		}
		done <- time.Since(start)
	}()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	statusOf(t, r, a)
	if d := time.Since(start); d > bound {
		t.Errorf("workspace.status during the pause took %v, want within %v", d, bound)
	}
	if d := <-done; d > bound {
		t.Errorf("workspace.pause took %v, want within %v", d, bound)
	}
	// The stop of a workspace whose own paced reads are under way does
	// not wait for the rate either: its drain reads them unpaced.
	start = time.Now()
	if _, rerr := r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: a}); rerr != nil {
		t.Fatalf("workspace.pause: %+v", rerr)
	}
	if d := time.Since(start); d > bound {
		t.Errorf("workspace.pause of the workspace with the paced ingest took %v, want within %v", d, bound)
	}
}

// Slow initial ingest: an ingest read commits its version at once
// instead of waiting for the group window. At most lowWorkers of them
// wait for a commit, so the window, sized for many writers, cost every
// file 20 ms (79 files/s on C-SMALL).
func TestIngestCommitSkipsGroupWindow(t *testing.T) {
	fastStatus(t)
	old := store.GroupWindow
	store.GroupWindow = time.Hour
	t.Cleanup(func() { store.GroupWindow = old })
	r := resRegistry(t, func(*resources) {})
	root := realTemp(t)
	for i := range 4 {
		writeFile(t, filepath.Join(root, "f"+strconv.Itoa(i)), strconv.Itoa(i))
	}
	id := register(t, r, root, false)
	c := captureOf(r, id)
	caught := func() bool {
		c.refresh()
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.catchReason == ""
	}
	end := time.Now().Add(captureTimeout)
	for !caught() && time.Now().Before(end) {
		time.Sleep(10 * time.Millisecond)
	}
	if !caught() {
		t.Errorf("ingest of 4 files not done after %v with a group window of %v", captureTimeout, store.GroupWindow)
		// Commit what waits until the committer closes, so the registry
		// can stop.
		go func() {
			for !errors.Is(c.commit.Flush(), store.ErrCommitterClosed) {
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
}

// Review of the ingest fix, should-fix 1: a thread of the pool that
// frees goes to the workspaces refused one in turn, not back to the
// workspace whose read just ended, so the initial ingest of a workspace
// registered during another one's large ingest is not starved by it.
// Reads are paced (1 MiB/s, 8 KiB files, about 128 files/s in all), so
// the first ingest still has work queued while both are counted.
func TestIngestFairAcrossWorkspaces(t *testing.T) {
	old := youngAge
	youngAge = 0
	t.Cleanup(func() { youngAge = old })
	fastStatus(t)
	r := resRegistry(t, func(rs *resources) { rs.limit = newRateLimiter(1 << 20) })
	fill := func(n int) string {
		root := realTemp(t)
		for i := range n {
			name := "f" + strconv.Itoa(i)
			writeFile(t, filepath.Join(root, name), strings.Repeat(name, (8<<10)/len(name)))
		}
		return root
	}
	const filesA, filesB = 600, 200
	rootA, rootB := fill(filesA), fill(filesB)
	protected := func(id string) int64 { return statusOf(t, r, id).Ingest.FilesProtected }
	a := ingestFed(t, r, rootA, filesA)
	waitFor(t, "ingest reads of the first workspace", func() bool { return protected(a) >= 10 })
	b := ingestFed(t, r, rootB, filesB)
	a0, b0 := protected(a), protected(b)
	var doneA, doneB int64
	waitFor(t, "80 ingest reads after the second workspace's scan", func() bool {
		doneA, doneB = protected(a)-a0, protected(b)-b0
		return doneA+doneB >= 80
	})
	if a0+doneA >= filesA {
		t.Fatalf("the first workspace's ingest ended (%d files) before the count: the test proves nothing", filesA)
	}
	t.Logf("while both had work queued, the first workspace stored %d files and the second %d", doneA, doneB)
	if doneB*4 < doneA+doneB {
		t.Errorf("while the first workspace had work queued, the second stored %d files and the first %d: the second workspace's ingest is starved", doneB, doneA)
	}
}

// Review of the ingest fix, should-fix 1: a thread that frees is offered
// to the users the pool refused, oldest first and each once, with the
// thread free: one that takes nothing passes it on to the next.
func TestLowPoolKicksWaitersInOrder(t *testing.T) {
	rs := newResources(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	t.Cleanup(rs.stopMemory)
	busy, end := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(busy) }) // runs before stopMemory
	for range lowWorkers - 1 {
		if !rs.low.take() {
			t.Fatal("a free thread was refused")
		}
		rs.low.give(func() { <-busy })
	}
	if !rs.low.take() {
		t.Fatal("a free thread was refused")
	}
	rs.low.give(func() { <-end })
	kicked := make(chan string, 4)
	a := &lowWaiter{kick: func() { kicked <- "a" }} // takes nothing
	b := &lowWaiter{kick: func() {
		if !rs.low.take() {
			kicked <- "b refused"
			return
		}
		rs.low.give(func() {})
		kicked <- "b took"
	}}
	for _, w := range []*lowWaiter{a, b, a} {
		if rs.low.takeOrWait(w) {
			t.Fatal("a thread was free while every thread was busy")
		}
	}
	if n := rs.low.waiting(); n != 2 {
		t.Errorf("%d users wait for a thread, want 2: one refused twice waits once", n)
	}
	close(end)
	var got []string
	for range 2 {
		select {
		case k := <-kicked:
			got = append(got, k)
		case <-time.After(captureTimeout):
			t.Fatalf("kicked %v, then nothing for %v", got, captureTimeout)
		}
	}
	time.Sleep(50 * time.Millisecond)
	for len(kicked) > 0 {
		got = append(got, <-kicked)
	}
	if !slices.Equal(got, []string{"a", "b took"}) {
		t.Errorf("kicked %v, want [a b took]", got)
	}
	if n := rs.low.waiting(); n != 0 {
		t.Errorf("%d users still wait for a thread, want 0", n)
	}
}

// Review of the ingest fix, nit 2: an ingest read refused a thread puts
// its capture in the pool's queue, so the next thread that frees kicks
// its scheduler (TestLowPoolKicksWaitersInOrder) instead of leaving the
// read to the scheduler's retry. Two paced reads hold both threads.
func TestIngestRefusedWaitsForThread(t *testing.T) {
	old := youngAge
	youngAge = 0
	t.Cleanup(func() { youngAge = old })
	fastStatus(t)
	r := resRegistry(t, func(rs *resources) { rs.limit = newRateLimiter(1 << 20) })
	root := realTemp(t)
	for _, p := range []string{"a1.bin", "a2.bin"} {
		writeFile(t, filepath.Join(root, p), strings.Repeat(p[:2], 2<<20))
	}
	writeFile(t, filepath.Join(root, "a3.txt"), "a3")
	register(t, r, root, false)
	waitFor(t, "capture waiting for a thread of the pool", func() bool { return r.res.low.waiting() == 1 })
}
