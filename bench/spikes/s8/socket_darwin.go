//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

func confstr(name int) string {
	buf := make([]byte, 1024)
	if _, err := call(confstrAddr, uintptr(name), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))); err != nil {
		return en(err)
	}
	return cstr(buf)
}

func bindAt(path string) (int, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	must(err)
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: path}); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	must(unix.Listen(fd, 8))
	return fd, nil
}

func socket(dir string) {
	must(os.Chdir(dir))
	defer func() { must(os.Chdir("/")) }()
	base := dir + "/"
	longest := 0
	for n := len(base) + 1; n < 200; n++ {
		p := base + strings.Repeat("s", n-len(base))
		fd, err := bindAt(p)
		if err != nil {
			say("bind of a %d-byte path: %s", n, en(err))
			break
		}
		longest = n
		_ = unix.Close(fd)
		must(os.Remove(p))
	}
	say("longest socket path that binds: %d bytes", longest)
	long := dir + "/" + strings.Repeat("l", 150)
	must(os.Mkdir(long, 0o700))
	must(os.Chdir(long))
	fd, err := bindAt("s.sock")
	say("relative bind after chdir into a %d-byte folder: %s", len(long), en(err))
	if err == nil {
		c, _ := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		say("relative connect there: %s", en(unix.Connect(c, &unix.SockaddrUnix{Name: "s.sock"})))
		_ = unix.Close(c)
		_ = unix.Close(fd)
	}
	must(os.Chdir(dir))

	home, err := os.UserHomeDir()
	must(err)
	tmp := os.Getenv("TMPDIR")
	utmp := confstr(65537)
	say("$TMPDIR %s", tmp)
	say("confstr DARWIN_USER_TEMP_DIR %s (equal to TMPDIR: %v)", utmp, filepath.Clean(utmp) == filepath.Clean(tmp))
	say("confstr DARWIN_USER_CACHE_DIR %s", confstr(65538))
	say("confstr DARWIN_USER_DIR %s", confstr(65536))
	os.Unsetenv("TMPDIR")
	say("confstr DARWIN_USER_TEMP_DIR with TMPDIR unset: %s", confstr(65537))
	os.Setenv("TMPDIR", tmp)
	for _, p := range []string{utmp, confstr(65538)} {
		st := stat(filepath.Clean(p))
		say("  mode of it: %#o, owner is me: %v", st.Mode&0o7777, int(st.Uid) == os.Getuid())
	}
	for _, x := range []struct{ name, suffix string }{
		{"Application Support", "/Library/Application Support/rewindspace/run/daemon.sock"},
		{"~/.local/state", "/.local/state/rewindspace/run/daemon.sock"},
	} {
		say("%s: %d bytes for this HOME (%d); with a 31-byte user name %d", x.name, len(home+x.suffix), len(home), len("/Users/"+strings.Repeat("u", 31)+x.suffix))
	}
	say("DARWIN_USER_TEMP_DIR + rewindspace/daemon.sock: %d bytes", len(filepath.Join(utmp, "rewindspace/daemon.sock")))

	// umask, socket mode and who may connect; peer credentials.
	old := unix.Umask(0o077)
	fd, err = bindAt("peer.sock")
	must(err)
	defer unix.Close(fd)
	unix.Umask(old)
	st := stat("peer.sock")
	say("socket made with umask 077: mode %#o", st.Mode&0o7777)
	for _, mode := range []uint32{0o600, 0o400, 0o000} {
		must(unix.Chmod("peer.sock", mode))
		c, _ := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		err := unix.Connect(c, &unix.SockaddrUnix{Name: "peer.sock"})
		say("connect by the owner with socket mode %#o: %s", mode, en(err))
		if err == nil {
			a, _, err := unix.Accept(fd)
			must(err)
			if mode == 0o600 {
				peer(a)
			}
			_ = unix.Close(a)
		}
		_ = unix.Close(c)
	}
	// Another user: folder and socket permissions.
	otherUser()

	say("dirhelper job: %s", strings.Join(strings.Fields(out("plutil", "-p", "/System/Library/LaunchDaemons/com.apple.bsd.dirhelper.plist")), " "))
	say("periodic daily scripts: %q", out("ls", "/etc/periodic/daily"))
	say("man dirhelper: %s", strings.Join(strings.Fields(out("sh", "-c", "man dirhelper 2>/dev/null | col -b | head -40")), " "))
}

func peer(fd int) {
	x, err := unix.GetsockoptXucred(fd, 0 /* SOL_LOCAL */, unix.LOCAL_PEERCRED)
	if err == nil {
		say("LOCAL_PEERCRED: version %d, uid %d (mine %d), %d groups", x.Version, x.Uid, os.Getuid(), x.Ngroups)
	} else {
		say("LOCAL_PEERCRED: %s", en(err))
	}
	for _, o := range []struct {
		name string
		opt  int
	}{{"LOCAL_PEERPID", unix.LOCAL_PEERPID}, {"LOCAL_PEEREPID", unix.LOCAL_PEEREPID}} {
		v, err := unix.GetsockoptInt(fd, 0, o.opt)
		say("%s: %d (mine %d) %s", o.name, v, os.Getpid(), en(err))
	}
	var uid, gid uint32
	_, err = call(getpeereidAddr, uintptr(fd), uintptr(unsafe.Pointer(&uid)), uintptr(unsafe.Pointer(&gid)))
	say("getpeereid: euid %d egid %d %s", uid, gid, en(err))
	sdk := out("xcrun", "--show-sdk-path")
	say("sys/un.h options: %s", fmt.Sprint(strings.Fields(out("sh", "-c", "grep -o '#define[[:space:]]*LOCAL_[A-Z]*' "+sdk+"/usr/include/sys/un.h | awk '{print $2}'"))))
}

// otherUser connects as nobody to sockets in /tmp with various modes.
func otherUser() {
	must(os.Chdir("/")) // nobody cannot enter the work folder
	const py = "import socket,sys\ns=socket.socket(socket.AF_UNIX)\ntry:\n s.connect(sys.argv[1]); print('ok')\nexcept OSError as e:\n print(e.strerror)"
	for _, c := range []struct{ folder, sock os.FileMode }{{0o700, 0o777}, {0o755, 0o600}, {0o755, 0o700}, {0o755, 0o777}} {
		d, err := os.MkdirTemp("/tmp", "s8-")
		must(err)
		fd, err := bindAt(d + "/s")
		must(err)
		must(os.Chmod(d+"/s", c.sock))
		must(os.Chmod(d, c.folder))
		say("nobody connects, folder %#o socket %#o: %s", c.folder, c.sock, out("sudo", "-n", "-u", "nobody", "/usr/bin/python3", "-I", "-c", py, d+"/s"))
		_ = unix.Close(fd)
		must(os.RemoveAll(d))
	}
}
