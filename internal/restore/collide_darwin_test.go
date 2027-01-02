package restore

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
