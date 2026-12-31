package daemon

// Regression tests of the second PR #105 review, blocking finding 1: a
// failed write to the store is not Protected.

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

func writeFailed(t *testing.T, r *registry, id string) {
	t.Helper()
	waitStatus(t, r, id, inState(proto.StateUnprotected))
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "store_write_failed", "", true) {
		t.Errorf("gaps = %+v, want an open store_write_failed gap", gaps)
	}
}

// The first reads of a new workspace cannot be stored: Unprotected with a
// gap, also after as many tries as end the catch-up of a changing file,
// until the file is stored.
func TestStatusWriteFailsDuringCatchUp(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	var off atomic.Bool
	taken := holder(r, func(w capture.Work) bool { return !off.Load() && w.Kind == capture.WorkRead })
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a"), "a")
	id := register(t, r, root, false)
	release := take(t, taken)
	c := captureOf(r, id)
	if err := c.commit.Close(); err != nil {
		t.Fatal(err)
	}
	for range 3 { // the tries after which a changing file ends the catch-up
		close(release)
		release = take(t, taken)
	}
	writeFailed(t, r, id)
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "reconcile", "", true) {
		t.Errorf("gaps = %+v, want the catch-up still open", gaps)
	}
	// The only read is held, so no worker uses the committer.
	c.commit = store.NewCommitter(c.objs)
	off.Store(true)
	close(release)
	waitLatest(t, r, id, "a", content("a"))
	waitStatus(t, r, id, inState(proto.StateProtected))
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "store_write_failed", "", false) {
		t.Errorf("gaps = %+v, want the store_write_failed gap closed", gaps)
	}
}

// Every write path: content, chunks, symlink, rename, tombstone and missed
// marker.
func TestStatusWritePaths(t *testing.T) {
	closeCommitter := func(c *wsCapture) error { return c.commit.Close() }
	for _, tc := range []struct {
		name string
		fail func(c *wsCapture) error
		act  func(c *wsCapture, root string) error
	}{
		{"content", closeCommitter, func(_ *wsCapture, root string) error {
			return os.WriteFile(filepath.Join(root, "new"), []byte("new"), 0o600)
		}},
		{"chunks", func(c *wsCapture) error { return c.objs.Close() }, func(_ *wsCapture, root string) error {
			return os.WriteFile(filepath.Join(root, "big"), randomBytes(8<<20), 0o600)
		}},
		{"symlink", closeCommitter, func(_ *wsCapture, root string) error {
			return os.Symlink("a", filepath.Join(root, "link"))
		}},
		{"rename", closeCommitter, func(_ *wsCapture, root string) error {
			return os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b"))
		}},
		{"tombstone", closeCommitter, func(_ *wsCapture, root string) error {
			return os.Remove(filepath.Join(root, "a"))
		}},
		{"missed", closeCommitter, func(c *wsCapture, _ string) error {
			c.mark(job{w: capture.Work{Kind: capture.WorkMissed, Path: "a"}, seq: c.seq.Add(1)}, store.VersionMissed, time.Now())
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastStatus(t)
			r := testRegistry(t, rootExt4)
			root := realTemp(t)
			writeFile(t, filepath.Join(root, "a"), "a")
			id := register(t, r, root, false)
			waitLatest(t, r, id, "a", content("a"))
			waitStatus(t, r, id, inState(proto.StateProtected))
			c := captureOf(r, id)
			if err := tc.fail(c); err != nil {
				t.Fatal(err)
			}
			if err := tc.act(c, root); err != nil {
				t.Fatal(err)
			}
			writeFailed(t, r, id)
		})
	}
}

// A file that changes while it is read, or cannot be read, is not a failed
// write.
func TestPutReadErrorIsNotAStoreError(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id := register(t, r, realTemp(t), false)
	broken := errors.New("changed during the read")
	var storeErr error
	if _, err := captureOf(r, id).put(t.Context(), "a", iotest.ErrReader(broken), &storeErr); !errors.Is(err, broken) || storeErr != nil {
		t.Errorf("put = %v, store error %v; want the read error and no store error", err, storeErr)
	}
}

// randomBytes returns n bytes that FastCDC cuts into several chunks.
func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{1}).Read(b)
	return b
}

// failures makes the store fail for the paths that fail says, and counts
// the failures per path.
type failures struct {
	mu   sync.Mutex
	fail func(string) error
	n    map[string]int
}

func (f *failures) install(r *registry, fail func(string) error) {
	f.fail, f.n = fail, map[string]int{}
	r.failPut = func(p string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fail == nil {
			return nil
		}
		err := f.fail(p)
		if err != nil {
			f.n[p]++
		}
		return err
	}
}

func (f *failures) set(fail func(string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = fail
}

// waitTries waits until each of paths failed three times.
func (f *failures) waitTries(t *testing.T, paths ...string) {
	t.Helper()
	deadline := time.Now().Add(captureTimeout)
	for {
		f.mu.Lock()
		done := !slices.ContainsFunc(paths, func(p string) bool { return f.n[p] < 3 })
		f.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no three failures of each path")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func gapCount(gaps []store.Gap, reason string) int {
	n := 0
	for _, g := range gaps {
		if g.Reason == reason {
			n++
		}
	}
	return n
}

// Third PR #105 review: a file that never fits is not forgotten because
// another file is written, and a full disk stays reported for it, also
// with room for others.
func TestStatusOneFileNeverFits(t *testing.T) {
	for _, tc := range []struct {
		err    error
		causes []string
	}{
		{syscall.EDQUOT, nil},
		{syscall.ENOSPC, []string{"store_disk_full"}},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			fastStatus(t)
			r := testRegistry(t, rootExt4)
			var f failures
			f.install(r, func(p string) error {
				if p == "big" {
					return tc.err
				}
				return nil
			})
			root := realTemp(t)
			id := register(t, r, root, false)
			waitStatus(t, r, id, inState(proto.StateProtected))
			writeFile(t, filepath.Join(root, "big"), "big")
			f.waitTries(t, "big")
			writeFile(t, filepath.Join(root, "small"), "small")
			waitLatest(t, r, id, "small", content("small"))
			res := statusOf(t, r, id)
			if res.State != proto.StateUnprotected || !slices.Equal(causes(res), tc.causes) {
				t.Errorf("status after another file was stored = %+v, want unprotected with %q", res, tc.causes)
			}
			if gaps := gapsOf(t, r, id); !hasGap(gaps, "store_write_failed", "", true) || gapCount(gaps, "store_write_failed") != 1 {
				t.Errorf("gaps = %+v, want one open store_write_failed gap", gaps)
			}
			f.set(nil)
			waitLatest(t, r, id, "big", content("big"))
			waitStatus(t, r, id, inState(proto.StateProtected))
			if gaps := gapsOf(t, r, id); !hasGap(gaps, "store_write_failed", "", false) || gapCount(gaps, "store_write_failed") != 1 {
				t.Errorf("gaps = %+v, want the one gap closed", gaps)
			}
		})
	}
}

// Third PR #105 review: when writes work again, the state is not Protected
// until every file whose write failed is stored.
func TestStatusRecoveryStoresAll(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	var f failures
	f.install(r, func(string) error { return syscall.EDQUOT })
	var gate atomic.Bool
	held := make(chan chan struct{}, 64)
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if !gate.Load() || w.Kind != capture.WorkRead {
			return
		}
		release := make(chan struct{})
		held <- release
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	root := realTemp(t)
	var files []string
	for i := range 10 {
		files = append(files, "f"+strconv.Itoa(i))
		writeFile(t, filepath.Join(root, files[i]), "x")
	}
	id := register(t, r, root, false)
	f.waitTries(t, files...)
	gate.Store(true)
	first := take(t, held) // a retry, held before it reads
	f.set(nil)
	close(first)
	deadline := time.Now().Add(captureTimeout)
	for !slices.ContainsFunc(files, func(p string) bool { return len(versionsOf(t, r, id, p)) > 0 }) {
		if time.Now().After(deadline) {
			t.Fatal("no file stored")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if res := statusOf(t, r, id); res.State != proto.StateUnprotected {
		t.Errorf("status with files still not stored = %+v, want unprotected", res)
	}
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "store_write_failed", "", true) {
		t.Errorf("gaps = %+v, want the store_write_failed gap open", gaps)
	}
	gate.Store(false)
	for len(held) > 0 {
		close(<-held)
	}
	// A second worker may still be taking its held item.
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case release := <-held:
				close(release)
			case <-done:
				return
			}
		}
	}()
	waitStatus(t, r, id, inState(proto.StateProtected))
	for _, p := range files {
		if len(versionsOf(t, r, id, p)) == 0 {
			t.Errorf("protected with %s not stored", p)
		}
	}
}

// Issue #107: a failed content write is counted on its path only, so
// taking the path out of scope ends it without another write.
func TestStatusWriteFailedEndsOnExclude(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	var f failures
	f.install(r, func(p string) error {
		if p == "new" {
			return syscall.EIO
		}
		return nil
	})
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a", content("a"))
	waitStatus(t, r, id, inState(proto.StateProtected))
	writeFile(t, filepath.Join(root, "new"), "new")
	writeFailed(t, r, id)
	if rerr := setSetting(r, id, "exclude", `["new"]`); rerr != nil {
		t.Fatal(rerr)
	}
	waitStatus(t, r, id, inState(proto.StateProtected))
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "store_write_failed", "", false) {
		t.Errorf("gaps = %+v, want the store_write_failed gap closed", gaps)
	}
}
