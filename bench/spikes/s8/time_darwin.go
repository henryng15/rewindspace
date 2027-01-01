//go:build darwin

package main

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func now() int64 {
	var ts unix.Timespec
	must(unix.ClockGettime(unix.CLOCK_REALTIME, &ts))
	return ts.Nano()
}

func stat(path string) unix.Stat_t {
	var st unix.Stat_t
	must(unix.Lstat(path, &st))
	return st
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func timestamps(dir string) {
	step, zero := int64(1<<62), 0
	prev := now()
	for range 200000 {
		t := now()
		if t == prev {
			zero++
		} else if t-prev < step {
			step = t - prev
		}
		prev = t
	}
	say("clock_gettime(CLOCK_REALTIME): smallest step %d ns, %d of 200000 back-to-back reads equal", step, zero)

	// Back-to-back same-size writes: do two of them leave equal stamps?
	p := dir + "/f"
	write(p, "0000")
	fd, err := unix.Open(p, unix.O_WRONLY, 0)
	must(err)
	var st unix.Stat_t
	for _, mode := range []string{"write + fstat", "two writes, then fstat"} {
		var equalC, equalM, before, n int
		var minC, maxBehind, maxAhead int64 = 1 << 62, 0, -1 << 62
		var div, sub1us int64
		var last unix.Stat_t
		must(unix.Fstat(fd, &last))
		for end := time.Now().Add(5 * time.Second); n < 100000 && time.Now().Before(end); n++ {
			sample := now()
			_, err := unix.Pwrite(fd, []byte("abcd"), 0)
			must(err)
			if mode != "write + fstat" {
				var mid unix.Stat_t
				must(unix.Fstat(fd, &mid))
				_, err := unix.Pwrite(fd, []byte("efgh"), 0)
				must(err)
				must(unix.Fstat(fd, &st))
				if st.Ctim.Nano() == mid.Ctim.Nano() {
					equalC++
				}
				if st.Mtim.Nano() == mid.Mtim.Nano() {
					equalM++
				}
				continue
			}
			must(unix.Fstat(fd, &st))
			c := st.Ctim.Nano()
			after := now()
			if c == last.Ctim.Nano() {
				equalC++
			} else if d := c - last.Ctim.Nano(); d > 0 && d < minC {
				minC = d
			}
			if st.Mtim.Nano() == last.Mtim.Nano() {
				equalM++
			}
			if c < sample {
				before++
				maxBehind = max(maxBehind, sample-c)
			}
			maxAhead = max(maxAhead, c-after)
			if c%1000 != 0 {
				sub1us++
			}
			div = gcd(div, c)
			last = st
		}
		if mode == "write + fstat" {
			say("%s, %d rounds: equal ctime %d, equal mtime %d, smallest ctime gap %d ns, ctime with sub-microsecond digits %d, gcd of ctimes %d ns", mode, n, equalC, equalM, minC, sub1us, div)
			say("  against a CLOCK_REALTIME sample taken before the write: ctime earlier than the sample %d times (worst %d ns); largest ctime - (clock after the stat) %d ns", before, maxBehind, maxAhead)
		} else {
			say("%s, %d rounds: second write left ctime equal %d times, mtime equal %d times", mode, n, equalC, equalM)
		}
	}
	_ = unix.Close(fd)

	// Which operations move which stamp.
	show := func(name string, op func()) {
		a := stat(p)
		time.Sleep(20 * time.Millisecond)
		op()
		b := stat(p)
		say("%s: mtime changed %v, ctime changed %v, birthtime changed %v", name, a.Mtim != b.Mtim, a.Ctim != b.Ctim, a.Btim != b.Btim)
	}
	show("chmod to the same mode", func() { must(os.Chmod(p, 0o644)) })
	show("setxattr", func() { must(unix.Setxattr(p, "user.x", []byte("1"), 0)) })
	show("hard link", func() { must(os.Link(p, p+".l")) })
	show("rename", func() { must(os.Rename(p, p+".r")); must(os.Rename(p+".r", p)) })
	show("utimes to now", func() { t := time.Now(); must(os.Chtimes(p, t, t)) })
	show("utimes mtime one day before birthtime", func() { t := time.Now().Add(-24 * time.Hour); must(os.Chtimes(p, t, t)) })
	s := stat(p)
	say("after that: birthtime == mtime %v (a restore that sets an old mtime moves the birth time)", s.Btim == s.Mtim)
	s = stat(p)
	say("new file: birthtime %d.%09d", s.Btim.Sec, s.Btim.Nsec)

	mmapStamps(dir)

	// Inode numbers and generation.
	seen := map[uint64]bool{}
	var reused, lower int
	var prevIno uint64
	var gens, n int
	var first uint64
	for end := time.Now().Add(15 * time.Second); n < 50000 && time.Now().Before(end); n++ {
		q := dir + "/ino"
		fd, err := unix.Open(q, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
		must(err)
		var st unix.Stat_t
		must(unix.Fstat(fd, &st))
		must(unix.Close(fd))
		must(unix.Unlink(q))
		if seen[st.Ino] {
			reused++
		}
		seen[st.Ino] = true
		if st.Ino <= prevIno {
			lower++
		}
		if first == 0 {
			first = st.Ino
		}
		prevIno = st.Ino
		if st.Gen != 0 {
			gens++
		}
	}
	say("create+delete %d files: inode numbers reused %d, not increasing %d, first %d, last %d, nonzero st_gen %d", n, reused, lower, first, prevIno, gens)
	say("volume: %s", volCaps(dir))
}

func volCaps(dir string) string {
	return out("sh", "-c", "diskutil info \"$(df "+dir+" | tail -1 | awk '{print $1}')\" | grep -Ei 'personality|case'")
}

// mmapStamps writes through a shared mapping, which the racy rule must see.
func mmapStamps(dir string) {
	p := dir + "/mm"
	write(p, "0000")
	fd, err := unix.Open(p, unix.O_RDWR, 0)
	must(err)
	defer unix.Close(fd)
	m, err := unix.Mmap(fd, 0, 4, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(err)
	stamps := func() (int64, int64) { s := stat(p); return s.Mtim.Nano(), s.Ctim.Nano() }
	time.Sleep(20 * time.Millisecond)
	m0, c0 := stamps()
	m[0] = 'x'
	m1, c1 := stamps()
	say("mmap store: right after the store mtime changed %v, ctime changed %v", m1 != m0, c1 != c0)
	time.Sleep(20 * time.Millisecond)
	must(unix.Msync(m, unix.MS_SYNC))
	m2, c2 := stamps()
	say("after msync(MS_SYNC): mtime changed %v, ctime changed %v", m2 != m0, c2 != c0)
	time.Sleep(20 * time.Millisecond)
	m[1] = 'y'
	must(unix.Msync(m, unix.MS_SYNC))
	m3, c3 := stamps()
	say("second store + msync: mtime changed %v, ctime changed %v", m3 != m2, c3 != c2)
	time.Sleep(20 * time.Millisecond)
	m[2] = 'z'
	must(unix.Munmap(m))
	m4, c4 := stamps()
	say("third store + munmap, no msync: mtime changed %v, ctime changed %v", m4 != m3, c4 != c3)

	// A store that is never msynced, on a page already dirtied and cleaned:
	// when does a stamp move while the mapping stays open?
	m, err = unix.Mmap(fd, 0, 4, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(err)
	m[0] = 'a'
	must(unix.Msync(m, unix.MS_SYNC))
	time.Sleep(20 * time.Millisecond)
	m5, c5 := stamps()
	m[0] = 'b'
	b, err := os.ReadFile(p)
	must(err)
	m6, c6 := stamps()
	say("store on an open mapping: read(2) sees it %v, mtime changed %v, ctime changed %v", b[0] == 'b', m6 != m5, c6 != c5)
	time.Sleep(40 * time.Second)
	m7, c7 := stamps()
	say("40 s later, still no msync: mtime changed %v, ctime changed %v", m7 != m5, c7 != c5)
	must(unix.Munmap(m))
	m8, c8 := stamps()
	say("after munmap: mtime changed %v, ctime changed %v", m8 != m5, c8 != c5)
	unix.Sync()
	time.Sleep(2 * time.Second)
	m9, c9 := stamps()
	say("after sync(2): mtime changed %v, ctime changed %v", m9 != m5, c9 != c5)
}
