//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// one watches root, runs f and returns what was delivered.
func one(root string, flags uint32, f func()) []Ev {
	s := Open(root, Options{Flags: flags})
	defer s.Close()
	mark := s.Settle()
	f()
	s.Flush()
	s.Quiet(600*time.Millisecond, 5*time.Second)
	return s.From(mark)
}

const rawFlags = noDefer | watchRoot | fileEvents

// pathsGroup answers question 7.
func pathsGroup() {
	fmt.Printf("\n### Root path forms\n\n")
	real := tempDir("paths")
	defer os.RemoveAll(real)
	base := filepath.Base(real)
	varDir, err := os.MkdirTemp("", "s7-var-")
	check(err)
	defer os.RemoveAll(varDir)
	resolved, err := filepath.EvalSymlinks(varDir)
	check(err)
	link := real + "-link"
	check(os.Symlink(real, link))
	defer os.Remove(link)
	mkdir(real, "sub")
	parentLink := real + "-plink"
	check(os.Symlink(real, parentLink))
	defer os.Remove(parentLink)
	table("root given to the stream", "file written as", "path reported")
	for _, c := range []struct{ root, file string }{
		{real, real + "/a"},
		{"/tmp/" + base, "/tmp/" + base + "/b"},
		{"/tmp/" + base, real + "/c"},
		{varDir, varDir + "/d"},
		{resolved, varDir + "/e"},
		{link, link + "/f"},
		{link, real + "/g"},
		{parentLink + "/sub", real + "/sub/h"},
		{"/System/Volumes/Data" + real, real + "/i"},
		{real, "/System/Volumes/Data" + real + "/j"},
		{strings.ToUpper(real), real + "/k"},
	} {
		evs := one(c.root, defaultFlags, func() { write(c.file, "x") })
		var got []string
		for _, e := range evs {
			got = append(got, fmt.Sprintf("`%s` (%s)", e.Path, flagString(e.Flags)))
		}
		row("`"+c.root+"`", "`"+c.file+"`", strings.Join(got, "<br>"))
	}

	fmt.Printf("\n### Symlink inside the root that points outside\n\n")
	outside := tempDir("outside")
	defer os.RemoveAll(outside)
	check(os.Symlink(outside, real+"/out"))
	time.Sleep(500 * time.Millisecond)
	dump(real, one(real, defaultFlags, func() { write(real+"/out/through", "x") }), time.Time{})

	fmt.Printf("\n### Unicode and case\n\n")
	nfc, nfd := "caf\u00e9", "cafe\u0301"
	table("on disk (readdir bytes)", "operation, path used", "reported by CF extended data", "reported by raw C paths")
	q := func(s string) string { return fmt.Sprintf("`%+q`", s) }
	for _, c := range []struct{ name, create, use, renameTo string }{
		{"NFC name", nfc, nfc, ""},
		{"NFD name", nfd, nfd, ""},
		{"NFC file, opened by NFD", nfc, nfd, ""},
		{"NFD file, opened by NFC", nfd, nfc, ""},
		{"lower case, opened by upper case", "lower.txt", "LOWER.TXT", ""},
		{"mixed case, opened by lower case", "MiXed.txt", "mixed.txt", ""},
		{"case-only rename", "case.txt", "case.txt", "CASE.txt"},
		{"NFC to NFD rename", nfc, nfc, nfd},
	} {
		var got []string
		listing := ""
		for _, flags := range []uint32{defaultFlags, rawFlags} {
			d := tempDir("uni")
			write(d+"/"+c.create, "0")
			time.Sleep(300 * time.Millisecond)
			evs := one(d, flags, func() {
				if c.renameTo != "" {
					check(os.Rename(d+"/"+c.use, d+"/"+c.renameTo))
				} else {
					appendTo(d+"/"+c.use, "1")
				}
			})
			entries, err := os.ReadDir(d)
			check(err)
			var names []string
			for _, e := range entries {
				names = append(names, q(e.Name()))
			}
			listing = strings.Join(names, " ")
			var paths []string
			for _, e := range evs {
				paths = append(paths, q(strings.TrimPrefix(e.Path, d+"/")))
			}
			got = append(got, strings.Join(paths, " "))
			check(os.RemoveAll(d))
		}
		op := "append, " + q(c.use)
		if c.renameTo != "" {
			op = "rename " + q(c.use) + " to " + q(c.renameTo)
		}
		row(c.name+": "+listing, op, got[0], got[1])
	}
}
