package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A rename stores a version of content that no read of this process
// stored: it must not need a hold on the object.
func TestRenameAfterRestart(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "one")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("one"))
	waitConfirmed(t, r, id)

	r = restart(t, r)
	if err := os.Rename(filepath.Join(root, "a.txt"), filepath.Join(root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "b.txt", content("one"))
}

// Content captured by the running daemon, young reads included, is swept
// once its versions expired, without a restart.
func TestGCSweepsLiveCapture(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	for _, s := range []string{"one", "two", "three"} {
		writeFile(t, filepath.Join(root, "a.txt"), s)
		waitLatest(t, r, id, "a.txt", content(s))
		waitConfirmed(t, r, id)
	}
	r.mu.Lock()
	objs := r.captures[id].objs
	r.mu.Unlock()
	swept := 0
	for deadline := time.Now().Add(captureTimeout); ; time.Sleep(50 * time.Millisecond) {
		rep, err := objs.GC(context.Background(), time.Now().Add(400*24*time.Hour), 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if swept += rep.Objects; swept == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("GC swept %d objects, want the 2 superseded contents", swept)
		}
	}
}
