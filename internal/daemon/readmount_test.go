package daemon

import (
	"context"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
)

// noPoll holds back the poll of the mount table: it is read only when it
// is asked for. Call it before the registry starts.
func noPoll(t *testing.T) {
	old := mountPoll
	mountPoll = time.Hour
	t.Cleanup(func() { mountPoll = old }) // after r.stop
}

// readUnderNewMount holds a pending read of t/a.txt, mounts a tmpfs on t,
// with a file of the same name when secret is set, and lets the read go.
// Nothing of the tmpfs is stored, the hidden file gets no tombstone and no
// missed marker, and the read asks for the mount table (issue #71).
func readUnderNewMount(t *testing.T, secret bool) {
	r, id, root, release := holdReadOfA(t)
	mountTmpfs(t, filepath.Join(root, "t"))
	if secret {
		writeFile(t, filepath.Join(root, "t/a.txt"), "secret")
	}
	release()

	time.Sleep(2 * time.Second) // the read, and its retries
	if vs := versionsOf(t, r, id, "t/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of t/a.txt = %v, want only %q", vs, "a")
	}
	waitStatus(t, r, id, listsOnly(tmpfsItem))
	wantGaps(t, barrier(t, r, id, 10*time.Second), tmpfsGap)
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "t/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of t/a.txt = %v, want only %q", vs, "a")
	}
}

// holdReadOfA registers a workspace that holds t/a.txt, writes it again
// and holds the read of that change until release is called. The mount
// table is not polled.
func holdReadOfA(t *testing.T) (r *registry, id, root string, release func()) {
	noPoll(t)
	r, root = nsRegistry(t)
	var armed atomic.Bool
	reached, held := make(chan struct{}), make(chan struct{})
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind == capture.WorkRead && w.Path == "t/a.txt" && armed.CompareAndSwap(true, false) {
			close(reached)
			select {
			case <-held:
			case <-ctx.Done():
			}
		}
	}
	writeFile(t, filepath.Join(root, "t/a.txt"), "a")
	id = register(t, r, root, false)
	waitLatest(t, r, id, "t/a.txt", content("a"))
	waitStatus(t, r, id, inState(proto.StateProtected))

	armed.Store(true)
	writeFile(t, filepath.Join(root, "t/a.txt"), "a2")
	select {
	case <-reached:
	case <-time.After(captureTimeout):
		t.Fatal("no read of t/a.txt")
	}
	return r, id, root, func() { close(held) }
}

// Review of PR #192: a mount of a supported type is applied by the poll the
// refused read asks for, and the retry under the new scope finds no file.
// The hidden file still gets no tombstone and no missed marker (spec 6.3).
func TestReadUnderUnknownSupportedMount(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, id, root, release := holdReadOfA(t)
	bindMount(t, realTemp(t), filepath.Join(root, "t"))
	release()

	time.Sleep(2 * time.Second) // the read, and its retry
	settle(t, r, id, root)
	if res := barrier(t, r, id, 10*time.Second); !res.BarrierOK {
		t.Errorf("barrier = %+v, want ok", res)
	}
	if vs := versionsOf(t, r, id, "t/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of t/a.txt = %v, want only %q", vs, "a")
	}
}

func TestReadUnderUnknownMount(t *testing.T) {
	if inMountNS(t) {
		readUnderNewMount(t, true)
	}
}

func TestReadUnderUnknownEmptyMount(t *testing.T) {
	if inMountNS(t) {
		readUnderNewMount(t, false)
	}
}

// Issue #71: a scan that does not enter an unknown mount asks for the
// mount table at once.
func TestScanOfUnknownMountRereadsMounts(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	noPoll(t)
	r, root := nsRegistry(t)
	writeFile(t, filepath.Join(root, "t/a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "t/a.txt", content("a"))
	waitStatus(t, r, id, inState(proto.StateProtected))
	mountTmpfs(t, filepath.Join(root, "t"))
	mustSet(t, r, id, "exclude", `["none/"]`) // a full rescan
	waitStatus(t, r, id, listsOnly(tmpfsItem))
}
