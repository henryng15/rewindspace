package platform

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func mkStore(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
		t.Fatal(err)
	}
}

func names(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := ""
	for _, e := range entries {
		s += e.Name() + ";"
	}
	return s
}

// T1.9.6: a purge swaps the empty store with the old one in one step, so
// the name of the store is never missing.
func TestPurgeSwap(t *testing.T) {
	base := t.TempDir()
	empty, dir := filepath.Join(base, ".new-1"), filepath.Join(base, "id")
	mkStore(t, empty, "empty")
	mkStore(t, dir, "history")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			if _, err := os.Lstat(dir); err != nil {
				t.Errorf("the store is missing during a swap: %v", err)
				return
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	})
	defer wg.Wait()
	defer close(stop)
	for range 101 {
		if err := SwapDirs(empty, dir); err != nil {
			t.Fatal(err)
		}
	}
	if got, old := names(t, dir), names(t, empty); got != "empty;" || old != "history;" {
		t.Errorf("after the swap: store %q, old %q", got, old)
	}

	// Without both directories nothing moves.
	if err := SwapDirs(filepath.Join(base, ".new-2"), dir); err == nil {
		t.Error("swap with a missing directory: no error")
	}
	if got := names(t, dir); got != "empty;" {
		t.Errorf("after a failed swap: store %q", got)
	}
}

// T1.9.6: the quota clock counts from boot, by another source of the same
// time, and advances.
func TestBootClock(t *testing.T) {
	a := BootClock()
	ref, slack := sinceBoot(t)
	if d := a - ref; d < -slack || d > slack {
		t.Errorf("boot clock %v, time since boot %v", a, ref)
	}
	time.Sleep(50 * time.Millisecond)
	if d := BootClock() - a; d < 49*time.Millisecond || d > time.Minute {
		t.Errorf("boot clock advanced %v in 50ms", d)
	}
}

func TestRSS(t *testing.T) {
	before, err := RSS()
	if err != nil || before <= 0 {
		t.Fatalf("RSS: %d, %v", before, err)
	}
	big := make([]byte, 128<<20)
	for i := 0; i < len(big); i += 4096 {
		big[i] = byte(i) | 1
	}
	after, err := RSS()
	runtime.KeepAlive(big)
	if err != nil || after-before < 64<<20 {
		t.Errorf("RSS after touching 128 MiB: %d then %d, %v", before, after, err)
	}
}

// rssAtDepth calls RSS under depth frames, so that some depth has the stack
// grow between RSS and the system call.
func rssAtDepth(depth int) (int64, error) {
	if depth == 0 {
		return RSS()
	}
	return rssAtDepth(depth - 1)
}

// A stack that moves must not leave RSS with a pointer to the old one: the
// kernel then writes there, and RSS reads zero (PR 233 review).
func TestRSSStackMove(t *testing.T) {
	for depth := range 401 {
		var rss int64
		var err error
		var wg sync.WaitGroup
		wg.Go(func() { rss, err = rssAtDepth(depth) })
		wg.Wait()
		if err != nil || rss <= 0 {
			t.Fatalf("RSS at depth %d: %d, %v", depth, rss, err)
		}
	}
}

// onThread runs f on a thread of its own, which ends with it.
func onThread(f func()) {
	var wg sync.WaitGroup
	wg.Go(func() {
		runtime.LockOSThread()
		f()
	})
	wg.Wait()
}

func TestLowerPriority(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	normal := threadPriority(t)
	onThread(func() {
		if err := LowerPriority(10); err != nil {
			t.Error(err)
			return
		}
		wantLow(t, threadPriority(t))
	})
	if got := threadPriority(t); got != normal {
		t.Errorf("another thread has %+v, want %+v", got, normal)
	}
}

func TestStat(t *testing.T) {
	dir := t.TempDir()
	file, link := filepath.Join(dir, "f"), filepath.Join(dir, "l")
	if err := os.WriteFile(file, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("f", link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, link} {
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			t.Fatal(err)
		}
		want := FileStat{
			Mode: uint32(st.Mode), Size: st.Size,
			MtimeNs: st.Mtim.Nano(), CtimeNs: st.Ctim.Nano(), Inode: st.Ino,
		}
		if got := Stat(info); got != want {
			t.Errorf("Stat(%s) = %+v, want %+v", filepath.Base(p), got, want)
		}
	}
}
