//go:build darwin

package main

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// longWrite measures when APFS moves ctime, mtime and size during one long
// write and during writes to a file that stays open (S8 addendum, task
// T1.9.11). It runs on the default volume and on a case-sensitive image.
func longWrite(dir string) {
	stampRounds(dir, "default volume")

	img := dir + "/cs"
	s := out("hdiutil", "create", "-size", "3g", "-type", "SPARSE", "-fs", "Case-sensitive APFS", "-volname", "s8cs", img)
	if strings.Contains(s, "[exit") {
		must(fmt.Errorf("hdiutil create: %s", s))
	}
	mnt := dir + "/mnt"
	must(os.MkdirAll(mnt, 0o755))
	if s := out("hdiutil", "attach", "-nobrowse", "-mountpoint", mnt, img+".sparseimage"); strings.Contains(s, "[exit") {
		must(fmt.Errorf("hdiutil attach: %s", s))
	}
	defer out("hdiutil", "detach", "-force", mnt)
	stampRounds(mnt, "case-sensitive APFS image")
}

func stampRounds(dir, label string) {
	fmt.Printf("\n### one long write, %s\n\n", label)
	fmt.Println("Times are ms from the start of the write call. \"during\" counts stats that started and ended inside it: old = ctime from before the write, final = the ctime the file keeps, other = anything else. \"mixed\" counts reads that saw the new first byte and the old last byte; \"mixed after new ctime\" those of them that started after a stat had already returned the new ctime.")
	fmt.Println()
	fmt.Println("| case | write ms | stats during | old / final / other | longest stat ms | ctime first moved | final ctime | mtime first moved | final mtime | size first moved | moved after return | reads during | mixed | mixed after new ctime | longest read ms |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, c := range []struct {
		size    int
		nocache bool
		extend  bool
	}{
		{256 << 20, false, false}, {1 << 30, false, false},
		{256 << 20, true, false}, {1 << 30, true, false},
		{1 << 30, false, true},
	} {
		for rep := range 3 {
			oneWrite(dir, c.size, c.nocache, c.extend, rep)
		}
	}
	smallWrites(dir, label)
}

type stamp struct {
	t0, t1, ctime, mtime, size int64
}

func stampOf(path string) stamp {
	t0 := now()
	s := stat(path)
	return stamp{t0, now(), s.Ctim.Nano(), s.Mtim.Nano(), s.Size}
}

// oneWrite overwrites (or, with extend, fills an empty file with) size bytes
// in one pwrite while other goroutines stat and read the file.
func oneWrite(dir string, size int, nocache, extend bool, rep int) {
	p := dir + "/long"
	buf := make([]byte, size)
	fill := func(b byte) {
		for i := range buf {
			buf[i] = b
		}
	}
	fd, err := unix.Open(p, unix.O_RDWR|unix.O_CREAT|unix.O_TRUNC, 0o644)
	must(err)
	defer func() { _ = unix.Close(fd); _ = unix.Unlink(p) }()
	if !extend {
		fill('A')
		n, err := unix.Pwrite(fd, buf, 0)
		must(err)
		if n != size {
			must(fmt.Errorf("short write %d", n))
		}
	}
	must(unix.Fsync(fd))
	if nocache {
		_, err := unix.FcntlInt(uintptr(fd), unix.F_NOCACHE, 1)
		must(err)
	}
	fill('B')
	time.Sleep(50 * time.Millisecond)
	pre := stampOf(p)

	var stop atomic.Bool
	var wg, ready sync.WaitGroup
	stats := make([]stamp, 0, 1<<17)
	ready.Add(1)
	wg.Go(func() {
		for !stop.Load() {
			stats = append(stats, stampOf(p))
			if len(stats) == 1 {
				ready.Done()
			}
			pause()
		}
	})
	type read struct {
		t0, t1 int64
		mixed  bool
	}
	var reads []read
	if !extend {
		ready.Add(1)
		wg.Go(func() {
			rfd, err := unix.Open(p, unix.O_RDONLY, 0)
			must(err)
			defer unix.Close(rfd)
			var head, tail [1]byte
			for !stop.Load() {
				t0 := now()
				// Tail first: a front-to-back copy then shows old, new.
				_, err := unix.Pread(rfd, tail[:], int64(size-1))
				must(err)
				_, err = unix.Pread(rfd, head[:], 0)
				must(err)
				reads = append(reads, read{t0, now(), head[0] == 'B' && tail[0] == 'A'})
				if len(reads) == 1 {
					ready.Done()
				}
				pause()
			}
		})
	}
	ready.Wait()
	time.Sleep(5 * time.Millisecond)
	start := now()
	n, err := unix.Pwrite(fd, buf, 0)
	end := now()
	time.Sleep(5 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	must(err)
	if n != size {
		must(fmt.Errorf("short write %d", n))
	}
	atReturn := stampOf(p)
	time.Sleep(200 * time.Millisecond)
	final := stampOf(p)

	ms := func(t int64) string { return fmt.Sprintf("%+.3f", float64(t-start)/1e6) }
	var during, old, fin, other int
	var longest int64
	firstC, firstM, firstS := "never", "never", "never"
	var seen int64 // when the first stat with a new ctime returned
	for _, s := range stats {
		longest = max(longest, s.t1-s.t0)
		// The window in which the first stat with a new value ran.
		span := ms(s.t0) + ".." + ms(s.t1)
		if firstC == "never" && s.ctime != pre.ctime {
			firstC, seen = span, s.t1
		}
		if firstM == "never" && s.mtime != pre.mtime {
			firstM = span
		}
		if firstS == "never" && s.size != pre.size {
			firstS = fmt.Sprintf("%s (%d)", span, s.size)
		}
		if s.t0 < start || s.t1 > end {
			continue
		}
		during++
		switch s.ctime {
		case pre.ctime:
			old++
		case final.ctime:
			fin++
		default:
			other++
		}
	}
	var rn, mixed, late int
	var rlongest int64
	for _, r := range reads {
		rlongest = max(rlongest, r.t1-r.t0)
		if r.t0 >= start && r.t1 <= end {
			rn++
			if r.mixed {
				mixed++
				if seen != 0 && r.t0 >= seen {
					late++
				}
			}
		}
	}
	name := fmt.Sprintf("%d MiB", size>>20)
	if extend {
		name += " extending an empty file"
	} else {
		name += " in place"
	}
	if nocache {
		name += ", F_NOCACHE"
	}
	moved := atReturn.ctime != final.ctime || atReturn.mtime != final.mtime || atReturn.size != final.size
	fmt.Printf("| %s #%d | %s | %d | %d / %d / %d | %.3f | %s | %s | %s | %s | %s | %v | %d | %d | %d | %.3f |\n",
		name, rep+1, ms(end), during, old, fin, other, float64(longest)/1e6,
		firstC, ms(final.ctime), firstM, ms(final.mtime), firstS, moved, rn, mixed, late, float64(rlongest)/1e6)
}

// smallWrites writes 4 KiB many times to one descriptor and stats after each.
func smallWrites(dir, label string) {
	fmt.Printf("\n### 1000 writes of 4 KiB to a file held open, %s\n\n", label)
	fmt.Println("\"same\" counts calls after which the stamp equals the one before the call. \"outside\" counts calls whose new ctime or mtime is not between the clock reads around the call (1 µs slack).")
	fmt.Println()
	fmt.Println("| case | gap | calls | same ctime | same mtime | same size | outside | close moved ctime / mtime |")
	fmt.Println("|---|---|---|---|---|---|---|---|")
	block := make([]byte, 4096)
	for _, c := range []struct {
		name          string
		flags         int
		truncateFirst bool
	}{
		{"pwrite in place", 0, false},
		{"O_APPEND", unix.O_APPEND, false},
		{"ftruncate(0), then write", 0, true},
	} {
		for _, gap := range []time.Duration{time.Millisecond, 0} {
			p := dir + "/small"
			write(p, strings.Repeat("x", 64<<10))
			fd, err := unix.Open(p, unix.O_WRONLY|c.flags, 0)
			must(err)
			type count struct{ n, sameC, sameM, sameS, outside int }
			var wr, tr count
			prev := stampOf(p)
			step := func(k *count, op func() error) {
				before := now()
				must(op())
				after := now()
				s := stampOf(p)
				k.n++
				if s.ctime == prev.ctime {
					k.sameC++
				}
				out := func(t int64) bool { return t < before-1000 || t > after+1000 }
				if (s.ctime != prev.ctime && out(s.ctime)) || (s.mtime != prev.mtime && out(s.mtime)) {
					k.outside++
				}
				if s.mtime == prev.mtime {
					k.sameM++
				}
				if s.size == prev.size {
					k.sameS++
				}
				prev = s
			}
			for i := range 1000 {
				time.Sleep(gap)
				if c.truncateFirst {
					step(&tr, func() error { return unix.Ftruncate(fd, 0) })
					time.Sleep(gap)
				}
				step(&wr, func() error {
					var err error
					switch {
					case c.flags&unix.O_APPEND != 0:
						_, err = unix.Write(fd, block)
					case c.truncateFirst:
						// At offset 0, so the size is 4096 every time.
						_, err = unix.Pwrite(fd, block, 0)
					default:
						_, err = unix.Pwrite(fd, block, int64(i%16)*4096)
					}
					return err
				})
			}
			time.Sleep(20 * time.Millisecond)
			must(unix.Close(fd))
			s := stampOf(p)
			closed := fmt.Sprintf("%v / %v", s.ctime != prev.ctime, s.mtime != prev.mtime)
			row := func(name string, k count) {
				fmt.Printf("| %s | %v | %d | %d | %d | %d | %d | %s |\n", name, gap, k.n, k.sameC, k.sameM, k.sameS, k.outside, closed)
			}
			if c.truncateFirst {
				row("ftruncate(0)", tr)
				row("write after ftruncate", wr)
			} else {
				row(c.name, wr)
			}
			must(unix.Unlink(p))
		}
	}
}

// pause sleeps 100 µs in select, which overshoots less than the Go timer.
func pause() {
	tv := unix.NsecToTimeval(100_000)
	_, _ = unix.Select(0, nil, nil, nil, &tv)
}
