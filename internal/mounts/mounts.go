// Package mounts parses /proc/self/mounts and /proc/self/mountinfo, reads
// the mount table of macOS (T1.9.7) and
// classifies the filesystem that holds a path (T1.2.2). Registration
// (T1.2.13), the daemon's check of the mount points inside a workspace
// (T1.2.16) and rws doctor all call it, so they never disagree about a
// path. RealPath gives the name of a folder as it is on disk.
//
// The parser is a pure function over a reader, so tests run it on the
// fixture files in testdata/.
package mounts

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Mount is one line of /proc/self/mounts or /proc/self/mountinfo, with
// octal escapes decoded.
type Mount struct {
	// ID is the mount id of a line of /proc/self/mountinfo, which a mount
	// keeps until it is unmounted; 0 for /proc/self/mounts.
	ID int
	// MajorMinor is the device number of the mount's filesystem, as
	// "major:minor", from /proc/self/mountinfo; "" for /proc/self/mounts.
	MajorMinor string
	// Root is the folder of the mount's filesystem that is mounted, from
	// /proc/self/mountinfo ("/" unless a bind mount of a subfolder); ""
	// for /proc/self/mounts.
	Root    string
	Device  string
	Dir     string // mount point
	Type    string
	Options string
	// fsid is the filesystem id of a mount of Table on macOS; zero for a
	// parsed line.
	fsid [2]int32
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

// ParseInfo parses the content of /proc/self/mountinfo (proc(5)): "id
// parent major:minor root mount-point mount-options optional-fields... -
// type source super-options". Options holds the mount options and then
// the superblock options, comma-separated, as /proc/self/mounts shows
// them.
func ParseInfo(r io.Reader) ([]Mount, error) {
	var mounts []Mount
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		// The fields after the separator are split on single spaces, so
		// an empty source (mount -t tmpfs "" dir) stays a field.
		head, tail, ok := strings.Cut(line, " - ")
		f := strings.Fields(head)
		t := strings.Split(tail, " ")
		if !ok || len(f) < 6 || len(t) < 3 {
			return nil, fmt.Errorf("line %d: not a mountinfo line", n)
		}
		id, err := strconv.Atoi(f[0])
		if err != nil {
			return nil, fmt.Errorf("line %d: mount id %q", n, f[0])
		}
		mounts = append(mounts, Mount{
			ID:         id,
			MajorMinor: f[2],
			Root:       unescapeOctal(f[3]),
			Device:     unescapeOctal(t[1]),
			Dir:        unescapeOctal(f[4]),
			Type:       unescapeOctal(t[0]),
			Options:    unescapeOctal(f[5]) + "," + unescapeOctal(t[2]),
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

// fsidOf is a var so tests can see which paths For asks the kernel about.
var fsidOf = statfsID

// For returns the mount that holds p, an absolute path with symlinks
// already resolved: the deepest mount point that is p or a parent of it.
// When one directory is mounted more than once, the later line is the
// mount on top.
//
// For a list of Table on macOS the longest prefix is wrong through a
// firmlink: /Users is on /System/Volumes/Data, not on the system volume at
// "/" (S8 section 6). Firmlinks start on that volume only, so the kernel
// is asked about p only when the prefix says "/": statfs below another
// mount point could block on a server that stopped answering.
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
	if found && path.Clean(best.Dir) == "/" {
		if id, ok := fsidOf(p); ok {
			for _, m := range mounts {
				if m.fsid == id {
					return m, true
				}
			}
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

// CaseInsensitive reports whether m, a mount of Table on macOS, is a local
// APFS volume that ignores the case of a name.
func (m Mount) CaseInsensitive() bool { return m.option("caseinsensitive") }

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
	Supported       // ext4, btrfs, xfs (spec 6.1); local apfs on macOS (G1)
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
//
// macOS (G1, approved 2027-01-01): APFS is pending its evidence run
// (T1.11.2), and until then only darwin builds accept it, none of them
// released. Of a mount from Table only local APFS that is not
// case-sensitive is supported.
func (m Mount) Class() Class {
	if runtime.GOOS == "darwin" {
		if m.Type == "apfs" && m.option("local") && m.option("caseinsensitive") {
			return Supported
		}
		if m.fsid != [2]int32{} && types[m.Type] == Supported {
			return Untested
		}
	}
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

// caseSensitiveAPFS is the untested copy of a case-sensitive APFS volume,
// word for word as in docs/design/EXPERIENCE.md.
const caseSensitiveAPFS = "Rewindspace has not been tested on case-sensitive APFS and cannot promise that it sees every change there. " +
	"Move the project to a volume that is not case-sensitive, for example ~/projects."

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
	if runtime.GOOS == "darwin" && m.Type == "apfs" && m.option("local") && m.Class().Refused() {
		return caseSensitiveAPFS
	}
	return strings.ReplaceAll(reasons[m.Class()], "{type}", m.Type)
}

// CloudReason is the copy that says why registration refuses a cloud
// folder, word for word as in docs/design/EXPERIENCE.md.
const CloudReason = "Rewindspace does not protect iCloud Drive or other cloud folders, where a file that is not downloaded cannot be captured. " +
	"Move the project to a folder outside them, for example ~/projects."

// CloudDirs returns the cloud folders of the user whose home folder is home.
// They are Library/Mobile Documents (iCloud Drive) and Library/CloudStorage
// (File Provider extensions such as Dropbox or OneDrive): the locations
// Apple documents. No runner has a cloud account, so they are not verified
// (T1.11.4), and iCloud sync of Desktop and Documents, which stay where they
// are, is not detected.
func CloudDirs(home string) []string {
	if home == "" {
		return nil
	}
	return []string{path.Join(home, "Library/Mobile Documents"), path.Join(home, "Library/CloudStorage")}
}

// CloudFolder reports whether p is, or is inside, a cloud folder of the user
// whose home folder is home (CloudDirs).
func CloudFolder(p, home string) bool {
	return slices.ContainsFunc(CloudDirs(home), func(dir string) bool {
		_, ok := Below(p, dir)
		return ok
	})
}

// Below returns p relative to dir, "" for dir itself, and whether p is dir
// or inside it. Names are compared without case, as the default APFS does.
func Below(p, dir string) (string, bool) {
	p, dir = path.Clean(p), strings.TrimSuffix(path.Clean(dir), "/")
	if strings.EqualFold(p, dir) {
		return "", true
	}
	if len(p) <= len(dir) || p[len(dir)] != '/' || !strings.EqualFold(p[:len(dir)], dir) {
		return "", false
	}
	return p[len(dir)+1:], true
}
