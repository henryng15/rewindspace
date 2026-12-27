// This file holds the Path State Table (T1.2.5, phase 1 section 5.2,
// architecture section 3.1): the in-memory state of every known path,
// with the paths interned in a tree of components so shared directory
// prefixes are stored once.

package capture

import (
	"errors"
	"fmt"
	"hash/maphash"
	"io/fs"
	"iter"
	"strings"
	"sync"
	"unsafe"
)

// PathState is the capture state of one path (phase 1 section 5.2).
// The table stores it; the scheduler (T1.2.6) owns the transitions.
type PathState uint8

const (
	// PathClean is a path whose last known stat needs no capture.
	PathClean PathState = iota + 1
	// PathDirty is a path with a change to read once its settle deadline
	// is reached.
	PathDirty
	// PathReading is a path being read.
	PathReading
	// PathUnstable is a path that changed during 3 reads; it is read
	// again once it has been quiet for 2 s.
	PathUnstable
	// PathMissed is a path that vanished or was replaced before it could
	// be read; it is clean again once its marker is recorded.
	PathMissed
	// PathDurable is a path whose read content is committed.
	PathDurable
)

// String returns a stable id for the state.
func (s PathState) String() string {
	switch s {
	case PathClean:
		return "clean"
	case PathDirty:
		return "dirty"
	case PathReading:
		return "reading"
	case PathUnstable:
		return "unstable"
	case PathMissed:
		return "missed"
	case PathDurable:
		return "durable"
	}
	return fmt.Sprintf("state(%d)", int(s))
}

// Entry is what the table holds for one path (phase 1 section 5.2: last
// stat tuple, last durable version id, state, settle deadline; the
// interned path id is the table's own).
type Entry struct {
	// Stat is the last known stat tuple.
	Stat Stat
	// Version is the id of the path's last durable versions row, 0 when
	// it has none.
	Version int64
	// State is the capture state. Zero means no entry.
	State PathState
	// Deadline is the settle deadline in nanoseconds on the caller's
	// clock, 0 when none. The table only stores it.
	Deadline int64
	// Event is the wall time, in Unix nanoseconds, of the last event of
	// the change that the read of the last durable version went out for,
	// 0 when none or unknown. A rename over the path handled after that
	// read uses it for the change's missed marker (T1.2.20).
	Event int64
	// Earlier says that Version is of an earlier file at the path, not of
	// the file there now, which is not read yet: that file was made there
	// before the rename that took the earlier one away was stored (phase
	// 1 section 5.4, "Rename away"). A delete still gives the path the
	// tombstone of Version, but a rename gives the new name no version.
	Earlier bool
}

// ErrInvalidPath is returned for a path the table cannot hold.
var ErrInvalidPath = errors.New("capture: invalid path")

// nameMax is the longest path component Linux allows (NAME_MAX).
const nameMax = 255

// Table is the Path State Table: an Entry per known path.
//
// Paths are interned in a tree with parent-pointer encoding (phase 1
// section 5.2): every path component is one node that holds the index of
// its parent and its name in a shared byte arena, so a directory prefix
// is stored once however many paths share it. Directories are nodes
// without an entry, and a node that neither holds an entry nor has
// children is freed at once. A hash index maps (parent, name) to the
// child node; a lookup costs one probe per component.
//
// Memory is 88 bytes per node plus its name bytes and 4 to 8 bytes of
// index; Bytes reports it (about 137 bytes per path, 13.1 MiB, for the
// 100k-path workspace of TestTableMemory100k). Nodes live in fixed
// blocks, so the array grows without copying, and it keeps its high water
// mark: freed nodes are reused, not returned. Names of freed nodes are
// reclaimed by compacting the arena once they are half of it and at
// least 4096 bytes.
//
// A Table is safe for use by several goroutines: the event router, the
// reconcile scanner, readers and the commit coordinator of the capture
// pipeline (architecture section 3.1, phase 1 section 5.5) all reach it.
// Every operation is atomic. The callbacks of Upsert and DeleteSubtree,
// and the loop body of Subtree and SubtreeStats, run with the table
// locked: they must not call the table, and a long loop body delays
// writers.
type Table struct {
	mu   sync.RWMutex
	seed maphash.Seed
	// blocks hold the nodes, blockLen per block, so the node array grows
	// one block at a time and is never copied. Node 0 is the root (the
	// workspace directory); nodes counts the nodes ever allocated.
	blocks []*[blockLen]node
	nodes  uint32
	free   uint32 // first free node, linked through next; 0 when none
	names  []byte // name arena
	dead   int    // bytes of names that no node uses
	index  []uint32
	// indexed counts the nodes in index, every node in use but the root.
	indexed int
	entries int
	// scratch is the entry Upsert passes to its fn.
	scratch Entry
}

// node is one path component. Fields are ordered to avoid padding.
type node struct {
	size, mtime, ctime, version, deadline, event int64
	inode                                        uint64
	mode                                         uint32
	// parent, child (first), next and prev (siblings) are node indexes;
	// 0 is none, since the root is nobody's child or sibling.
	parent, child, next, prev uint32
	nameOff                   uint32
	nameLen                   uint8
	state                     PathState // 0: no entry
	used                      bool
	earlier                   bool // in the padding: no byte more
}

// blockLen is the number of nodes per block: 88 KiB, a whole number of
// pages, so a block wastes no heap.
const blockLen = 1024

const blockSize = int64(unsafe.Sizeof([blockLen]node{}))

// at returns the node id.
func (t *Table) at(id uint32) *node { return &t.blocks[id/blockLen][id%blockLen] }

// NewTable returns an empty table.
func NewTable() *Table {
	t := &Table{seed: maphash.MakeSeed(), blocks: []*[blockLen]node{new([blockLen]node)}, nodes: 1}
	t.at(0).used = true
	return t
}

// validPath reports whether path is a clean relative path whose
// components the kernel allows.
func validPath(path string) bool {
	if path == "." || !fs.ValidPath(path) {
		return false
	}
	for name := range strings.SplitSeq(path, "/") {
		if len(name) > nameMax {
			return false
		}
	}
	return true
}

func (n *node) entry() Entry {
	return Entry{
		Stat:     Stat{Mode: n.mode, Size: n.size, MtimeNs: n.mtime, CtimeNs: n.ctime, Inode: n.inode},
		Version:  n.version,
		State:    n.state,
		Deadline: n.deadline,
		Event:    n.event,
		Earlier:  n.earlier,
	}
}

func (n *node) setEntry(e Entry) {
	n.mode, n.size, n.mtime, n.ctime, n.inode = e.Stat.Mode, e.Stat.Size, e.Stat.MtimeNs, e.Stat.CtimeNs, e.Stat.Inode
	n.version, n.state, n.deadline, n.event, n.earlier = e.Version, e.State, e.Deadline, e.Event, e.Earlier
}

// name returns the name of the node id without copying it out of the
// arena. This is safe because arena bytes are never rewritten in place:
// add only appends after the bytes in use (append writes past len, never
// over a name), and compactNames copies the names into a new array and
// leaves the old one as it was, so a string returned here keeps its
// bytes even after the arena grows or is compacted. Callers use it only
// under the table lock and copy it before it leaves the table.
func (t *Table) name(id uint32) string {
	n := t.at(id)
	return unsafe.String(unsafe.SliceData(t.names[n.nameOff:]), int(n.nameLen))
}

// hash returns the index hash of the child name of parent.
func (t *Table) hash(parent uint32, name string) uint64 {
	h := maphash.String(t.seed, name) ^ uint64(parent)
	h *= 0x9e3779b97f4a7c15
	return h ^ h>>29
}

// child returns the child name of parent, or 0.
func (t *Table) child(parent uint32, name string) uint32 {
	if len(t.index) == 0 {
		return 0
	}
	mask := uint64(len(t.index) - 1)
	for i := t.hash(parent, name) & mask; ; i = (i + 1) & mask {
		id := t.index[i]
		if id == 0 {
			return 0
		}
		if t.at(id).parent == parent && t.name(id) == name {
			return id
		}
	}
}

// find returns the node of path, or 0 (the root is ".").
func (t *Table) find(path string) uint32 {
	if path == "." {
		return 0
	}
	// An invalid path has an empty, "." or ".." component, or one longer
	// than nameMax, and no node has such a name: it is not found.
	var id uint32
	for name := range strings.SplitSeq(path, "/") {
		if id = t.child(id, name); id == 0 {
			return 0
		}
	}
	return id
}

// Lookup returns the entry of path and whether path has one.
func (t *Table) Lookup(path string) (Entry, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	id := t.find(path)
	if id == 0 || t.at(id).state == 0 {
		return Entry{}, false
	}
	return t.at(id).entry(), true
}

// LookupStat returns the stat tuple of path, so the table is the known
// state of Scan. A nil *Table knows no path, so a nil table passed as
// Known is the empty state, as a nil Known is.
func (t *Table) LookupStat(path string) (Stat, bool) {
	if t == nil {
		return Stat{}, false
	}
	e, ok := t.Lookup(path)
	return e.Stat, ok
}

// Upsert calls fn with the entry of path, the zero Entry when path has
// none, and stores what fn leaves in it; fn must not keep e. An entry that fn leaves with
// State 0 is not stored, and an existing one is removed as Delete does,
// so fn can update known paths only. path is slash-separated, relative to
// the workspace root and clean (fs.ValidPath, not "."), with components
// of at most 255 bytes; any other path is ErrInvalidPath and fn is not
// called.
func (t *Table) Upsert(path string, fn func(e *Entry)) error {
	if !validPath(path) {
		return fmt.Errorf("%w: %q", ErrInvalidPath, path)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var id uint32
	for name := range strings.SplitSeq(path, "/") {
		c := t.child(id, name)
		if c == 0 {
			c = t.add(id, name)
		}
		id = c
	}
	n := t.at(id)
	had := n.state != 0
	// fn gets a pointer to a field of the table, not to a local that
	// would escape to the heap on every call.
	t.scratch = n.entry()
	fn(&t.scratch)
	e := t.scratch
	if e.State == 0 {
		e = Entry{}
	}
	n.setEntry(e)
	switch {
	case had && e.State == 0:
		t.entries--
	case !had && e.State != 0:
		t.entries++
	}
	t.prune(id)
	return nil
}

// Delete removes the entry of path and returns it. A directory node
// above other entries stays.
func (t *Table) Delete(path string) (Entry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	id := t.find(path)
	if id == 0 || t.at(id).state == 0 {
		return Entry{}, false
	}
	e := t.at(id).entry()
	t.at(id).setEntry(Entry{})
	t.entries--
	t.prune(id)
	return e, true
}

// Subtree yields every path at or below dir ("." for all) that has an
// entry, with its entry, in no particular order. The table is read-locked
// while the loop runs: its body must not call the table.
func (t *Table) Subtree(dir string) iter.Seq2[string, Entry] {
	return func(yield func(string, Entry) bool) {
		t.mu.RLock()
		defer t.mu.RUnlock()
		id := t.find(dir)
		if id == 0 && dir != "." {
			return
		}
		var buf []byte
		if dir != "." {
			buf = append(buf, dir...)
		}
		t.walk(id, buf, func(path string, n *node) bool { return yield(path, n.entry()) })
	}
}

// SubtreeStats yields the stat tuple of every entry at or below dir, so
// the table is the known state of Scan. A nil *Table yields nothing.
func (t *Table) SubtreeStats(dir string) iter.Seq2[string, Stat] {
	return func(yield func(string, Stat) bool) {
		if t == nil {
			return
		}
		for p, e := range t.Subtree(dir) {
			if !yield(p, e.Stat) {
				return
			}
		}
	}
}

// walk calls fn for the node id, whose path is in buf (empty for the
// root), and every node below it that holds an entry, depth first. It
// returns false when fn did.
func (t *Table) walk(id uint32, buf []byte, fn func(path string, n *node) bool) bool {
	if t.at(id).state != 0 && !fn(string(buf), t.at(id)) {
		return false
	}
	for c := t.at(id).child; c != 0; c = t.at(c).next {
		b := buf
		if len(b) > 0 {
			b = append(b, '/')
		}
		if !t.walk(c, append(b, t.name(c)...), fn) {
			return false
		}
	}
	return true
}

// DeleteSubtree removes every entry at or below dir ("." for all), as
// for a directory that was deleted or moved away, and returns how many
// it removed. removed, when not nil, is called with each removed path
// and its entry, with the table locked.
func (t *Table) DeleteSubtree(dir string, removed func(path string, e Entry)) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	id := t.find(dir)
	if id == 0 && dir != "." {
		return 0
	}
	before := t.entries
	if removed != nil {
		var buf []byte
		if dir != "." {
			buf = append(buf, dir...)
		}
		t.walk(id, buf, func(path string, n *node) bool {
			removed(path, n.entry())
			return true
		})
	}
	for c := t.at(id).child; c != 0; {
		next := t.at(c).next
		t.freeTree(c)
		c = next
	}
	t.at(id).child = 0
	if t.at(id).state != 0 {
		t.at(id).setEntry(Entry{})
		t.entries--
	}
	t.prune(id)
	t.compactNames()
	return before - t.entries
}

// freeTree frees the node id and every node below it without unlinking
// them one by one; the caller unlinks id or its whole sibling list.
func (t *Table) freeTree(id uint32) {
	for c := t.at(id).child; c != 0; {
		next := t.at(c).next
		t.freeTree(c)
		c = next
	}
	if t.at(id).state != 0 {
		t.entries--
	}
	t.release(id)
}

// Len returns the number of entries.
func (t *Table) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.entries
}

// Bytes returns the heap memory the table holds: its node array, name
// arena and index at their capacity. It is the figure the RSS ceiling
// logic (P1-FR-73) reads; the table has nothing it can drop to shrink it.
func (t *Table) Bytes() int64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return int64(unsafe.Sizeof(*t)) + int64(cap(t.blocks))*int64(unsafe.Sizeof(t.blocks[0])) +
		int64(len(t.blocks))*blockSize + int64(cap(t.names)) + int64(cap(t.index))*4
}

// nodesInUse returns the number of nodes in use, the root included.
func (t *Table) nodesInUse() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.indexed + 1
}

// add creates the child name of parent and returns it.
func (t *Table) add(parent uint32, name string) uint32 {
	var id uint32
	if t.free != 0 {
		id = t.free
		t.free = t.at(id).next
	} else {
		id = t.nodes
		if id%blockLen == 0 {
			t.blocks = append(t.blocks, new([blockLen]node))
		}
		t.nodes++
	}
	off := len(t.names)
	t.names = append(t.names, name...)
	p := t.at(parent)
	*t.at(id) = node{parent: parent, next: p.child, nameOff: uint32(off), nameLen: uint8(len(name)), used: true}
	if p.child != 0 {
		t.at(p.child).prev = id
	}
	p.child = id
	t.insert(id)
	return id
}

// prune frees id and then its ancestors for as long as they hold no
// entry and have no children.
func (t *Table) prune(id uint32) {
	for id != 0 && t.at(id).state == 0 && t.at(id).child == 0 {
		n := t.at(id)
		parent := n.parent
		if n.prev != 0 {
			t.at(n.prev).next = n.next
		} else {
			t.at(parent).child = n.next
		}
		if n.next != 0 {
			t.at(n.next).prev = n.prev
		}
		t.release(id)
		id = parent
	}
	t.compactNames()
}

// release removes id from the index and puts it on the free list.
func (t *Table) release(id uint32) {
	t.remove(id)
	t.dead += int(t.at(id).nameLen)
	*t.at(id) = node{next: t.free}
	t.free = id
}

// insert adds id to the index, growing it to stay at most 3/4 full.
func (t *Table) insert(id uint32) {
	if (t.indexed+1)*4 > len(t.index)*3 {
		t.rehash(max(64, 2*len(t.index)))
	}
	t.place(id)
	t.indexed++
}

func (t *Table) place(id uint32) {
	mask := uint64(len(t.index) - 1)
	i := t.hash(t.at(id).parent, t.name(id)) & mask
	for t.index[i] != 0 {
		i = (i + 1) & mask
	}
	t.index[i] = id
}

func (t *Table) rehash(size int) {
	old := t.index
	t.index = make([]uint32, size)
	for _, id := range old {
		if id != 0 {
			t.place(id)
		}
	}
}

// remove deletes id from the index (linear probing with backward shift,
// so no tombstones are left).
func (t *Table) remove(id uint32) {
	mask := uint64(len(t.index) - 1)
	i := t.hash(t.at(id).parent, t.name(id)) & mask
	for t.index[i] != id {
		i = (i + 1) & mask
	}
	for j := i; ; {
		t.index[i] = 0
		for {
			j = (j + 1) & mask
			c := t.index[j]
			if c == 0 {
				t.indexed--
				return
			}
			home := t.hash(t.at(c).parent, t.name(c)) & mask
			// c stays when its home slot is cyclically in (i, j].
			if i <= j && i < home && home <= j || i > j && (i < home || home <= j) {
				continue
			}
			t.index[i] = c
			i = j
			break
		}
	}
}

// compactNames rewrites the name arena without the names of freed
// nodes once they are half of it and at least 4096 bytes, so a small
// table does not copy its names on every delete.
func (t *Table) compactNames() {
	if t.dead < 4096 || 2*t.dead < len(t.names) {
		return
	}
	names := make([]byte, 0, len(t.names)-t.dead)
	for id := uint32(1); id < t.nodes; id++ {
		n := t.at(id)
		if !n.used {
			continue
		}
		off := len(names)
		names = append(names, t.names[n.nameOff:n.nameOff+uint32(n.nameLen)]...)
		n.nameOff = uint32(off)
	}
	t.names, t.dead = names, 0
}
