// Command s1 is the Phase 0 spike S1 watcher: it prints every inotify event
// under the given directories for a fixed time. It exists because inotifywait
// is not installed on REF-WSL. See docs/spikes/S1.md.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var names = []struct {
	bit  uint32
	name string
}{
	{syscall.IN_ACCESS, "ACCESS"}, {syscall.IN_MODIFY, "MODIFY"},
	{syscall.IN_ATTRIB, "ATTRIB"}, {syscall.IN_CLOSE_WRITE, "CLOSE_WRITE"},
	{syscall.IN_CLOSE_NOWRITE, "CLOSE_NOWRITE"}, {syscall.IN_OPEN, "OPEN"},
	{syscall.IN_MOVED_FROM, "MOVED_FROM"}, {syscall.IN_MOVED_TO, "MOVED_TO"},
	{syscall.IN_CREATE, "CREATE"}, {syscall.IN_DELETE, "DELETE"},
	{syscall.IN_DELETE_SELF, "DELETE_SELF"}, {syscall.IN_MOVE_SELF, "MOVE_SELF"},
	{syscall.IN_UNMOUNT, "UNMOUNT"}, {syscall.IN_Q_OVERFLOW, "Q_OVERFLOW"},
	{syscall.IN_IGNORED, "IGNORED"}, {syscall.IN_ISDIR, "ISDIR"},
}

func maskString(m uint32) string {
	var parts []string
	for _, n := range names {
		if m&n.bit != 0 {
			parts = append(parts, n.name)
		}
	}
	return strings.Join(parts, "|")
}

func main() {
	dur := flag.Duration("for", 30*time.Second, "how long to watch")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: s1 [-for 30s] dir...")
		os.Exit(2)
	}
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC)
	if err != nil {
		fmt.Fprintln(os.Stderr, "inotify_init1:", err)
		os.Exit(1)
	}
	const mask = syscall.IN_ALL_EVENTS &^ (syscall.IN_ACCESS | syscall.IN_OPEN | syscall.IN_CLOSE_NOWRITE)
	paths := map[int]string{}
	add := func(dir string) {
		wd, err := syscall.InotifyAddWatch(fd, dir, mask)
		if err != nil {
			fmt.Fprintln(os.Stderr, "add watch", dir, err)
			return
		}
		paths[wd] = dir
	}
	for _, root := range flag.Args() {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				add(p)
			}
			return nil
		})
	}
	start := time.Now()
	fmt.Printf("READY %d watches\n", len(paths))
	go func() {
		time.Sleep(*dur)
		fmt.Println("DONE")
		os.Exit(0)
	}()
	buf := make([]byte, 64*1024)
	for {
		n, err := syscall.Read(fd, buf)
		if err != nil {
			fmt.Fprintln(os.Stderr, "read:", err)
			os.Exit(1)
		}
		for off := 0; off+syscall.SizeofInotifyEvent <= n; {
			ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
			name := ""
			if ev.Len > 0 {
				raw := buf[off+syscall.SizeofInotifyEvent : off+syscall.SizeofInotifyEvent+int(ev.Len)]
				name = strings.TrimRight(string(raw), "\x00")
			}
			dir := paths[int(ev.Wd)]
			fmt.Printf("%6dms %s %s cookie=%d\n", time.Since(start).Milliseconds(),
				filepath.Join(dir, name), maskString(ev.Mask), ev.Cookie)
			if ev.Mask&syscall.IN_CREATE != 0 && ev.Mask&syscall.IN_ISDIR != 0 {
				add(filepath.Join(dir, name))
			}
			off += syscall.SizeofInotifyEvent + int(ev.Len)
		}
	}
}
