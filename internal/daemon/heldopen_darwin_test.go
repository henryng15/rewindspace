package daemon

import (
	"os"
	"testing"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// heldMounts is the fake mount table of these tests: a supported root.
var heldMounts = []mounts.Mount{{Device: "/dev/disk3s5", Dir: "/", Type: "apfs", Options: "rw,local,caseinsensitive"}}

// heldWrite writes s over the start of the file at p, which stays open
// until the test ends: macOS sends no event before the close (S7). A
// write through a shared map would move no timestamp (S8).
func heldWrite(t *testing.T, p, s string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if _, err := f.WriteAt([]byte(s), 0); err != nil {
		t.Fatal(err)
	}
}
