//go:build darwin

package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// sdkDefines reads the named flags from the headers of the active SDK.
func sdkDefines() map[string]int {
	defs := map[string]int{}
	sdk := out("xcrun", "--show-sdk-path")
	re := regexp.MustCompile(`^#define\s+((?:O|AT|RENAME)_[A-Z_]*(?:BENEATH|NOFOLLOW|UNIQUE|RESOLVE)[A-Z_]*)\s+(0x[0-9a-fA-F]+)`)
	for _, h := range []string{"sys/fcntl.h", "sys/stdio.h", "sys/unistd.h"} {
		f, err := os.Open(filepath.Join(sdk, "usr/include", h))
		if err != nil {
			say("%s: %v", h, err)
			continue
		}
		s := bufio.NewScanner(f)
		for s.Scan() {
			if m := re.FindStringSubmatch(s.Text()); m != nil {
				v, err := strconv.ParseInt(m[2], 0, 64)
				must(err)
				defs[m[1]] = int(v)
			}
		}
		_ = f.Close()
	}
	return defs
}

// method opens rel beneath the directory rootFD and returns the descriptor.
type method struct {
	name string
	open func(rootFD int, rel string) (int, error)
}

func flagged(extra int) func(int, string) (int, error) {
	return func(rootFD int, rel string) (int, error) {
		return unix.Openat(rootFD, rel, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|extra, 0)
	}
}

// walk opens rel one component at a time, following no link.
func walk(rootFD int, rel string) (int, error) {
	parts := strings.Split(rel, "/")
	fd := rootFD
	for i, p := range parts {
		if p == "" || p == "." || p == ".." {
			if fd != rootFD {
				_ = unix.Close(fd)
			}
			return -1, unix.EINVAL
		}
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, p, flags, 0)
		if fd != rootFD {
			_ = unix.Close(fd)
		}
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func content(fd int) string {
	b := make([]byte, 64)
	n, err := unix.Read(fd, b)
	if err != nil {
		return "read:" + en(err)
	}
	return string(b[:n])
}

func resolve(dir string) {
	defs := sdkDefines()
	var names []string
	for k, v := range defs {
		names = append(names, fmt.Sprintf("%s=%#x", k, v))
	}
	sort.Strings(names)
	say("flags defined in the SDK headers: %s", strings.Join(names, " "))

	// Values to test at run time even where the SDK lacks them: an unknown
	// open flag may be ignored silently, which the cases below would show.
	beneath, fromSDK := defs["O_RESOLVE_BENEATH"]
	if !fromSDK {
		beneath = 0x1000
	}
	say("O_RESOLVE_BENEATH tested as %#x (from this SDK: %v)", beneath, fromSDK)
	nfa := unix.O_NOFOLLOW_ANY

	root, outside := filepath.Join(dir, "root"), filepath.Join(dir, "outside")
	for _, d := range []string{root + "/d/sub", outside + "/sub"} {
		must(os.MkdirAll(d, 0o755))
	}
	write(root+"/d/f", "inside")
	write(root+"/d/sub/f", "inside")
	write(outside+"/f", "outside")
	write(outside+"/sub/f", "outside")
	must(os.Symlink("../outside", root+"/out"))      // escaping dir link
	must(os.Symlink("d", root+"/in"))                // inside dir link
	must(os.Symlink("d/f", root+"/flink"))           // inside file link
	must(os.Symlink(outside+"/f", root+"/d/absout")) // absolute file link
	rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	must(err)
	defer unix.Close(rootFD)

	methods := []method{
		{"O_NOFOLLOW", flagged(unix.O_NOFOLLOW)},
		{"O_NOFOLLOW_ANY", flagged(nfa)},
		{"O_RESOLVE_BENEATH", flagged(beneath)},
		{"BENEATH+NOFOLLOW_ANY", flagged(beneath | nfa)},
		{"walk", walk},
	}
	cases := []string{"d/f", "d/sub/f", "out/f", "in/f", "flink", "d/absout", "../outside/f", "d/../d/f", "d/../../outside/f", outside + "/f"}
	fmt.Printf("\n| path |")
	for _, m := range methods {
		fmt.Printf(" %s |", m.name)
	}
	fmt.Printf("\n|---|%s\n", strings.Repeat("---|", len(methods)))
	for _, c := range cases {
		fmt.Printf("| %s |", strings.Replace(c, dir, "<abs>", 1))
		for _, m := range methods {
			fd, err := m.open(rootFD, c)
			if err != nil {
				fmt.Printf(" %s |", en(err))
				continue
			}
			fmt.Printf(" %s |", content(fd))
			_ = unix.Close(fd)
		}
		fmt.Println()
	}
	fmt.Println()

	// Flag combinations on a final symlink, and an absolute path through
	// a system symlink (/tmp -> private/tmp).
	for _, c := range []struct {
		name  string
		flags int
		path  string
	}{
		{"NOFOLLOW_ANY|NOFOLLOW on a file", nfa | unix.O_NOFOLLOW, "d/f"},
		{"NOFOLLOW_ANY|SYMLINK on a link", nfa | unix.O_SYMLINK, "flink"},
		{"NOFOLLOW_ANY|SYMLINK below a linked dir", nfa | unix.O_SYMLINK, "in/f"},
		{"SYMLINK on a link", unix.O_SYMLINK, "flink"},
		{"SYMLINK below a linked dir", unix.O_SYMLINK, "in/f"},
		{"BENEATH|SYMLINK on an escaping link", beneath | unix.O_SYMLINK, "out"},
		{"NOFOLLOW_ANY absolute via /tmp", nfa, "/tmp"},
		{"BENEATH|NOFOLLOW_ANY|SYMLINK on a link", beneath | nfa | unix.O_SYMLINK, "flink"},
		{"BENEATH|NOFOLLOW_ANY|SYMLINK on an escaping link", beneath | nfa | unix.O_SYMLINK, "out"},
		{"BENEATH|NOFOLLOW_ANY|SYMLINK below a linked dir", beneath | nfa | unix.O_SYMLINK, "in/f"},
	} {
		fd, err := unix.Openat(rootFD, c.path, unix.O_RDONLY|unix.O_NONBLOCK|c.flags, 0)
		got := en(err)
		if err == nil {
			var st unix.Stat_t
			must(unix.Fstat(fd, &st))
			got += ", fd is a " + typeName(st.Mode)
			_ = unix.Close(fd)
		}
		say("%s (%s): %s", c.name, c.path, got)
	}

	// Path-based calls that stand in for the *at calls on an O_PATH handle.
	var st unix.Stat_t
	say("fstatat AT_SYMLINK_NOFOLLOW in/f (linked parent): %s", en(unix.Fstatat(rootFD, "in/f", &st, unix.AT_SYMLINK_NOFOLLOW)))
	for _, k := range []string{"AT_SYMLINK_NOFOLLOW_ANY", "AT_RESOLVE_BENEATH"} {
		v, ok := defs[k]
		if !ok {
			v = map[string]int{"AT_SYMLINK_NOFOLLOW_ANY": 0x800, "AT_RESOLVE_BENEATH": 0x2000}[k]
		}
		for _, p := range []string{"d/f", "in/f", "out/f", "../outside/f", "flink"} {
			err := unix.Fstatat(rootFD, p, &st, v)
			kind := ""
			if err == nil {
				kind = fmt.Sprintf(" (mode %#o)", st.Mode&unix.S_IFMT)
			}
			say("fstatat %s (%#x, in SDK: %v) %s: %s%s", k, v, ok, p, en(err), kind)
		}
	}

	attack(dir, rootFD, methods)
}

// attack swaps d in root between a real folder and a symlink out of the
// root while each method opens files below it.
func attack(dir string, rootFD int, methods []method) {
	root := filepath.Join(dir, "root")
	must(os.Symlink("../outside", root+"/swap"))
	must(os.Symlink("../../outside/f", root+"/d/swapf"))
	write(root+"/d/file", "inside")
	fmt.Printf("\n| attack target | method | opens | inside | escapes | errors |\n|---|---|---|---|---|---|\n")
	for _, a := range []struct{ name, x, y, rel string }{
		{"parent dir swapped with link", "d", "swap", "d/f"},
		{"final file swapped with link", "d/file", "d/swapf", "d/file"},
	} {
		for _, m := range methods {
			var stop atomic.Bool
			done := make(chan int)
			go func() {
				n := 0
				for !stop.Load() {
					must(unix.RenameatxNp(rootFD, a.x, rootFD, a.y, unix.RENAME_SWAP))
					n++
				}
				if n%2 == 1 {
					must(unix.RenameatxNp(rootFD, a.x, rootFD, a.y, unix.RENAME_SWAP))
				}
				done <- n
			}()
			errs := map[string]int{}
			opens, inside, escapes := 0, 0, 0
			for end := time.Now().Add(3 * time.Second); time.Now().Before(end); opens++ {
				fd, err := m.open(rootFD, a.rel)
				if err != nil {
					errs[en(err)]++
					continue
				}
				switch c := content(fd); c {
				case "inside":
					inside++
				case "outside":
					escapes++
				default:
					errs["content "+c]++
				}
				_ = unix.Close(fd)
			}
			stop.Store(true)
			swaps := <-done
			fmt.Printf("| %s (%d swaps) | %s | %d | %d | %d | %v |\n", a.name, swaps, m.name, opens, inside, escapes, errs)
		}
	}
	fmt.Println()
}
