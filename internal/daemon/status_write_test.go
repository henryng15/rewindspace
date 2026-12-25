package daemon

// Regression tests of the second PR #105 review, blocking finding 1: a
// failed write to the store is not Protected.

import (
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync/atomic"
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
// gap, also after the catch-up has given up on them, until a write
// succeeds.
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
	for range 3 { // the tries after which the catch-up ends
		close(release)
		release = take(t, taken)
	}
	writeFailed(t, r, id)
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "reconcile", "", false) {
		t.Errorf("gaps = %+v, want the catch-up over", gaps)
	}
	if res := statusOf(t, r, id); res.State != proto.StateUnprotected {
		t.Errorf("status after the catch-up = %+v, want unprotected", res)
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
	if _, err := captureOf(r, id).put(iotest.ErrReader(broken), &storeErr); !errors.Is(err, broken) || storeErr != nil {
		t.Errorf("put = %v, store error %v; want the read error and no store error", err, storeErr)
	}
}

// randomBytes returns n bytes that FastCDC cuts into several chunks.
func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{1}).Read(b)
	return b
}
