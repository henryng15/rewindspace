package capture

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var traceFlags = map[string]uint32{
	"MustScanSubDirs": fsMustScanSubDirs,
	"UserDropped":     fsUserDropped,
	"Mount":           fsMount,
	"Unmount":         fsUnmount,
	"Created":         fsCreated,
	"Removed":         fsRemoved,
	"InodeMetaMod":    0x00000400,
	"Renamed":         fsRenamed,
	"Modified":        fsModified,
	"IsFile":          0x00010000,
	"IsDir":           fsIsDir,
}

type s7Trace struct {
	Ops []struct {
		T     float64 `json:"t_ms"`
		Op    string  `json:"op"`
		Path  string  `json:"path"`
		To    string  `json:"to"`
		Inode uint64  `json:"inode"`
	} `json:"ops"`
	Events []struct {
		T     float64  `json:"t_ms"`
		Batch int      `json:"batch"`
		Path  string   `json:"path"`
		Flags []string `json:"flags"`
		Raw   uint32   `json:"flags_raw"`
		ID    uint64   `json:"id"`
		Inode uint64   `json:"inode"`
	} `json:"events"`
}

// fileState is what the recorded operations leave in the root at atMS:
// setup is what the scenario made before the stream started (see
// bench/spikes/s7/traces_darwin.go).
func fileState(t *testing.T, tr s7Trace, setup map[string]fsStat, atMS float64) map[string]fsStat {
	state := maps.Clone(setup)
	if state == nil {
		state = map[string]fsStat{}
	}
	for _, op := range tr.Ops {
		if op.T > atMS {
			break
		}
		switch op.Op {
		case "create-write-close", "truncate-write-close", "append-close":
			if !strings.HasPrefix(op.Path, "(outside)/") {
				state[op.Path] = fsStat{Exists: true, Inode: op.Inode}
			}
		case "remove":
			delete(state, op.Path)
		case "rename":
			moved := map[string]fsStat{}
			for p, st := range state {
				if inSubtree(p, op.Path) {
					delete(state, p)
					moved[op.To+p[len(op.Path):]] = st
				}
			}
			if strings.HasPrefix(op.Path, "(outside)/") {
				moved[op.To] = fsStat{Exists: true, Dir: true, Inode: op.Inode}
			}
			if !strings.HasPrefix(op.To, "(outside)/") {
				maps.Copy(state, moved)
			}
		case "hdiutil-attach", "hdiutil-detach":
		default:
			t.Fatalf("unknown operation %q", op.Op)
		}
	}
	return state
}

func show(evs []Event) []string {
	var out []string
	for _, e := range evs {
		s := e.Op.String()
		if e.Path != "" {
			s += " " + e.Path
		}
		if e.Dir {
			s += "/"
		}
		if e.Cookie != 0 {
			s += fmt.Sprintf(" #%d", e.Cookie)
		}
		out = append(out, s)
	}
	return out
}

func TestTranslateTraces(t *testing.T) {
	file := func(inode uint64) fsStat { return fsStat{Exists: true, Inode: inode} }
	dir := func(inode uint64) fsStat { return fsStat{Exists: true, Dir: true, Inode: inode} }
	tests := map[string]struct {
		setup  map[string]fsStat
		want   []string
		mounts int
	}{
		"append-after-20s": {want: []string{"close_write a.txt", "close_write a.txt"}},
		"atomic-save": {
			setup: map[string]fsStat{"a.txt": file(3097634)},
			want:  []string{"moved_from .a.txt.tmp #1", "moved_to a.txt #1"},
		},
		"case-only-rename": {
			setup: map[string]fsStat{"case.txt": file(3097988)},
			want:  []string{"moved_from case.txt #1", "moved_to CASE.txt #1"},
		},
		"create-delete": {want: []string{"delete a.txt"}},
		"create-delete-recreate": {
			want: []string{"delete a.txt", "create a.txt", "close_write a.txt"},
		},
		"drop-flagged-on-root": {}, // built below
		"folder-moved-in-and-out": {
			setup: map[string]fsStat{"leaving": dir(3097978), "leaving/x": file(3097980)},
			want:  []string{"moved_to in/ #1", "moved_from leaving/ #2"},
		},
		"folder-rename": {
			setup: map[string]fsStat{"tree": dir(3097955), "tree/sub/y": file(3097958)},
			want:  []string{"moved_from tree/ #1", "moved_to tree2/ #1", "close_write tree2/sub/y"},
		},
		"in-place-write": {
			setup: map[string]fsStat{"a.txt": file(3097557)},
			want:  []string{"close_write a.txt"},
		},
		"mount-unmount": {want: []string{"close_write mnt/a.txt"}, mounts: 2},
		"rename-over-existing": {
			setup: map[string]fsStat{"a.txt": file(3097944), "b.txt": file(3097945)},
			want:  []string{"moved_from a.txt #1", "moved_to b.txt #1"},
		},
		"rename-pair": {
			setup: map[string]fsStat{"a.txt": file(3097767)},
			want:  []string{"moved_from a.txt #1", "moved_to b.txt #1"},
		},
	}
	files, err := filepath.Glob("../../bench/spikes/s7/traces/*.json")
	if err != nil || len(files) != len(tests) {
		t.Fatalf("traces: %d files, want %d (%v)", len(files), len(tests), err)
	}
	for _, name := range slices.Sorted(maps.Keys(tests)) {
		t.Run(name, func(t *testing.T) {
			tc := tests[name]
			raw, err := os.ReadFile("../../bench/spikes/s7/traces/" + name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var tr s7Trace
			if err := json.Unmarshal(raw, &tr); err != nil {
				t.Fatal(err)
			}
			drop := name == "drop-flagged-on-root"
			translator := newFSTranslator(1)
			var got []Event
			var recs []fsRecord
			mounts := 0
			start := time.Unix(0, 0)
			at := func(ms float64) time.Time { return start.Add(time.Duration(ms * float64(time.Millisecond))) }
			for i, e := range tr.Events {
				var flags uint32
				for _, f := range e.Flags {
					bit, ok := traceFlags[f]
					if !ok {
						t.Fatalf("unknown flag %q", f)
					}
					flags |= bit
				}
				if flags != e.Raw {
					t.Fatalf("flags of %s: %#x, want %#x", e.Path, flags, e.Raw)
				}
				var now fsStat
				if drop {
					// The only operation creates files and removes none.
					now = file(e.Inode)
					switch {
					case e.Path == ".":
						tc.want = append(tc.want, "overflow")
					case flags&fsModified == 0:
						tc.want = append(tc.want, "create "+e.Path)
					default:
						tc.want = append(tc.want, "close_write "+e.Path)
					}
				} else {
					now = fileState(t, tr, tc.setup, tr.Events[i-len(recs)].T)[e.Path]
				}
				recs = append(recs, fsRecord{Path: e.Path, Flags: flags, ID: e.ID, Inode: e.Inode, Now: now})
				if i+1 < len(tr.Events) && tr.Events[i+1].Batch == e.Batch {
					continue
				}
				out, m := translator.translate(recs, at(e.T))
				got = append(got, out...)
				if m {
					mounts++
				}
				recs = nil
			}
			got = append(got, translator.expire(at(1e9))...)
			if g := show(got); !slices.Equal(g, tc.want) {
				t.Errorf("events:\n got %q\nwant %q", g, tc.want)
			}
			if mounts != tc.mounts {
				t.Errorf("mount signals: %d, want %d", mounts, tc.mounts)
			}
		})
	}
}

func TestTranslate(t *testing.T) {
	const (
		isFile = 0x00010000
		// The metadata flags.
		inodeMeta, owner, xattr = 0x00000400, 0x00004000, 0x00008000
		rootInode               = 7
	)
	gone := fsStat{}
	file := func(inode uint64) fsStat { return fsStat{Exists: true, Inode: inode} }
	dir := func(inode uint64) fsStat { return fsStat{Exists: true, Dir: true, Inode: inode} }
	rec := func(path string, flags uint32, id, inode uint64, now fsStat) fsRecord {
		return fsRecord{Path: path, Flags: flags, ID: id, Inode: inode, Now: now}
	}
	one := func(r ...fsRecord) [][]fsRecord { return [][]fsRecord{r} }
	from := rec("a", isFile|fsRenamed, 10, 1, gone)
	to := rec("b", isFile|fsRenamed, 11, 1, file(1))
	tests := []struct {
		name       string
		deliveries [][]fsRecord
		want       []string
		mounts     bool
	}{
		{name: "must scan", deliveries: one(rec(".", fsMustScanSubDirs, 1, 0, dir(rootInode))), want: []string{"overflow"}},
		{name: "user dropped below the root", deliveries: one(rec("d", fsUserDropped|fsIsDir, 1, 0, dir(2))), want: []string{"overflow"}},
		{name: "kernel dropped", deliveries: one(rec(".", fsKernelDropped, 1, 0, dir(rootInode))), want: []string{"overflow"}},
		{name: "root removed, once", deliveries: one(rec(".", fsRootChanged, 0, 0, gone), rec(".", fsRootChanged, 0, 0, gone)), want: []string{"root_gone"}},
		{name: "root replaced", deliveries: one(rec(".", fsRootChanged, 0, 0, dir(8))), want: []string{"root_gone"}},
		{name: "root still there", deliveries: one(rec(".", fsRootChanged, 0, 0, dir(rootInode)))},
		{name: "event on the root itself", deliveries: one(rec(".", owner|fsIsDir, 1, rootInode, dir(rootInode)))},
		{name: "split rename", deliveries: [][]fsRecord{{from}, {to}}, want: []string{"moved_from a #1", "moved_to b #1"}},
		{
			name:       "rename over a file",
			deliveries: [][]fsRecord{{from, to}, {rec("b", isFile|fsRenamed|fsCreated|fsModified, 12, 2, file(1))}},
			want:       []string{"moved_from a #1", "moved_to b #1"},
		},
		{
			name: "moved in over a file",
			deliveries: one(
				rec("b", isFile|fsRenamed, 10, 1, file(1)),
				rec("b", isFile|fsRenamed|fsCreated|fsModified, 11, 2, file(1))),
			want: []string{"moved_to b #1"},
		},
		{
			name: "moved in over a file, split",
			deliveries: [][]fsRecord{
				{rec("b", isFile|fsRenamed, 10, 1, file(1))},
				{rec("b", isFile|fsRenamed|fsCreated|fsModified, 11, 2, file(1))},
			},
			want: []string{"moved_to b #1"},
		},
		{
			name:       "drop inside a rename pair",
			deliveries: [][]fsRecord{{from}, {rec(".", fsMustScanSubDirs|fsUserDropped, 20, 0, dir(rootInode))}, {to}},
			want:       []string{"overflow", "moved_from a #1", "moved_to b #1"},
		},
		{
			name:       "other record ends a half",
			deliveries: one(from, rec("c", isFile|fsModified, 30, 3, file(3))),
			want:       []string{"moved_from a #1", "close_write c"},
		},
		{
			name:       "other file is no pair",
			deliveries: one(from, rec("b", isFile|fsRenamed, 11, 2, file(2))),
			want:       []string{"moved_from a #1", "close_write b"},
		},
		{
			name:       "a name that keeps the file is no old half",
			deliveries: one(rec("a", isFile|fsRenamed|fsModified, 10, 1, file(1)), rec("h", isFile|fsRenamed|fsModified, 11, 1, file(1))),
			want:       []string{"close_write a", "close_write h"},
		},
		{
			name:       "renamed then removed",
			deliveries: one(from, rec("b", isFile|fsRenamed|fsRemoved, 11, 1, gone)),
			want:       []string{"moved_from a #1", "moved_to b #1", "delete b"},
		},
		{name: "removed after an old rename", deliveries: one(rec("a", isFile|fsRenamed|fsRemoved, 1, 1, gone)), want: []string{"delete a"}},
		{name: "moved out", deliveries: one(from), want: []string{"moved_from a #1"}},
		{
			name:       "moved away, another file there",
			deliveries: one(rec("a", isFile|fsRenamed, 10, 1, file(2))),
			want:       []string{"moved_from a #1", "create a"},
		},
		{name: "gone without a removed flag", deliveries: one(rec("a", isFile|fsCreated|fsModified, 1, 1, gone)), want: []string{"delete a"}},
		{name: "folder gone", deliveries: one(rec("d", fsIsDir|fsRemoved, 1, 1, gone)), want: []string{"delete d/"}},
		{name: "removed, another file there", deliveries: one(rec("a", isFile|fsRemoved, 1, 1, file(2))), want: []string{"delete a", "create a"}},
		{name: "modified", deliveries: one(rec("a", isFile|fsCreated|fsModified, 1, 1, file(1))), want: []string{"close_write a"}},
		{name: "created", deliveries: one(rec("a", isFile|fsCreated, 1, 1, file(1))), want: []string{"create a"}},
		{name: "metadata", deliveries: one(rec("a", isFile|inodeMeta|owner|xattr, 1, 1, file(1))), want: []string{"attrib a"}},
		{name: "folder created", deliveries: one(rec("d", fsIsDir|fsCreated, 1, 1, dir(1))), want: []string{"create d/"}},
		{name: "folder moved in", deliveries: one(rec("d", fsIsDir|fsRenamed, 1, 1, dir(1))), want: []string{"moved_to d/ #1"}},
		{name: "folder metadata", deliveries: one(rec("d", fsIsDir|owner, 1, 1, dir(1))), want: []string{"attrib d/"}},
		{name: "lstat decides folder or file", deliveries: one(rec("a", fsIsDir|fsModified, 1, 1, file(1))), want: []string{"close_write a"}},
		{name: "mount", deliveries: one(rec("m", fsMount, 1, 0, dir(2))), mounts: true},
		{name: "unmount", deliveries: one(rec("m", fsUnmount, 1, 0, dir(3))), mounts: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr := newFSTranslator(rootInode)
			now := time.Unix(100, 0)
			var got []Event
			mounts := false
			for _, d := range tc.deliveries {
				out, m := tr.translate(d, now)
				got = append(got, out...)
				mounts = mounts || m
				now = now.Add(time.Millisecond)
			}
			got = append(got, tr.expire(now.Add(movePairWindow))...)
			if g := show(got); !slices.Equal(g, tc.want) {
				t.Errorf("events:\n got %q\nwant %q", g, tc.want)
			}
			if mounts != tc.mounts {
				t.Errorf("mounts: %v, want %v", mounts, tc.mounts)
			}
		})
	}
}

func TestTranslatePairWindow(t *testing.T) {
	now := time.Unix(100, 0)
	from := []fsRecord{{Path: "a", Flags: fsRenamed, ID: 10, Inode: 1}}
	to := []fsRecord{{Path: "b", Flags: fsRenamed, ID: 11, Inode: 1, Now: fsStat{Exists: true, Inode: 1}}}
	check := func(what string, got []Event, want ...string) {
		t.Helper()
		if !slices.Equal(show(got), want) {
			t.Errorf("%s: got %q, want %q", what, show(got), want)
		}
	}

	// The ids prove a pair, however late the next delivery is handled.
	tr := newFSTranslator(7)
	if !tr.deadline().IsZero() {
		t.Fatalf("deadline with no half: %v", tr.deadline())
	}
	out, _ := tr.translate(from, now)
	check("half", out)
	if tr.deadline() != now.Add(movePairWindow) {
		t.Fatalf("deadline: %v", tr.deadline())
	}
	check("early expire", tr.expire(now.Add(movePairWindow-1)))
	out, _ = tr.translate(to, now.Add(150*time.Millisecond))
	check("late pair", out, "moved_from a #1", "moved_to b #1")
	if !tr.deadline().IsZero() {
		t.Errorf("deadline after the pair: %v", tr.deadline())
	}

	// Only an expire call before the second record splits the pair. The
	// renamed file then waits for a record of a file it replaced.
	tr = newFSTranslator(7)
	tr.translate(from, now)
	check("expire", tr.expire(now.Add(movePairWindow)), "moved_from a #1")
	out, _ = tr.translate(to, now.Add(movePairWindow))
	check("second half", out)
	if tr.deadline() != now.Add(2*movePairWindow) {
		t.Errorf("deadline of the renamed file: %v", tr.deadline())
	}
	check("expire again", tr.expire(now.Add(2*movePairWindow)), "close_write b")
}

// TestTranslateRenameOverMissed: a file moved over one whose change was
// not read yet reaches the scheduler as a moved-to, so the change gets its
// missed marker (spec 2.2).
func TestTranslateRenameOverMissed(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "b", "old")
	h.durable("b", 7)
	put(t, h.root, "b", "unread change")
	replaced := diskStat(t, h.root, "b").Inode
	h.ev(OpCloseWrite, "b")
	changed := h.clock.now()
	put(t, h.root, "new", "moved in")
	if err := os.Rename(filepath.Join(h.root, "new"), filepath.Join(h.root, "b")); err != nil {
		t.Fatal(err)
	}
	inode := diskStat(t, h.root, "b").Inode

	tr := newFSTranslator(7)
	holds := fsStat{Exists: true, Inode: inode}
	out, _ := tr.translate([]fsRecord{
		{Path: "b", Flags: fsRenamed, ID: 10, Inode: inode, Now: holds},
		{Path: "b", Flags: fsRenamed | fsCreated | fsModified, ID: 11, Inode: replaced, Now: holds},
	}, h.clock.now())
	for _, e := range append(out, tr.expire(h.clock.now().Add(movePairWindow))...) {
		h.s.Event(e)
	}
	h.after(movePairWindow)
	h.after(time.Second)
	h.want(missed("b", changed), read("b"))
}

// Scenario S-07 on macOS (T1.10.6): vim with backupcopy=no renames
// notes.txt to notes.txt~, writes a new notes.txt and deletes the backup.
// The records are those of one save on macos-15: the backup's rename comes
// only in the record of its removal, 16 ids after the old name, with the
// new file's record in between. They still make a rename, and the new file
// is made at the old name, as inotify reports them, so the path keeps its
// history: no tombstone between the saves.
func TestTranslateRenameAwaySave(t *testing.T) {
	const (
		isFile = 0x00010000
		meta   = 0x00000400 | 0x00004000 // InodeMetaMod, ChangeOwner
	)
	want := []string{"moved_from notes.txt #1", "moved_to notes.txt~ #1", "create notes.txt", "close_write notes.txt", "delete notes.txt~"}
	// save returns the records of one save of the file with inode old,
	// whose new file has inode inode.
	save := func(old, inode uint64) []fsRecord {
		made := fsStat{Exists: true, Inode: inode}
		return []fsRecord{
			{Path: "notes.txt", Flags: isFile | fsCreated | fsRenamed | fsModified, ID: 33314197, Inode: old, Now: made},
			{Path: "notes.txt", Flags: isFile | fsCreated | fsModified | meta, ID: 33314210, Inode: inode, Now: made},
			{Path: "notes.txt~", Flags: isFile | fsRenamed | fsRemoved, ID: 33314213, Inode: old},
		}
	}
	t.Run("events", func(t *testing.T) {
		tr := newFSTranslator(7)
		now := time.Unix(100, 0)
		out, _ := tr.translate(save(3590814, 3590852), now)
		out = append(out, tr.expire(now.Add(movePairWindow))...)
		if g := show(out); !slices.Equal(g, want) {
			t.Errorf("events:\n got %q\nwant %q", g, want)
		}
	})
	// Two saves on macos-26, each in two deliveries: the backup's record
	// comes in the second one.
	t.Run("two deliveries", func(t *testing.T) {
		const old, inode = 3109852, 3109865
		made := fsStat{Exists: true, Inode: inode}
		for name, deliveries := range map[string][][]fsRecord{
			"first save": {
				{
					{Path: "notes.txt", Flags: isFile | fsRenamed, ID: 30146439, Inode: old, Now: made},
					{Path: "notes.txt~", Flags: isFile | fsRenamed, ID: 30146440, Inode: old, Now: fsStat{Exists: true, Inode: old}},
					{Path: "notes.txt", Flags: isFile | fsCreated | 0x400, ID: 30146446, Inode: inode, Now: made},
				},
				{
					{Path: "notes.txt", Flags: isFile | fsCreated | fsModified | meta, ID: 30146452, Inode: inode, Now: made},
					{Path: "notes.txt~", Flags: isFile | fsRenamed | fsRemoved, ID: 30146455, Inode: old},
				},
			},
			"second save": {
				{
					{Path: "notes.txt", Flags: isFile | fsCreated | fsRenamed | fsModified | meta, ID: 30147076, Inode: old, Now: made},
					{Path: "notes.txt", Flags: isFile | fsCreated | fsModified | meta, ID: 30147089, Inode: inode, Now: made},
				},
				{
					{Path: "notes.txt~", Flags: isFile | fsRenamed | fsRemoved, ID: 30147092, Inode: old},
				},
			},
		} {
			tr := newFSTranslator(7)
			now := time.Unix(100, 0)
			var got []Event
			for _, d := range deliveries {
				out, _ := tr.translate(d, now)
				got = append(got, out...)
			}
			got = append(got, tr.expire(now.Add(movePairWindow))...)
			if g := show(got); !slices.Equal(g, want) {
				t.Errorf("%s: events:\n got %q\nwant %q", name, g, want)
			}
		}
	})
	t.Run("history", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "notes.txt", "v1")
		h.durable("notes.txt", 7)
		old := diskStat(t, h.root, "notes.txt").Inode
		if err := os.Rename(filepath.Join(h.root, "notes.txt"), filepath.Join(h.root, "notes.txt~")); err != nil {
			t.Fatal(err)
		}
		put(t, h.root, "notes.txt", "v1 and v2")
		if err := os.Remove(filepath.Join(h.root, "notes.txt~")); err != nil {
			t.Fatal(err)
		}
		tr := newFSTranslator(7)
		out, _ := tr.translate(save(old, diskStat(t, h.root, "notes.txt").Inode), h.clock.now())
		for _, e := range append(out, tr.expire(h.clock.now().Add(movePairWindow))...) {
			h.s.Event(e)
		}
		h.want(renamed("notes.txt", "notes.txt~", 7))
		at := h.clock.now()
		h.s.Complete(renamed("notes.txt", "notes.txt~", 7), durableResult(Stat{}, 8))
		// The backup was gone when its events were handled, which gives
		// it a missed marker as on Linux.
		h.want(missed("notes.txt~", at), tomb("notes.txt~", 8))
		if e, _ := h.tab.Lookup("notes.txt"); e.Version != 7 {
			t.Errorf("entry of the new notes.txt %+v, want the version 7 of the earlier file", e)
		}
		h.after(time.Second)
		h.want(read("notes.txt"))
	})
	// The rename is stored before the scheduler hears of the new file: the
	// source's tombstone waits for an IN_CREATE (issue #218).
	t.Run("new file in a later delivery", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "notes.txt", "v1")
		h.durable("notes.txt", 7)
		old := diskStat(t, h.root, "notes.txt").Inode
		if err := os.Rename(filepath.Join(h.root, "notes.txt"), filepath.Join(h.root, "notes.txt~")); err != nil {
			t.Fatal(err)
		}
		tr := newFSTranslator(7)
		var got []Event
		feed := func(evs []Event) {
			got = append(got, evs...)
			for _, e := range evs {
				h.s.Event(e)
			}
		}
		out, _ := tr.translate([]fsRecord{
			{Path: "notes.txt", Flags: isFile | fsRenamed, ID: 10, Inode: old},
			{Path: "notes.txt~", Flags: isFile | fsRenamed, ID: 11, Inode: old, Now: fsStat{Exists: true, Inode: old}},
		}, h.clock.now())
		feed(out)
		h.want(renamed("notes.txt", "notes.txt~", 7))
		h.s.Complete(renamed("notes.txt", "notes.txt~", 7), durableResult(Stat{}, 8))
		h.want()

		h.after(renameAwayGrace / 2)
		put(t, h.root, "notes.txt", "v1 and v2")
		if err := os.Remove(filepath.Join(h.root, "notes.txt~")); err != nil {
			t.Fatal(err)
		}
		inode := diskStat(t, h.root, "notes.txt").Inode
		out, _ = tr.translate([]fsRecord{
			{Path: "notes.txt", Flags: isFile | fsCreated | fsModified | meta, ID: 24, Inode: inode, Now: fsStat{Exists: true, Inode: inode}},
			{Path: "notes.txt~", Flags: isFile | fsRenamed | fsRemoved, ID: 27, Inode: old},
		}, h.clock.now())
		feed(out)
		feed(tr.expire(h.clock.now().Add(movePairWindow)))
		if g := show(got); !slices.Equal(g, want) {
			t.Errorf("events:\n got %q\nwant %q", g, want)
		}
		h.want(tomb("notes.txt~", 8))
		if e, _ := h.tab.Lookup("notes.txt"); e.Version != 7 || !e.Earlier {
			t.Errorf("entry of the new notes.txt %+v, want the version 7 of the earlier file", e)
		}
		h.after(time.Second)
		h.want(read("notes.txt"))
	})
}

// TestTranslateFlushQueued: at a sync no record is still to come, so flush
// decides the old name of a rename and the records queued behind it, and
// leaves nothing held.
func TestTranslateFlushQueued(t *testing.T) {
	tr := newFSTranslator(7)
	out, _ := tr.translate([]fsRecord{
		{Path: "a", Flags: fsRenamed, ID: 10, Inode: 1, Now: fsStat{Exists: true, Inode: 2}},
		{Path: "a", Flags: fsCreated | fsModified, ID: 12, Inode: 2, Now: fsStat{Exists: true, Inode: 2}},
	}, time.Unix(100, 0))
	if len(out) != 0 {
		t.Fatalf("events before the sync: %q", show(out))
	}
	want := []string{"moved_from a #1", "create a", "close_write a"}
	if g := show(tr.flush(nil)); !slices.Equal(g, want) {
		t.Errorf("events:\n got %q\nwant %q", g, want)
	}
	if !tr.deadline().IsZero() {
		t.Errorf("deadline after the flush: %v", tr.deadline())
	}
}
