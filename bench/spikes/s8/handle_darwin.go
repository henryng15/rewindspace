//go:build darwin

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

var openFlags = []struct {
	name  string
	flags int
}{
	{"O_RDONLY+NONBLOCK", unix.O_RDONLY | unix.O_NONBLOCK},
	{"O_EVTONLY", unix.O_EVTONLY},
	{"O_EVTONLY+NONBLOCK", unix.O_EVTONLY | unix.O_NONBLOCK},
	{"O_SYMLINK", unix.O_SYMLINK | unix.O_NONBLOCK},
	{"O_EVTONLY+SYMLINK+NONBLOCK", unix.O_EVTONLY | unix.O_SYMLINK | unix.O_NONBLOCK},
	{"O_SEARCH", unix.O_SEARCH | unix.O_NONBLOCK},
}

func child(mode string, args []string) {
	switch mode {
	case "open": // path flags
		flags, err := strconv.Atoi(args[1])
		must(err)
		fd, err := unix.Open(args[0], flags, 0)
		if err != nil {
			fmt.Print(en(err))
			return
		}
		var st unix.Stat_t
		must(unix.Fstat(fd, &st))
		s := fmt.Sprintf("fd type %s", typeName(st.Mode))
		_, err = unix.Read(fd, make([]byte, 1))
		s += ", read " + en(err)
		if st.Mode&unix.S_IFMT == unix.S_IFIFO {
			// A registered reader lets a writer open without ENXIO.
			w, werr := unix.Open(args[0], unix.O_WRONLY|unix.O_NONBLOCK, 0)
			s += ", writer open " + en(werr)
			if werr == nil {
				_ = unix.Close(w)
			}
		}
		fmt.Print(s)
	case "detached": // marker
		time.Sleep(1500 * time.Millisecond)
		sid, _ := unix.Getsid(0)
		write(args[0], fmt.Sprintf("pid %d ppid %d sid %d", os.Getpid(), os.Getppid(), sid))
	case "spawn": // marker
		exe, err := os.Executable()
		must(err)
		c := exec.Command(exe, "-sub", "detached", args[0])
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		must(c.Start())
		sid, _ := unix.Getsid(0)
		fmt.Printf("parent pid %d sid %d started %d", os.Getpid(), sid, c.Process.Pid)
	case "flock": // path
		fd, err := unix.Open(args[0], unix.O_RDWR, 0)
		must(err)
		fmt.Print(en(unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)))
	case "flockhold": // path
		fd, err := unix.Open(args[0], unix.O_RDWR, 0)
		must(err)
		must(unix.Flock(fd, unix.LOCK_EX))
		fmt.Println("locked")
		time.Sleep(30 * time.Second)
	case "keyread": // keychain
		fmt.Print(out("/usr/bin/security", "find-generic-password", "-s", keyService, "-a", keyAccount, "-w", args[0]))
	}
}

func typeName(mode uint16) string {
	switch mode & unix.S_IFMT {
	case unix.S_IFREG:
		return "file"
	case unix.S_IFDIR:
		return "dir"
	case unix.S_IFLNK:
		return "symlink"
	case unix.S_IFIFO:
		return "fifo"
	case unix.S_IFSOCK:
		return "socket"
	case unix.S_IFCHR:
		return "chardev"
	}
	return fmt.Sprintf("%#o", mode&unix.S_IFMT)
}

// sub runs this binary in child mode with a time limit.
func sub(limit time.Duration, args ...string) string {
	exe, err := os.Executable()
	must(err)
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	b, err := exec.CommandContext(ctx, exe, append([]string{"-sub"}, args...)...).CombinedOutput()
	if ctx.Err() != nil {
		return "BLOCKED"
	}
	s := strings.TrimSpace(string(b))
	if err != nil {
		s += " [" + err.Error() + "]"
	}
	return s
}

func handle(dir string) {
	write(dir+"/file", "data")
	write(dir+"/file000", "data")
	must(os.Chmod(dir+"/file000", 0))
	must(os.Mkdir(dir+"/dir", 0o755))
	must(os.Mkdir(dir+"/dir000", 0))
	must(os.Mkdir(dir+"/dirx", 0o111))
	must(os.Symlink("file", dir+"/link"))
	must(unix.Mkfifo(dir+"/fifo", 0o644))
	sfd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	must(err)
	must(os.Chdir(dir)) // a short relative socket name
	must(unix.Bind(sfd, &unix.SockaddrUnix{Name: "sock"}))
	must(os.Chdir("/"))
	defer unix.Close(sfd)

	fmt.Printf("\n| object | flags | result of open |\n|---|---|---|\n")
	for _, o := range []string{"file", "file000", "dir", "dir000", "dirx", "link", "fifo", "sock", "/dev/null", "/dev/zero"} {
		p := o
		if !strings.HasPrefix(o, "/") {
			p = dir + "/" + o
		}
		for _, f := range openFlags {
			fmt.Printf("| %s | %s | %s |\n", o, f.name, sub(2*time.Second, "open", p, strconv.Itoa(f.flags)))
		}
	}
	fmt.Println()

	// What a descriptor of each kind can still do.
	for _, f := range []struct {
		name  string
		flags int
	}{{"O_RDONLY", unix.O_RDONLY}, {"O_EVTONLY", unix.O_EVTONLY}, {"O_SEARCH", unix.O_SEARCH}} {
		dfd, err := unix.Open(dir+"/dir", f.flags|unix.O_DIRECTORY, 0)
		if err != nil {
			say("%s on a directory: %s", f.name, en(err))
			continue
		}
		var st unix.Stat_t
		cfd, cerr := unix.Openat(dfd, "new-"+f.name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
		if cerr == nil {
			_ = unix.Close(cfd)
		}
		serr := unix.Fstatat(dfd, "new-"+f.name, &st, unix.AT_SYMLINK_NOFOLLOW)
		_, rerr := unix.ReadDirent(dfd, make([]byte, 4096))
		say("%s directory fd: openat create %s, fstatat %s, readdir %s, fsync %s", f.name, en(cerr), en(serr), en(rerr), en(unix.Fsync(dfd)))
		_ = unix.Close(dfd)
	}

	// F_GETPATH follows renames; what it says after unlink or with links.
	write(dir+"/moving", "data")
	fd, err := unix.Open(dir+"/moving", unix.O_EVTONLY, 0)
	must(err)
	p, err := fdPath(fd)
	say("F_GETPATH: %s %s", strings.Replace(p, dir, "<dir>", 1), en(err))
	must(os.Rename(dir+"/moving", dir+"/moved"))
	p, err = fdPath(fd)
	say("F_GETPATH after rename: %s %s", strings.Replace(p, dir, "<dir>", 1), en(err))
	must(os.Link(dir+"/moved", dir+"/second"))
	p, err = fdPath(fd)
	say("F_GETPATH after a second hard link: %s %s", strings.Replace(p, dir, "<dir>", 1), en(err))
	must(os.Remove(dir + "/moved"))
	p, err = fdPath(fd)
	say("F_GETPATH after removing one name (one left): %s %s", strings.Replace(p, dir, "<dir>", 1), en(err))
	must(os.Remove(dir + "/second"))
	p, err = fdPath(fd)
	var st unix.Stat_t
	must(unix.Fstat(fd, &st))
	say("F_GETPATH after the last unlink: %s %s, fstat nlink %d", strings.Replace(p, dir, "<dir>", 1), en(err), st.Nlink)
	_ = unix.Close(fd)

	// Reopen and link from a handle.
	write(dir+"/src", "data")
	for _, f := range []struct {
		name  string
		flags int
	}{{"O_EVTONLY", unix.O_EVTONLY}, {"O_RDONLY", unix.O_RDONLY}} {
		fd, err := unix.Open(dir+"/src", f.flags, 0)
		must(err)
		dev := fmt.Sprintf("/dev/fd/%d", fd)
		for _, m := range []struct {
			name  string
			flags int
		}{{"O_RDONLY", unix.O_RDONLY}, {"O_RDWR", unix.O_RDWR}} {
			n, err := unix.Open(dev, m.flags, 0)
			res := en(err)
			if err == nil {
				res = "ok, content " + content(n)
				_ = unix.Close(n)
			}
			say("handle %s: open %s %s: %s", f.name, "/dev/fd/N", m.name, res)
		}
		say("handle %s: linkat(/dev/fd/N, AT_SYMLINK_FOLLOW): %s", f.name, en(unix.Linkat(unix.AT_FDCWD, dev, unix.AT_FDCWD, dir+"/ln-"+f.name, unix.AT_SYMLINK_FOLLOW)))
		say("handle %s: fclonefileat: %s", f.name, en(unix.Fclonefileat(fd, unix.AT_FDCWD, dir+"/clone-"+f.name, 0)))
		_ = unix.Close(fd)
	}
	fd, err = unix.Open(dir+"/src", unix.O_RDONLY, 0)
	must(err)
	must(os.Remove(dir + "/src"))
	say("fclonefileat after the source was unlinked: %s", en(unix.Fclonefileat(fd, unix.AT_FDCWD, dir+"/clone-unlinked", 0)))
	_ = unix.Close(fd)

	// linkat by name, without following a final link.
	must(unix.Linkat(unix.AT_FDCWD, dir+"/file", unix.AT_FDCWD, dir+"/hard", 0))
	err = unix.Linkat(unix.AT_FDCWD, dir+"/link", unix.AT_FDCWD, dir+"/hardlink-of-link", 0)
	var ls unix.Stat_t
	_ = unix.Lstat(dir+"/hardlink-of-link", &ls)
	say("linkat(flags 0) on a symlink: %s, the new name is a %s", en(err), typeName(ls.Mode))

	// readlink from a handle.
	lfd, err := unix.Open(dir+"/link", unix.O_RDONLY|unix.O_SYMLINK, 0)
	must(err)
	buf := make([]byte, 100)
	n, err := unix.Readlinkat(lfd, "", buf)
	say("readlinkat(symlink handle, \"\"): %s %q", en(err), buf[:max(n, 0)])
	n, err = call(freadlinkAddr, uintptr(lfd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	say("freadlink(symlink handle): %s %q", en(err), buf[:max(n, 0)])
	_ = unix.Close(lfd)
}
