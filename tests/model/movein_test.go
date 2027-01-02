package model

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/store"
)

// Found by TestCaptureModel: a file moved into the workspace from outside
// it, or from an excluded folder (which has no watch), and before it is
// read another file of the workspace renamed over it. The moved-in file
// was never stored, so its loss must leave a missed marker at the path
// (P1-FR-15, spec 2.1), and the latest version is the file renamed over
// it.
func TestMoveInThenRenameOver(t *testing.T) {
	e := newEnv(t)
	for i, from := range []string{"outside", "excluded folder"} {
		dir := fmt.Sprintf("s%d", i+1)
		ws := filepath.Join(e.root, dir)
		p := func(n string) string { return filepath.Join(ws, n) }
		mustT(t, os.Mkdir(ws, 0o755))
		mustT(t, os.Mkdir(p("node_modules"), 0o755))
		mustT(t, os.WriteFile(p("a"), []byte("second"), 0o644))
		e.barrierOK(t)
		src := filepath.Join(e.out, dir+"-c")
		if from == "excluded folder" {
			src = p("node_modules/c")
		}
		mustT(t, os.WriteFile(src, []byte("first"), 0o644))
		born := now()
		mustT(t, os.Rename(src, p("c")))
		mustT(t, os.Rename(p("a"), p("c")))
		// Well past the pairing window and the settle delay.
		time.Sleep(500 * time.Millisecond)
		e.barrierOK(t)
		hist, err := e.history(dir + "/c")
		mustT(t, err)
		id := e.objectID([]byte("second"))
		if len(hist) == 0 || hist[len(hist)-1].kind != store.VersionContent || string(hist[len(hist)-1].object) != string(id[:]) {
			t.Errorf("from %s: history of c %v, want the content %q (%x) last", from, hist, "second", id[:4])
		}
		// macOS (G3): a file replaced within one delivery gets no marker.
		if runtime.GOOS != "darwin" && !slices.ContainsFunc(hist, func(v version) bool { return v.kind == store.VersionMissed && v.capturedMS >= born }) {
			t.Errorf("from %s: history of c %v has no missed marker for the moved-in file that was never read", from, hist)
		}
	}
}
