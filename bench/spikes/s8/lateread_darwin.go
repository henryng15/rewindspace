//go:build darwin

package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const blockSize = 4096

// lateRead checks whether data can still be copying once a stat returns the
// new ctime and mtime of a long write (S8 addendum, task T1.9.11). It reads
// the whole file, last block first, as soon as the new stamps are visible.
func lateRead(dir string) {
	lateRounds(dir, "default volume")

	img := dir + "/cs"
	s := out("hdiutil", "create", "-size", "3g", "-type", "SPARSE", "-fs", "Case-sensitive APFS", "-volname", "s8lr", img)
	if strings.Contains(s, "[exit") {
		must(fmt.Errorf("hdiutil create: %s", s))
	}
	mnt := dir + "/mnt"
	must(os.MkdirAll(mnt, 0o755))
	if s := out("hdiutil", "attach", "-nobrowse", "-mountpoint", mnt, img+".sparseimage"); strings.Contains(s, "[exit") {
		must(fmt.Errorf("hdiutil attach: %s", s))
	}
	defer out("hdiutil", "detach", "-force", mnt)
	lateRounds(mnt, "case-sensitive APFS image")
}

// tag fills b so that every 4 KiB block names the round and its own place.
func tag(b []byte, off int, gen uint64) {
	for i := 0; i < len(b); i += 8 {
		binary.LittleEndian.PutUint64(b[i:], gen<<32|uint64((off+i)/blockSize))
	}
}

// stale counts the blocks of b, read at off, that are not wholly of round gen.
func stale(b []byte, off int, gen uint64) (n int) {
	for i := 0; i < len(b); i += blockSize {
		want := gen<<32 | uint64((off+i)/blockSize)
		for j := i; j < i+blockSize; j += 8 {
			if binary.LittleEndian.Uint64(b[j:]) != want {
				n++
				break
			}
		}
	}
	return n
}

func lateRounds(dir, label string) {
	// The writer must get a processor back as soon as its call returns, or
	// the time measured after it is late.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2 * runtime.NumCPU()))
	fmt.Printf("\n### whole-file reads after the new stamps, %s\n\n", label)
	fmt.Println("A \"late read\" starts after a stat returned a new ctime and mtime and before the write call has returned. It reads every 4 KiB block, last first. Window = time from the new ctime to the return, ms.")
	fmt.Println()
	fmt.Println("| case | rounds | window p50 / max | rounds with a late read | late reads | blocks checked late | stale blocks late | old last block before the stamps | one stamp new, the other old |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|")
	for _, c := range []struct {
		name            string
		size, rounds    int
		nocache, extend bool
	}{
		{"16 MiB in place", 16 << 20, 1000, false, false},
		{"16 MiB in place, F_NOCACHE", 16 << 20, 500, true, false},
		{"256 MiB in place", 256 << 20, 100, false, false},
		{"1024 MiB in place", 1 << 30, 30, false, false},
		{"1024 MiB in place, F_NOCACHE", 1 << 30, 30, true, false},
		{"1024 MiB into an empty file", 1 << 30, 30, false, true},
	} {
		lateCase(dir, c.name, c.size, c.rounds, c.nocache, c.extend, 20*time.Second)
	}
}

func lateCase(dir, name string, size, rounds int, nocache, extend bool, budget time.Duration) {
	p := dir + "/late"
	buf := make([]byte, size)
	chunk := make([]byte, 1<<20)
	tail := make([]byte, blockSize)
	fd, err := unix.Open(p, unix.O_RDWR|unix.O_CREAT|unix.O_TRUNC, 0o644)
	must(err)
	defer func() { _ = unix.Close(fd); _ = unix.Unlink(p) }()
	rfd, err := unix.Open(p, unix.O_RDONLY, 0)
	must(err)
	defer unix.Close(rfd)
	put := func(gen uint64) {
		tag(buf, 0, gen)
		n, err := unix.Pwrite(fd, buf, 0)
		must(err)
		if n != size {
			must(fmt.Errorf("short write %d", n))
		}
	}
	put(0)
	if nocache {
		_, err := unix.FcntlInt(uintptr(fd), unix.F_NOCACHE, 1)
		must(err)
	}

	var windows []float64
	var done, hit, reads, checked, bad, early, split int
	for end := time.Now().Add(budget); done < rounds && time.Now().Before(end); done++ {
		gen := uint64(done + 1)
		if extend {
			must(unix.Ftruncate(fd, 0))
		}
		tag(buf, 0, gen)
		must(unix.Fsync(fd))
		time.Sleep(time.Millisecond)
		pre := stat(p)

		var returned atomic.Int64
		var ready, writing atomic.Bool
		finished := make(chan struct{})
		var late []int64 // start of each late read
		var roundChecked, roundBad int
		go func() {
			defer close(finished)
			ready.Store(true)
			for returned.Load() == 0 {
				s := stat(p)
				newC, newM := s.Ctim != pre.Ctim, s.Mtim != pre.Mtim
				if newC != newM {
					split++
				}
				if !newC || !newM {
					if writing.Load() {
						n, err := unix.Pread(rfd, tail, int64(size-blockSize))
						must(err)
						// The stamps may have moved since the stat, so this
						// only shows that the check can see old data.
						if n == blockSize && stale(tail, size-blockSize, gen) != 0 {
							early++
						}
					}
					continue
				}
				for returned.Load() == 0 {
					late = append(late, now())
					// Last block first: a front-to-back copy ends there.
					for off := size - len(chunk); off >= 0; off -= len(chunk) {
						n, err := unix.Pread(rfd, chunk, int64(off))
						must(err)
						roundChecked += len(chunk) / blockSize
						// A short read has blocks the file does not hold yet.
						roundBad += (len(chunk)-n)/blockSize + stale(chunk[:n-n%blockSize], off, gen)
					}
				}
			}
		}()
		for !ready.Load() {
		}
		writing.Store(true)
		n, err := unix.Pwrite(fd, buf, 0)
		ret := now()
		returned.Store(ret)
		<-finished
		must(err)
		if n != size {
			must(fmt.Errorf("short write %d", n))
		}
		s := stat(p)
		windows = append(windows, float64(ret-s.Ctim.Nano())/1e6)
		inside := 0
		for _, t := range late {
			if t < ret {
				inside++
			}
		}
		if inside > 0 {
			hit++
			reads += inside
			checked += roundChecked
			bad += roundBad
		}
	}
	slices.Sort(windows)
	fmt.Printf("| %s | %d | %.3f / %.3f | %d | %d | %d | %d | %d | %d |\n",
		name, done, windows[len(windows)/2], windows[len(windows)-1], hit, reads, checked, bad, early, split)
}
