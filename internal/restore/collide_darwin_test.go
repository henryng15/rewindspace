package restore

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// On case-sensitive APFS two cases of a name are two files, and two Unicode
// forms are still one.
func TestApplyCaseSensitiveAPFS(t *testing.T) {
	dir := t.TempDir()
	img, mnt := filepath.Join(dir, "cs.dmg"), filepath.Join(dir, "mnt")
	if err := os.Mkdir(mnt, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("hdiutil", args...).CombinedOutput(); err != nil {
			t.Fatalf("hdiutil %v: %v: %s", args, err, out)
		}
	}
	run("create", "-size", "40m", "-fs", "Case-sensitive APFS", "-volname", "rwscs", img)
	run("attach", "-nobrowse", "-mountpoint", mnt, img)
	t.Cleanup(func() { run("detach", "-force", mnt) })
	root, err := filepath.EvalSymlinks(mnt)
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(root, "ws")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	e := openEnv(t, root, t.TempDir())
	a, _ := e.applier()
	write := func(rel string) Item { return e.write(rel, "", rel) }
	wantOutcomes(t, e.apply(a, PolicySkip, write("a.txt"), write("A.txt"), write("\u00e9"), write("e\u0301")),
		map[string]string{"A.txt": "applied", "a.txt": "applied",
			"\u00e9": "skipped name_collision", "e\u0301": "skipped name_collision"})
}

// respell renames old to new, which differ only by case, in the root.
func (e *env) respell(old, new string) {
	e.t.Helper()
	e.must(os.Rename(filepath.Join(e.root, old), filepath.Join(e.root, new)))
}

// A rename made on disk while the temporary file is written is seen before
// the target is replaced.
func TestApplyRenamedDuringTempWrite(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	it := e.write("D/x.txt", "old", "new")
	renamed, old := false, fsync
	t.Cleanup(func() { fsync = old })
	fsync = func(fd int) error {
		if !renamed {
			renamed = true
			e.respell("D/x.txt", "D/X.txt")
		}
		return old(fd)
	}
	r := a.newRun(Plan{Items: []Item{it}}, PolicySkip, []Snapshot{{State: it.Expected}})
	r.id = 7
	devs, temps := map[dirID]int{}, map[int]bool{}
	t.Cleanup(func() {
		for _, fd := range devs {
			unix.Close(fd)
		}
	})
	if why, err := r.prepare(context.Background(), 0, devs, temps); why != "" || err != nil || !renamed {
		t.Fatalf("prepare = %q, %v, renamed %v", why, err, renamed)
	}
	o, why, err := r.replace(context.Background(), 0, devs, temps)
	if o != Skipped || why != NameCollision || err != nil {
		t.Errorf("replace = %q %q %v, want skipped name_collision", o, why, err)
	}
	if got := e.read("D/X.txt"); got != "old" {
		t.Errorf("D/X.txt = %q", got)
	}
	e.noTemps()
}

// A change of the folder that came before a write of the apply is not hidden
// by that write.
func TestNamesChangedBeforeOwnWrite(t *testing.T) {
	e := newEnv(t)
	e.disk("D/x.txt", "old")
	fd, err := unix.Open(filepath.Join(e.root, "D"), unix.O_RDONLY|unix.O_DIRECTORY, 0)
	e.must(err)
	defer unix.Close(fd)
	d := dirNames{}
	if other, err := d.other(fd, "x.txt"); other || err != nil {
		t.Fatalf("other = %v, %v", other, err)
	}
	e.respell("D/x.txt", "D/X.txt")
	done := d.writing(fd)
	e.disk("D/own", "made")
	done("own", true)
	if other, err := d.other(fd, "x.txt"); !other || err != nil {
		t.Errorf("other = %v, %v, want true", other, err)
	}
}
