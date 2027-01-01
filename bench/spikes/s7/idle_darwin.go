//go:build darwin

package main

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const idleFor = 30 * time.Second

func cpuTime() time.Duration {
	var u syscall.Rusage
	check(syscall.Getrusage(syscall.RUSAGE_SELF, &u))
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// idleChild sleeps, with or without a stream, and prints its own cost.
func idleChild(root string, stream bool) {
	start := time.Now()
	var s *Stream
	if stream {
		s = Open(root, Options{Latency: 0.05})
	}
	opened := time.Since(start)
	time.Sleep(time.Second)
	before := cpuTime()
	time.Sleep(idleFor)
	fmt.Printf("%s|%s|%s|%s\n", ms(opened), ms(cpuTime()-before), footprint(), ms(before))
	if s != nil {
		s.Close()
	}
}

func fseventsd() string {
	out, err := exec.Command("/bin/sh", "-c", "ps -axo rss=,time=,comm= | grep '[f]seventsd$' | awk '{print $1\" KiB, cpu \"$2}'").Output()
	if err != nil {
		return "not readable"
	}
	return strings.TrimSpace(string(out))
}

// idleGroup answers question 11.
func idleGroup() {
	root := tempDir("idle")
	defer os.RemoveAll(root)
	const dirs, files = 1000, 100
	for d := range dirs {
		dir := mkdir(root, fmt.Sprintf("%03d", d%50), fmt.Sprint(d))
		for f := range files {
			write(filepath.Join(dir, fmt.Sprint(f)), "x")
		}
	}
	fmt.Println()
	table("full walk with lstat of every entry (what a barrier without events would cost)", "entries", "ms")
	for i := range 3 {
		start := time.Now()
		entries := 0
		check(filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			entries++
			_, err = d.Info()
			return err
		}))
		row(fmt.Sprintf("run %d", i+1), entries, ms(time.Since(start)))
	}
	time.Sleep(15 * time.Second)
	exe, err := os.Executable()
	check(err)
	fmt.Printf("\n%d files in %d folders; each row is its own process, idle for %v. RSS includes the Go runtime and the linked frameworks.\n", dirs*files, dirs, idleFor)
	table("run", "stream", "open (ms)", "CPU while idle (ms)", "RSS (KiB)", "CPU until idle began (ms)", "fseventsd RSS and CPU time before -> after")
	for i := range 2 {
		for _, stream := range []bool{false, true} {
			a := fseventsd()
			args := []string{"-idle-child", root}
			if stream {
				args = append(args, "-stream")
			}
			cmd := exec.Command(exe, args...)
			cmd.Stderr = os.Stderr
			pipe, err := cmd.StdoutPipe()
			check(err)
			check(cmd.Start())
			line, err := bufio.NewReader(pipe).ReadString('\n')
			check(err)
			check(cmd.Wait())
			parts := strings.Split(strings.TrimSpace(line), "|")
			row(i+1, stream, parts[0], parts[1], parts[2], parts[3], a+" -> "+fseventsd())
		}
	}
}
