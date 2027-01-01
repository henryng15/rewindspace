//go:build darwin

package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// rss returns ri_resident_size and ri_phys_footprint of this process from
// proc_pid_rusage(RUSAGE_INFO_V2).
func rss() (uint64, uint64, error) {
	var b [512]byte
	_, err := call(procRusageAddr, uintptr(os.Getpid()), 2, uintptr(unsafe.Pointer(&b[0])))
	return binary.LittleEndian.Uint64(b[64:]), binary.LittleEndian.Uint64(b[72:]), err
}

// spin is the time of a fixed amount of CPU work.
func spin() time.Duration {
	buf := make([]byte, 64<<20)
	t := time.Now()
	for range 4 {
		sha256.Sum256(buf)
	}
	return time.Since(t).Round(time.Millisecond)
}

// ioTime is the time of 100 writes each followed by F_FULLFSYNC, and of 256 MiB
// written with F_NOCACHE.
func ioTime(dir string) (time.Duration, time.Duration) {
	f, err := os.Create(dir + "/io")
	must(err)
	defer f.Close()
	buf := make([]byte, 1<<20)
	t := time.Now()
	for range 100 {
		_, err := f.Write(buf[:4096])
		must(err)
		must(f.Sync())
	}
	a := time.Since(t)
	_, err = unix.FcntlInt(f.Fd(), unix.F_NOCACHE, 1)
	must(err)
	t = time.Now()
	for range 256 {
		_, err := f.Write(buf)
		must(err)
	}
	return a.Round(time.Millisecond), time.Since(t).Round(time.Millisecond)
}

func process(dir string) {
	r, f, err := rss()
	var ru unix.Rusage
	must(unix.Getrusage(unix.RUSAGE_SELF, &ru))
	say("proc_pid_rusage: resident %d KiB, phys_footprint %d KiB (%s); getrusage maxrss %d (bytes on darwin); ps rss %s KiB", r>>10, f>>10, en(err), ru.Maxrss, out("ps", "-o", "rss=", "-p", itoa(os.Getpid())))
	big := make([]byte, 100<<20)
	for i := 0; i < len(big); i += 4096 {
		big[i] = byte(i)
	}
	r2, f2, _ := rss()
	say("after touching 100 MiB: resident +%d MiB, footprint +%d MiB", (r2-r)>>20, (f2-f)>>20)
	runtime.KeepAlive(big)

	// Priorities, on one locked thread.
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		cpu := spin()
		a, b := ioTime(dir)
		say("normal: CPU work %v, 100 fullfsyncs %v, 256 MiB uncached %v", cpu, a, b)
		for _, p := range []struct {
			name          string
			scope, policy uintptr
		}{{"IOPOL_UTILITY (thread)", 1, 4}, {"IOPOL_THROTTLE (thread)", 1, 3}} {
			_, err := call(setiopolicyAddr, 0 /* IOPOL_TYPE_DISK */, p.scope, p.policy)
			got, _ := call(getiopolicyAddr, 0, p.scope, 0)
			a, b := ioTime(dir)
			say("%s: set %s, reads back %d; 100 fullfsyncs %v, 256 MiB uncached %v", p.name, en(err), got, a, b)
		}
		_, _ = call(setiopolicyAddr, 0, 1, 0)
		err := unix.Setpriority(3 /* PRIO_DARWIN_THREAD */, 0, unix.PRIO_DARWIN_BG)
		got, gerr := unix.Getpriority(3, 0)
		cpu = spin()
		a, b = ioTime(dir)
		say("setpriority(PRIO_DARWIN_THREAD, BG): set %s, get %d (%s); CPU work %v, 100 fullfsyncs %v, 256 MiB uncached %v", en(err), got, en(gerr), cpu, a, b)
		must(unix.Setpriority(3, 0, 0))
		say("back to normal: CPU work %v", spin())
		say("setpriority(PRIO_PROCESS, 0, 10): %s", en(unix.Setpriority(unix.PRIO_PROCESS, 0, 10)))
		v, err := unix.Getpriority(unix.PRIO_PROCESS, 0)
		say("  getpriority(PRIO_PROCESS) now %d (%s): the whole process on darwin", v, en(err))
	}()
	<-done

	// A detached child outlives its parent.
	marker := dir + "/marker"
	sid, _ := unix.Getsid(0)
	say("this process sid %d; %s", sid, sub(5*time.Second, "spawn", marker))
	time.Sleep(3 * time.Second)
	b, err := os.ReadFile(marker)
	say("detached grandchild after its parent exited: %q (%s)", b, en(err))

	// flock across processes.
	lock := dir + "/lock"
	write(lock, "")
	exe, err := os.Executable()
	must(err)
	holder := exec.Command(exe, "-sub", "flockhold", lock)
	pipe, err := holder.StdoutPipe()
	must(err)
	must(holder.Start())
	line, err := bufio.NewReader(pipe).ReadString('\n')
	must(err)
	say("holder says %s; second process LOCK_EX|NB: %s", strings.TrimSpace(line), sub(5*time.Second, "flock", lock))
	must(holder.Process.Kill())
	_ = holder.Wait()
	say("after SIGKILL of the holder: %s", sub(5*time.Second, "flock", lock))
}

func itoa(n int) string { return strconv.Itoa(n) }
