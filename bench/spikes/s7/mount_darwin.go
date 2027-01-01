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
	unmount := func() { detach(mnt) }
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
	show(s, "unmount", unmount)
	s.Close()
	attach()
	defer detach(mnt)
	// Is the parent's stream ordered across the two volumes? A cookie on the
	// parent volume after a write on the mounted one.
	table("cookie on the parent volume, writes on the mounted volume: stream latency", "rounds", "misses when the cookie arrived", "of them flagged MustScanSubDirs", "never arrived")
	for _, latency := range []float64{0, 0.05} {
		s = Open(root, Options{Latency: latency})
		s.Settle()
		misses, flagged, never, rounds := 0, 0, 0, 0
		var missed []string
		start := time.Now()
		for ; rounds < 1000 && time.Since(start) < 25*time.Second; rounds++ {
			mark := s.Len()
			p := filepath.Join(mnt, fmt.Sprintf("r%v-%d", latency, rounds))
			write(p, "x")
			cookie := filepath.Join(root, fmt.Sprintf(".cookie%v-%d", latency, rounds))
			write(cookie, "")
			s.Wait(cookie, mark, 0, 5*time.Second)
			if _, _, ok := s.Find(p, mark, fCreated); !ok {
				misses++
				missed = append(missed, p)
				for _, e := range s.From(mark) {
					if e.Flags&fMustScan != 0 {
						flagged++
						break
					}
				}
			}
		}
		s.Quiet(2*time.Second, 10*time.Second)
		for _, p := range missed {
			if _, _, ok := s.Find(p, 0, fCreated); !ok {
				never++
			}
		}
		row(latency, rounds, misses, flagged, never)
		s.Close()
	}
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

// detach ejects the image mounted at dir; a volume just written is often busy.
func detach(dir string) {
	var out []byte
	var err error
	for range 20 {
		if out, err = exec.Command("hdiutil", "detach", "-force", dir).CombinedOutput(); err == nil {
			return
		}
		time.Sleep(time.Second)
	}
	fmt.Printf("\ncould not detach %s: %v: %s\n", filepath.Base(dir), err, out)
}

func output(name string, args ...string) string {
	out, err := exec.Command(name, args...).Output()
	check(err)
	return string(out)
}
