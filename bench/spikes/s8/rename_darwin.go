//go:build darwin

package main

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// listing is the names in dir with the content of the files.
func listing(dir string) string {
	es, err := os.ReadDir(dir)
	must(err)
	var s []string
	for _, e := range es {
		switch {
		case e.IsDir():
			s = append(s, e.Name()+"/["+listing(dir+"/"+e.Name())+"]")
		case e.Type()&os.ModeSymlink != 0:
			s = append(s, e.Name()+"@")
		default:
			b, err := os.ReadFile(dir + "/" + e.Name())
			must(err)
			s = append(s, e.Name()+"="+string(b))
		}
	}
	return strings.Join(s, " ")
}

func rename(dir string) {
	n := 0
	// one runs a rename of from to to in a new folder that setup fills.
	one := func(title string, setup func(d string), from, to string, flags uint32) {
		n++
		d := dir + "/" + string(rune('a'+n))
		must(os.Mkdir(d, 0o755))
		setup(d)
		fd, err := unix.Open(d, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		must(err)
		defer unix.Close(fd)
		err = unix.RenameatxNp(fd, from, fd, to, flags)
		say("%s: %s; now: %s", title, en(err), listing(d))
	}
	two := func(a, b string) func(string) {
		return func(d string) { write(d+"/"+a, "A"); write(d+"/"+b, "B") }
	}
	single := func(a string) func(string) {
		return func(d string) { write(d+"/"+a, "A") }
	}
	one("EXCL onto an existing file", two("x", "y"), "x", "y", unix.RENAME_EXCL)
	one("EXCL to a free name", single("x"), "x", "y", unix.RENAME_EXCL)
	one("SWAP two files", two("x", "y"), "x", "y", unix.RENAME_SWAP)
	one("SWAP with a missing target", single("x"), "x", "y", unix.RENAME_SWAP)
	one("SWAP two non-empty dirs", func(d string) {
		must(os.Mkdir(d+"/p", 0o755))
		must(os.Mkdir(d+"/q", 0o755))
		write(d+"/p/1", "P")
		write(d+"/q/2", "Q")
	}, "p", "q", unix.RENAME_SWAP)
	one("SWAP file and symlink", func(d string) { write(d+"/x", "A"); must(os.Symlink("x", d+"/l")) }, "x", "l", unix.RENAME_SWAP)
	linked := func(d string) {
		must(os.Mkdir(d+"/real", 0o755))
		write(d+"/real/f", "A")
		must(os.Symlink("real", d+"/l"))
	}
	one("plain rename below a linked dir", linked, "l/f", "g", 0)
	one("NOFOLLOW_ANY below a linked dir", linked, "l/f", "g", unix.RENAME_NOFOLLOW_ANY)
	one("NOFOLLOW_ANY of a symlink itself", linked, "l", "l2", unix.RENAME_NOFOLLOW_ANY)
	one("case-only rename, no flag", single("name"), "name", "NAME", 0)
	one("case-only rename, EXCL", single("name"), "name", "NAME", unix.RENAME_EXCL)
	one("case-only SWAP", single("name"), "name", "NAME", unix.RENAME_SWAP)
	one("rename onto a name that differs in case, no flag", two("x", "target"), "x", "TARGET", 0)
	one("rename onto a name that differs in case, EXCL", two("x", "target"), "x", "TARGET", unix.RENAME_EXCL)
	one("dir over empty dir, no flag", func(d string) { must(os.Mkdir(d+"/p", 0o755)); must(os.Mkdir(d+"/q", 0o755)) }, "p", "q", 0)
}
