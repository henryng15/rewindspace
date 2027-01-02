package model

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/store"
)

// Found by TestCaptureModel: two files moved into the workspace from
// outside it, one after the other, to the same path that holds a stored
// file, neither read before the next one replaced it. The kernel may
// merge the two moved-to events, and then the daemon cannot tell that x
// was there (spec 2.2, owner decision of 2026-12-26): x alone may
// lack a missed marker. y is a lost content the daemon knows of when it is
// deleted, so it needs its marker (P1-FR-15, spec 2.1). The case without
// the delete runs 5 times, since the merge depends on timing.
func TestDoubleMoveIn(t *testing.T) {
	e := newEnv(t)
	n := 0
	run := func(del bool) []version {
		n++
		dir := fmt.Sprintf("s%d", n)
		ws, out := filepath.Join(e.root, dir), filepath.Join(e.out, dir)
		mustT(t, os.Mkdir(ws, 0o755))
		mustT(t, os.Mkdir(out, 0o755))
		mustT(t, os.WriteFile(filepath.Join(ws, "a"), []byte("first"), 0o644))
		e.barrierOK(t)
		for _, name := range []string{"x", "y"} {
			mustT(t, os.WriteFile(filepath.Join(out, name), []byte(name), 0o644))
			mustT(t, os.Rename(filepath.Join(out, name), filepath.Join(ws, "a")))
		}
		if del {
			mustT(t, os.Remove(filepath.Join(ws, "a")))
		}
		// Well past the pairing window and the settle delay.
		time.Sleep(500 * time.Millisecond)
		e.barrierOK(t)
		hist, err := e.history(dir + "/a")
		mustT(t, err)
		return hist
	}
	markers := func(hist []version) int {
		k := 0
		for _, v := range hist {
			if v.kind == store.VersionMissed {
				k++
			}
		}
		return k
	}
	// macOS (G3): y, moved in and deleted within one delivery, may have no
	// marker either.
	need := 1
	if runtime.GOOS == "darwin" {
		need = 0
	}
	if hist := run(true); markers(hist) < need || markers(hist) > 2 || hist[len(hist)-1].kind != store.VersionTombstone {
		t.Errorf("x and y moved in, then deleted: history %v, want a missed marker for y (x may have one too) and a tombstone last", hist)
	}
	id := e.objectID([]byte("y"))
	for range 5 {
		hist := run(false)
		last := hist[len(hist)-1]
		if markers(hist) > 1 || last.kind != store.VersionContent || !bytes.Equal(last.object, id[:]) {
			t.Errorf("x and y moved in: history %v, want y's content last and at most one missed marker (for x)", hist)
		}
	}
}
