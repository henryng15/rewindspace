//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

func run(name string, args ...string) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		panic(fmt.Sprintf("%s %v: %v: %s", name, args, err, out))
	}
}

// mountGroup answers question 9.
func mountGroup() {
	base := tempDir("mnt")
	defer os.RemoveAll(base)
	root := mkdir(base, "root")
	mnt := mkdir(root, "mnt")
	img := filepath.Join(base, "img.dmg")
	run("hdiutil", "create", "-size", "40m", "-fs", "APFS", "-volname", "s7vol", img)
	attach := func() { run("hdiutil", "attach", "-nobrowse", "-mountpoint", mnt, img) }
	detach := func() { run("hdiutil", "detach", "-force", mnt) }
	show := func(s *Stream, title string, f func()) {
		mark := s.Len()
		f()
		s.Flush()
		s.Quiet(1500*time.Millisecond, 10*time.Second)
		fmt.Printf("\n**%s**\n\n", title)
		dump(root, s.From(mark), time.Time{})
	}
	s := Open(root, Options{})
	s.Settle()
	show(s, "image mounted inside the root after the stream started", attach)
	show(s, "write and mkdir on the mounted volume", func() {
		write(filepath.Join(mnt, "after"), "x")
		mkdir(mnt, "dir")
		write(filepath.Join(mnt, "dir", "f"), "x")
	})
	fmt.Printf("\ndevice UUID of the root volume %q, of the mounted volume %q\n", deviceUUID(root), deviceUUID(mnt))
	s.Close()
	s = Open(root, Options{})
	s.Settle()
	show(s, "stream started with the volume already mounted: append, create, delete", func() {
		appendTo(filepath.Join(mnt, "after"), "y")
		write(filepath.Join(mnt, "later"), "x")
		check(os.Remove(filepath.Join(mnt, "dir", "f")))
	})
	show(s, "unmount", detach)
	s.Close()
	attach()
	defer detach()
	s = Open(mnt, Options{})
	defer s.Close()
	s.Settle()
	fmt.Printf("\n**stream whose root is the mount point itself**\n\n")
	mark := s.Len()
	write(filepath.Join(mnt, "direct"), "x")
	s.Flush()
	s.Quiet(1500*time.Millisecond, 10*time.Second)
	dump(root, s.From(mark), time.Time{})
}
