package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"pgregory.net/rapid"
)

const day = 24 * time.Hour

// gcNow is the fixed clock of the GC tests; ago(n) is n days before it.
var gcNow = time.UnixMilli(1_800_000_000_000)

func ago(days int) int64 { return gcNow.Add(-time.Duration(days) * day).UnixMilli() }

// gcStore is an object store with a committer that writes one version per
// call.
type gcStore struct {
	*objStore
	c     *Committer
	paths map[string]int64
	seq   int64
}

func newGCStore(t *testing.T) *gcStore {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	return &gcStore{objStore: s, c: newCommitter(t, s), paths: map[string]int64{}}
}

func (g *gcStore) write(t *testing.T, rel string, kind int64, content []byte, atMS int64) Committed {
	t.Helper()
	pid, ok := g.paths[rel]
	if !ok {
		pid = newPath(t, g.meta, rel)
		g.paths[rel] = pid
	}
	g.seq++
	p := mustSubmit(t, g.c, Write{Content: content, Version: &Version{PathID: pid, Seq: g.seq, Kind: kind, CapturedAtMS: atMS}})
	if err := g.c.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	return mustWait(t, p)
}

func (g *gcStore) content(t *testing.T, rel string, content []byte, atMS int64) Committed {
	t.Helper()
	return g.write(t, rel, VersionContent, content, atMS)
}

func (g *gcStore) gc(t *testing.T, retention time.Duration) GCReport {
	t.Helper()
	r, err := g.GC(t.Context(), gcNow, retention)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	return r
}

func (g *gcStore) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := g.meta.db.ExecContext(t.Context(), q, args...); err != nil {
		t.Fatal(err)
	}
}

func (g *gcStore) hasVersion(t *testing.T, id int64) bool {
	t.Helper()
	_, ok, err := g.meta.Version(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// liveBytes checks that packs.live_bytes counts exactly the records the
// objects rows reference.
func checkLiveBytes(t *testing.T, m *Meta) {
	t.Helper()
	if n := queryInt(t, m, `SELECT count(*) FROM packs WHERE live_bytes <> (SELECT coalesce(sum(stored_len + ?), 0)
		FROM objects WHERE pack_id = packs.id)`, RecordHeaderSize+RecordTagSize); n != 0 {
		t.Fatalf("%d packs rows with a wrong live_bytes", n)
	}
}

func TestGCSweepsExpiredContent(t *testing.T) {
	g := newGCStore(t)
	old := g.content(t, "a", detBytes(1, 500), ago(30))
	kept := g.content(t, "a", detBytes(2, 500), ago(20))
	cur := g.content(t, "a", detBytes(3, 500), ago(1))
	r := g.gc(t, 7*day)
	if r.Versions != 1 || r.Objects != 1 || r.Bytes <= 500 {
		t.Fatalf("GC = %+v, want 1 version, 1 object and its record bytes", r)
	}
	if g.hasVersion(t, old.VersionID) {
		t.Fatal("the version superseded 20 days ago is still there")
	}
	if _, err := g.Get(t.Context(), old.ObjectID); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Get of the swept object: %v, want ErrObjectNotFound", err)
	}
	// Captured 20 days ago, but current until yesterday.
	mustGet(t, g.objStore, kept.ObjectID, detBytes(2, 500))
	mustGet(t, g.objStore, cur.ObjectID, detBytes(3, 500))
	checkLiveBytes(t, g.meta)
	// Content that was swept is stored again.
	again := g.content(t, "a", detBytes(1, 500), ago(0))
	mustGet(t, g.objStore, again.ObjectID, detBytes(1, 500))
	checkLiveBytes(t, g.meta)
}

func TestGCKeepsLatestAndDeleted(t *testing.T) {
	g := newGCStore(t)
	live := g.content(t, "live", detBytes(1, 100), ago(400))
	// Deleted within retention: the content before the tombstone stays,
	// past a missed marker too.
	recent := g.content(t, "recent", detBytes(2, 100), ago(90))
	g.write(t, "recent", VersionMissed, nil, ago(60))
	g.write(t, "recent", VersionMissed, nil, ago(50))
	tomb := g.write(t, "recent", VersionTombstone, nil, ago(3))
	// A path whose newest row is a missed marker may still exist.
	missed := g.content(t, "missed", detBytes(3, 100), ago(90))
	g.write(t, "missed", VersionMissed, nil, ago(60))
	// Deleted before retention: all of it expires but the tombstone.
	gone := g.content(t, "gone", detBytes(4, 100), ago(90))
	goneTomb := g.write(t, "gone", VersionTombstone, nil, ago(30))
	g.content(t, "live2", detBytes(5, 100), ago(0))
	g.gc(t, 7*day)
	for name, c := range map[string]Committed{"live": live, "recent": recent, "missed": missed} {
		if !g.hasVersion(t, c.VersionID) {
			t.Errorf("%s: its newest content version expired", name)
		}
		if _, err := g.Get(t.Context(), c.ObjectID); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if !g.hasVersion(t, tomb.VersionID) {
		t.Error("the tombstone within retention expired")
	}
	if g.hasVersion(t, gone.VersionID) || !g.hasVersion(t, goneTomb.VersionID) {
		t.Errorf("a path deleted before retention: content kept %v, tombstone kept %v, want false, true",
			g.hasVersion(t, gone.VersionID), g.hasVersion(t, goneTomb.VersionID))
	}
}

// T1.5.8 (review of T1.3.6, should-fix 1): GC keeps the newest tombstone
// of a path deleted before retention, so a file recreated later has a row
// before the action that recreates it and counts as created on the
// Timeline, not as modified.
func TestGCKeepsNewestTombstone(t *testing.T) {
	g := newGCStore(t)
	old := g.content(t, "f", detBytes(1, 100), ago(90))
	tomb := g.write(t, "f", VersionTombstone, nil, ago(30))
	g.content(t, "other", detBytes(2, 100), ago(0)) // holds the highest seq and id
	r := g.gc(t, 7*day)
	if r.Versions != 1 || r.Objects != 1 {
		t.Errorf("GC = %+v, want 1 version and 1 object", r)
	}
	if g.hasVersion(t, old.VersionID) || !g.hasVersion(t, tomb.VersionID) {
		t.Fatalf("content kept %v, tombstone kept %v, want false, true",
			g.hasVersion(t, old.VersionID), g.hasVersion(t, tomb.VersionID))
	}
	if n := queryInt(t, g.meta, `SELECT count(*) FROM versions WHERE path_id = ?`, g.paths["f"]); n != 1 {
		t.Fatalf("%d rows of the deleted path, want 1", n)
	}
	// A second run keeps the lone tombstone too.
	if r := g.gc(t, 7*day); r.Versions != 0 || !g.hasVersion(t, tomb.VersionID) {
		t.Fatalf("second GC = %+v, tombstone kept %v, want nothing removed", r, g.hasVersion(t, tomb.VersionID))
	}
	// An action recreates the file.
	res, err := g.meta.db.ExecContext(t.Context(), `INSERT INTO actions(kind, started_seq, ended_seq, started_at_ms, ended_at_ms)
		VALUES (?, ?, ?, ?, ?)`, int64(ActionTerminalCommand), g.seq+1, g.seq+1, gcNow.UnixMilli(), gcNow.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	aid, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	again := g.write(t, "f", VersionContent, detBytes(3, 100), gcNow.UnixMilli())
	g.exec(t, `UPDATE versions SET action_id = ?, size = 100 WHERE id = ?`, aid, again.VersionID)
	labels, err := NewLabelCipher([MasterKeySize]byte{1}, [16]byte{2})
	if err != nil {
		t.Fatal(err)
	}
	page, _, err := g.meta.Timeline(t.Context(), labels, TimelineQuery{Before: g.seq + 2, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].Created != 1 || page[0].Modified != 0 || page[0].BytesChanged != 100 {
		t.Fatalf("Timeline = %+v, want one action with the file created and 100 bytes changed", page)
	}
}

// The row with the highest seq stays whatever its age: capture goes on
// from it.
func TestGCKeepsLastSeq(t *testing.T) {
	g := newGCStore(t)
	g.content(t, "a", detBytes(1, 100), ago(90))
	g.write(t, "a", VersionTombstone, nil, ago(60))
	g.gc(t, 7*day)
	if seq, err := g.meta.LastSeq(t.Context()); err != nil || seq != g.seq {
		t.Fatalf("LastSeq = %d, %v, want %d", seq, err, g.seq)
	}
}

// A corrupt newest version does not replace the last readable one.
func TestGCKeepsLastReadableVersion(t *testing.T) {
	g := newGCStore(t)
	older := g.content(t, "a", detBytes(1, 100), ago(90))
	good := g.content(t, "a", detBytes(2, 100), ago(60))
	bad := g.content(t, "a", detBytes(3, 100), ago(30))
	g.exec(t, `UPDATE objects SET corrupt = 1 WHERE id = ?`, bad.ObjectID[:])
	g.gc(t, 7*day)
	if g.hasVersion(t, older.VersionID) || !g.hasVersion(t, good.VersionID) || !g.hasVersion(t, bad.VersionID) {
		t.Fatalf("kept older=%v good=%v bad=%v, want false, true, true",
			g.hasVersion(t, older.VersionID), g.hasVersion(t, good.VersionID), g.hasVersion(t, bad.VersionID))
	}
}

func TestGCChunkedContent(t *testing.T) {
	g := newGCStore(t)
	big := detBytes(7, 6<<20)
	edited := append(slices.Clone(big), detBytes(8, 100)...)
	old := g.content(t, "a", detBytes(9, 3<<20), ago(90))
	first := g.content(t, "a", big, ago(60))
	cur := g.content(t, "a", edited, ago(30))
	g.gc(t, 7*day)
	for _, c := range []Committed{old, first} {
		if _, err := g.Get(t.Context(), c.ObjectID); !errors.Is(err, ErrObjectNotFound) {
			t.Fatalf("Get of a swept manifest: %v, want ErrObjectNotFound", err)
		}
	}
	// The chunks the two manifests share stay.
	mustGet(t, g.objStore, cur.ObjectID, edited)
	if n := queryInt(t, g.meta, `SELECT count(*) FROM chunks WHERE object_id <> ?`, cur.ObjectID[:]); n != 0 {
		t.Fatalf("%d chunks rows of swept manifests", n)
	}
	chunks := queryInt(t, g.meta, `SELECT count(DISTINCT chunk_id) FROM chunks`)
	if n := objectRows(t, g.meta); n != chunks+1 {
		t.Fatalf("%d objects rows, want the manifest and its %d chunks", n, chunks)
	}
	checkLiveBytes(t, g.meta)
}

func TestGCUnfinishedRestoreKeepsEverything(t *testing.T) {
	for state, want := range map[int]int{0: 0, 1: 0, 2: 1, 3: 1, 4: 0, 99: 0} {
		t.Run(fmt.Sprint(state), func(t *testing.T) {
			g := newGCStore(t)
			g.content(t, "a", detBytes(1, 100), ago(90))
			g.content(t, "a", detBytes(2, 100), ago(60))
			g.exec(t, `INSERT INTO restores(state, plan, created_at_ms) VALUES (?, x'00', ?)`, state, ago(80))
			if r := g.gc(t, 7*day); r.Versions != want || r.Objects != want || r.Busy != (want == 0) {
				t.Fatalf("GC with a restore in state %d = %+v, want %d expired and Busy %v", state, r, want, want == 0)
			}
			if busy, err := g.meta.Restoring(t.Context()); err != nil || busy != (want == 0) {
				t.Errorf("Restoring with a restore in state %d = %v, %v; want %v", state, busy, err, want == 0)
			}
		})
	}
}

// An object handed to a writer stays until its versions row commits.
func TestGCKeepsObjectsInFlight(t *testing.T) {
	g := newGCStore(t)
	g.content(t, "a", detBytes(1, 100), ago(90))
	g.content(t, "a", detBytes(2, 6<<20), ago(90))
	g.content(t, "a", detBytes(3, 100), ago(60))
	pid := g.paths["a"]

	// Content stored before, as a stream, and again in a group.
	id, err := g.PutReader(t.Context(), bytes.NewReader(detBytes(2, 6<<20)))
	if err != nil {
		t.Fatal(err)
	}
	staged := mustSubmit(t, g.c, Write{Content: detBytes(1, 100), Version: contentVersion(pid, 100, nil)})
	fresh, err := g.PutReader(t.Context(), bytes.NewReader(detBytes(4, 100)))
	if err != nil {
		t.Fatal(err)
	}
	g.gc(t, 7*day)
	streamed := mustSubmit(t, g.c, Write{Object: &id, Version: contentVersion(pid, 101, nil)})
	late := mustSubmit(t, g.c, Write{Object: &fresh, Version: contentVersion(pid, 102, nil)})
	if err := g.c.Flush(); err != nil {
		t.Fatal(err)
	}
	mustGet(t, g.objStore, mustWait(t, staged).ObjectID, detBytes(1, 100))
	mustGet(t, g.objStore, mustWait(t, streamed).ObjectID, detBytes(2, 6<<20))
	mustGet(t, g.objStore, mustWait(t, late).ObjectID, detBytes(4, 100))
}

// Once its version committed, a streamed object is swept like any other.
func TestGCSweepsStreamedContent(t *testing.T) {
	g := newGCStore(t)
	g.content(t, "a", detBytes(1, 100), ago(90))
	pid := g.paths["a"]
	// Twice: the second stream finds every chunk stored.
	for i := range int64(2) {
		id, err := g.PutReader(t.Context(), bytes.NewReader(detBytes(2, 6<<20)))
		if err != nil {
			t.Fatal(err)
		}
		v := contentVersion(pid, 100+i, nil)
		v.CapturedAtMS = ago(60)
		p := mustSubmit(t, g.c, Write{Object: &id, Version: v})
		if err := g.c.Flush(); err != nil {
			t.Fatal(err)
		}
		mustWait(t, p)
		g.Release(id)
	}
	g.seq = 101
	g.content(t, "a", detBytes(3, 100), ago(30))
	g.gc(t, 7*day)
	if n := objectRows(t, g.meta); n != 1 {
		t.Fatalf("%d objects rows, want only the newest content", n)
	}
}

// A row of an object that its writer did not take from the store, as a
// rename writes, leaves the hold of another writer alone.
func TestGCHoldIsPerWriter(t *testing.T) {
	g := newGCStore(t)
	x := detBytes(1, 100)
	id := g.content(t, "a", x, ago(90)).ObjectID
	g.content(t, "a", detBytes(2, 100), ago(80))
	held, err := g.PutReader(t.Context(), bytes.NewReader(x))
	if err != nil {
		t.Fatal(err)
	}
	pid := newPath(t, g.meta, "b")
	rename := contentVersion(pid, 100, nil)
	rename.CapturedAtMS = ago(70)
	p := mustSubmit(t, g.c, Write{Object: &id, Version: rename})
	if err := g.c.Flush(); err != nil {
		t.Fatal(err)
	}
	mustWait(t, p)
	g.paths["b"], g.seq = pid, 100
	g.content(t, "b", detBytes(3, 100), ago(60))
	g.gc(t, 7*day)
	mustGet(t, g.objStore, held, x)
	g.Release(held)
	g.gc(t, 7*day)
	if _, err := g.Get(t.Context(), id); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Get after Release: %v, want ErrObjectNotFound", err)
	}
}

// A write that stores nothing leaves no hold: a failed PutReader and a
// group that fails to commit.
func TestGCFailedWritesHoldNothing(t *testing.T) {
	g := newGCStore(t)
	big, small := detBytes(1, 6<<20), detBytes(2, 100)
	first := g.content(t, "a", big, ago(90))
	second := g.content(t, "a", small, ago(80))
	g.content(t, "a", detBytes(3, 100), ago(60))
	broken := errors.New("broken")
	if _, err := g.PutReader(t.Context(), io.MultiReader(bytes.NewReader(big), iotest.ErrReader(broken))); !errors.Is(err, broken) {
		t.Fatalf("PutReader: %v", err)
	}
	pid := g.paths["a"]
	missing := [32]byte{1}
	one := mustSubmit(t, g.c, Write{Content: small, Version: contentVersion(pid, 100, nil)})
	bare := mustSubmit(t, g.c, Write{Content: detBytes(4, 100)})
	two := mustSubmit(t, g.c, Write{Object: &missing, Version: contentVersion(pid, 101, nil)})
	if err := g.c.Flush(); err == nil {
		t.Fatal("the group committed")
	}
	for _, p := range []*Pending{one, bare, two} {
		mustWaitErr(t, p)
	}
	g.gc(t, 7*day)
	for _, id := range [][32]byte{first.ObjectID, second.ObjectID} {
		if _, err := g.Get(t.Context(), id); !errors.Is(err, ErrObjectNotFound) {
			t.Errorf("Get: %v, want ErrObjectNotFound", err)
		}
	}
	if n := len(g.held); n != 0 {
		t.Errorf("%d objects still held", n)
	}
}

// Objects that never got a version are swept once no writer of this
// process holds them.
func TestGCSweepsOrphansAfterReopen(t *testing.T) {
	g := newGCStore(t)
	id := mustPut(t, g.objStore, detBytes(1, 100))
	if r := g.gc(t, day); r.Objects != 0 {
		t.Fatalf("GC swept %d objects a writer holds", r.Objects)
	}
	g.c.Close()
	g.close()
	s := openObjStore(t, g.dir, g.keys)
	r, err := s.GC(t.Context(), gcNow, day)
	if err != nil || r.Objects != 1 {
		t.Fatalf("GC after reopen = %+v, %v, want 1 object", r, err)
	}
	if _, err := s.Get(t.Context(), id); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Get: %v", err)
	}
}

// No versions row ever references an object that is not stored.
func TestCommitRefusesVersionOfMissingObject(t *testing.T) {
	g := newGCStore(t)
	pid := newPath(t, g.meta, "a")
	id := [32]byte{1}
	p := mustSubmit(t, g.c, Write{Object: &id, Version: contentVersion(pid, 1, nil)})
	if err := g.c.Flush(); err == nil {
		t.Fatal("a versions row of a missing object committed")
	}
	mustWaitErr(t, p)
	if n := versionRows(t, g.meta); n != 0 {
		t.Fatalf("%d versions rows, want 0", n)
	}
}

func TestGCRefusesBadInput(t *testing.T) {
	g := newGCStore(t)
	for _, retention := range []time.Duration{0, -day} {
		if _, err := g.GC(t.Context(), gcNow, retention); err == nil {
			t.Errorf("GC with retention %v succeeded", retention)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.GC(ctx, gcNow, day); err == nil {
		t.Error("GC with a cancelled context succeeded")
	}
}

// modelRow is one versions row of the property test.
type modelRow struct {
	path    int
	kind    int64
	content []byte // nil for a row without an object
	day     int    // days since the start
	id      int64
	obj     [32]byte
	seq     int64
}

// keptRows is the retention rule, stated row by row (spec section 5, phase 1
// section 5.8): rows in seq order, checkpoints as (seq, day) pairs.
func keptRows(rows []modelRow, corrupt map[[32]byte]bool, checkpoints [][2]int64, now, retention int) map[int64]bool {
	kept := map[int64]bool{}
	byPath := map[int][]modelRow{}
	for _, r := range rows {
		byPath[r.path] = append(byPath[r.path], r)
	}
	young := func(day int) bool { return now-day <= retention }
	for _, p := range byPath {
		last := p[len(p)-1]
		// The newest content at or before seq, and the newest one not
		// marked corrupt.
		content := func(seq int64) {
			newest := false
			for _, r := range slices.Backward(p) {
				if r.seq > seq || r.content == nil {
					continue
				}
				if !newest {
					kept[r.id], newest = true, true
				}
				if !corrupt[r.obj] {
					kept[r.id] = true
					return
				}
			}
		}
		// The newest row stays, a tombstone too (T1.5.8).
		kept[last.id] = true
		if last.kind != VersionTombstone {
			content(last.seq)
		}
		for i, r := range p {
			// Current at some moment within retention.
			if young(r.day) || i+1 < len(p) && young(p[i+1].day) {
				kept[r.id] = true
			}
			if r.kind == VersionTombstone && young(r.day) {
				content(r.seq)
			}
		}
		for _, c := range checkpoints {
			if now-int(c[1]) > 30 {
				continue
			}
			for _, r := range slices.Backward(p) {
				if r.seq <= c[0] {
					kept[r.id] = true
					content(c[0])
					break
				}
			}
		}
	}
	return kept
}

// Invariant 5 (docs/03-engineering-standards.md section 2.1): after GC, the
// newest durable version of every existing path and every in-retention
// tombstone predecessor is still restorable. Every row the retention rule
// keeps is restorable byte for byte, every other row is gone, and no object
// is left that no row needs.
func TestGCSafetyProperty(t *testing.T) {
	root := t.TempDir()
	// A few contents, so paths share objects and revert to old ones; two
	// are chunked and share chunks.
	big := detBytes(100, 5<<20)
	contents := [][]byte{[]byte(""), detBytes(1, 200), detBytes(2, 200), detBytes(3, 200),
		big, append(slices.Clone(big), 'x')}
	rapid.Check(t, func(rt *rapid.T) {
		dir, err := os.MkdirTemp(root, "gc")
		if err != nil {
			rt.Fatal(err)
		}
		defer os.RemoveAll(dir)
		must := func(err error) {
			if err != nil {
				rt.Fatal(err)
			}
		}
		meta, err := OpenMeta(t.Context(), dir)
		must(err)
		defer meta.Close()
		// One store for every round: GC runs next to the writer's holds.
		s, err := OpenObjectStore(t.Context(), meta, objPacksDir(dir), testStoreID, testKeys(1))
		must(err)
		defer s.Close()
		c := NewCommitter(s)
		defer c.Close()
		start := gcNow.Add(-1000 * day)
		at := func(d int) int64 { return start.Add(time.Duration(d) * day).UnixMilli() }
		var rows []modelRow
		var checkpoints [][2]int64
		corrupt := map[[32]byte]bool{}
		var pids [3]int64
		for i := range pids {
			pids[i], err = meta.PathID(t.Context(), fmt.Sprint("p", i), 0)
			must(err)
		}
		now, seq := 0, int64(0)
		add := func(w Write, r modelRow) {
			seq++
			r.path, r.day, r.seq = rapid.IntRange(0, len(pids)-1).Draw(rt, "path"), now, seq
			w.Version = &Version{PathID: pids[r.path], Seq: seq, Kind: r.kind, CapturedAtMS: at(now)}
			p, err := c.Submit(t.Context(), w)
			must(err)
			must(c.Flush())
			res, err := p.Wait(t.Context())
			must(err)
			r.id = res.VersionID
			if r.content != nil {
				r.obj = res.ObjectID
			}
			rows = append(rows, r)
		}
		for round := range rapid.IntRange(1, 3).Draw(rt, "rounds") {
			for range rapid.IntRange(1, 10).Draw(rt, "ops") {
				now += rapid.IntRange(0, 12).Draw(rt, "days")
				var withObject []modelRow
				for _, r := range rows {
					if r.content != nil {
						withObject = append(withObject, r)
					}
				}
				switch op := rapid.IntRange(0, 12).Draw(rt, "op"); {
				case op == 0:
					_, err := meta.db.ExecContext(t.Context(), `INSERT INTO checkpoints(seq, at_ms, reason, barrier_ok)
						VALUES (?, ?, 'manual', 1)`, seq, at(now))
					must(err)
					checkpoints = append(checkpoints, [2]int64{seq, int64(now)})
				case op <= 2:
					add(Write{}, modelRow{kind: VersionTombstone})
				case op == 3:
					add(Write{}, modelRow{kind: VersionMissed})
				case op == 4 && len(withObject) > 0: // a rename's new row
					src := rapid.SampledFrom(withObject).Draw(rt, "source")
					add(Write{Object: &src.obj}, modelRow{kind: src.kind, content: src.content})
				case op == 5 && len(withObject) > 0:
					src := rapid.SampledFrom(withObject).Draw(rt, "damaged")
					_, err := meta.db.ExecContext(t.Context(), `UPDATE objects SET corrupt = 1 WHERE id = ?`, src.obj[:])
					must(err)
					corrupt[src.obj] = true
				default:
					b := contents[rapid.IntRange(0, len(contents)-1).Draw(rt, "content")]
					kind := VersionContent
					if op == 6 {
						kind = VersionSymlink
					}
					add(Write{Content: b}, modelRow{kind: kind, content: b})
					// Content put again replaces a damaged copy.
					delete(corrupt, rows[len(rows)-1].obj)
				}
			}

			now += rapid.IntRange(0, 40).Draw(rt, "idle")
			retention := rapid.IntRange(1, 20).Draw(rt, "retention")
			_, err := s.GC(t.Context(), start.Add(time.Duration(now)*day), time.Duration(retention)*day)
			must(err)
			kept := keptRows(rows, corrupt, checkpoints, now, retention)
			rows = slices.DeleteFunc(rows, func(r modelRow) bool { return !kept[r.id] })

			var got, want []int64
			q, err := meta.db.QueryContext(t.Context(), `SELECT id FROM versions ORDER BY id`)
			must(err)
			for q.Next() {
				var id int64
				must(q.Scan(&id))
				got = append(got, id)
			}
			must(q.Err())
			q.Close()
			for _, r := range rows {
				want = append(want, r.id)
				if r.content == nil {
					continue
				}
				b, err := s.Get(t.Context(), r.obj)
				if err != nil || !bytes.Equal(b, r.content) {
					rt.Fatalf("round %d: version %d of p%d is not restorable: %v", round, r.id, r.path, err)
				}
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				rt.Fatalf("round %d (now %d, retention %d): versions %v, want %v", round, now, retention, got, want)
			}
			var needed int64
			must(meta.db.QueryRowContext(t.Context(), `WITH v AS (SELECT DISTINCT object_id id FROM versions WHERE object_id IS NOT NULL)
				SELECT count(*) FROM (SELECT id FROM v UNION SELECT chunk_id FROM chunks WHERE object_id IN (SELECT id FROM v))`).Scan(&needed))
			var objects int64
			must(meta.db.QueryRowContext(t.Context(), `SELECT count(*) FROM objects`).Scan(&objects))
			if objects != needed {
				rt.Fatalf("round %d: %d objects rows, the versions need %d", round, objects, needed)
			}
		}
	})
}

// T1.4.6 review 2 follow-up: from restore.apply's claim, before its
// restore is recorded, GC removes nothing; without the claim it does.
func TestGCRestoreClaimKeepsEverything(t *testing.T) {
	g := newGCStore(t)
	g.content(t, "a", detBytes(1, 100), ago(90))
	g.content(t, "a", detBytes(2, 100), ago(60))
	var claimed atomic.Bool
	claimed.Store(true)
	g.SetRestoreClaim(claimed.Load)
	if r := g.gc(t, 7*day); r.Versions != 0 || r.Objects != 0 || !r.Busy {
		t.Fatalf("GC with a restore claimed = %+v, want nothing removed and Busy", r)
	}
	claimed.Store(false)
	if r := g.gc(t, 7*day); r.Versions != 1 || r.Busy {
		t.Fatalf("GC once the claim ended = %+v, want 1 version expired", r)
	}
}
