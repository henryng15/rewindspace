//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// opsGroup answers question 8.
func opsGroup() {
	root := tempDir("ops")
	defer os.RemoveAll(root)
	p := func(n string) string { return filepath.Join(root, n) }
	for _, n := range []string{"chmod", "xattr", "utimes", "linksrc", "mmap", "cloneSrc", "trunc", "held", "heldfsync", "viaLink", "ftrunc", "unlinked", "excl", "same"} {
		write(p(n), "some content of "+n+"\n")
	}
	check(os.Link(p("viaLink"), p("viaLink2")))
	time.Sleep(2 * time.Second)
	s := Open(root, Options{})
	defer s.Close()
	s.Settle()
	step := func(title string, f func(mark func(string))) {
		from := s.Len()
		start := time.Now()
		var marks []string
		f(func(m string) { marks = append(marks, fmt.Sprintf("%s at +%sms", m, ms(time.Since(start)))) })
		s.Quiet(700*time.Millisecond, 5*time.Second)
		fmt.Printf("\n**%s**\n\n", title)
		if len(marks) > 0 {
			fmt.Printf("%v\n\n", marks)
		}
		dump(root, s.From(from), start)
	}
	step("chmod 600", func(func(string)) { check(os.Chmod(p("chmod"), 0o600)) })
	step("setxattr", func(func(string)) { check(unix.Setxattr(p("xattr"), "user.s7", []byte("v"), 0)) })
	step("utimes (set mtime to 2020)", func(func(string)) {
		t := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		check(os.Chtimes(p("utimes"), t, t))
	})
	step("hard link linksrc -> linkdst", func(func(string)) { check(os.Link(p("linksrc"), p("linkdst"))) })
	step("write through one of two hard links (viaLink2)", func(func(string)) { appendTo(p("viaLink2"), "x") })
	step("symlink create", func(func(string)) { check(os.Symlink("linksrc", p("sym"))) })
	step("clonefile", func(func(string)) { check(unix.Clonefile(p("cloneSrc"), p("cloneDst"), 0)) })
	step("O_TRUNC then write", func(func(string)) { check(os.WriteFile(p("trunc"), []byte("new"), 0o644)) })
	step("ftruncate on an open file, close 2 s later", func(mark func(string)) {
		f, err := os.OpenFile(p("ftrunc"), os.O_RDWR, 0)
		check(err)
		check(f.Truncate(1))
		mark("truncated")
		time.Sleep(2 * time.Second)
		check(f.Close())
		mark("closed")
	})
	step("open for write, close without writing", func(func(string)) {
		f, err := os.OpenFile(p("same"), os.O_RDWR, 0)
		check(err)
		check(f.Close())
	})
	step("held open: 3 writes 1 s apart, no close for 5 s", func(mark func(string)) {
		f, err := os.OpenFile(p("held"), os.O_WRONLY|os.O_APPEND, 0)
		check(err)
		for i := range 3 {
			_, err := f.WriteString("line\n")
			check(err)
			mark(fmt.Sprintf("write %d", i+1))
			time.Sleep(time.Second)
		}
		s.Flush()
		mark("FlushSync returned, file still open")
		time.Sleep(2 * time.Second)
		check(f.Close())
		mark("closed")
	})
	step("held open: write, fsync, close 3 s later", func(mark func(string)) {
		f, err := os.OpenFile(p("heldfsync"), os.O_WRONLY|os.O_APPEND, 0)
		check(err)
		_, err = f.WriteString("line\n")
		check(err)
		check(f.Sync())
		mark("fsynced")
		time.Sleep(3 * time.Second)
		check(f.Close())
		mark("closed")
	})
	step("create, write, keep open 3 s", func(mark func(string)) {
		f, err := os.Create(p("newheld"))
		check(err)
		_, err = f.WriteString("line\n")
		check(err)
		mark("written")
		time.Sleep(3 * time.Second)
		check(f.Close())
		mark("closed")
	})
	for _, closeFirst := range []bool{false, true} {
		title := "mmap write: store, msync after 2 s, munmap and close after 2 s more"
		if closeFirst {
			title = "mmap write after close(fd): store, no msync, munmap after 2 s"
		}
		step(title, func(mark func(string)) {
			f, err := os.OpenFile(p("mmap"), os.O_RDWR, 0)
			check(err)
			m, err := syscall.Mmap(int(f.Fd()), 0, 8, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			check(err)
			if closeFirst {
				check(f.Close())
				mark("fd closed")
				time.Sleep(time.Second)
			}
			m[0]++
			mark("stored")
			time.Sleep(2 * time.Second)
			if !closeFirst {
				check(unix.Msync(m, unix.MS_SYNC))
				mark("msync")
				time.Sleep(2 * time.Second)
			}
			check(syscall.Munmap(m))
			mark("munmap")
			if !closeFirst {
				check(f.Close())
				mark("closed")
			}
		})
	}
	step("write to an unlinked file, then close", func(mark func(string)) {
		f, err := os.OpenFile(p("unlinked"), os.O_WRONLY, 0)
		check(err)
		check(os.Remove(p("unlinked")))
		mark("removed")
		time.Sleep(time.Second)
		_, err = f.WriteString("x")
		check(err)
		check(f.Close())
		mark("closed")
	})
	step("exchange two files (renamex_np RENAME_SWAP)", func(func(string)) {
		check(unix.RenamexNp(p("excl"), p("same"), unix.RENAME_SWAP))
	})
	step("mkdir and rmdir", func(func(string)) {
		mkdir(root, "emptydir")
		time.Sleep(200 * time.Millisecond)
		check(os.Remove(p("emptydir")))
	})
	step("rm -r of a folder with a file", func(func(string)) {
		mkdir(root, "rmr", "in")
		write(p("rmr/in/f"), "f")
		s.Quiet(700*time.Millisecond, 5*time.Second)
		check(os.RemoveAll(p("rmr")))
	})
	step("read only (cat)", func(func(string)) {
		_, err := os.ReadFile(p("linksrc"))
		check(err)
	})
}
