package restore

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A folder whose filesystem is not the one the mount table gave is not
// written into; one that it did give is.
func TestApplyMountCheck(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	e.must(os.MkdirAll(filepath.Join(e.root, "m"), 0o755))
	var st unix.Stat_t
	e.must(unix.Stat(e.root, &st))
	a.Mounts = map[string]uint64{"m": uint64(st.Dev) + 1000}
	wantOutcomes(t, e.apply(a, PolicySkip, e.write("m/a", "old", "new"), e.write("m/sub/b", "", "made"), e.write("c", "old", "new")),
		map[string]string{"c": "applied", "m/a": "skipped unsupported_filesystem", "m/sub/b": "skipped unsupported_filesystem"})
	if e.read("m/a") != "old" || e.read("m/sub") != "-" {
		t.Errorf("changed on an unknown mount: %q %q", e.read("m/a"), e.read("m/sub"))
	}
	a.Mounts["m"] = uint64(st.Dev)
	wantOutcomes(t, e.apply(a, PolicySkip, e.write("m/a", "old", "new")), map[string]string{"m/a": "applied"})
}
