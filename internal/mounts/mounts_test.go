package mounts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func parse(t *testing.T, file string) []Mount {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m, err := Parse(f)
	if err != nil {
		t.Fatalf("Parse(%s): %v", file, err)
	}
	return m
}

func TestParse(t *testing.T) {
	m := parse(t, "mounts-linux.txt")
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

	wsl := parse(t, "mounts-wsl2.txt")
	var c Mount
	for _, x := range wsl {
		if x.Dir == "/mnt/c" {
			c = x
		}
	}
	if c.Device != `C:\` || c.Type != "9p" || !strings.HasPrefix(c.Options, "rw,noatime,aname=drvfs;path=C:\\;") {
		t.Errorf("/mnt/c = %+v", c)
	}

	if n := len(parse(t, "mounts-network.txt")); n != 26 {
		t.Errorf("mounts-network.txt: got %d mounts, want 26", n)
	}

	for _, bad := range []string{"onlytwo fields\n", "a b c\n"} {
		if got, err := Parse(strings.NewReader(bad)); err == nil {
			t.Errorf("Parse(%q) = %+v, want an error", bad, got)
		}
	}
	if got, err := Parse(strings.NewReader("")); err != nil || len(got) != 0 {
		t.Errorf("empty input: %+v, %v", got, err)
	}
}

// TestFor runs the T0.6 MountFor cases and the classifier on the mount it
// finds. Every class has at least one fixture mount.
func TestFor(t *testing.T) {
	cases := []struct {
		file, path  string
		dir, fstype string
		class       Class
	}{
		{"mounts-wsl2.txt", "/home/u/projects/app", "/", "ext4", Supported},
		{"mounts-wsl2.txt", "/", "/", "ext4", Supported},
		{"mounts-wsl2.txt", "/mnt/c", "/mnt/c", "9p", Drvfs},
		{"mounts-wsl2.txt", "/mnt/c/Users/u/work/app", "/mnt/c", "9p", Drvfs},
		{"mounts-wsl2.txt", "/mnt/d/x", "/mnt/d", "9p", Drvfs},
		// A name that only starts like a mount point is not inside it.
		{"mounts-wsl2.txt", "/mnt/cdrom/x", "/", "ext4", Supported},
		// 9p without aname=drvfs is not a Windows drive.
		{"mounts-wsl2.txt", "/usr/lib/wsl/drivers/x", "/usr/lib/wsl/drivers", "9p", Untested},
		{"mounts-wsl2.txt", "/usr/lib/wsl/lib/libcuda.so", "/usr/lib/wsl/lib", "overlay", Untested},
		// The deepest mount wins over its parents.
		{"mounts-wsl2.txt", "/mnt/wslg/distro/etc", "/mnt/wslg/distro", "ext4", Supported},
		// The same mount point twice: the later mount is on top.
		{"mounts-wsl2.txt", "/run/user/7", "/run/user", "tmpfs", Untested},
		{"mounts-wsl2.txt", "/snap/core24/2307/usr", "/snap/core24/2307", "fuse.snapfuse", FUSE},
		{"mounts-wsl2.txt", "/sys/fs/fuse/connections/40", "/sys/fs/fuse/connections", "fusectl", Untested},
		{"mounts-wsl1.txt", "/mnt/c/work", "/mnt/c", "drvfs", Drvfs},
		{"mounts-wsl1.txt", "/home/u", "/", "lxfs", Untested},
		{"mounts-linux.txt", "/home/ana/src", "/home", "xfs", Supported},
		{"mounts-linux.txt", "/home/ana/cache/x", "/home/ana/cache", "xfs", Supported},
		{"mounts-linux.txt", "/media/ana/My Disk/proj", "/media/ana/My Disk", "ext4", Supported},
		{"mounts-linux.txt", "/srv/tab\tand\\back slash/a", "/srv/tab\tand\\back slash", "btrfs", Supported},
		{"mounts-linux.txt", "/var/lib/docker/overlay2/3f2a9c/merged/app", "/var/lib/docker/overlay2/3f2a9c/merged", "overlay", Untested},
		{"mounts-linux.txt", "/mnt/shared/p", "/mnt/shared", "9p", Untested},
		{"mounts-linux.txt", "/tmp/x", "/tmp", "tmpfs", Untested},
		{"mounts-linux.txt", "/boot/efi/x", "/boot/efi", "vfat", Untested},
		// Unclean input is cleaned before matching.
		{"mounts-linux.txt", "/tmp/../home//ana/", "/home", "xfs", Supported},
		{"mounts-network.txt", "/net/home/ana/app", "/net/home", "nfs4", NFS},
		{"mounts-network.txt", "/net/old/app", "/net/old", "nfs", NFS},
		{"mounts-network.txt", "/mnt/nas/My Projects/app", "/mnt/nas/My Projects", "cifs", SMB},
		{"mounts-network.txt", "/mnt/media/x", "/mnt/media", "smb3", SMB},
		{"mounts-network.txt", "/home/ana/remote/app", "/home/ana/remote", "fuse.sshfs", SSHFS},
		{"mounts-network.txt", "/mnt/ceph/app", "/mnt/ceph", "ceph", Network},
		{"mounts-network.txt", "/lustre/app", "/lustre", "lustre", Network},
		// Kernel network and cluster filesystems (PR 47 review, should-fix 1).
		{"mounts-network.txt", "/gpfs/fs0/app", "/gpfs/fs0", "gpfs", Network},
		{"mounts-network.txt", "/mnt/beegfs/app", "/mnt/beegfs", "beegfs", Network},
		{"mounts-network.txt", "/mnt/orangefs/app", "/mnt/orangefs", "orangefs", Network},
		{"mounts-network.txt", "/mnt/pvfs2/app", "/mnt/pvfs2", "pvfs2", Network},
		{"mounts-network.txt", "/cluster/ocfs2/app", "/cluster/ocfs2", "ocfs2", Network},
		{"mounts-network.txt", "/cluster/gfs2/app", "/cluster/gfs2", "gfs2", Network},
		{"mounts-network.txt", "/mnt/netware/app", "/mnt/netware", "ncpfs", Network},
		{"mounts-network.txt", "/coda/app", "/coda", "coda", Network},
		{"mounts-network.txt", "/mnt/gluster/app", "/mnt/gluster", "glusterfs", Network},
		// 9p from a remote server is network; 9p over virtio or a WSL file
		// descriptor is untested (issue #48).
		{"mounts-network.txt", "/mnt/9p-tcp/app", "/mnt/9p-tcp", "9p", Network},
		{"mounts-network.txt", "/mnt/9p-rdma/app", "/mnt/9p-rdma", "9p", Network},
		{"mounts-network.txt", "/home/ana/gdrive/app", "/home/ana/gdrive", "fuse.rclone", FUSE},
		{"mounts-network.txt", "/media/ana/USB/app", "/media/ana/USB", "fuseblk", FUSE},
		{"mounts-network.txt", "/home/ana/fused", "/home/ana/fused", "fuse", FUSE},
		// A local disk mounted inside an NFS share is local.
		{"mounts-network.txt", "/net/home/ana/local/app", "/net/home/ana/local", "xfs", Supported},
		{"mounts-network.txt", "/home/ana/app", "/", "ext4", Supported},
	}
	for _, tc := range cases {
		t.Run(tc.file+":"+tc.path, func(t *testing.T) {
			got, ok := For(parse(t, tc.file), tc.path)
			if !ok {
				t.Fatalf("For(%q) found nothing", tc.path)
			}
			if got.Dir != tc.dir || got.Type != tc.fstype || got.Class() != tc.class || got.Drvfs() != (tc.class == Drvfs) {
				t.Errorf("For(%q) = %+v (class %v, drvfs %v), want dir %q type %q class %v",
					tc.path, got, got.Class(), got.Drvfs(), tc.dir, tc.fstype, tc.class)
			}
		})
	}
	if got, ok := For([]Mount{{Dir: "/mnt/c", Type: "drvfs"}}, "/home/u"); ok {
		t.Errorf("no covering mount: got %+v", got)
	}
}

func TestClass(t *testing.T) {
	cases := []struct {
		class   Class
		id      string
		refused bool
	}{
		{Untested, "untested", true},
		{Supported, "supported", false},
		{Drvfs, "drvfs", true},
		{NFS, "nfs", true},
		{SMB, "smb", true},
		{SSHFS, "sshfs", true},
		{Network, "network", true},
		{FUSE, "fuse", true},
	}
	for _, tc := range cases {
		if got := tc.class.String(); got != tc.id {
			t.Errorf("Class(%d).String() = %q, want %q", tc.class, got, tc.id)
		}
		if got := tc.class.Refused(); got != tc.refused {
			t.Errorf("%s: Refused() = %v, want %v", tc.id, got, tc.refused)
		}
		if r := reasons[tc.class]; (r != "") != tc.refused {
			t.Errorf("%s: copy %q; want copy exactly when refused", tc.id, r)
		}
	}
	// The drvfs copy is the one T0.6 shipped in rws doctor.
	if got, want := (Mount{Type: "drvfs"}).Reason(), "WSL does not report file changes on Windows drives. "+
		"Move the project into the Linux filesystem, for example ~/projects."; got != want {
		t.Errorf("drvfs copy = %q, want %q", got, want)
	}
	// fuseblk is a local disk (ntfs-3g, exfat-fuse on a USB disk), so the
	// FUSE copy must not send the user to a local disk (PR 47 review, nit 1).
	if r := (Mount{Type: "fuseblk"}).Reason(); strings.Contains(r, "local disk") || !strings.Contains(r, "~/projects") {
		t.Errorf("FUSE copy %q must fit fuseblk: no \"local disk\" advice, still an example path", r)
	}
	// Only a transport to a remote server makes 9p a network filesystem.
	for _, opts := range []string{"rw,trans=virtio", "rw,trans=fd,rfd=8,wfd=8", "rw,aname=drivers;trans=tcp", "rw,transport=tcp", ""} {
		if c := (Mount{Type: "9p", Options: opts}).Class(); c != Untested {
			t.Errorf("9p %q: class %v, want untested", opts, c)
		}
	}
	// Type names are matched exactly: a prefix of a listed type is not that type.
	for _, typ := range []string{"nfsd", "cifsx", "fusectl", "fuse_", "ext4dev", "EXT4"} {
		if c := (Mount{Type: typ}).Class(); c != Untested {
			t.Errorf("type %q: class %v, want untested", typ, c)
		}
	}
}

// Issue #48: only ext4, btrfs and xfs are accepted. Every other type is
// refused, and its reason says why: the copy of its class, or for a type
// that is not tested the untested copy, which names the type.
func TestAllowList(t *testing.T) {
	untested := func(typ string) string {
		return "Rewindspace has not been tested on " + typ + " and cannot promise that it sees every change there. " +
			"Move the project to an ext4, btrfs or xfs folder, for example ~/projects."
	}
	cases := []struct {
		m      Mount
		class  Class
		reason string
	}{
		{Mount{Type: "ext4", Options: "rw,relatime"}, Supported, ""},
		{Mount{Type: "btrfs", Options: "rw,relatime,subvol=/home"}, Supported, ""},
		{Mount{Type: "xfs", Options: "rw,relatime"}, Supported, ""},
		{Mount{Type: "tmpfs", Options: "rw,nosuid,nodev"}, Untested, untested("tmpfs")},
		{Mount{Type: "overlay", Options: "rw,lowerdir=/l,upperdir=/u,workdir=/w"}, Untested, untested("overlay")},
		{Mount{Type: "zfs", Options: "rw,xattr,noacl"}, Untested, untested("zfs")},
		{Mount{Type: "vfat", Options: "rw,fmask=0077"}, Untested, untested("vfat")},
		{Mount{Type: "9p", Options: "rw,trans=virtio,version=9p2000.L"}, Untested, untested("9p")},
		{Mount{Type: "virtiofs", Options: "rw,relatime"}, Untested, untested("virtiofs")},
		{Mount{Type: "lxfs", Options: "rw,noatime"}, Untested, untested("lxfs")},
		{Mount{Type: "rwsunknownfs", Options: "rw"}, Untested, untested("rwsunknownfs")},
		// A Windows drive over 9p keeps its own copy, not the untested one.
		{Mount{Type: "9p", Options: "rw,noatime,aname=drvfs;path=C:\\;uid=1000,trans=fd"}, Drvfs, reasons[Drvfs]},
		{Mount{Type: "nfs4", Options: "rw"}, NFS, reasons[NFS]},
		{Mount{Type: "fuse.rclone", Options: "rw"}, FUSE, reasons[FUSE]},
	}
	for _, tc := range cases {
		c := tc.m.Class()
		if c != tc.class {
			t.Errorf("%s %q: class %v, want %v", tc.m.Type, tc.m.Options, c, tc.class)
		}
		if got, want := c.Refused(), tc.class != Supported; got != want {
			t.Errorf("%s: Refused() = %v, want %v", tc.m.Type, got, want)
		}
		if got := tc.m.Reason(); got != tc.reason {
			t.Errorf("%s: Reason() = %q, want %q", tc.m.Type, got, tc.reason)
		}
		if tc.class != Supported && tc.reason == "" {
			t.Errorf("%s: a refused type needs a reason", tc.m.Type)
		}
	}
}

// Every refused class has its copy in docs/design/EXPERIENCE.md, word for
// word, so the code and the copy cannot drift apart (issue #23 item 2).
// The untested copy keeps its {type} placeholder there.
func TestReasonsInExperience(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "design", "EXPERIENCE.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, c := range []Class{Untested, Drvfs, NFS, SMB, SSHFS, Network, FUSE} {
		row := "`" + c.String() + "` | `" + reasons[c] + "`"
		if reasons[c] == "" || !strings.Contains(doc, row) {
			t.Errorf("%s: EXPERIENCE.md has no row %q", c, row)
		}
	}
	if row := "`untested` | `" + caseSensitiveAPFS + "`"; !strings.Contains(doc, row) {
		t.Errorf("EXPERIENCE.md has no row %q", row)
	}
}

// TestParseInfo parses /proc/self/mountinfo (T1.2.16): the mount id, the
// mount point with octal escapes decoded, the type after the optional
// fields, and the per-mount and superblock options together, so the
// classifier sees aname=drvfs or trans=tcp as in /proc/self/mounts.
func TestParseInfo(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "mountinfo-wsl2.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m, err := ParseInfo(f)
	if err != nil {
		t.Fatalf("ParseInfo: %v", err)
	}
	want := []Mount{
		{ID: 85, MajorMinor: "8:48", Root: "/", Device: "/dev/sdd", Dir: "/", Type: "ext4", Options: "rw,relatime,rw,discard,errors=remount-ro,data=ordered"},
		{ID: 81, MajorMinor: "0:34", Root: "/", Device: "none", Dir: "/mnt/wsl", Type: "tmpfs", Options: "rw,relatime,rw"},
		{ID: 82, MajorMinor: "0:36", Root: "/", Device: "drivers", Dir: "/usr/lib/wsl/drivers", Type: "9p",
			Options: "ro,nosuid,nodev,noatime,ro,aname=drivers;fmask=222;dmask=222,cache=0x5,access=client,msize=65536,trans=fd,rfd=8,wfd=8"},
		{ID: 96, MajorMinor: "0:53", Root: "/", Device: `C:\`, Dir: "/mnt/c", Type: "9p",
			Options: `rw,noatime,rw,aname=drvfs;path=C:\;uid=1000;gid=1000;symlinkroot=/mnt/,cache=0x5,access=client,msize=65536,trans=fd,rfd=6,wfd=6`},
		{ID: 120, MajorMinor: "0:60", Root: "/", Device: "none", Dir: "/home/u/My Project/data", Type: "tmpfs", Options: "rw,relatime,rw,size=65536k"},
		{ID: 121, MajorMinor: "8:48", Root: "/home/u/cache", Device: "/dev/sdd", Dir: "/home/u/My Project/data/cache", Type: "ext4", Options: "rw,relatime,rw,discard"},
		{ID: 122, MajorMinor: "8:48", Root: "/srv/shared", Device: "/dev/sdd", Dir: "/home/u/My Project/shared", Type: "ext4", Options: "rw,relatime,rw,discard"},
		// An empty source, as `mount -t tmpfs "" dir` gives (T1.2.16 review).
		{ID: 130, MajorMinor: "0:70", Root: "/", Device: "", Dir: "/home/u/empty-source", Type: "tmpfs", Options: "rw,relatime,rw,uid=1000,gid=1000"},
	}
	if len(m) != len(want) {
		t.Fatalf("got %d mounts, want %d: %+v", len(m), len(want), m)
	}
	for i := range want {
		if m[i] != want[i] {
			t.Errorf("line %d = %+v, want %+v", i+1, m[i], want[i])
		}
	}
	for _, tc := range []struct {
		path  string
		class Class
	}{
		{"/mnt/c/work", Drvfs},
		{"/usr/lib/wsl/drivers/x", Untested},
		{"/home/u/My Project/data/x", Untested},
		{"/home/u/My Project/data/cache/x", Supported},
		{"/home/u/My Project/src", Supported},
	} {
		if got, ok := For(m, tc.path); !ok || got.Class() != tc.class {
			t.Errorf("For(%q) = %+v (class %v), want class %v", tc.path, got, got.Class(), tc.class)
		}
	}
	for _, bad := range []string{
		"1 2 3:4 / /x rw - ext4\n",            // no source and options
		"1 2 3:4 / /x rw - ext4 a\n",          // no options
		"1 2 3:4 / /x rw shared:1 ext4 a b\n", // no separator
		"x 2 3:4 / /x rw - ext4 a rw\n",       // id not a number
	} {
		if got, err := ParseInfo(strings.NewReader(bad)); err == nil {
			t.Errorf("ParseInfo(%q) = %+v, want an error", bad, got)
		}
	}
}
