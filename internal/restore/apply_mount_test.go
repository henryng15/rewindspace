//go:build linux

package restore

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeMount makes statx report another mount for the folder m of the
// workspace and everything below it, or answer as fail says.
func fakeMount(t *testing.T, e *env, fail func(*unix.Statx_t) error) {
	t.Helper()
	root, err := filepath.EvalSymlinks(e.root)
	e.must(err)
	old := statx
	t.Cleanup(func() { statx = old })
	statx = func(fd int, name string, flags, mask int, stx *unix.Statx_t) error {
		if err := old(fd, name, flags, mask, stx); err != nil {
			return err
		}
		at, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)) // "" for AT_FDCWD
		if m := filepath.Join(root, "m"); at == m || strings.HasPrefix(at, m+"/") {
			stx.Mnt_id += 1000
		}
		if fail != nil {
			return fail(stx)
		}
		return nil
	}
}

// Issue #71 item 3: a folder on a mount the apply does not know is never
// written into, and the rest of the restore goes on.
func TestApplyUnknownMount(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	items := []Item{
		e.write("m/f", "old", "new"),
		e.write("m/new/f", "", "new"), // its folder is not made
		e.remove("m/gone", "old"),
		e.write("out", "old", "new"),
	}
	e.disk("m/keep", "")
	// Deleted under a folder that is missing below the mount: the file the
	// mount hides may be there, so it is not done.
	items = append(items, Item{Path: "m/hidden/f", Expected: State{Object: e.id("old")}})
	fakeMount(t, e, nil)
	wantOutcomes(t, e.apply(a, PolicyOverwrite, items...), map[string]string{
		"m/f":        "skipped unsupported_filesystem",
		"m/new/f":    "skipped unsupported_filesystem",
		"m/gone":     "skipped unsupported_filesystem",
		"m/hidden/f": "skipped unsupported_filesystem",
		"out":        "applied",
	})
	if e.read("m/f") != "old" || e.read("m/gone") != "old" {
		t.Error("changed a file on an unknown mount")
	}
	if _, err := os.Lstat(filepath.Join(e.root, "m/new")); err == nil {
		t.Error("made a folder on an unknown mount")
	}
	e.noTemps()
}

// A mount the apply knows is written into, and where statx does not tell
// the mount there is no check.
func TestApplyMountAllowed(t *testing.T) {
	for name, c := range map[string]struct {
		known bool
		fail  func(*unix.Statx_t) error
	}{
		"known mount": {known: true},
		"ENOSYS":      {fail: func(*unix.Statx_t) error { return unix.ENOSYS }},
		"EPERM":       {fail: func(*unix.Statx_t) error { return unix.EPERM }},
		"no mount id": {fail: func(s *unix.Statx_t) error { s.Mask &^= unix.STATX_MNT_ID; return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, _ := e.applier()
			item := e.write("m/d/f", "old", "new")
			fakeMount(t, e, c.fail)
			if c.known {
				var stx unix.Statx_t
				e.must(statx(unix.AT_FDCWD, e.root, 0, unix.STATX_MNT_ID, &stx))
				a.Mounts = map[string]uint64{".": stx.Mnt_id, "m": stx.Mnt_id + 1000}
			}
			wantOutcomes(t, e.apply(a, PolicyOverwrite, item), map[string]string{"m/d/f": "applied"})
		})
	}
}
