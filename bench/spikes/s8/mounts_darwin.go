//go:build darwin

package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func fsstat() []unix.Statfs_t {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	must(err)
	l := make([]unix.Statfs_t, n+8)
	n, err = unix.Getfsstat(l, unix.MNT_NOWAIT)
	must(err)
	return l[:n]
}

// image creates and mounts a disk image of the filesystem fs at mnt.
func image(dir, name, fs, mnt string) (func(), error) {
	img := dir + "/" + name + ".dmg"
	if s := out("hdiutil", "create", "-size", "60m", "-fs", fs, "-volname", name, img); strings.Contains(s, "[exit") {
		return nil, fmt.Errorf("hdiutil create: %s", s)
	}
	must(os.MkdirAll(mnt, 0o755))
	if s := out("hdiutil", "attach", "-nobrowse", "-mountpoint", mnt, img); strings.Contains(s, "[exit") {
		return nil, fmt.Errorf("hdiutil attach: %s", s)
	}
	return func() { out("hdiutil", "detach", "-force", mnt) }, nil
}

func describe(path string) string {
	var s unix.Statfs_t
	if err := unix.Statfs(path, &s); err != nil {
		return en(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return en(err)
	}
	return fmt.Sprintf("type %s, mounted on %s, flags %s, st_dev %#x, ino %d, st_flags %#x", cstr(s.Fstypename[:]), cstr(s.Mntonname[:]), mntFlags(s.Flags), st.Dev, st.Ino, st.Flags)
}

func mountGroup(dir string) {
	fmt.Printf("\n| type | mounted on | from | flags | fsid |\n|---|---|---|---|---|\n")
	home, err := os.UserHomeDir()
	must(err)
	for _, s := range fsstat() {
		fmt.Printf("| %s | %s | %s | %s | %v |\n", cstr(s.Fstypename[:]), cstr(s.Mntonname[:]), cstr(s.Mntfromname[:]), mntFlags(s.Flags), s.Fsid.Val)
	}
	fmt.Println()
	var d []time.Duration
	for range 200 {
		t := time.Now()
		fsstat()
		d = append(d, time.Since(t))
	}
	lat("getfsstat(MNT_NOWAIT) of the whole table", d)

	for _, p := range []string{"/", "/System/Volumes/Data", "/Users", "/System/Volumes/Data/Users", "/Applications", "/private/var", "/tmp", home, dir} {
		name := p
		if p == home {
			name = "$HOME"
		} else if p == dir {
			name = "work folder"
		}
		say("%s: %s", name, strings.ReplaceAll(describe(p), home, "$HOME"))
	}
	say("firmlinks file: %s", strings.ReplaceAll(out("sh", "-c", "head -30 /usr/share/firmlinks | tr '\\n\\t' '; '"), home, "$HOME"))
	write(dir+"/fl", "x")
	for _, p := range []string{dir + "/fl", "/System/Volumes/Data" + dir + "/fl"} {
		fd, err := unix.Open(p, unix.O_RDONLY, 0)
		got := en(err)
		if err == nil {
			got, _ = fdPath(fd)
			_ = unix.Close(fd)
		}
		say("open %s -> F_GETPATH %s", strings.Replace(p, dir, "<dir>", 1), strings.Replace(got, dir, "<dir>", 1))
		fd, err = unix.Open(p, unix.O_RDONLY|unix.O_NOFOLLOW_ANY, 0)
		say("  with O_NOFOLLOW_ANY: %s", en(err))
		if err == nil {
			_ = unix.Close(fd)
		}
	}

	// A mount inside the workspace, and notification of it.
	root := dir + "/ws"
	must(os.MkdirAll(root+"/sub", 0o755))
	write(root+"/sub/hidden", "under the mount")
	say("before the mount, sub: %s", describe(root+"/sub"))
	oldFD, err := unix.Open(root+"/sub", unix.O_RDONLY, 0)
	must(err)
	kq, err := unix.Kqueue()
	must(err)
	defer unix.Close(kq)
	_, err = unix.Kevent(kq, []unix.Kevent_t{{Ident: 0, Filter: unix.EVFILT_FS, Flags: unix.EV_ADD | unix.EV_CLEAR}}, nil, nil)
	say("kevent EVFILT_FS register: %s", en(err))
	events := func(what string) {
		ev := make([]unix.Kevent_t, 8)
		start := time.Now()
		var got []string
		for {
			ts := unix.NsecToTimespec(int64(2 * time.Second))
			if len(got) > 0 {
				ts = unix.NsecToTimespec(int64(300 * time.Millisecond))
			}
			n, err := unix.Kevent(kq, nil, ev, &ts)
			if err == unix.EINTR {
				continue
			}
			must(err)
			if n == 0 || len(got) > 20 {
				break
			}
			for _, e := range ev[:n] {
				got = append(got, fmt.Sprintf("fflags %#x data %d at +%v", e.Fflags, e.Data, time.Since(start).Round(time.Millisecond)))
			}
		}
		say("EVFILT_FS events after %s: %d %v", what, len(got), got)
	}
	events("nothing")
	detach, err := image(dir, "inside", "APFS", root+"/sub")
	if err != nil {
		say("mount inside the root: %v", err)
	} else {
		events("create + attach")
		say("after the mount, sub: %s", describe(root+"/sub"))
		say("root: %s", describe(root))
		var s unix.Statfs_t
		must(unix.Fstatfs(oldFD, &s))
		say("descriptor opened before the mount: fstatfs mounted on %s", strings.Replace(cstr(s.Mntonname[:]), dir, "<dir>", 1))
		rfd, err := unix.Open(root, unix.O_RDONLY, 0)
		must(err)
		fd, err := unix.Openat(rfd, "sub", unix.O_RDONLY|unix.O_NOFOLLOW_ANY, 0)
		say("openat(root, sub, O_NOFOLLOW_ANY) over the mount: %s", en(err))
		if err == nil {
			must(unix.Fstatfs(fd, &s))
			say("  fstatfs of it: mounted on %s, fsid %v", strings.Replace(cstr(s.Mntonname[:]), dir, "<dir>", 1), s.Fsid.Val)
			_ = unix.Close(fd)
		}
		fd, err = unix.Openat(rfd, "sub", unix.O_RDONLY|0x1000, 0)
		say("openat(root, sub, O_RESOLVE_BENEATH) over the mount: %s", en(err))
		if err == nil {
			_ = unix.Close(fd)
		}
		_ = unix.Close(rfd)
		es, _ := os.ReadDir(root + "/sub")
		var n []string
		for _, e := range es {
			n = append(n, e.Name())
		}
		say("names in the mounted folder: %v (hidden file no longer listed)", n)
		detach()
		events("detach")
	}
	_ = unix.Close(oldFD)

	// Other filesystem types a workspace could sit on.
	for _, f := range []struct{ name, fs string }{{"hfs", "HFS+"}, {"exfat", "ExFAT"}, {"fat", "MS-DOS FAT32"}, {"apfsx", "Case-sensitive APFS"}} {
		detach, err := image(dir, f.name, f.fs, dir+"/m-"+f.name)
		if err != nil {
			say("%s image: %v", f.fs, err)
			continue
		}
		say("%s image: %s", f.fs, describe(dir+"/m-"+f.name))
		detach()
	}
	nfs(dir)

	// Dataless files.
	var st unix.Stat_t
	write(dir+"/dataless", "x")
	err = unix.Chflags(dir+"/dataless", unix.SF_DATALESS)
	_ = unix.Stat(dir+"/dataless", &st)
	say("chflags(SF_DATALESS) by a user process: %s, st_flags now %#x", en(err), st.Flags)
	// IOPOL_TYPE_VFS_MATERIALIZE_DATALESS_FILES 3, scope process 0, OFF 1.
	_, err = call(setiopolicyAddr, 3, 0, 1)
	got, gerr := call(getiopolicyAddr, 3, 0, 0)
	say("setiopolicy_np(MATERIALIZE_DATALESS, process, OFF): %s, getiopolicy_np reads %d (%s)", en(err), got, en(gerr))
	say("iCloud Drive folder present: %s", exists(home+"/Library/Mobile Documents/com~apple~CloudDocs"))
}

func exists(p string) string {
	_, err := os.Stat(p)
	return en(err)
}

// nfs mounts a loopback NFS export to read its statfs answer.
func nfs(dir string) {
	src, mnt := dir+"/export", dir+"/nfsmnt"
	must(os.MkdirAll(src, 0o755))
	must(os.MkdirAll(mnt, 0o755))
	write(dir+"/exports", fmt.Sprintf("\"%s\" -mapall=%d localhost\n", src, os.Getuid()))
	if s := out("sudo", "-n", "sh", "-c", "cat '"+dir+"/exports' >> /etc/exports && nfsd enable; nfsd update; nfsd start"); s != "" {
		say("nfsd: %s", strings.ReplaceAll(s, "\n", "; "))
	}
	time.Sleep(3 * time.Second)
	ok := false
	for _, opts := range []string{"vers=3,locallocks", "vers=3,nolocks", "vers=4"} {
		s := out("sudo", "-n", "mount_nfs", "-o", opts+",resvport,soft,timeo=10,retrans=2", "localhost:"+src, mnt)
		say("mount_nfs -o %s: %q", opts, strings.ReplaceAll(s, dir, "<dir>"))
		if ok = s == ""; ok {
			break
		}
	}
	if !ok {
		return
	}
	say("NFS loopback: %s", describe(mnt))
	out("sudo", "-n", "umount", "-f", mnt)
}
