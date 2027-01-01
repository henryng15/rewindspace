//go:build darwin

// Command s8 probes macOS filesystem and process primitives for the port of
// Rewindspace (spike S8, docs/spikes/S8.md). Each -group answers one
// question and prints Markdown.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var groups = []struct {
	name string
	run  func(dir string)
}{
	{"facts", facts},
	{"resolve", resolve},
	{"handle", handle},
	{"rename", rename},
	{"durability", durability},
	{"time", timestamps},
	{"mounts", mountGroup},
	{"names", names},
	{"meta", meta},
	{"socket", socket},
	{"proc", process},
	{"keychain", keychain},
	{"longwrite", longWrite},
	{"lateread", lateRead},
}

func main() {
	group := flag.String("group", "", "probe group, or all")
	sub := flag.String("sub", "", "internal: child process mode")
	base := flag.String("dir", "", "base folder (default $TMPDIR)")
	flag.Parse()
	if *sub != "" {
		child(*sub, flag.Args())
		return
	}
	found := false
	for _, g := range groups {
		if *group != "all" && *group != g.name {
			continue
		}
		found = true
		dir, err := os.MkdirTemp(*base, "s8-"+g.name+"-")
		must(err)
		// F_GETPATH and statfs report resolved paths.
		dir, err = filepath.EvalSymlinks(dir)
		must(err)
		fmt.Printf("\n## %s\n\n", g.name)
		start := time.Now()
		g.run(dir)
		say("group took %.1f s", time.Since(start).Seconds())
		_ = exec.Command("chflags", "-R", "nouchg", dir).Run()
		_ = exec.Command("chmod", "-R", "-N", dir).Run()
		_ = exec.Command("chmod", "-R", "u+rwX", dir).Run()
		_ = os.RemoveAll(dir)
	}
	if !found {
		fmt.Fprintf(os.Stderr, "unknown group %q\n", *group)
		os.Exit(2)
	}
}

func say(format string, a ...any) { fmt.Printf("- "+format+"\n", a...) }

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// en names the errno of err.
func en(err error) string {
	if err == nil {
		return "ok"
	}
	var e syscall.Errno
	if errors.As(err, &e) {
		if e == 107 {
			return "ENOTCAPABLE" // sys/errno.h; x/sys has no name for it
		}
		if n := unix.ErrnoName(e); n != "" {
			return n
		}
		return fmt.Sprintf("errno %d", int(e))
	}
	return err.Error()
}

// out runs a command and returns its trimmed output with any error.
func out(name string, args ...string) string {
	b, err := exec.Command(name, args...).CombinedOutput()
	s := strings.TrimSpace(string(b))
	if err != nil {
		s += " [" + err.Error() + "]"
	}
	return s
}

func write(path, content string) {
	must(os.WriteFile(path, []byte(content), 0o644))
}

func fdPath(fd int) (string, error) {
	var buf [1024]byte
	// F_GETPATH takes a pointer, which FcntlInt cannot pass safely.
	//lint:ignore SA1019 a probe; x/sys has no F_GETPATH wrapper
	if _, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GETPATH, uintptr(ptr(&buf[0]))); errno != 0 {
		return "", errno
	}
	return unix.ByteSliceToString(buf[:]), nil
}

func pct(d []time.Duration, p float64) time.Duration {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[int(p*float64(len(d)-1))]
}

func lat(name string, d []time.Duration) {
	say("%s: n=%d p50=%v p99=%v max=%v", name, len(d), pct(d, .5), pct(d, .99), pct(d, 1))
}

func facts(dir string) {
	say("sw_vers: %s", strings.ReplaceAll(out("sw_vers"), "\n", ", "))
	say("uname: %s %s", out("uname", "-r"), out("uname", "-m"))
	say("cpu: %s, ncpu %s, memsize %s", out("sysctl", "-n", "machdep.cpu.brand_string"), out("sysctl", "-n", "hw.ncpu"), out("sysctl", "-n", "hw.memsize"))
	say("hv_vmm_present: %s, model %s", out("sysctl", "-n", "kern.hv_vmm_present"), out("sysctl", "-n", "hw.model"))
	say("SDK: %s, sip: %s", out("xcrun", "--show-sdk-version"), out("csrutil", "status"))
	var st unix.Statfs_t
	must(unix.Statfs(dir, &st))
	say("work folder filesystem: %s on %s from %s, flags %s", cstr(st.Fstypename[:]), cstr(st.Mntonname[:]), cstr(st.Mntfromname[:]), mntFlags(st.Flags))
	say("uid %d (root: %v)", os.Getuid(), os.Getuid() == 0)
	say("errno 107 in the SDK: %s", out("sh", "-c", "grep -w 107 \"$(xcrun --show-sdk-path)/usr/include/sys/errno.h\" | head -2"))
}

func cstr(b []byte) string { return unix.ByteSliceToString(b) }

func mntFlags(f uint32) string {
	var s []string
	for _, x := range []struct {
		bit  uint32
		name string
	}{
		{unix.MNT_RDONLY, "rdonly"}, {unix.MNT_NODEV, "nodev"}, {unix.MNT_NOSUID, "nosuid"},
		{unix.MNT_LOCAL, "local"}, {unix.MNT_JOURNALED, "journaled"}, {unix.MNT_DONTBROWSE, "nobrowse"},
		{unix.MNT_ROOTFS, "rootfs"}, {unix.MNT_AUTOMOUNTED, "automounted"}, {unix.MNT_SNAPSHOT, "snapshot"},
		{unix.MNT_ASYNC, "async"}, {unix.MNT_SYNCHRONOUS, "sync"}, {unix.MNT_UNION, "union"},
		{unix.MNT_QUARANTINE, "quarantine"}, {unix.MNT_IGNORE_OWNERSHIP, "noowners"}, {unix.MNT_CPROTECT, "protect"},
		{unix.MNT_REMOVABLE, "removable"},
	} {
		if f&x.bit != 0 {
			s = append(s, x.name)
		}
	}
	return fmt.Sprintf("%#x (%s)", f, strings.Join(s, ","))
}
