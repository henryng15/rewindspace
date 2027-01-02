// Package model holds the model-based property test of capture (T1.2.10,
// docs/03-engineering-standards.md section 2.2).
package model

// TestCaptureModel runs random sequences of file operations on a real
// workspace captured by a real daemon, and after each barrier checks
// what the store holds against a model of the files, by the capture
// guarantees of docs/01-protection-guarantees.md section 2:
//
//   - every file and symlink in scope is stored, and its latest version
//     has its content (object id), kind and mode bits (spec 1.1, 1.2, 2.2);
//   - every stored path that is no longer a file or symlink has a
//     tombstone or a missed marker as its latest version;
//   - nothing out of scope is stored: excluded folders and secret files
//     (spec 1.3, 1.4), nor anything outside the workspace;
//   - no silent loss: every content that was deleted or replaced (by a
//     delete, a rename or move in over it, or a folder delete) was stored
//     at that path before it died (a version with its object id), or has
//     a missed marker there (P1-FR-15, spec 2.1), or a gap covers its path
//     and the time from its death to the barrier that checks it (spec
//     2.2, section 7);
//   - after a crash (SIGKILL, then a start), the same: only what was
//     durable before it survives (spec section 3, section 8 "Daemon
//     killed"), the reconcile scan of the start captures the files as they
//     are (spec 6.2), and a content lost while the daemon did not run is
//     covered by the gap of the downtime (spec section 8).
//
// The run length: rapid runs 100 sequences (-rapid.checks, 20 with
// -short) of about 30 operations (-rapid.steps, 15 with -short). Each
// daemon serves 100 sequences, then a new one with a new workspace takes
// over, so a long run does not grow one store without bound. The nightly
// run of 10k sequences is
//
//	go test ./tests/model -run TestCaptureModel -rapid.checks=10000 -timeout 0
//
// Limits of spec section 8 that the generator stays out of, so that the
// checks hold as stated: every write is one short write call, never a
// write longer than the young-file delay N, never through a shared
// memory map, never with O_NOCMTIME; no file is made unreadable (a chmod
// keeps the owner's read bit), which spec 2.2 reports as a gap rather
// than capturing. The no-event limit of spec 2.2 (a change with no
// event counts from when a scan finds it; one deleted before that is not
// reported) is taken into account by the model: a content deleted below
// a folder made or moved in since the last barrier, which may not have
// had a watch yet, may have no version.

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/henryng15/rewindspace/internal/store"
)

// sequencesPerDaemon is how many sequences one daemon and workspace
// serve.
const sequencesPerDaemon = 100

func TestCaptureModel(t *testing.T) {
	e := newEnv(t)
	st := stats{gapReasons: map[string]int{}}
	rapid.Check(t, func(rt *rapid.T) {
		if e.sequences == sequencesPerDaemon {
			e.stop(t)
			e = newEnv(t)
		}
		e.sequences++
		runSequence(rt, e, &st)
	})
	t.Logf("%d sequences, %d operations, %d crashes, %d barriers (%d retried); %d checks of a final file, %d of a gone path; %d deaths checked: %d stored before, %d missed markers, %d below a new folder, %d covered by a gap, %d excused as a kernel merge",
		st.sequences, st.ops, st.crashes, st.barriers, st.retried, st.files, st.gone,
		st.deaths, st.diedStored, st.diedMissed, st.excusedFresh, st.excusedGap, st.excusedMerge)
	if delivery > 0 {
		t.Logf("%d deaths excused as within one delivery of %v (G3)", st.excusedDelivery, delivery)
	}
	if len(st.gapReasons) > 0 {
		t.Logf("gaps of the barriers retried: %v", st.gapReasons)
	}
}

// stats counts what a run checked, so a run that checks little shows.
type stats struct {
	sequences, ops, crashes, barriers, retried int
	files, gone                                int
	deaths, diedStored, diedMissed             int
	excusedFresh, excusedGap, excusedMerge     int
	excusedDelivery                            int            // macOS only, see delivery
	gapReasons                                 map[string]int // of the barriers retried
}

// delivery bounds, on macOS, "one delivery" of FSEvents (spec 2.2, G3):
// a content that lived no longer may be lost with no version and no missed
// marker. A delivery usually takes 10 to 40 ms; the rest is room for a
// loaded runner with the race detector. It is 0 on Linux.
var delivery = func() time.Duration {
	if runtime.GOOS == "darwin" {
		return 100 * time.Millisecond
	}
	return 0
}()

type kind int

const (
	kindFile kind = iota
	kindDir
	kindLink
)

// node is a file, folder or symlink of the model.
type node struct {
	kind kind
	data []byte      // a file's content or a symlink's target
	perm fs.FileMode // a file's permission bits
	// born is when the content came to this path (written, or renamed or
	// moved in), in Unix ms, taken before the operation.
	born int64
}

// death is a content in scope that was deleted or replaced.
type death struct {
	rel      string
	kind     int64 // store.VersionContent or store.VersionSymlink
	id       [32]byte
	born, at int64 // Unix ms: when it came to rel, and when it died
	// until is when the same content (kind and object) next came to rel
	// before the check, in Unix ms, or 0. A version stored from then on
	// may be of that later content, and nothing in the history tells the
	// two apart, so it does not stand for this one.
	until int64
	// merge: it came to rel by a move or rename, and the next operation
	// on rel replaced it by a move from outside the workspace or from a
	// folder without a watch, so the kernel may have merged the two moves
	// (see mergeable).
	merge bool
}

// Names: files and symlinks take fileNames, folders dirNames, so a folder
// never has a file pattern such as a secret file name.
var (
	fileNames   = []string{"a", "b", "c", ".env", "k.pem"}
	dirNames    = []string{"d", "e", "node_modules"}
	linkTargets = []string{"a", "../a", "d/b", "/nonexistent", "no such file"}
	perms       = []fs.FileMode{0o600, 0o640, 0o644, 0o700, 0o755}
)

// model is one sequence: the folder sN of the workspace that it works in,
// its files, and what it must check.
type model struct {
	e       *env
	st      *stats
	prefix  string           // sN, relative to the workspace root
	ws, out string           // absolute: the sequence folder and its folder outside
	fs      map[string]*node // relative to ws
	// fresh are the folders made or moved in since the last barrier: they
	// may have no watch yet, so a change below them may have no event.
	fresh map[string]bool
	// deaths are the contents that died since the last check, with no
	// fresh folder above them.
	deaths []death
	// used are the rows of the history of each path that a death was
	// matched with.
	used map[string]map[int64]bool
	// mergeable are the paths whose file came by a move or rename, with
	// no operation since then that touched the path, its folder or a
	// folder above it, and no barrier or crash. If the next operation on
	// the path moves a file onto it from outside the workspace or from a
	// folder without a watch (an excluded folder, or one made since the
	// last barrier), Linux inotify can merge the two events, and the
	// daemon cannot tell that the first file was there: spec 2.2, the
	// `timeout` reason (owner decision of 2026-12-26, in chat). Only that
	// first file may lack a marker; the one moved over it is not
	// mergeable.
	mergeable map[string]*node
	outN      int // names taken outside
}

func runSequence(rt *rapid.T, e *env, st *stats) {
	st.sequences++
	m := &model{
		e: e, st: st, prefix: fmt.Sprintf("s%d", e.sequences),
		fs: map[string]*node{}, fresh: map[string]bool{}, used: map[string]map[int64]bool{},
		mergeable: map[string]*node{},
	}
	m.ws, m.out = filepath.Join(e.root, m.prefix), filepath.Join(e.out, m.prefix)
	for _, d := range []string{m.ws, m.out} {
		if err := os.Mkdir(d, 0o755); err != nil {
			rt.Fatal(err)
		}
	}
	// The sequence folder has its watch before the first operation.
	m.barrier(rt)
	rt.Repeat(map[string]func(*rapid.T){
		"create":   m.create,
		"write":    m.write,
		"append":   m.append,
		"rewrite":  m.rewrite,
		"truncate": m.truncate,
		"rename":   m.rename,
		"over":     m.renameOver,
		"delete":   m.delete,
		"lose":     m.lose,
		"mkdir":    m.mkdir,
		"rmdir":    m.rmdir,
		"chmod":    m.chmod,
		"symlink":  m.symlink,
		"movein":   m.moveIn,
		"moveout":  m.moveOut,
		"sleep":    m.sleep,
		"crash":    m.crash,
		"barrier": func(rt *rapid.T) {
			m.op(rt, "barrier")
			m.barrier(rt)
			m.check(rt)
		},
	})
	m.barrier(rt)
	m.check(rt)
}

// inScope says whether the default scope with secret files not protected
// keeps rel (spec 1.3, 1.4): no excluded folder above it and not a
// secret file name. Only names from fileNames and dirNames occur.
func inScope(rel string) bool {
	parts := strings.Split(rel, "/")
	base := parts[len(parts)-1]
	return inScopeDir(rel) && base != ".env" && !strings.HasSuffix(base, ".pem")
}

// inScopeDir says whether no part of rel is an excluded folder.
func inScopeDir(rel string) bool {
	for _, p := range strings.Split(rel, "/") {
		if p == "node_modules" || p == "__pycache__" {
			return false
		}
	}
	return true
}

func (m *model) abs(rel string) string { return filepath.Join(m.ws, rel) }

func join(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// under returns rel and the paths below it, sorted.
func (m *model) under(rel string) []string {
	var out []string
	for p := range m.fs {
		if p == rel || strings.HasPrefix(p, rel+"/") {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// pick draws one path whose node passes keep, and skips the operation
// when there is none.
func (m *model) pick(rt *rapid.T, label string, keep func(string, *node) bool) string {
	var ps []string
	for p, n := range m.fs {
		if keep(p, n) {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		rt.Skip("nothing to pick")
	}
	slices.Sort(ps)
	return rapid.SampledFrom(ps).Draw(rt, label)
}

func isFile(_ string, n *node) bool   { return n.kind == kindFile }
func notDir(_ string, n *node) bool   { return n.kind != kindDir }
func anyNode(string, *node) bool      { return true }
func nonEmpty(_ string, n *node) bool { return n.kind == kindFile && len(n.data) > 0 }

// pickDir draws a folder: the sequence folder ("") or one below it with
// fewer than three levels, so paths stay short.
func (m *model) pickDir(rt *rapid.T, label string, skip string) string {
	ds := []string{""}
	for p, n := range m.fs {
		if n.kind == kindDir && strings.Count(p, "/") < 2 && (skip == "" || (p != skip && !strings.HasPrefix(p, skip+"/"))) {
			ds = append(ds, p)
		}
	}
	slices.Sort(ds)
	return rapid.SampledFrom(ds).Draw(rt, label)
}

func content(rt *rapid.T, label string, minLen, maxLen int) []byte {
	return rapid.SliceOfN(rapid.ByteRange('a', 'z'), minLen, maxLen).Draw(rt, label)
}

// freshAbove says whether a folder above rel is fresh.
func (m *model) freshAbove(rel string) bool {
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		if m.fresh[d] {
			return true
		}
	}
	return false
}

// died records that the content at rel, from the operation at ms, was
// deleted or replaced.
func (m *model) died(rel string, ms int64) { m.diedBy(rel, ms, false) }

// diedBy is died; move says that a move from outside the workspace or
// from an excluded folder replaced the content.
func (m *model) diedBy(rel string, ms int64, move bool) {
	n := m.fs[rel]
	merge := move && m.mergeable[rel] == n
	switch {
	case !inScope(rel):
	case m.freshAbove(rel):
		m.st.excusedFresh++
	default:
		m.deaths = append(m.deaths, death{rel: rel, kind: versionKind(n), id: m.e.objectID(n.data), born: n.born, at: ms, merge: merge})
	}
}

// versionKind is the kind of version that stores the file or symlink n.
func versionKind(n *node) int64 {
	if n.kind == kindLink {
		return store.VersionSymlink
	}
	return store.VersionContent
}

// came records that the content of the file or symlink at rel came there
// at its born time: it ends the window of each earlier death at rel of
// the same content (see death.until).
func (m *model) came(rel string) {
	n := m.fs[rel]
	var id [32]byte
	for i := range m.deaths {
		d := &m.deaths[i]
		if d.rel != rel || d.until != 0 || d.kind != versionKind(n) {
			continue
		}
		if id == ([32]byte{}) {
			id = m.e.objectID(n.data)
		}
		if d.id == id {
			d.until = n.born
		}
	}
}

// touch ends the merge window of every mergeable path that an operation
// on the paths ps touched: the path itself, a path in its folder, or a
// folder above it.
func (m *model) touch(ps ...string) {
	for p := range m.mergeable {
		for _, q := range ps {
			if q == p || path.Dir(q) == path.Dir(p) || strings.HasPrefix(p, q+"/") {
				delete(m.mergeable, p)
				break
			}
		}
	}
}

func now() int64 { return time.Now().UnixMilli() }

// perm reads back the permission bits of a file just made (the umask
// applies).
func (m *model) perm(rt *rapid.T, rel string) fs.FileMode {
	fi, err := os.Lstat(m.abs(rel))
	if err != nil {
		rt.Fatal(err)
	}
	return fi.Mode().Perm()
}

func (m *model) op(rt *rapid.T, format string, args ...any) {
	m.st.ops++
	rt.Logf(format, args...)
}

func must(rt *rapid.T, err error) {
	if err != nil {
		rt.Helper()
		rt.Fatal(err)
	}
}

// create makes a new file, or writes an existing one from its start.
func (m *model) create(rt *rapid.T) {
	rel := join(m.pickDir(rt, "dir", ""), rapid.SampledFrom(fileNames).Draw(rt, "name"))
	data := content(rt, "data", 0, 40)
	n := m.fs[rel]
	if n != nil && n.kind != kindFile {
		rt.Skip("not a file")
	}
	m.op(rt, "create %s %q", rel, data)
	ms := now()
	must(rt, os.WriteFile(m.abs(rel), data, 0o644))
	m.touch(rel)
	if n == nil {
		n = &node{kind: kindFile}
		m.fs[rel] = n
		n.perm = m.perm(rt, rel)
	}
	n.data, n.born = data, ms
	m.came(rel)
}

// write writes a file from its start with new content of any size.
func (m *model) write(rt *rapid.T) {
	rel := m.pick(rt, "file", isFile)
	data := content(rt, "data", 0, 40)
	m.op(rt, "write %s %q", rel, data)
	ms := now()
	must(rt, os.WriteFile(m.abs(rel), data, 0))
	m.touch(rel)
	m.fs[rel].data, m.fs[rel].born = data, ms
	m.came(rel)
}

func (m *model) append(rt *rapid.T) {
	rel := m.pick(rt, "file", isFile)
	data := content(rt, "data", 1, 20)
	m.op(rt, "append %s %q", rel, data)
	ms := now()
	f, err := os.OpenFile(m.abs(rel), os.O_WRONLY|os.O_APPEND, 0)
	must(rt, err)
	_, err = f.Write(data)
	must(rt, err)
	must(rt, f.Close())
	n := m.fs[rel]
	m.touch(rel)
	n.data, n.born = append(slices.Clip(n.data), data...), ms
	m.came(rel)
}

// rewrite writes new bytes of the same size in place: only mtime and
// ctime tell the change (spec section 8, racy timestamps).
func (m *model) rewrite(rt *rapid.T) {
	rel := m.pick(rt, "file", nonEmpty)
	n := m.fs[rel]
	data := content(rt, "data", len(n.data), len(n.data))
	m.op(rt, "rewrite %s %q", rel, data)
	ms := now()
	f, err := os.OpenFile(m.abs(rel), os.O_WRONLY, 0)
	must(rt, err)
	_, err = f.WriteAt(data, 0)
	must(rt, err)
	must(rt, f.Close())
	m.touch(rel)
	n.data, n.born = data, ms
	m.came(rel)
}

func (m *model) truncate(rt *rapid.T) {
	rel := m.pick(rt, "file", nonEmpty)
	n := m.fs[rel]
	size := rapid.IntRange(0, len(n.data)-1).Draw(rt, "size")
	m.op(rt, "truncate %s %d", rel, size)
	ms := now()
	must(rt, os.Truncate(m.abs(rel), int64(size)))
	m.touch(rel)
	n.data, n.born = n.data[:size], ms
	m.came(rel)
}

// rename moves a file, symlink or folder to a new name in the workspace,
// or over an existing file or symlink.
func (m *model) rename(rt *rapid.T) {
	src := m.pick(rt, "src", anyNode)
	names := fileNames
	if m.fs[src].kind == kindDir {
		names = dirNames
	}
	dst := join(m.pickDir(rt, "dstdir", src), rapid.SampledFrom(names).Draw(rt, "dstname"))
	m.renameTo(rt, src, dst)
}

// renameOver moves a file or symlink over another one.
func (m *model) renameOver(rt *rapid.T) {
	src := m.pick(rt, "src", notDir)
	dst := m.pick(rt, "dst", func(p string, n *node) bool { return p != src && n.kind != kindDir })
	m.renameTo(rt, src, dst)
}

func (m *model) renameTo(rt *rapid.T, src, dst string) {
	if src == dst {
		rt.Skip("same path")
	}
	old := m.fs[dst]
	if old != nil && (old.kind == kindDir || m.fs[src].kind == kindDir) {
		rt.Skip("a folder over or under something")
	}
	m.op(rt, "rename %s %s", src, dst)
	// A file from a folder without a watch (an excluded folder, or one
	// made since the last barrier) comes with a moved-to event that has
	// no pair, as from outside the workspace.
	file := m.fs[src].kind != kindDir
	unpaired := file && (!inScopeDir(path.Dir(src)) || m.freshAbove(src)) && inScope(dst)
	merged := unpaired && old != nil && m.mergeable[dst] == old
	ms := now()
	must(rt, os.Rename(m.abs(src), m.abs(dst)))
	if old != nil {
		m.diedBy(dst, ms, unpaired)
		delete(m.fs, dst)
	}
	m.touch(src, dst)
	m.move(src, dst, ms)
	if file && inScope(dst) && !merged { // only the first of the two may lack a marker
		m.mergeable[dst] = m.fs[dst]
	}
}

// move renames src and everything below it to dst in the model. A folder
// that comes into scope from an excluded folder may have no watch yet.
func (m *model) move(src, dst string, ms int64) {
	entered := m.fs[src].kind == kindDir && !inScopeDir(src) && inScopeDir(dst)
	for _, p := range m.under(src) {
		q := dst + strings.TrimPrefix(p, src)
		m.fs[q] = m.fs[p]
		m.fs[q].born = ms
		delete(m.fs, p)
		if m.fs[q].kind != kindDir {
			m.came(q)
		}
		fresh := m.fresh[p]
		delete(m.fresh, p)
		if fresh || (entered && m.fs[q].kind == kindDir) {
			m.fresh[q] = true
		}
	}
}

func (m *model) delete(rt *rapid.T) {
	rel := m.pick(rt, "path", notDir)
	m.op(rt, "delete %s", rel)
	ms := now()
	must(rt, os.Remove(m.abs(rel)))
	m.died(rel, ms)
	m.touch(rel)
	delete(m.fs, rel)
}

// lose writes new content to a file in scope and deletes it at once,
// before the daemon can read it: the change of spec 2.1 and P1-FR-15
// that must leave a missed marker.
func (m *model) lose(rt *rapid.T) {
	rel := m.pick(rt, "file", func(p string, n *node) bool { return n.kind == kindFile && inScope(p) })
	data := content(rt, "data", 1, 40)
	m.op(rt, "lose %s %q", rel, data)
	n := m.fs[rel]
	ms := now()
	must(rt, os.WriteFile(m.abs(rel), data, 0))
	m.touch(rel)
	n.data, n.born = data, ms
	m.came(rel)
	ms = now()
	must(rt, os.Remove(m.abs(rel)))
	m.died(rel, ms)
	delete(m.fs, rel)
}

func (m *model) mkdir(rt *rapid.T) {
	rel := join(m.pickDir(rt, "dir", ""), rapid.SampledFrom(dirNames).Draw(rt, "name"))
	if m.fs[rel] != nil {
		rt.Skip("exists")
	}
	m.op(rt, "mkdir %s", rel)
	must(rt, os.Mkdir(m.abs(rel), 0o755))
	m.touch(rel)
	m.fs[rel] = &node{kind: kindDir}
	m.fresh[rel] = true
}

// rmdir deletes a folder and everything in it.
func (m *model) rmdir(rt *rapid.T) {
	rel := m.pick(rt, "dir", func(_ string, n *node) bool { return n.kind == kindDir })
	m.op(rt, "rmdir %s", rel)
	ms := now()
	must(rt, os.RemoveAll(m.abs(rel)))
	m.touch(rel)
	gone := m.under(rel)
	for _, p := range gone {
		if m.fs[p].kind != kindDir {
			m.died(p, ms) // before the folders above it lose their freshness
		}
	}
	for _, p := range gone {
		delete(m.fs, p)
		delete(m.fresh, p)
	}
}

// chmod changes the permission bits of a file; the owner keeps read and
// write.
func (m *model) chmod(rt *rapid.T) {
	rel := m.pick(rt, "file", isFile)
	perm := rapid.SampledFrom(perms).Draw(rt, "perm")
	m.op(rt, "chmod %s %o", rel, perm)
	must(rt, os.Chmod(m.abs(rel), perm))
	m.touch(rel)
	m.fs[rel].perm = perm
}

func (m *model) symlink(rt *rapid.T) {
	rel := join(m.pickDir(rt, "dir", ""), rapid.SampledFrom(fileNames).Draw(rt, "name"))
	if m.fs[rel] != nil {
		rt.Skip("exists")
	}
	target := rapid.SampledFrom(linkTargets).Draw(rt, "target")
	m.op(rt, "symlink %s -> %s", rel, target)
	ms := now()
	must(rt, os.Symlink(target, m.abs(rel)))
	m.touch(rel)
	m.fs[rel] = &node{kind: kindLink, data: []byte(target), born: ms}
	m.came(rel)
}

// moveIn makes a file, or a folder with one file, outside the workspace
// and renames it in, as a new path or over a file or symlink.
func (m *model) moveIn(rt *rapid.T) {
	isDir := rapid.Bool().Draw(rt, "isdir")
	names := fileNames
	if isDir {
		names = dirNames
	}
	dst := join(m.pickDir(rt, "dstdir", ""), rapid.SampledFrom(names).Draw(rt, "dstname"))
	old := m.fs[dst]
	if old != nil && (isDir || old.kind == kindDir) {
		rt.Skip("a folder over or under something")
	}
	data := content(rt, "data", 0, 40)
	m.outN++
	src := filepath.Join(m.out, fmt.Sprintf("in%d", m.outN))
	file := src
	if isDir {
		must(rt, os.Mkdir(src, 0o755))
		file = filepath.Join(src, "a")
	}
	must(rt, os.WriteFile(file, data, 0o644))
	m.op(rt, "move in %s (folder %v) %q", dst, isDir, data)
	ms := now()
	merged := !isDir && old != nil && m.mergeable[dst] == old
	must(rt, os.Rename(src, m.abs(dst)))
	if old != nil {
		m.diedBy(dst, ms, !isDir)
	}
	m.touch(dst)
	if isDir {
		m.fs[dst] = &node{kind: kindDir}
		m.fresh[dst] = true
		m.fs[dst+"/a"] = &node{kind: kindFile, data: data, born: ms}
		m.fs[dst+"/a"].perm = m.perm(rt, dst+"/a")
		m.came(dst + "/a")
	} else {
		m.fs[dst] = &node{kind: kindFile, data: data, born: ms}
		m.fs[dst].perm = m.perm(rt, dst)
		m.came(dst)
		if inScope(dst) && !merged { // only the first of the two may lack a marker
			m.mergeable[dst] = m.fs[dst]
		}
	}
}

// moveOut renames a file, symlink or folder out of the workspace: its
// content moves, it is not lost.
func (m *model) moveOut(rt *rapid.T) {
	rel := m.pick(rt, "path", anyNode)
	m.outN++
	m.op(rt, "move out %s", rel)
	must(rt, os.Rename(m.abs(rel), filepath.Join(m.out, fmt.Sprintf("out%d", m.outN))))
	m.touch(rel)
	for _, p := range m.under(rel) {
		delete(m.fs, p)
		delete(m.fresh, p)
	}
}

// sleep lets the daemon catch up for up to 300 ms, longer than the
// settle delay, so reads also run between operations and not only after
// the sequence. It is not workspace.pause. A wait lets the watcher read
// the queued events, so it ends every merge window (see mergeable).
func (m *model) sleep(rt *rapid.T) {
	ms := rapid.IntRange(0, 300).Draw(rt, "ms")
	m.op(rt, "sleep %d ms", ms)
	time.Sleep(time.Duration(ms) * time.Millisecond)
	if ms > 0 {
		clear(m.mergeable)
	}
}

// crash kills the daemon with SIGKILL and starts it again, in one draw of
// six, so a sequence has about one crash in two. What was in flight is
// lost; the start reconciles the workspace and records the downtime as a
// gap (spec section 8).
func (m *model) crash(rt *rapid.T) {
	if rapid.IntRange(0, 5).Draw(rt, "rare") != 0 {
		rt.Skip("no crash this time")
	}
	m.op(rt, "crash")
	m.st.crashes++
	m.e.crash(rt)
	clear(m.mergeable)
}

// barrier runs checkpoint.barrier until it returns barrier_ok, up to 3
// times: a gap it returns is recorded, and the next barrier covers what
// the last one could not.
func (m *model) barrier(rt *rapid.T) {
	for try := 1; ; try++ {
		m.st.barriers++
		res, err := m.e.barrier()
		if err != nil {
			rt.Fatalf("barrier: %v", err)
		}
		if res.BarrierOK {
			break
		}
		rt.Logf("barrier %d: barrier_ok = false, gaps %+v", try, res.Gaps)
		m.st.retried++
		for _, g := range res.Gaps {
			m.st.gapReasons[g.Reason]++
		}
		if try == 3 {
			rt.Fatalf("barrier_ok = false %d times in a row; gaps %+v", try, res.Gaps)
		}
	}
	clear(m.fresh)
	clear(m.mergeable)
}

// check compares the store with the model, right after a barrier.
func (m *model) check(rt *rapid.T) {
	rows, err := m.e.latestUnder(m.prefix)
	must(rt, err)
	for rel, n := range m.fs {
		if n.kind == kindDir || !inScope(rel) {
			continue
		}
		m.st.files++
		l, ok := rows[rel]
		var want latest
		switch n.kind {
		case kindFile:
			id := m.e.objectID(n.data)
			want = latest{kind: store.VersionContent, object: id[:], mode: int64(n.perm)}
		case kindLink:
			id := m.e.objectID(n.data)
			want = latest{kind: store.VersionSymlink, object: id[:]}
		}
		got := l
		if got.kind == store.VersionContent {
			got.mode &= int64(fs.ModePerm)
		} else {
			got.mode = 0
		}
		if !ok {
			rt.Fatalf("%s/%s is not stored, want %v of %q", m.prefix, rel, want, n.data)
		}
		if got.kind != want.kind || !bytes.Equal(got.object, want.object) || got.mode != want.mode {
			rt.Fatalf("%s/%s: latest version %v, want %v of %q", m.prefix, rel, got, want, n.data)
		}
	}
	for rel, l := range rows {
		if !inScope(rel) {
			rt.Fatalf("%s/%s is out of scope and stored: latest %v", m.prefix, rel, l)
		}
		if n := m.fs[rel]; n != nil && n.kind != kindDir {
			continue // checked above
		}
		m.st.gone++
		if l.kind != store.VersionTombstone && l.kind != store.VersionMissed {
			rt.Fatalf("%s/%s is gone but its latest version is %v, want a tombstone or a missed marker", m.prefix, rel, l)
		}
	}
	m.checkDeaths(rt)
	stray, err := m.e.strayPaths()
	must(rt, err)
	if len(stray) > 0 {
		rt.Fatalf("stored paths outside every sequence folder: %q", stray)
	}
}

// checkDeaths checks, right after a barrier, every content that died since
// the last check, in the order they died. Each needs a row of its own in
// the history of its path, which no other death has used in this
// sequence: a version with its object id stored after it came there and
// before the same content came there again, or a missed marker whose
// time (the last event of the change it stands for) is after it came
// there. So two contents lost at one path need two markers, a marker of
// an earlier loss does not stand for a later one, and a version of the
// same content made again later does not stand for the lost one. Without such a row, a gap must cover its path from its death up to
// now.
func (m *model) checkDeaths(rt *rapid.T) {
	checked := now()
	var gaps []gap
	// A death the kernel merge may excuse takes a row only after every
	// other death has taken its own.
	order := slices.Clone(m.deaths)
	slices.SortStableFunc(order, func(a, b death) int {
		switch {
		case a.merge == b.merge:
			return 0
		case b.merge:
			return -1
		}
		return 1
	})
	for _, d := range order {
		m.st.deaths++
		hist, err := m.e.history(m.prefix + "/" + d.rel)
		must(rt, err)
		used := m.used[d.rel]
		if used == nil {
			used = map[int64]bool{}
			m.used[d.rel] = used
		}
		switch d.match(hist, used) {
		case "stored":
			m.st.diedStored++
			continue
		case "missed":
			m.st.diedMissed++
			continue
		}
		if delivery > 0 && d.at-d.born <= delivery.Milliseconds() {
			m.st.excusedDelivery++
			continue
		}
		if d.merge {
			m.st.excusedMerge++
			continue
		}
		if gaps == nil {
			gaps, err = m.e.gapsSince(d.at)
			must(rt, err)
		}
		if slices.ContainsFunc(gaps, func(g gap) bool {
			return g.covers(m.prefix+"/"+d.rel) && (g.toMS == 0 || g.toMS >= d.at) && g.fromMS <= checked
		}) {
			m.st.excusedGap++
			continue
		}
		rt.Fatalf("%s/%s: its content %x (%s, there since %d) died at %d with no version of it and no missed marker left for it, and no gap (silent loss); history %v; gaps %+v",
			m.prefix, d.rel, d.id[:4], kindName(d.kind), d.born, d.at, hist, gaps)
	}
	m.deaths = nil
}

// match finds the row of hist, which no other death has used, that
// stands for d, marks it used and says what it is: "stored" for a
// version of the content, "missed" for a missed marker, or "" when there
// is none.
func (d death) match(hist []version, used map[int64]bool) string {
	claim := func(match func(version) bool) bool {
		i := slices.IndexFunc(hist, func(h version) bool { return !used[h.seq] && match(h) })
		if i >= 0 {
			used[hist[i].seq] = true
		}
		return i >= 0
	}
	if claim(func(h version) bool {
		return h.kind == d.kind && bytes.Equal(h.object, d.id[:]) && h.capturedMS >= d.born &&
			(d.until == 0 || h.capturedMS < d.until)
	}) {
		return "stored"
	}
	if claim(func(h version) bool { return h.kind == store.VersionMissed && h.capturedMS >= d.born }) {
		return "missed"
	}
	return ""
}

func kindName(k int64) string {
	if k == store.VersionSymlink {
		return "symlink"
	}
	return "file"
}
