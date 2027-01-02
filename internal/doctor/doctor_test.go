//go:build linux

package doctor

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// mountsData holds the mounts fixtures, which moved to internal/mounts
// with the parser (T1.2.2).
const mountsData = "../mounts/testdata/"

func open(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestParseProcVersion(t *testing.T) {
	cases := []struct {
		file string
		want Kernel
	}{
		{"version-wsl2.txt", Kernel{Release: "6.18.58.1-microsoft-standard-WSL2", WSL: true}},
		{"version-wsl1.txt", Kernel{Release: "4.4.0-19041-Microsoft", WSL: true}},
		{"version-linux.txt", Kernel{Release: "6.8.0-49-generic", WSL: false}},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			got, err := ParseProcVersion(open(t, tc.file))
			if err != nil || got != tc.want {
				t.Errorf("ParseProcVersion = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
	for _, bad := range []string{"", "\n", "FreeBSD 14.1-RELEASE", "Linux version"} {
		if got, err := ParseProcVersion(strings.NewReader(bad)); err == nil {
			t.Errorf("ParseProcVersion(%q) = %+v, want an error", bad, got)
		}
	}
}

func TestParseOSRelease(t *testing.T) {
	cases := []struct{ file, want string }{
		{"os-release-ubuntu.txt", "Ubuntu 24.04.3 LTS"},
		{"os-release-name-only.txt", "Alpine Linux"},
	}
	for _, tc := range cases {
		got, err := ParseOSRelease(open(t, tc.file))
		if err != nil || got != tc.want {
			t.Errorf("%s: ParseOSRelease = %q, %v; want %q", tc.file, got, err, tc.want)
		}
	}
	got, err := ParseOSRelease(strings.NewReader("ID=x\n"))
	if err != nil || got != "" {
		t.Errorf("no name: ParseOSRelease = %q, %v; want \"\"", got, err)
	}
	got, err = ParseOSRelease(strings.NewReader(`PRETTY_NAME="A \"quoted\" name"` + "\n"))
	if err != nil || got != `A "quoted" name` {
		t.Errorf("escaped quotes: ParseOSRelease = %q, %v", got, err)
	}
}

func TestParseLimit(t *testing.T) {
	for file, want := range map[string]int64{"max_user_watches.txt": 524288, "max_queued_events.txt": 16384} {
		got, err := ParseLimit(open(t, file))
		if err != nil || got != want {
			t.Errorf("%s: ParseLimit = %d, %v; want %d", file, got, err, want)
		}
	}
	for _, bad := range []string{"", "\n", "abc\n", "12 34\n", "-1\n"} {
		if got, err := ParseLimit(strings.NewReader(bad)); err == nil {
			t.Errorf("ParseLimit(%q) = %d, want an error", bad, got)
		}
	}
}

// procFS builds a root filesystem from fixture files: fs path -> fixture
// path relative to this package.
func procFS(t *testing.T, files map[string]string) fstest.MapFS {
	t.Helper()
	fsys := fstest.MapFS{}
	for name, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		fsys[name] = &fstest.MapFile{Data: b}
	}
	return fsys
}

func wslFS(t *testing.T) fstest.MapFS {
	return procFS(t, map[string]string{
		"etc/os-release":                        "testdata/os-release-ubuntu.txt",
		"proc/version":                          "testdata/version-wsl2.txt",
		"proc/self/mounts":                      mountsData + "mounts-wsl2.txt",
		"proc/sys/fs/inotify/max_user_watches":  "testdata/max_user_watches.txt",
		"proc/sys/fs/inotify/max_queued_events": "testdata/max_queued_events.txt",
	})
}

func items(t *testing.T, got []Item) map[string]Item {
	t.Helper()
	m := map[string]Item{}
	for _, it := range got {
		m[it.Name] = it
	}
	return m
}

func TestCollectWSLHome(t *testing.T) {
	got := Collect(wslFS(t), "/home/u/projects/app")
	platform := runtime.GOOS + "/" + runtime.GOARCH
	want := []Item{
		{Name: "os", Value: "Ubuntu 24.04.3 LTS (" + platform + ")"},
		{Name: "kernel", Value: "6.18.58.1-microsoft-standard-WSL2"},
		{Name: "wsl", Value: "yes"},
		{Name: "path", Value: "/home/u/projects/app"},
		{Name: "filesystem", Value: "ext4, mounted at /"},
		{Name: "drvfs", Value: "no"},
		{Name: "max_user_watches", Value: "524288"},
		{Name: "max_queued_events", Value: "16384"},
	}
	if len(got) != len(want) {
		t.Fatalf("Collect = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("item %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// S1: inotify delivers no events on drvfs, so doctor flags it as a problem
// and says why.
func TestCollectDrvfs(t *testing.T) {
	it := items(t, Collect(wslFS(t), "/mnt/c/Users/u/work/app"))
	if fs := it["filesystem"]; fs.Value != "9p, mounted at /mnt/c" || fs.Problem {
		t.Errorf("filesystem = %+v", fs)
	}
	d := it["drvfs"]
	if !d.Problem || !strings.HasPrefix(d.Value, "yes") ||
		!strings.Contains(d.Value, "WSL does not report file changes on Windows drives") ||
		!strings.Contains(d.Value, "~/projects") {
		t.Errorf("drvfs = %+v, want a problem that says why and what to do", d)
	}
}

// Network and FUSE mounts are refused (P1-FR-02): the filesystem line is
// the problem and carries the copy of the class.
func TestCollectNetworkAndFUSE(t *testing.T) {
	fsys := procFS(t, map[string]string{"proc/self/mounts": mountsData + "mounts-network.txt"})
	cases := []struct{ path, fs, reason string }{
		{"/net/home/ana/app", "nfs4, mounted at /net/home", "NFS does not report file changes made on other machines"},
		{"/mnt/nas/My Projects/app", "cifs, mounted at /mnt/nas/My Projects", "SMB shares do not report file changes made on other machines"},
		{"/home/ana/remote/app", "fuse.sshfs, mounted at /home/ana/remote", "SSHFS does not report file changes made on the remote machine"},
		{"/mnt/ceph/app", "ceph, mounted at /mnt/ceph", "Network filesystems do not report file changes made on other machines"},
		{"/home/ana/gdrive/app", "fuse.rclone, mounted at /home/ana/gdrive", "FUSE filesystems do not report every file change"},
	}
	for _, tc := range cases {
		it := items(t, Collect(fsys, tc.path))
		f := it["filesystem"]
		if !f.Problem || !strings.HasPrefix(f.Value, tc.fs+". Not supported: "+tc.reason+".") ||
			!strings.Contains(f.Value, "~/projects") {
			t.Errorf("%s: filesystem = %+v, want a problem that starts %q", tc.path, f, tc.fs+". Not supported: "+tc.reason)
		}
		if d := it["drvfs"]; d != (Item{Name: "drvfs", Value: "no"}) {
			t.Errorf("%s: drvfs = %+v", tc.path, d)
		}
	}
	// A local disk inside the NFS share is fine.
	it := items(t, Collect(fsys, "/net/home/ana/local/app"))
	if f := it["filesystem"]; f != (Item{Name: "filesystem", Value: "xfs, mounted at /net/home/ana/local"}) {
		t.Errorf("local disk in a share: filesystem = %+v", f)
	}
}

// Issue #48: a type that spec 6.1 does not list is not tested, so doctor
// flags it on the filesystem line with the untested copy, which names the
// type.
func TestCollectUntested(t *testing.T) {
	cases := []struct{ file, path, fs, typ string }{
		{"mounts-linux.txt", "/tmp/proj", "tmpfs, mounted at /tmp", "tmpfs"},
		{"mounts-linux.txt", "/boot/efi/proj", "vfat, mounted at /boot/efi", "vfat"},
		{"mounts-linux.txt", "/var/lib/docker/overlay2/3f2a9c/merged/app", "overlay, mounted at /var/lib/docker/overlay2/3f2a9c/merged", "overlay"},
		{"mounts-linux.txt", "/mnt/shared/app", "9p, mounted at /mnt/shared", "9p"},
		{"mounts-wsl1.txt", "/home/u/app", "lxfs, mounted at /", "lxfs"},
	}
	for _, tc := range cases {
		it := items(t, Collect(procFS(t, map[string]string{"proc/self/mounts": mountsData + tc.file}), tc.path))
		want := Item{Name: "filesystem", Problem: true, Value: tc.fs + ". Not supported: Rewindspace has not been tested on " + tc.typ +
			" and cannot promise that it sees every change there. Move the project to an ext4, btrfs or xfs folder, for example ~/projects."}
		if f := it["filesystem"]; f != want {
			t.Errorf("%s: filesystem = %+v, want %+v", tc.path, f, want)
		}
		if d := it["drvfs"]; d != (Item{Name: "drvfs", Value: "no"}) {
			t.Errorf("%s: drvfs = %+v", tc.path, d)
		}
	}
}

// T1.2.2: rws doctor and the shared classifier give the same answer for
// every mount point of every fixture: doctor flags the path exactly when
// the classifier refuses it, says drvfs exactly for the drvfs class and
// prints the class copy. Registration (T1.2.13) adds its half.
func TestCollectAgreesWithClassifier(t *testing.T) {
	files, err := filepath.Glob(mountsData + "mounts-*.txt")
	if err != nil || len(files) < 4 {
		t.Fatalf("fixtures %v, %v; want at least 4", files, err)
	}
	classes := map[mounts.Class]bool{}
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		list, err := mounts.Parse(f)
		f.Close()
		if err != nil || len(list) == 0 {
			t.Fatalf("%s: %d mounts, %v", file, len(list), err)
		}
		fsys := procFS(t, map[string]string{"proc/self/mounts": file})
		for _, m := range list {
			p := path.Join(m.Dir, "x")
			want, ok := mounts.For(list, p)
			if !ok {
				t.Fatalf("%s: no mount for %q", file, p)
			}
			c := want.Class()
			classes[c] = true
			it := items(t, Collect(fsys, p))
			fsItem, drvfs := it["filesystem"], it["drvfs"]
			if got := fsItem.Problem || drvfs.Problem; got != c.Refused() {
				t.Errorf("%s %q: doctor problem %v, classifier %v refused %v (%+v, %+v)",
					file, p, got, c, c.Refused(), fsItem, drvfs)
			}
			if got := strings.HasPrefix(drvfs.Value, "yes"); got != (c == mounts.Drvfs) {
				t.Errorf("%s %q: doctor drvfs %q, classifier %v", file, p, drvfs.Value, c)
			}
			if !strings.HasPrefix(fsItem.Value, want.Type+", mounted at "+want.Dir) {
				t.Errorf("%s %q: doctor filesystem %q, classifier mount %+v", file, p, fsItem.Value, want)
			}
			if c.Refused() && !strings.Contains(fsItem.Value+drvfs.Value, "Not supported: "+want.Reason()) {
				t.Errorf("%s %q: doctor does not print the %v copy: %+v, %+v", file, p, c, fsItem, drvfs)
			}
		}
	}
	for c := mounts.Untested; c <= mounts.FUSE; c++ {
		if !classes[c] {
			t.Errorf("no fixture mount has class %v", c)
		}
	}
}

func TestCollectMissingFiles(t *testing.T) {
	// Only /proc/version: every other check reports unknown as a problem.
	got := items(t, Collect(procFS(t, map[string]string{"proc/version": "testdata/version-linux.txt"}), "/home/u"))
	if os := got["os"]; os.Value != runtime.GOOS+"/"+runtime.GOARCH || os.Problem {
		t.Errorf("os without os-release = %+v", os)
	}
	if w := got["wsl"]; w.Value != "no" || w.Problem {
		t.Errorf("wsl = %+v", w)
	}
	for _, name := range []string{"filesystem", "drvfs", "max_user_watches", "max_queued_events"} {
		it := got[name]
		if !it.Problem || !strings.HasPrefix(it.Value, "unknown") {
			t.Errorf("%s = %+v, want an unknown problem", name, it)
		}
	}
	if v := got["max_user_watches"].Value; !strings.Contains(v, "/proc/sys/fs/inotify/max_user_watches") {
		t.Errorf("max_user_watches %q must name the file it could not read", v)
	}

	got = items(t, Collect(fstest.MapFS{}, "/home/u"))
	for _, name := range []string{"kernel", "wsl"} {
		if it := got[name]; !it.Problem || !strings.HasPrefix(it.Value, "unknown") {
			t.Errorf("%s without /proc/version = %+v", name, it)
		}
	}
}

// os-release falls back to /usr/lib/os-release, as os-release(5) says.
func TestCollectOSReleaseFallback(t *testing.T) {
	fsys := procFS(t, map[string]string{"usr/lib/os-release": "testdata/os-release-name-only.txt"})
	if got := items(t, Collect(fsys, "/"))["os"].Value; !strings.HasPrefix(got, "Alpine Linux (") {
		t.Errorf("os = %q", got)
	}
}

func TestWrite(t *testing.T) {
	var b strings.Builder
	err := Write(&b, []Item{
		{Name: "os", Value: "Ubuntu"},
		{Name: "max_queued_events", Value: "16384"},
		{Name: "drvfs", Value: "yes. Not supported", Problem: true},
	})
	want := "" +
		"os:                Ubuntu\n" +
		"max_queued_events: 16384\n" +
		"drvfs:             yes. Not supported\n"
	if err != nil || b.String() != want {
		t.Errorf("Write printed\n%s(err %v), want\n%s", b.String(), err, want)
	}
}

func TestKeychain(t *testing.T) {
	if got, want := Keychain(nil), (Item{Name: "keychain", Value: "available (Secret Service)"}); got != want {
		t.Errorf("Keychain(nil) = %+v, want %+v", got, want)
	}
	// No keychain is supported (P1-FR-80 file fallback), so it is not a
	// problem; the line says where the key goes instead.
	got := Keychain(errors.New("no D-Bus session bus"))
	if got.Name != "keychain" || got.Problem ||
		!strings.HasPrefix(got.Value, "not available (no D-Bus session bus)") ||
		!strings.Contains(got.Value, "0600 file") {
		t.Errorf("Keychain(err) = %+v", got)
	}
}

func TestStoreDir(t *testing.T) {
	root := t.TempDir()
	mk := func(name string, mode os.FileMode) string {
		p := filepath.Join(root, name)
		if err := os.Mkdir(p, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil { // umask may narrow Mkdir
			t.Fatal(err)
		}
		return p
	}
	uid := os.Getuid()

	ok := mk("ok", 0o700)
	if got, want := StoreDir(ok, uid), (Item{Name: "store", Value: ok + ", mode 0700"}); got != want {
		t.Errorf("ok: %+v, want %+v", got, want)
	}
	missing := filepath.Join(root, "missing")
	if got, want := StoreDir(missing, uid), (Item{Name: "store", Value: missing + " (not created yet)"}); got != want {
		t.Errorf("missing: %+v, want %+v", got, want)
	}
	for _, m := range []os.FileMode{0o755, 0o750, 0o701} {
		p := mk("wide-"+strconv.FormatUint(uint64(m), 8), m)
		got := StoreDir(p, uid)
		if !got.Problem || !strings.HasPrefix(got.Value, p+", mode 0"+strconv.FormatUint(uint64(m), 8)+".") ||
			!strings.Contains(got.Value, "The history store has wider permissions than 0700 and is not used") ||
			!strings.Contains(got.Value, "chmod 700 "+p) {
			t.Errorf("mode %o: %+v, want a problem with the copy and the fix", m, got)
		}
	}
	if got := StoreDir(ok, uid+1); !got.Problem || !strings.Contains(got.Value, "owned by uid "+strconv.Itoa(uid)) {
		t.Errorf("foreign owner: %+v", got)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := StoreDir(file, uid); !got.Problem || !strings.Contains(got.Value, "not a directory") {
		t.Errorf("file: %+v", got)
	}
}
