package model

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/store"
)

// Found by TestCaptureModel: a file renamed out of the workspace, then a
// new file made at its path within the 100 ms rename pairing window. Once
// a barrier returns barrier_ok, the new file must be the latest version
// of the path, whether the old file was read (it gets a tombstone) or not
// (a missed marker): the note of the old file must come before the
// version of the new one.
func TestMoveOutThenCreate(t *testing.T) {
	e := newEnv(t)
	for i, read := range []bool{false, true} {
		dir := fmt.Sprintf("s%d", i+1)
		ws := filepath.Join(e.root, dir)
		mustT(t, os.Mkdir(ws, 0o755))
		e.barrierOK(t)
		mustT(t, os.WriteFile(filepath.Join(ws, "b"), []byte("old"), 0o644))
		if read {
			e.barrierOK(t)
		}
		mustT(t, os.Rename(filepath.Join(ws, "b"), filepath.Join(e.out, dir+"-b")))
		mustT(t, os.WriteFile(filepath.Join(ws, "b"), []byte("new"), 0o644))
		// Well past the pairing window and the settle delay.
		time.Sleep(time.Second)
		e.barrierOK(t)
		rows, err := e.latestUnder(dir)
		mustT(t, err)
		id := e.objectID([]byte("new"))
		if l := rows["b"]; l.kind != store.VersionContent || !bytes.Equal(l.object, id[:]) {
			t.Errorf("old file read first %v: latest version of b is %v, want its content %q (%x)", read, l, "new", id[:4])
		}
	}
}

func (e *env) barrierOK(t *testing.T) {
	t.Helper()
	res, err := e.barrier()
	if err != nil || !res.BarrierOK {
		t.Fatalf("barrier: %v %+v", err, res)
	}
}

func mustT(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
