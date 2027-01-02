package capture

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

// PR #72, spec section 8 (racy timestamps), on the running kernel: the
// reader's sequence is a clock sample, then the stat it compares with,
// and a writer may write in between and after. Every second same-size
// write that leaves the stat equal must be flagged by the racy rule. On a
// kernel before 6.13 such writes happen: at least one in 2000 tries.
func TestRacyRuleOnThisKernel(t *testing.T) {
	name := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(name, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var res unix.Timespec
	if err := unix.ClockGetres(unix.CLOCK_REALTIME_COARSE, &res); err != nil {
		t.Fatal(err)
	}
	const tries = 2000
	equal, missed := 0, 0
	for i := range tries {
		if _, err := f.WriteAt([]byte{byte(i)}, 10); err != nil {
			t.Fatal(err)
		}
		sample := coarseNow()
		var a, b unix.Stat_t
		if err := unix.Fstat(int(f.Fd()), &a); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte{byte(i + 1)}, 20); err != nil {
			t.Fatal(err)
		}
		if err := unix.Fstat(int(f.Fd()), &b); err != nil {
			t.Fatal(err)
		}
		if statOf(&a) == statOf(&b) {
			equal++
			if !racy(statOf(&a).CtimeNs, sample) {
				missed++
			}
		}
	}
	rel, old := kernelBefore613(t)
	t.Logf("kernel %s, coarse clock resolution %d ns: %d of %d second writes left the stat equal, %d of them not flagged racy",
		rel, res.Nano(), equal, tries, missed)
	if missed != 0 {
		t.Fatalf("kernel %s, coarse resolution %d ns: %d of %d stat-equal second writes (of %d tries) were not flagged racy",
			rel, res.Nano(), missed, equal, tries)
	}
	if old && equal == 0 {
		t.Fatalf("kernel %s predates multigrain timestamps, but no second write in %d tries left the stat equal", rel, tries)
	}
}

// kernelBefore613 reports whether the running kernel predates multigrain
// timestamps (Linux 6.13), where ctime comes from the coarse clock.
func kernelBefore613(t *testing.T) (string, bool) {
	t.Helper()
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		t.Fatal(err)
	}
	rel := unix.ByteSliceToString(u.Release[:])
	var major, minor int
	if _, err := fmt.Sscanf(rel, "%d.%d", &major, &minor); err != nil {
		t.Fatalf("kernel release %q: %v", rel, err)
	}
	return rel, major < 6 || major == 6 && minor < 13
}
