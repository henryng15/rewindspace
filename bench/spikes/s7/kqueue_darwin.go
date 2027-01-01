//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const vnodeNotes = unix.NOTE_WRITE | unix.NOTE_DELETE | unix.NOTE_EXTEND | unix.NOTE_ATTRIB | unix.NOTE_RENAME | unix.NOTE_LINK | unix.NOTE_REVOKE

func register(kq int, path string) (int, error) {
	fd, err := unix.Open(path, unix.O_EVTONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	ev := unix.Kevent_t{Ident: uint64(fd), Filter: unix.EVFILT_VNODE, Flags: unix.EV_ADD | unix.EV_CLEAR, Fflags: vnodeNotes}
	if _, err := unix.Kevent(kq, []unix.Kevent_t{ev}, nil, nil); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func footprint() string {
	out, err := exec.Command("ps", "-o", "rss=", "-p", fmt.Sprint(os.Getpid())).Output()
	check(err)
	return strings.TrimSpace(string(out))
}

// kqueueGroup answers question 10.
func kqueueGroup() {
	out, err := exec.Command("/bin/sh", "-c", "echo \"ulimit -n $(ulimit -Sn), hard $(ulimit -Hn)\"; sysctl kern.maxfiles kern.maxfilesperproc kern.num_files; launchctl limit maxfiles").Output()
	check(err)
	fmt.Printf("\n```\n%s```\n", out)

	root := tempDir("kq")
	defer os.RemoveAll(root)
	kq, err := unix.Kqueue()
	check(err)
	defer unix.Close(kq)

	const n = 200
	paths := make([]string, n)
	fds := map[uint64]int{}
	for i := range paths {
		paths[i] = filepath.Join(root, fmt.Sprintf("l%03d", i))
		write(paths[i], "0")
		fd, err := register(kq, paths[i])
		check(err)
		fds[uint64(fd)] = i
	}
	var lat []time.Duration
	events := make([]unix.Kevent_t, 16)
	timeout := unix.Timespec{Sec: 2}
	early := 0
	for _, p := range paths {
		got := make(chan time.Time, 1)
		go func() {
			if k, err := unix.Kevent(kq, nil, events, &timeout); err == nil && k > 0 {
				got <- time.Now()
			}
			close(got)
		}()
		time.Sleep(5 * time.Millisecond)
		write(p, "content")
		closed := time.Now()
		if at, ok := <-got; ok {
			if at.Before(closed) {
				early++
			}
			lat = append(lat, at.Sub(closed))
		}
		// Drain what else the write produced.
		zero := unix.Timespec{}
		time.Sleep(time.Millisecond)
		_, err = unix.Kevent(kq, nil, events, &zero)
		check(err)
	}
	table("kqueue NOTE_WRITE latency from close (ms)", "n", "p50", "p95", "p99", "max", "before close returned")
	row("per-file watch", len(lat), pct(lat), early)

	dirfd, err := register(kq, root)
	check(err)
	zero := unix.Timespec{}
	write(filepath.Join(root, "newfile"), "x")
	time.Sleep(100 * time.Millisecond)
	k, err := unix.Kevent(kq, nil, events, &zero)
	check(err)
	for _, e := range events[:k] {
		if e.Ident == uint64(dirfd) {
			fmt.Printf("\ndirectory watch after a file was made in it: fflags=%#x (NOTE_WRITE=%#x), data=%d; a kevent carries no name\n", e.Fflags, unix.NOTE_WRITE, e.Data)
		}
	}

	// How many files one process can watch, and what it costs.
	const max = 150000
	many := mkdir(root, "many")
	for i := range max {
		if i%500 == 0 {
			mkdir(many, fmt.Sprintf("%03d", i/500))
		}
		write(filepath.Join(many, fmt.Sprintf("%03d", i/500), fmt.Sprint(i)), "")
	}
	before := footprint()
	start := time.Now()
	count := 0
	var opened []int
	var failure error
	for i := range max {
		fd, err := register(kq, filepath.Join(many, fmt.Sprintf("%03d", i/500), fmt.Sprint(i)))
		if err != nil {
			failure = err
			break
		}
		opened = append(opened, fd)
		count++
		if count == 10000 || count == 100000 {
			fmt.Printf("\n%d files registered in %.2f s; process RSS %s KiB before, %s KiB now\n", count, time.Since(start).Seconds(), before, footprint())
		}
	}
	fmt.Printf("\nregistered %d of %d files in %.2f s, then: %v\n", count, max, time.Since(start).Seconds(), failure)
	for _, fd := range opened {
		_ = unix.Close(fd)
	}
}
