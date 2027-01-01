//go:build darwin

package main

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// names runs the name checks on the default volume and on a case-sensitive
// APFS image.
func names(dir string) {
	say("### default volume")
	nameChecks(dir + "/default")
	mnt := dir + "/cs"
	detach, err := image(dir, "cs", "Case-sensitive APFS", mnt)
	if err != nil {
		say("case-sensitive image: %v", err)
		return
	}
	defer detach()
	say("### case-sensitive APFS image: %s", describe(mnt))
	nameChecks(mnt + "/names")
	rename(mnt + "/names")
}

func create(path string) error {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err == nil {
		_ = unix.Close(fd)
	}
	return err
}

func readNames(dir string) []string {
	es, err := os.ReadDir(dir)
	must(err)
	var s []string
	for _, e := range es {
		s = append(s, fmt.Sprintf("%+q", e.Name()))
	}
	return s
}

func nameChecks(dir string) {
	must(os.MkdirAll(dir, 0o755))
	n := 0
	fresh := func() string {
		n++
		d := fmt.Sprintf("%s/%d", dir, n)
		must(os.Mkdir(d, 0o755))
		return d
	}
	cs, err := unix.Pathconf(dir, 11)
	cp, err2 := unix.Pathconf(dir, 12)
	say("pathconf CASE_SENSITIVE %d (%s), CASE_PRESERVING %d (%s)", cs, en(err), cp, en(err2))
	nm, _ := unix.Pathconf(dir, 4)
	pm, _ := unix.Pathconf(dir, 5)
	say("pathconf NAME_MAX %d, PATH_MAX %d", nm, pm)

	pair := func(what, a, b string) {
		d := fresh()
		must(create(d + "/" + a))
		var st unix.Stat_t
		look := unix.Lstat(d+"/"+b, &st)
		second := create(d + "/" + b)
		say("%s: created %+q; lookup of %+q: %s; exclusive create of it: %s; listing %v", what, a, b, en(look), en(second), readNames(d))
	}
	pair("case", "Foo", "foo")
	pair("NFC then NFD", "caf\u00e9", "cafe\u0301")
	pair("NFD then NFC", "cafe\u0301", "caf\u00e9")
	pair("Hangul", "\uac00", "\u1100\u1161")
	pair("sharp s", "stra\u00dfe", "STRASSE")
	pair("Greek final sigma", "\u03c3", "\u03c2")
	pair("Kelvin sign", "k", "\u212a")
	pair("compatibility ligature", "fi", "\ufb01")
	pair("dotless i", "I", "\u0131")

	for _, x := range []struct{ what, name string }{
		{"invalid UTF-8 ff fe", "a\xff\xfe"},
		{"lone continuation byte", "a\x80"},
		{"encoded surrogate", "a\xed\xa0\x80"},
		{"overlong slash", "a\xc0\xaf"},
		{"unassigned code point U+0378", "a\u0378"},
		{"noncharacter U+FFFF", "a\uffff"},
		{"private use U+E000", "a\ue000"},
		{"newline and colon", "a\n:b"},
	} {
		d := fresh()
		err := create(d + "/" + x.name)
		say("%s %+q: %s", x.what, x.name, en(err))
	}

	for _, x := range []struct{ what, unit string }{{"ASCII", "a"}, {"2-byte e-acute", "\u00e9"}, {"3-byte CJK", "\u4e2d"}, {"4-byte emoji", "\U0001F600"}} {
		d := fresh()
		best := 0
		var first error
		for i := 1; i <= 1100; i++ {
			name := d + "/" + strings.Repeat(x.unit, i)
			err := create(name)
			if err != nil {
				first = err
				break
			}
			best = i
			must(unix.Unlink(name))
		}
		say("longest %s name: %d characters = %d bytes, then %s", x.what, best, best*len(x.unit), en(first))
	}

	// Path length: absolute calls against descriptor-relative ones.
	d := fresh()
	comp := strings.Repeat("d", 200)
	fd, err := unix.Open(d, unix.O_RDONLY, 0)
	must(err)
	path := d
	absFail := ""
	depth := 0
	for ; depth < 40; depth++ {
		if err := unix.Mkdirat(fd, comp, 0o755); err != nil {
			say("mkdirat at depth %d (path %d bytes): %s", depth, len(path), en(err))
			break
		}
		next, err := unix.Openat(fd, comp, unix.O_RDONLY, 0)
		must(err)
		_ = unix.Close(fd)
		fd = next
		path += "/" + comp
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil && absFail == "" {
			absFail = fmt.Sprintf("%s at %d bytes", en(err), len(path))
		}
	}
	p, gerr := fdPath(fd)
	say("descriptor-relative depth reached %d (%d bytes); absolute lstat first fails: %s; F_GETPATH of the deepest: %d bytes (%s)", depth, len(path), absFail, len(p), en(gerr))
	_, err = unix.Openat(unix.AT_FDCWD, path, unix.O_RDONLY, 0)
	say("open of the whole deep path: %s", en(err))
	_ = unix.Close(fd)
}
