package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// The read of a live change commits at once: it does not wait out the
// group window in its worker (T1.2.24, P1-NFR-03).
func TestCaptureLiveReadCommitsAtOnce(t *testing.T) {
	window := store.GroupWindow
	store.GroupWindow = time.Hour // groups end at a flush, not by the clock
	t.Cleanup(func() { store.GroupWindow = window })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "seed"), "seed")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "seed", content("seed"))
	waitStatus(t, r, id, inState(proto.StateProtected))
	// A worker still waiting for its commit would hold up the stop.
	c := captureOf(r, id)
	t.Cleanup(func() { _ = c.commit.Flush() })
	writeFile(t, filepath.Join(root, "live"), "live")
	waitLatest(t, r, id, "live", content("live"))
}

// Three reads of one workspace run at once, so capture keeps up with 100
// writes/s through a slow fsync (T1.2.24, P1-NFR-03 and P1-NFR-04).
func TestCaptureThreeReadsAtOnce(t *testing.T) {
	r := testRegistry(t, rootExt4)
	held, release := make(chan string, 3), make(chan struct{})
	t.Cleanup(func() { close(release) })
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind != capture.WorkRead || !strings.HasPrefix(w.Path, "held") {
			return
		}
		held <- w.Path
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	root := realTemp(t)
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	for _, name := range []string{"held1", "held2", "held3"} {
		writeFile(t, filepath.Join(root, name), name)
	}
	for i := range 3 {
		select {
		case <-held:
		case <-time.After(captureTimeout):
			t.Fatalf("%d reads run at once, want 3", i)
		}
	}
}
