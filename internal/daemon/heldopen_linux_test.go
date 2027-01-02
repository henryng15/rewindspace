package daemon

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// heldWrite writes s over the start of the file at p, which stays open
// until the test ends, with no event: Linux reports a pwrite at once, so
// it writes through a shared map, which sends none before it is closed,
// as any write on macOS.
func heldWrite(t *testing.T, p, s string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	m, err := unix.Mmap(int(f.Fd()), 0, len(s), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = unix.Munmap(m)
		_ = f.Close()
	})
	copy(m, s)
}

// heldMounts is the fake mount table of these tests: a supported root.
var heldMounts = rootExt4
