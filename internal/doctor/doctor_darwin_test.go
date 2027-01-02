package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctorDarwin(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fsys := os.DirFS("/")
	got := map[string]Item{}
	for _, it := range append(Collect(fsys, dir), Watches(fsys, dir, os.Geteuid(), 0)) {
		got[it.Name] = it
		if it.Problem {
			t.Errorf("%s: problem: %s", it.Name, it.Value)
		}
	}
	for _, name := range []string{"wsl", "drvfs", "max_user_watches", "max_queued_events", "inotify_watches"} {
		if v := got[name].Value; v != "not on this system" {
			t.Errorf("%s = %q, want \"not on this system\"", name, v)
		}
	}
	if v := got["kernel"].Value; !strings.HasPrefix(v, "Darwin ") {
		t.Errorf("kernel = %q, want Darwin and its release", v)
	}
	if v, want := got["filesystem"].Value, "apfs, mounted at /System/Volumes/Data"; v != want {
		t.Errorf("filesystem = %q, want %q", v, want)
	}
}

// The path line shows the name on disk, which registration uses.
func TestDoctorDarwinPathCase(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(base, "Proj")
	if err := os.Mkdir(want, 0o700); err != nil {
		t.Fatal(err)
	}
	typed := filepath.Join(base, "pROJ")
	if _, err := os.Stat(typed); err != nil {
		t.Skipf("the volume is case-sensitive: %v", err)
	}
	for _, it := range Collect(os.DirFS("/"), typed) {
		if it.Name == "path" && it.Value != want {
			t.Errorf("path = %q, want %q", it.Value, want)
		}
	}
}
