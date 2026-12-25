package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestParseFdinfo(t *testing.T) {
	got, err := ParseFdinfo(open(t, "fdinfo-inotify.txt"))
	want := []Watch{{8, 48, 0x38f1}, {8, 48, 0x3d3ed}, {259, 5, 0x1d99}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("ParseFdinfo(inotify) = %v, %v; want %v", got, err, want)
	}
	if got, err := ParseFdinfo(open(t, "fdinfo-file.txt")); err != nil || len(got) != 0 {
		t.Errorf("ParseFdinfo(file) = %v, %v; want no watches", got, err)
	}
	for _, bad := range []string{"inotify wd:1 sdev:800030\n", "inotify wd:1 ino:zz sdev:800030\n", "inotify wd:1 ino:1 sdev:-1\n"} {
		if got, err := ParseFdinfo(strings.NewReader(bad)); err == nil {
			t.Errorf("ParseFdinfo(%q) = %v, want an error", bad, got)
		}
	}
}

// procTree writes a fixture /proc under root. Each process maps a pid
// directory name to its uid and its fdinfo files.
type proc struct {
	uid    int
	fdinfo map[string]string
}

func writeProc(t *testing.T, root string, procs map[string]proc) {
	t.Helper()
	for pid, p := range procs {
		dir := filepath.Join(root, "proc", pid)
		if err := os.MkdirAll(filepath.Join(dir, "fdinfo"), 0o755); err != nil {
			t.Fatal(err)
		}
		status := fmt.Sprintf("Name:\tfixture\nUid:\t%d\t%d\t%d\t%d\n", p.uid, p.uid, p.uid, p.uid)
		if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o644); err != nil {
			t.Fatal(err)
		}
		for fd, info := range p.fdinfo {
			if err := os.WriteFile(filepath.Join(dir, "fdinfo", fd), []byte(info), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func writeLimit(t *testing.T, root string, n int) {
	t.Helper()
	dir := filepath.Join(root, "proc/sys/fs/inotify")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "max_user_watches"), []byte(fmt.Sprintln(n)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// watchLine is an fdinfo line for a watch on the inode of path, encoding
// the device as the kernel does (major << 20 | minor).
func watchLine(t *testing.T, wd int, path string) string {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	sdev := unix.Major(st.Dev)<<20 | unix.Minor(st.Dev)
	return fmt.Sprintf("inotify wd:%x ino:%x sdev:%x mask:4000fc6 ignored_mask:0 fhandle-bytes:8 fhandle-type:1 f_handle:00\n", wd, st.Ino, sdev)
}

const fdinfoHead = "pos:\t0\nflags:\t02004000\nmnt_id:\t17\nino:\t1042\n"

// T1.2.3, section 5.4: the fixture /proc counts each watch once. Watches
// of the user's processes count, through every inotify fd; /proc/self,
// /proc/thread-self and task directories repeat a process and are not
// counted again; another user's processes do not count; the workspace's
// in-scope directories that the daemon already watches are part of the
// in-use count and are not added again, while the same directories
// watched by another program (an editor) still need the daemon's own.
func TestWatches(t *testing.T) {
	const uid, daemonPID = 1000, 200
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	for _, d := range []string{"a/b", "node_modules/x"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(root, "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	editor := proc{uid: uid, fdinfo: map[string]string{
		"0": "pos:\t0\nflags:\t0100002\nmnt_id:\t30\nino:\t1234\n",
		"7": fdinfoHead + watchLine(t, 1, ws) + watchLine(t, 2, filepath.Join(ws, "a")) + watchLine(t, 3, filepath.Join(ws, "a/b")),
		"9": fdinfoHead + watchLine(t, 1, other),
	}}
	daemon := proc{uid: uid, fdinfo: map[string]string{
		"5": fdinfoHead + watchLine(t, 1, ws) + watchLine(t, 2, filepath.Join(ws, "a")),
		"6": fdinfoHead + watchLine(t, 1, other),
	}}
	stranger := proc{uid: uid + 1, fdinfo: map[string]string{
		"3": fdinfoHead + watchLine(t, 1, ws) + watchLine(t, 2, other),
	}}
	writeProc(t, root, map[string]proc{
		"100":            editor,
		"200":            daemon,
		"300":            stranger,
		"self":           editor,
		"thread-self":    editor,
		"100/task/100":   editor,
		"200/task/201":   daemon,
		"300/task/300":   stranger,
		"100/task/10000": editor,
	})
	fsys := os.DirFS(root)

	// In use: editor 3 + 1, daemon 2 + 1. The workspace has 3 in-scope
	// directories (ws, a, a/b), 2 of them watched by the daemon.
	cases := []struct {
		name      string
		limit     int
		daemonPID int
		value     string
		problem   bool
	}{
		{"daemon watches part", 100, daemonPID, "7 in use + 1 for this workspace = 8 of 100 (8%)", false},
		{"no daemon", 100, 0, "7 in use + 3 for this workspace = 10 of 100 (10%)", false},
		{"at 80%", 10, daemonPID, "7 in use + 1 for this workspace = 8 of 10 (80%)", false},
		{"over 80%", 10, 0, "7 in use + 3 for this workspace = 10 of 10 (100%). Over 80%: raise the limit with `sudo sysctl -w fs.inotify.max_user_watches=1048576` and keep it across restarts with `echo fs.inotify.max_user_watches=1048576 | sudo tee /etc/sysctl.d/60-rewindspace.conf`", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeLimit(t, root, tc.limit)
			got := Watches(fsys, "/ws", uid, tc.daemonPID)
			want := Item{Name: "inotify_watches", Value: tc.value, Problem: tc.problem}
			if got != want {
				t.Errorf("Watches =\n%+v\nwant\n%+v", got, want)
			}
		})
	}

	t.Run("limit far over", func(t *testing.T) {
		writeLimit(t, root, 2)
		got := Watches(fsys, "/ws", uid, 0)
		if !got.Problem || !strings.Contains(got.Value, "max_user_watches=1048576 ") {
			t.Errorf("Watches = %+v, want a problem suggesting 1048576", got)
		}
	})

	t.Run("unreadable process", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads any file")
		}
		writeLimit(t, root, 100)
		writeProc(t, root, map[string]proc{"400": editor})
		fdinfo := filepath.Join(root, "proc/400/fdinfo")
		if err := os.Chmod(fdinfo, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(fdinfo, 0o755); os.RemoveAll(filepath.Join(root, "proc/400")) })
		got := Watches(fsys, "/ws", uid, daemonPID)
		if want := "at least 7 in use + 1 for this workspace = 8 of 100 (8%)"; got.Value != want || got.Problem {
			t.Errorf("Watches = %+v, want value %q and no problem", got, want)
		}
	})

	t.Run("no limit file", func(t *testing.T) {
		if err := os.Remove(filepath.Join(root, "proc/sys/fs/inotify/max_user_watches")); err != nil {
			t.Fatal(err)
		}
		got := Watches(fsys, "/ws", uid, daemonPID)
		if !got.Problem || !strings.HasPrefix(got.Value, "unknown (") || !strings.Contains(got.Value, "max_user_watches") {
			t.Errorf("Watches = %+v, want unknown naming max_user_watches", got)
		}
	})
}
