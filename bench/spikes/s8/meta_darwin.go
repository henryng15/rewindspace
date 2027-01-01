//go:build darwin

package main

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func xattrs(path string) []string {
	buf := make([]byte, 4096)
	n, err := unix.Llistxattr(path, buf)
	if err != nil {
		return []string{en(err)}
	}
	return strings.FieldsFunc(string(buf[:n]), func(r rune) bool { return r == 0 })
}

// full is what a faithful restore would have to carry.
func full(path string) string {
	st := stat(path)
	rsrc := "none"
	if b, err := os.ReadFile(path + "/..namedfork/rsrc"); err == nil && len(b) > 0 {
		rsrc = fmt.Sprintf("%q", b)
	}
	acl := "none"
	if l := strings.Split(out("ls", "-led", path), "\n"); len(l) > 1 {
		acl = strings.TrimSpace(strings.Join(l[1:], " "))
		if i := strings.Index(acl, " "); i > 0 && strings.HasPrefix(acl, "0:") {
			acl = "0: " + strings.Replace(acl[i+1:], "user:"+os.Getenv("USER"), "user:<me>", 1)
		}
	}
	return fmt.Sprintf("mode %#o, uid %d gid %d, st_flags %#x, xattrs %v, rsrc %s, acl %s, mtime %d, birth %d, nlink %d",
		st.Mode&0o7777, st.Uid, st.Gid, st.Flags, xattrs(path), rsrc, acl, st.Mtim.Sec, st.Btim.Sec, st.Nlink)
}

func decorate(p, acl string) {
	write(p, "original")
	must(os.Chmod(p, 0o750))
	must(unix.Setxattr(p, "user.test", []byte("v"), 0))
	must(unix.Setxattr(p, "com.apple.quarantine", []byte("0083;00000000;s8;"), 0))
	must(os.WriteFile(p+"/..namedfork/rsrc", []byte("resource"), 0o644))
	say("chmod +a: %q", out("chmod", "+a", acl, p))
	must(unix.Chflags(p, unix.UF_HIDDEN|unix.UF_NODUMP))
}

func meta(dir string) {
	write(dir+"/new", "x")
	say("a file this process just wrote has xattrs: %v", xattrs(dir+"/new"))
	must(os.Mkdir(dir+"/newdir", 0o755))
	say("a folder this process just made has xattrs: %v", xattrs(dir+"/newdir"))
	say("echo from /bin/sh: %s xattrs %v", out("sh", "-c", "echo x > '"+dir+"/shfile'"), xattrs(dir+"/shfile"))

	p := dir + "/f"
	decorate(p, "everyone deny delete")
	say("original: %s", full(p))

	// Write a temp file and rename it over the original, as the restore does.
	copyTo := dir + "/tmp"
	write(copyTo, "restored")
	must(os.Chmod(copyTo, 0o750))
	err := os.Rename(copyTo, p)
	say("rename temp over it (ACL deny delete set): %s", en(err))
	say("after: %s", full(p))

	// The same without the deny entry, so that the rename succeeds.
	a := dir + "/a"
	decorate(a, "everyone allow read")
	say("original with an allow ACL: %s", full(a))
	write(a+".tmp", "restored")
	say("rename temp over it: %s", en(os.Rename(a+".tmp", a)))
	say("after write + rename: %s", full(a))

	// Clone keeps metadata, so a restore could clone the target's metadata.
	q := dir + "/g"
	decorate(q, "everyone deny delete")
	must(unix.Clonefile(q, dir+"/g.clone", 0))
	say("clonefile of the original: %s", full(dir+"/g.clone"))

	must(unix.Clonefile(q, dir+"/g.clone-acl", 4 /* CLONE_ACL */))
	say("clonefile with CLONE_ACL: %s", full(dir+"/g.clone-acl"))

	// RENAME_SWAP keeps metadata with its inode.
	write(dir+"/other", "other")
	err = unix.RenameatxNp(unix.AT_FDCWD, dir+"/other", unix.AT_FDCWD, q, unix.RENAME_SWAP)
	say("RENAME_SWAP new file with the decorated one: %s; name now: %s", en(err), full(q))

	// Immutable and append flags.
	for _, f := range []struct {
		name string
		flag int
	}{{"uchg", unix.UF_IMMUTABLE}, {"uappnd", unix.UF_APPEND}} {
		d := dir + "/" + f.name
		write(d, "locked")
		must(unix.Chflags(d, f.flag))
		write(d+".tmp", "new")
		werr := os.WriteFile(d, []byte("w"), 0o644)
		say("%s: open for write %s, rename over %s, unlink %s, rename away %s", f.name, en(werr), en(os.Rename(d+".tmp", d)), en(unix.Unlink(d)), en(os.Rename(d, d+".away")))
		must(unix.Chflags(d, 0))
	}
	// An immutable folder refuses new names.
	must(os.Mkdir(dir+"/lockdir", 0o755))
	must(unix.Chflags(dir+"/lockdir", unix.UF_IMMUTABLE))
	say("create in a uchg folder: %s", en(create(dir+"/lockdir/x")))
	must(unix.Chflags(dir+"/lockdir", 0))

	// Read-only mode does not stop the rename of the restore.
	write(dir+"/ro", "ro")
	must(os.Chmod(dir+"/ro", 0o400))
	write(dir+"/ro.tmp", "new")
	say("rename over a mode 0400 file: %s", en(os.Rename(dir+"/ro.tmp", dir+"/ro")))
}
