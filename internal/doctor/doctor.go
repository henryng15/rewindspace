// Package doctor checks the machine Rewindspace runs on: OS, kernel, WSL,
// the filesystem of a workspace path and the inotify limits (P0-FR-09),
// the inotify watches in use against the limit (T1.2.3), the OS keychain
// and the store directory (T1.1.7), the store integrity summary and the
// daemon version match (T1.1.8).
//
// The parsers are pure functions over readers, so tests run them on fixture
// files in testdata/. The mounts parser and the filesystem classifier live
// in internal/mounts, which registration shares (T1.2.2). Collect reads the
// real files through an fs.FS rooted at "/". On macOS the WSL and inotify
// checks say they are not on this system (T1.9.7).
package doctor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/store"
)

// Kernel is what /proc/version says about the running kernel.
type Kernel struct {
	Release string // for example 6.18.58.1-microsoft-standard-WSL2
	WSL     bool   // the kernel was built by Microsoft for WSL 1 or WSL 2
}

// ParseProcVersion parses the content of /proc/version, which starts with
// "Linux version <release> ". WSL kernels name Microsoft in the line: the
// release ends in -Microsoft (WSL 1) or -microsoft-standard-WSL2.
func ParseProcVersion(r io.Reader) (Kernel, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return Kernel{}, err
	}
	f := strings.Fields(string(b))
	if len(f) < 3 || f[0] != "Linux" || f[1] != "version" {
		return Kernel{}, errors.New(`does not start with "Linux version <release>"`)
	}
	return Kernel{Release: f[2], WSL: strings.Contains(strings.ToLower(string(b)), "microsoft")}, nil
}

// ParseOSRelease returns PRETTY_NAME from an os-release file, or NAME when
// there is no PRETTY_NAME, or "" when there is neither.
func ParseOSRelease(r io.Reader) (string, error) {
	vars := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		key, value, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || strings.HasPrefix(key, "#") {
			continue
		}
		vars[key] = unquote(value)
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if v := vars["PRETTY_NAME"]; v != "" {
		return v, nil
	}
	return vars["NAME"], nil
}

// unquote strips the shell quoting os-release(5) allows: single quotes, or
// double quotes with backslash escapes.
func unquote(v string) string {
	if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		return v[1 : len(v)-1]
	}
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		var b strings.Builder
		inner := v[1 : len(v)-1]
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) {
				i++
			}
			b.WriteByte(inner[i])
		}
		return b.String()
	}
	return v
}

// ParseLimit parses a /proc/sys file that holds one non-negative integer.
func ParseLimit(r io.Reader) (int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("negative value %d", n)
	}
	return n, nil
}

// notHere is the value of a check of Linux or WSL on another system.
const notHere = "not on this system"

// Item is one line of the report.
type Item struct {
	Name  string
	Value string
	// Problem is set when the check could not run or found something
	// Rewindspace cannot work with.
	Problem bool
}

// Collect runs every check for p, an absolute path with symlinks already
// resolved. fsys is rooted at "/". A check that cannot read its file
// reports "unknown (<reason>)" as a problem; the other checks still run.
func Collect(fsys fs.FS, p string) []Item {
	var items []Item
	add := func(name, value string, problem bool) {
		items = append(items, Item{Name: name, Value: value, Problem: problem})
	}

	platform := runtime.GOOS + "/" + runtime.GOARCH
	if name, err := parseFile(fsys, ParseOSRelease, "etc/os-release", "usr/lib/os-release"); err == nil && name != "" {
		add("os", name+" ("+platform+")", false)
	} else {
		// os-release is optional; the platform alone is still an answer.
		add("os", platform, false)
	}

	addKernel(fsys, add)

	// The name on disk, which registration uses (macOS ignores case).
	if real, err := mounts.RealPath(p); err == nil {
		p = real
	}
	add("path", p, false)
	// The shared classifier decides, as registration does (T1.2.2): every
	// type but ext4, btrfs and xfs is refused (issue #48). The copy goes
	// on the drvfs line for drvfs and on the filesystem line for every
	// other refused class.
	list, err := mountTable(fsys)
	drvfs := func(value string, problem bool) {
		if runtime.GOOS == "darwin" { // there is no WSL to mount a Windows drive
			value, problem = notHere, false
		}
		add("drvfs", value, problem)
	}
	m, found := mounts.For(list, p)
	switch c := m.Class(); {
	case err != nil:
		add("filesystem", unknown(err), true)
		drvfs(unknown(err), true)
	case !found:
		err = errors.New(noMount)
		add("filesystem", unknown(err), true)
		drvfs(unknown(err), true)
	case c == mounts.Drvfs:
		add("filesystem", m.Type+", mounted at "+m.Dir, false)
		drvfs("yes. Not supported: "+m.Reason(), true)
	case c.Refused():
		add("filesystem", m.Type+", mounted at "+m.Dir+". Not supported: "+m.Reason(), true)
		drvfs("no", false)
	default:
		add("filesystem", m.Type+", mounted at "+m.Dir, false)
		drvfs("no", false)
	}

	for _, name := range []string{"max_user_watches", "max_queued_events"} {
		if runtime.GOOS == "darwin" {
			add(name, notHere, false)
		} else if n, err := parseFile(fsys, ParseLimit, "proc/sys/fs/inotify/"+name); err != nil {
			add(name, unknown(err), true)
		} else {
			add(name, strconv.FormatInt(n, 10), false)
		}
	}
	return items
}

// parseFile parses the first of names that exists. Errors name the file as
// an absolute path.
func parseFile[T any](fsys fs.FS, parse func(io.Reader) (T, error), names ...string) (T, error) {
	var zero T
	var err error
	for _, name := range names {
		var f fs.File
		f, err = fsys.Open(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			break
		}
		v, perr := parse(f)
		f.Close()
		if perr != nil {
			return zero, fmt.Errorf("/%s: %w", name, perr)
		}
		return v, nil
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = fmt.Errorf("/%s: %w", pe.Path, pe.Err)
	}
	return zero, err
}

func unknown(err error) string { return "unknown (" + err.Error() + ")" }

// Write prints the report, one "name: value" line per item, values aligned.
func Write(w io.Writer, items []Item) error {
	width := 0
	for _, it := range items {
		width = max(width, len(it.Name))
	}
	for _, it := range items {
		if _, err := fmt.Fprintf(w, "%-*s %s\n", width+1, it.Name+":", it.Value); err != nil {
			return err
		}
	}
	return nil
}

// Keychain reports the result of probing the OS keychain (P1-FR-80). No
// keychain is not a problem: the key manager keeps the key in a 0600 file.
func Keychain(probe error) Item {
	if probe == nil {
		return Item{Name: "keychain", Value: "available (Secret Service)"}
	}
	return Item{Name: "keychain", Value: "not available (" + probe.Error() + "). " +
		"Rewindspace keeps the encryption key of a new store in a 0600 file instead."}
}

// StoreDir checks dir, the store directory ($DATA_DIR): a store that does
// not exist yet is fine; one that exists must be a directory owned by uid
// with no group or other permission bits (P1-FR-81). It checks this one
// folder; the daemon checks the whole store (T1.6.1).
func StoreDir(dir string, uid int) Item {
	item := func(value string, problem bool) Item {
		return Item{Name: "store", Value: value, Problem: problem}
	}
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return item(dir+" (not created yet)", false)
	case err != nil:
		return item(unknown(err), true)
	case !fi.IsDir():
		return item(dir+": not a directory", true)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
		return item(fmt.Sprintf("%s: owned by uid %d, not by this user. The history store is not used.", dir, st.Uid), true)
	}
	perm := fi.Mode().Perm()
	if perm&0o077 != 0 {
		return item(fmt.Sprintf("%s, mode %04o. The history store has wider permissions than 0700 and is not used. "+
			"Fix it with: chmod 700 %s", dir, perm, dir), true)
	}
	return item(fmt.Sprintf("%s, mode %04o", dir, perm), false)
}

// ErrDaemonNotRunning is the error Daemon gets when nothing listens on the
// daemon socket.
var ErrDaemonNotRunning = errors.New("the daemon is not running")

// Integrity summarises the integrity of every workspace store under
// dataDir ($DATA_DIR) from objects.corrupt and packs.scrubbed_at_ms, which
// rws fsck and the scrubber (T1.5.5) write (T1.1.8, issue #23): how many
// stored copies failed verification, when a pack was last checked and how
// many packs were never checked. A corrupt object is a problem; a store
// that was never checked is not. The databases are opened read-only: no
// database is created or migrated (SQLite may create the -shm file of a
// WAL database). The corrupt copy follows the scrub_corrupt row of
// docs/design/EXPERIENCE.md.
func Integrity(ctx context.Context, dataDir string) Item {
	item := func(value string, problem bool) Item {
		return Item{Name: "integrity", Value: value, Problem: problem}
	}
	wsDir := filepath.Join(dataDir, store.WorkspacesDirName)
	ents, err := os.ReadDir(wsDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return item("no store yet", false)
	case err != nil:
		return item(unknown(err), true)
	}
	var sum store.Integrity
	found := false
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		in, err := store.ReadIntegrity(ctx, filepath.Join(wsDir, e.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue // a workspace directory without its database yet
		}
		if err != nil {
			return item(unknown(fmt.Errorf("workspace %s: %w", e.Name(), err)), true)
		}
		found = true
		sum.Packs += in.Packs
		sum.Unverified += in.Unverified
		sum.Corrupt += in.Corrupt
		if in.LastCheck.After(sum.LastCheck) {
			sum.LastCheck = in.LastCheck
		}
	}
	switch {
	case !found:
		return item("no store yet", false)
	case sum.Packs == 0 && sum.Corrupt == 0:
		return item("no stored copies yet", false)
	}
	var parts []string
	switch sum.Corrupt {
	case 0:
		parts = append(parts, "no stored copy failed verification")
	case 1:
		parts = append(parts, "1 stored copy failed verification and cannot be restored")
	default:
		parts = append(parts, fmt.Sprintf("%d stored copies failed verification and cannot be restored", sum.Corrupt))
	}
	if sum.LastCheck.IsZero() {
		parts = append(parts, "never checked")
	} else {
		parts = append(parts, "last check "+sum.LastCheck.UTC().Format(time.RFC3339))
		if sum.Unverified > 0 {
			parts = append(parts, fmt.Sprintf("%d of %d packs not checked yet", sum.Unverified, sum.Packs))
		}
	}
	return item(strings.Join(parts, "; "), sum.Corrupt > 0)
}

// Daemon compares the version the running daemon gave in daemon.hello
// with the CLI version (T1.1.8, engineering standards section 6). err is
// the error of the exchange: one matching ErrDaemonNotRunning is not a
// problem, since rws works without a daemon; any other is. Another
// version is a problem: the two must come from the same release.
func Daemon(cliVersion, daemonVersion string, err error) Item {
	item := func(value string, problem bool) Item {
		return Item{Name: "daemon", Value: value, Problem: problem}
	}
	switch {
	case errors.Is(err, ErrDaemonNotRunning):
		return item("not running", false)
	case err != nil:
		return item(unknown(err), true)
	case daemonVersion == cliVersion:
		return item(daemonVersion+" (same as rws)", false)
	}
	return item(fmt.Sprintf("%s, but rws is %s. Use rws and rewindspaced from the same release: restart the daemon after an upgrade.",
		daemonVersion, cliVersion), true)
}
