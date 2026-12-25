// Package mounts parses /proc/self/mounts and classifies the filesystem
// that holds a path (T1.2.2). Registration (T1.2.13) and rws doctor both
// call it, so the two never disagree about a path.
//
// The parser is a pure function over a reader, so tests run it on the
// fixture files in testdata/.
package mounts

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"strings"
)

// Mount is one line of /proc/self/mounts, with octal escapes decoded.
type Mount struct {
	Device  string
	Dir     string // mount point
	Type    string
	Options string
}

// Parse parses the content of /proc/self/mounts: one mount per line,
// "device dir type options dump pass", fields separated by spaces. The
// kernel writes a space, tab, newline or backslash inside a field as an
// octal escape such as \040.
func Parse(r io.Reader) ([]Mount, error) {
	var mounts []Mount
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		if len(f) < 4 {
			return nil, fmt.Errorf("line %d: %d fields, want at least 4", n, len(f))
		}
		mounts = append(mounts, Mount{
			Device:  unescapeOctal(f[0]),
			Dir:     unescapeOctal(f[1]),
			Type:    unescapeOctal(f[2]),
			Options: unescapeOctal(f[3]),
		})
	}
	return mounts, sc.Err()
}

// unescapeOctal decodes \NNN escapes (three octal digits) and leaves any
// other backslash as it is.
func unescapeOctal(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctal(s[i+1]) && isOctal(s[i+2]) && isOctal(s[i+3]) {
			b.WriteByte((s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }

// For returns the mount that holds p, an absolute path with symlinks
// already resolved: the deepest mount point that is p or a parent of it.
// When one directory is mounted more than once, the later line is the
// mount on top.
func For(mounts []Mount, p string) (Mount, bool) {
	p = path.Clean(p)
	best, found := Mount{}, false
	for _, m := range mounts {
		dir := path.Clean(m.Dir)
		inside := dir == "/" || p == dir || strings.HasPrefix(p, dir+"/")
		if inside && (!found || len(dir) >= len(path.Clean(best.Dir))) {
			best, found = m, true
		}
	}
	return best, found
}

// Drvfs reports whether m is a WSL mount of a Windows drive: type drvfs
// (WSL 1), or 9p with aname=drvfs (WSL 2, spike S1). inotify delivers no
// events there.
func (m Mount) Drvfs() bool {
	if m.Type == "drvfs" {
		return true
	}
	if m.Type != "9p" {
		return false
	}
	// WSL 2 joins the drvfs options with ';' inside one ',' option.
	for _, opt := range strings.FieldsFunc(m.Options, func(r rune) bool { return r == ',' || r == ';' }) {
		if opt == "aname=drvfs" {
			return true
		}
	}
	return false
}

// option reports whether opt is one of the comma-separated options of m.
func (m Mount) option(opt string) bool {
	for _, o := range strings.Split(m.Options, ",") {
		if o == opt {
			return true
		}
	}
	return false
}

// Class is what the protection guarantees say about the filesystem of a
// mount. Only Supported is accepted (spec 6.1, issue #48); every other
// class is refused. Its String is the id of its copy in
// docs/design/EXPERIENCE.md (section "Unsupported filesystems").
type Class int

const (
	// Untested is every type that spec section 6.1 does not list and that
	// has no class of its own, for example tmpfs, overlay, zfs, vfat,
	// virtiofs, lxfs, 9p over virtio or an unknown type (spec 6.3).
	Untested  Class = iota
	Supported       // ext4, btrfs, xfs (spec 6.1)
	Drvfs           // a Windows drive in WSL (spec 6.3)
	NFS             // spec 6.3
	SMB             // SMB or CIFS share (spec 6.3)
	SSHFS           // spec 6.3
	Network         // any other network filesystem (spec 6.3)
	FUSE            // FUSE other than SSHFS (spec 1.2, P1-FR-02)
)

// types maps the mount types that have a fixed class. 9p (drvfs or a
// remote server) and fuse.<name> need more than a lookup and are handled
// in Class.
var types = map[string]Class{
	"ext4":       Supported,
	"btrfs":      Supported,
	"xfs":        Supported,
	"drvfs":      Drvfs,
	"nfs":        NFS,
	"nfs4":       NFS,
	"cifs":       SMB,
	"smb3":       SMB,
	"smbfs":      SMB,
	"fuse.sshfs": SSHFS,
	"ceph":       Network,
	"afs":        Network,
	"lustre":     Network,
	"gpfs":       Network,
	"beegfs":     Network,
	"orangefs":   Network,
	"pvfs2":      Network,
	"ocfs2":      Network, // cluster filesystems on shared storage: other
	"gfs2":       Network, // nodes write without an inotify event here
	"ncpfs":      Network,
	"coda":       Network,
	"glusterfs":  Network,
	"fuse":       FUSE,
	"fuseblk":    FUSE,
}

// Class classifies m by its type.
func (m Mount) Class() Class {
	if c, ok := types[m.Type]; ok {
		return c
	}
	switch {
	case m.Drvfs():
		return Drvfs
	case m.Type == "9p" && (m.option("trans=tcp") || m.option("trans=rdma")):
		// A 9p server reached over the network. 9p over virtio or a file
		// descriptor (WSL) without aname=drvfs is untested.
		return Network
	case strings.HasPrefix(m.Type, "fuse.") && len(m.Type) > len("fuse."):
		return FUSE
	}
	return Untested
}

var ids = [...]string{
	Untested:  "untested",
	Supported: "supported",
	Drvfs:     "drvfs",
	NFS:       "nfs",
	SMB:       "smb",
	SSHFS:     "sshfs",
	Network:   "network",
	FUSE:      "fuse",
}

// String returns the class id.
func (c Class) String() string {
	if c < 0 || int(c) >= len(ids) {
		return fmt.Sprintf("Class(%d)", int(c))
	}
	return ids[c]
}

// Refused reports whether c is not supported, so registration refuses a
// workspace on it and rws doctor flags it (spec 6.3, P1-FR-02).
func (c Class) Refused() bool { return c != Supported }

const local = " Move the project to a local disk, for example ~/projects."

// reasons holds the copy of every refused class, word for word as in
// docs/design/EXPERIENCE.md. Reason fills in {type}.
var reasons = map[Class]string{
	Untested: "Rewindspace has not been tested on {type} and cannot promise that it sees every change there. " +
		"Move the project to an ext4, btrfs or xfs folder, for example ~/projects.",
	Drvfs:   "WSL does not report file changes on Windows drives. Move the project into the Linux filesystem, for example ~/projects.",
	NFS:     "NFS does not report file changes made on other machines." + local,
	SMB:     "SMB shares do not report file changes made on other machines." + local,
	SSHFS:   "SSHFS does not report file changes made on the remote machine." + local,
	Network: "Network filesystems do not report file changes made on other machines." + local,
	FUSE:    "FUSE filesystems do not report every file change. Move the project to a supported filesystem, for example ~/projects.",
}

// Reason returns the copy that says why registration refuses m and what
// to do: the copy of its class, with the type of m in the untested copy.
// It is "" when m is supported.
func (m Mount) Reason() string {
	return strings.ReplaceAll(reasons[m.Class()], "{type}", m.Type)
}
