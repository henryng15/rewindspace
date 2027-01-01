//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// renameGroup answers question 4.
func renameGroup() {
	base := tempDir("ren")
	defer os.RemoveAll(base)
	root := mkdir(base, "root")
	out := mkdir(base, "outside")
	join := func(p string) string { return filepath.Join(root, p) }
	mkdir(join("d1"))
	mkdir(join("d2"))
	for _, p := range []string{"a", "d1/b", "over-src", "over-dst", "tree/x", "tree/sub/y", "leave", "leavedir/k"} {
		mkdir(filepath.Dir(join(p)))
		write(join(p), p)
	}
	write(filepath.Join(out, "come"), "c")
	mkdir(out, "comedir", "sub")
	write(filepath.Join(out, "comedir", "sub", "m"), "m")
	time.Sleep(time.Second)
	s := Open(root, Options{})
	defer s.Close()
	s.Settle()
	step := func(title string, f func()) {
		mark := s.Len()
		f()
		s.Flush()
		s.Quiet(600*time.Millisecond, 5*time.Second)
		fmt.Printf("\n**%s**\n\n", title)
		dump(root, s.From(mark), time.Time{})
	}
	mv := func(a, b string) { check(os.Rename(a, b)) }
	fmt.Printf("\ninodes: a=%d tree=%d over-src=%d over-dst=%d\n", inodeOf(join("a")), inodeOf(join("tree")), inodeOf(join("over-src")), inodeOf(join("over-dst")))
	step("file rename in one folder: a -> a2", func() { mv(join("a"), join("a2")) })
	step("file move between folders: d1/b -> d2/b", func() { mv(join("d1/b"), join("d2/b")) })
	step("rename over an existing file: over-src -> over-dst", func() { mv(join("over-src"), join("over-dst")) })
	step("folder rename with children: tree -> tree2", func() { mv(join("tree"), join("tree2")) })
	step("write in the renamed folder", func() { appendTo(join("tree2/sub/y"), "z") })
	step("file moved out of the root", func() { mv(join("leave"), filepath.Join(out, "left")) })
	step("write to the file that left", func() { appendTo(filepath.Join(out, "left"), "z") })
	step("folder moved out of the root", func() { mv(join("leavedir"), filepath.Join(out, "leftdir")) })
	step("file moved into the root", func() { mv(filepath.Join(out, "come"), join("come")) })
	step("folder with children moved into the root", func() { mv(filepath.Join(out, "comedir"), join("comedir")) })
	step("the root itself renamed (WatchRoot)", func() { mv(root, root+"-moved") })
	step("write under the moved root", func() { write(filepath.Join(root+"-moved", "after"), "a") })
	step("root renamed back", func() { mv(root+"-moved", root) })

	pairs(false)
	pairs(true)
}

// pairs renames 2,000 files and checks how the two halves can be paired.
func pairs(noise bool) {
	root := tempDir("pairs")
	defer os.RemoveAll(root)
	const n = 2000
	d1, d2 := mkdir(root, "from"), mkdir(root, "to")
	noisy := mkdir(root, "noise")
	old := make([]string, n)
	inodes := make([]uint64, n)
	for i := range old {
		old[i] = filepath.Join(d1, fmt.Sprintf("o%04d", i))
		write(old[i], "x")
		inodes[i] = inodeOf(old[i])
	}
	time.Sleep(time.Second)
	s := Open(root, Options{Latency: 0.01})
	defer s.Close()
	mark := s.Settle()
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; noise && !stop.Load(); i++ {
			write(filepath.Join(noisy, fmt.Sprint(i%500)), "n")
		}
	}()
	for i := range old {
		check(os.Rename(old[i], filepath.Join(d2, fmt.Sprintf("n%04d", i))))
		if i%10 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	stop.Store(true)
	<-done
	s.Flush()
	s.Quiet(time.Second, 20*time.Second)
	var both, oldFirst, adjacent, near, sameBatch, inodeMatch, renamedFlag int
	for i := range old {
		a, ai, ok1 := s.Find(old[i], mark, fRenamed)
		b, bi, ok2 := s.Find(filepath.Join(d2, fmt.Sprintf("n%04d", i)), mark, fRenamed)
		if !ok1 || !ok2 {
			continue
		}
		both++
		if ai < bi {
			oldFirst++
		}
		if b.ID == a.ID+1 {
			adjacent++
		}
		if bi == ai+1 {
			near++
		}
		if a.Batch == b.Batch {
			sameBatch++
		}
		if a.Inode == inodes[i] && b.Inode == inodes[i] {
			inodeMatch++
		}
		if a.Flags&fRenamed != 0 && b.Flags&fRenamed != 0 {
			renamedFlag++
		}
	}
	fmt.Printf("\n**pairing %d renames, noise writer %v**\n", n, noise)
	table("both paths reported with Renamed", "old delivered first", "new id = old id + 1", "new is the next event delivered", "same delivery", "both carry the file's inode")
	row(both, oldFirst, adjacent, near, sameBatch, inodeMatch)
}
