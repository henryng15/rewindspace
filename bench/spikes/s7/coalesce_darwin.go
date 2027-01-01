//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func inodeOf(path string) uint64 {
	var st syscall.Stat_t
	if syscall.Lstat(path, &st) != nil {
		return 0
	}
	return st.Ino
}

// dump prints the events with paths relative to root.
func dump(root string, evs []Ev, start time.Time) {
	fmt.Println("```")
	if len(evs) == 0 {
		fmt.Println("(no event)")
	}
	first := uint64(0)
	if len(evs) > 0 {
		first = evs[0].ID
	}
	for i, e := range evs {
		if i == 40 {
			fmt.Printf("... %d more\n", len(evs)-i)
			break
		}
		p := strings.TrimPrefix(e.Path, root)
		if p == "" {
			p = "(root)"
		}
		at := ""
		if !start.IsZero() {
			at = fmt.Sprintf("+%sms ", ms(e.At.Sub(start)))
		}
		fmt.Printf("%sid+%d batch=%d ino=%d %q %s\n", at, e.ID-first, e.Batch, e.Inode, p, flagString(e.Flags))
	}
	fmt.Println("```")
}

// coalesceGroup answers question 2.
func coalesceGroup() {
	for _, latency := range []float64{0, 0.05} {
		fmt.Printf("\n### Repeated saves, stream latency %v\n", latency)
		table("operation on one path", "writes", "gap", "events for the path", "events for temp files", "union of flags on the path")
		for _, n := range []int{1, 10, 100, 1000} {
			for _, gap := range []time.Duration{0, 5 * time.Millisecond} {
				if n == 1000 && gap != 0 {
					continue
				}
				for _, atomicSave := range []bool{false, true} {
					repeat(latency, n, gap, atomicSave)
				}
			}
		}
	}
	for _, latency := range []float64{0, 0.05} {
		for _, gap := range []time.Duration{0, 500 * time.Millisecond, 3 * time.Second} {
			fmt.Printf("\n### create, delete, create again; %v between the steps, stream latency %v\n\n", gap, latency)
			root := tempDir("cdc")
			s := Open(root, Options{Latency: latency})
			mark := s.Settle()
			p := filepath.Join(root, "x")
			write(p, "first")
			a := inodeOf(p)
			time.Sleep(gap)
			check(os.Remove(p))
			time.Sleep(gap)
			write(p, "second")
			b := inodeOf(p)
			s.Quiet(700*time.Millisecond, 5*time.Second)
			fmt.Printf("first inode %d, second inode %d\n\n", a, b)
			dump(root, s.From(mark), time.Time{})
			fmt.Printf("\nthen, %v later, one append:\n\n", gap)
			time.Sleep(gap)
			mark = s.Len()
			appendTo(p, "more")
			s.Quiet(700*time.Millisecond, 5*time.Second)
			dump(root, s.From(mark), time.Time{})
			s.Close()
			check(os.RemoveAll(root))
		}
	}
	fmt.Printf("\n### Flags of a file that is older than the stream\n\n")
	root := tempDir("old")
	defer os.RemoveAll(root)
	p := filepath.Join(root, "old")
	write(p, "x")
	for _, wait := range []time.Duration{time.Second, 20 * time.Second} {
		time.Sleep(wait)
		s := Open(root, Options{})
		mark := s.Settle()
		appendTo(p, "y")
		s.Quiet(700*time.Millisecond, 5*time.Second)
		fmt.Printf("\nappend, %v after the last change of the file:\n\n", wait)
		dump(root, s.From(mark), time.Time{})
		s.Close()
	}
}

func repeat(latency float64, n int, gap time.Duration, atomicSave bool) {
	root := tempDir("co")
	defer os.RemoveAll(root)
	p := filepath.Join(root, "target")
	write(p, "0")
	time.Sleep(200 * time.Millisecond)
	s := Open(root, Options{Latency: latency})
	defer s.Close()
	mark := s.Settle()
	for i := range n {
		if atomicSave {
			tmp := filepath.Join(root, fmt.Sprintf(".tmp%d", i))
			write(tmp, "content")
			check(os.Rename(tmp, p))
		} else {
			write(p, "content")
		}
		time.Sleep(gap)
	}
	s.Quiet(time.Second, 15*time.Second)
	onPath, onTmp, union := 0, 0, uint32(0)
	for _, e := range s.From(mark) {
		if e.Path == p {
			onPath++
			union |= e.Flags
		} else {
			onTmp++
		}
	}
	name := "in place"
	if atomicSave {
		name = "atomic save"
	}
	row(name, n, gap, onPath, onTmp, flagString(union))
}
