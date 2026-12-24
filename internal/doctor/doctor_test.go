package doctor

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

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

func parseMounts(t *testing.T, file string) []Mount {
	t.Helper()
	m, err := ParseMounts(open(t, file))
	if err != nil {
		t.Fatalf("ParseMounts(%s): %v", file, err)
	}
	return m
}

func TestParseMounts(t *testing.T) {
	m := parseMounts(t, "mounts-linux.txt")
	if len(m) != 13 {
		t.Fatalf("got %d mounts, want 13: %+v", len(m), m)
	}
	want := Mount{Device: "/dev/nvme0n1p2", Dir: "/", Type: "ext4", Options: "rw,relatime,errors=remount-ro"}
	if m[3] != want {
		t.Errorf("line 4 = %+v, want %+v", m[3], want)
	}
	// Octal escapes: \040 space, \011 tab, \134 backslash.
	if got := m[8].Dir; got != "/media/ana/My Disk" {
		t.Errorf("escaped space: dir %q", got)
	}
	if got := m[9].Dir; got != "/srv/tab\tand\\back slash" {
		t.Errorf("escaped tab and backslash: dir %q", got)
	}

	wsl := parseMounts(t, "mounts-wsl2.txt")
	var c Mount
	for _, x := range wsl {
		if x.Dir == "/mnt/c" {
			c = x
		}
	}
	if c.Device != `C:\` || c.Type != "9p" || !strings.HasPrefix(c.Options, "rw,noatime,aname=drvfs;path=C:\\;") {
		t.Errorf("/mnt/c = %+v", c)
	}

	for _, bad := range []string{"onlytwo fields\n", "a b c\n"} {
		if got, err := ParseMounts(strings.NewReader(bad)); err == nil {
			t.Errorf("ParseMounts(%q) = %+v, want an error", bad, got)
		}
	}
	if got, err := ParseMounts(strings.NewReader("")); err != nil || len(got) != 0 {
		t.Errorf("empty input: %+v, %v", got, err)
	}
}

func TestMountFor(t *testing.T) {
	cases := []struct {
		file, path   string
		dir, fstype  string
		drvfs        bool
		wantNotFound bool
	}{
		{"mounts-wsl2.txt", "/home/u/projects/app", "/", "ext4", false, false},
		{"mounts-wsl2.txt", "/", "/", "ext4", false, false},
		{"mounts-wsl2.txt", "/mnt/c", "/mnt/c", "9p", true, false},
		{"mounts-wsl2.txt", "/mnt/c/Users/u/work/app", "/mnt/c", "9p", true, false},
		{"mounts-wsl2.txt", "/mnt/d/x", "/mnt/d", "9p", true, false},
		// A name that only starts like a mount point is not inside it.
		{"mounts-wsl2.txt", "/mnt/cdrom/x", "/", "ext4", false, false},
		// 9p without aname=drvfs is not a Windows drive.
		{"mounts-wsl2.txt", "/usr/lib/wsl/drivers/x", "/usr/lib/wsl/drivers", "9p", false, false},
		{"mounts-wsl2.txt", "/usr/lib/wsl/lib/libcuda.so", "/usr/lib/wsl/lib", "overlay", false, false},
		// The deepest mount wins over its parents.
		{"mounts-wsl2.txt", "/mnt/wslg/distro/etc", "/mnt/wslg/distro", "ext4", false, false},
		// The same mount point twice: the later mount is on top.
		{"mounts-wsl2.txt", "/run/user/7", "/run/user", "tmpfs", false, false},
		{"mounts-wsl1.txt", "/mnt/c/work", "/mnt/c", "drvfs", true, false},
		{"mounts-wsl1.txt", "/home/u", "/", "lxfs", false, false},
		{"mounts-linux.txt", "/home/ana/src", "/home", "xfs", false, false},
		{"mounts-linux.txt", "/home/ana/cache/x", "/home/ana/cache", "xfs", false, false},
		{"mounts-linux.txt", "/media/ana/My Disk/proj", "/media/ana/My Disk", "ext4", false, false},
		{"mounts-linux.txt", "/srv/tab\tand\\back slash/a", "/srv/tab\tand\\back slash", "btrfs", false, false},
		{"mounts-linux.txt", "/var/lib/docker/overlay2/3f2a9c/merged/app", "/var/lib/docker/overlay2/3f2a9c/merged", "overlay", false, false},
		{"mounts-linux.txt", "/mnt/shared/p", "/mnt/shared", "9p", false, false},
		// Unclean input is cleaned before matching.
		{"mounts-linux.txt", "/tmp/../home//ana/", "/home", "xfs", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.file+":"+tc.path, func(t *testing.T) {
			got, ok := MountFor(parseMounts(t, tc.file), tc.path)
			if !ok {
				t.Fatalf("MountFor(%q) found nothing", tc.path)
			}
			if got.Dir != tc.dir || got.Type != tc.fstype || got.Drvfs() != tc.drvfs {
				t.Errorf("MountFor(%q) = %+v (drvfs %v), want dir %q type %q drvfs %v",
					tc.path, got, got.Drvfs(), tc.dir, tc.fstype, tc.drvfs)
			}
		})
	}
	if got, ok := MountFor([]Mount{{Dir: "/mnt/c", Type: "drvfs"}}, "/home/u"); ok {
		t.Errorf("no covering mount: got %+v", got)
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

// procFS builds a root filesystem from fixture files: fs path -> testdata
// file name.
func procFS(t *testing.T, files map[string]string) fstest.MapFS {
	t.Helper()
	fsys := fstest.MapFS{}
	for name, file := range files {
		b, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		fsys[name] = &fstest.MapFile{Data: b}
	}
	return fsys
}

func wslFS(t *testing.T) fstest.MapFS {
	return procFS(t, map[string]string{
		"etc/os-release":                        "os-release-ubuntu.txt",
		"proc/version":                          "version-wsl2.txt",
		"proc/self/mounts":                      "mounts-wsl2.txt",
		"proc/sys/fs/inotify/max_user_watches":  "max_user_watches.txt",
		"proc/sys/fs/inotify/max_queued_events": "max_queued_events.txt",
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

func TestCollectMissingFiles(t *testing.T) {
	// Only /proc/version: every other check reports unknown as a problem.
	got := items(t, Collect(procFS(t, map[string]string{"proc/version": "version-linux.txt"}), "/home/u"))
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
	fsys := procFS(t, map[string]string{"usr/lib/os-release": "os-release-name-only.txt"})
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
