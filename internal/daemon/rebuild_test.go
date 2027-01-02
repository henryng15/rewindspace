package daemon

// T1.2.8 part 1: the Path State Table is rebuilt from the store at daemon
// start and the start scan compares against it.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/store"
)

// metaDB opens the database of workspace id, for reading and for changing
// what a stopped daemon left.
func metaDB(t *testing.T, r *registry, id string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// readLog counts the reads of each path that the workers carry out.
type readLog struct {
	mu    sync.Mutex
	paths []string
}

func (l *readLog) count(rel string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, p := range l.paths {
		if p == rel {
			n++
		}
	}
	return n
}

// startAgain starts a daemon on the data of r, which is stopped, and
// waits until its start scan and the reads it found are done, so what was
// not read by then is not read.
func startAgain(t *testing.T, r *registry, id string) (*registry, *readLog) {
	t.Helper()
	log := &readLog{}
	n := newRegistry(r.dataDir, r.kc, r.log)
	n.readMounts, n.procFS = r.readMounts, r.procFS
	n.holdWork = func(_ context.Context, w capture.Work) {
		if w.Kind == capture.WorkRead {
			log.mu.Lock()
			log.paths = append(log.paths, w.Path)
			log.mu.Unlock()
		}
	}
	n.start(context.Background())
	t.Cleanup(n.stop)
	waitCaughtUp(t, n, id)
	return n, log
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(captureTimeout); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s after %v", what, captureTimeout)
		}
	}
}

func waitCaughtUp(t *testing.T, r *registry, id string) {
	t.Helper()
	c := captureOf(r, id)
	if c == nil {
		t.Fatal("no capture runs")
	}
	waitFor(t, "end of the start reconcile", func() bool {
		c.refresh()
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.catchReason == ""
	})
}

// waitConfirmed waits until no latest version of the workspace is young.
func waitConfirmed(t *testing.T, r *registry, id string) {
	t.Helper()
	db := metaDB(t, r, id)
	waitFor(t, "confirmation of the young versions", func() bool {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM versions v WHERE young = 1 AND seq =
			(SELECT max(seq) FROM versions WHERE path_id = v.path_id)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 0
	})
}

// Test (6): the table rebuilt after a restart matches the stored stats, so
// an unchanged file or link is not read again and gets no row; changed and
// new files do, and a deleted one gets a tombstone (test (7)).
func TestRebuildAfterRestart(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	for _, p := range []string{"same.txt", "changed.txt", "deleted.txt", "dir/deep.txt", "file-then-dir"} {
		writeFile(t, filepath.Join(root, p), p)
	}
	if err := os.Symlink("same.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	id := register(t, r, root, false)
	for _, p := range []string{"same.txt", "changed.txt", "deleted.txt", "dir/deep.txt", "file-then-dir"} {
		waitLatest(t, r, id, p, content(p))
	}
	waitLatest(t, r, id, "link", version{kind: store.VersionSymlink, content: "same.txt"})
	waitConfirmed(t, r, id)

	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(root, "same.txt"), &st); err != nil {
		t.Fatal(err)
	}
	var ctime, inode int64
	if err := metaDB(t, r, id).QueryRow(`SELECT v.ctime_ns, v.inode FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path = 'same.txt'`).Scan(&ctime, &inode); err != nil {
		t.Fatal(err)
	}
	if ctime != st.Ctim.Nano() || inode != int64(st.Ino) {
		t.Errorf("stored ctime_ns %d inode %d, want %d %d", ctime, inode, st.Ctim.Nano(), st.Ino)
	}
	unchanged := []string{"same.txt", "dir/deep.txt", "link"}
	before := map[string][]row{}
	for _, p := range unchanged {
		before[p] = rowsOf(t, r, id, p)
	}

	r.stop()
	writeFile(t, filepath.Join(root, "changed.txt"), "changed while down")
	writeFile(t, filepath.Join(root, "new.txt"), "made while down")
	for _, p := range []string{"deleted.txt", "file-then-dir"} {
		if err := os.Remove(filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(root, "file-then-dir", "x"), "x")
	r, reads := startAgain(t, r, id)

	waitLatest(t, r, id, "changed.txt", content("changed while down"))
	waitLatest(t, r, id, "new.txt", content("made while down"))
	waitLatest(t, r, id, "deleted.txt", version{kind: store.VersionTombstone})
	waitLatest(t, r, id, "file-then-dir", version{kind: store.VersionTombstone})
	for _, p := range unchanged {
		if got := rowsOf(t, r, id, p); !slices.Equal(got, before[p]) {
			t.Errorf("%s: rows %v after the restart, want %v", p, got, before[p])
		}
		if n := reads.count(p); n != 0 {
			t.Errorf("%s was read %d times after the restart, want 0", p, n)
		}
	}
	// A second restart adds no second tombstone.
	waitConfirmed(t, r, id)
	gone := rowsOf(t, r, id, "deleted.txt")
	r.stop()
	r, _ = startAgain(t, r, id)
	if got := rowsOf(t, r, id, "deleted.txt"); !slices.Equal(got, gone) {
		t.Errorf("deleted.txt: rows %v after a second restart, want %v", got, gone)
	}
}

// A version without the full tuple (from before migration 4, a rename, a
// missed marker, a damaged row) never matches: its file is read once, and
// a file that is gone gets a tombstone.
func TestRebuildRowsWithoutStat(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	files := []string{"old.txt", "from.txt", "missed.txt", "missed-gone.txt", "damaged.txt", "damaged-gone.txt"}
	for _, p := range files {
		writeFile(t, filepath.Join(root, p), p)
	}
	id := register(t, r, root, false)
	for _, p := range files {
		waitLatest(t, r, id, p, content(p))
	}
	if err := os.Rename(filepath.Join(root, "from.txt"), filepath.Join(root, "to.txt")); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "to.txt", content("from.txt"))
	waitLatest(t, r, id, "from.txt", version{kind: store.VersionTombstone})
	waitConfirmed(t, r, id)
	r.stop()

	db := metaDB(t, r, id)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const of = ` WHERE path_id = (SELECT id FROM paths WHERE rel_path = ?)`
	exec(`UPDATE versions SET ctime_ns = NULL, inode = NULL`+of, "old.txt")
	for i, p := range []string{"missed.txt", "missed-gone.txt"} {
		exec(`INSERT INTO versions(path_id, seq, kind, captured_at_ms) SELECT id, ?, 3, 0 FROM paths WHERE rel_path = ?`, 1000+i, p)
	}
	exec(`UPDATE versions SET size = 'not a number'`+of, "damaged.txt")
	exec(`UPDATE versions SET object_id = x'00'`+of, "damaged-gone.txt")
	for _, p := range []string{"missed-gone.txt", "damaged-gone.txt"} {
		if err := os.Remove(filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	counts := map[string]int{}
	rows := func(p string) int {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM versions`+of, p).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	read := []string{"old.txt", "to.txt", "missed.txt", "damaged.txt"}
	for _, p := range read {
		counts[p] = rows(p)
	}

	r, reads := startAgain(t, r, id)
	for _, p := range read {
		if n, got := reads.count(p), rows(p); n != 1 || got != counts[p]+1 {
			t.Errorf("%s: %d reads and %d rows after the restart, want 1 read and %d rows", p, n, got, counts[p]+1)
		}
	}
	// The damaged row of damaged-gone.txt has no readable object, so its
	// versions are read from the rows.
	for _, p := range []string{"missed-gone.txt", "damaged-gone.txt"} {
		waitFor(t, "tombstone of "+p, func() bool {
			var kind int64
			if err := db.QueryRow(`SELECT kind FROM versions`+of+` ORDER BY seq DESC LIMIT 1`, p).Scan(&kind); err != nil {
				t.Fatal(err)
			}
			return kind == store.VersionTombstone
		})
	}
	waitConfirmed(t, r, id)
	r.stop()
	_, reads = startAgain(t, r, id)
	for _, p := range read {
		if n := reads.count(p); n != 0 {
			t.Errorf("%s was read %d times after a second restart, want 0", p, n)
		}
	}
}

// What the scope took out while the daemon was down is not deleted: a path
// now excluded keeps its latest version also when its file is gone.
func TestRebuildScopeChangedWhileDown(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "out/a.txt"), "a")
	writeFile(t, filepath.Join(root, "in.txt"), "in")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "out/a.txt", content("a"))
	waitLatest(t, r, id, "in.txt", content("in"))
	waitConfirmed(t, r, id)
	before := rowsOf(t, r, id, "out/a.txt")
	r.stop()
	if _, err := metaDB(t, r, id).Exec(`UPDATE workspace SET exclude = '["out/"]'`); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	r, _ = startAgain(t, r, id)
	settle(t, r, id, root)
	if got := rowsOf(t, r, id, "out/a.txt"); !slices.Equal(got, before) {
		t.Errorf("out/a.txt: rows %v, want %v", got, before)
	}
}

// Issue #114: a second read that finds the same content clears the young
// mark, so the file is not read again after a restart.
func TestRebuildYoungMarkCleared(t *testing.T) {
	old := youngAge
	youngAge = time.Hour // every read is young, however slow the machine
	t.Cleanup(func() { youngAge = old })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	waitConfirmed(t, r, id)
	before := rowsOf(t, r, id, "a.txt")
	r.stop()
	youngAge = old
	_, reads := startAgain(t, r, id)
	if got := rowsOf(t, r, id, "a.txt"); !slices.Equal(got, before) || reads.count("a.txt") != 0 {
		t.Errorf("after the restart: rows %v, %d reads; want %v and no read", got, reads.count("a.txt"), before)
	}
}

// Test (9) and the make-up read of a second read lost by a restart (owner
// decision on PR #113): a write in place that changes no stat, made after
// the young first read and before the second one, with the daemon stopped
// in between. A store into a shared mapping whose page is already writable
// is such a write. With same content instead, the make-up read adds no row.
func TestRebuildMakesUpSecondRead(t *testing.T) {
	for _, final := range []string{"final!", "first!"} {
		t.Run(final, func(t *testing.T) {
			old := youngAge
			youngAge = time.Hour
			t.Cleanup(func() { youngAge = old })
			r := testRegistry(t, rootExt4)
			// The second read waits for the stop.
			r.holdWork = func(ctx context.Context, w capture.Work) {
				if w.Recheck {
					<-ctx.Done()
				}
			}
			root := realTemp(t)
			name := filepath.Join(root, "a.txt")
			writeFile(t, name, "start!")
			f, err := os.OpenFile(name, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			m, err := syscall.Mmap(int(f.Fd()), 0, 6, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Munmap(m)
			copy(m, "first!") // faults the page and sets the times
			time.Sleep(20 * time.Millisecond)
			id := register(t, r, root, false)
			waitLatest(t, r, id, "a.txt", content("first!"))
			before := rowsOf(t, r, id, "a.txt")
			r.stop()

			var st, after unix.Stat_t
			if err := unix.Lstat(name, &st); err != nil {
				t.Fatal(err)
			}
			copy(m, final)
			if err := unix.Lstat(name, &after); err != nil {
				t.Fatal(err)
			}
			if after.Ctim != st.Ctim || after.Mtim != st.Mtim {
				t.Skip("the store into the mapping changed the times: the page was written back")
			}
			youngAge = old
			time.Sleep(capture.RecheckDelay) // the file is no longer young

			r, reads := startAgain(t, r, id)
			if n := reads.count("a.txt"); n != 1 {
				t.Errorf("a.txt was read %d times after the restart, want 1", n)
			}
			waitLatest(t, r, id, "a.txt", content(final))
			waitConfirmed(t, r, id)
			got := rowsOf(t, r, id, "a.txt")
			if want := len(before) + map[bool]int{true: 1}[final != "first!"]; len(got) != want {
				t.Errorf("a.txt has %d rows, want %d: %v", len(got), want, got)
			}
			r.stop()
			_, reads = startAgain(t, r, id)
			if n := reads.count("a.txt"); n != 0 {
				t.Errorf("a.txt was read %d times after a second restart, want 0", n)
			}
		})
	}
}

// The rebuild of a large table: 100k paths with 3 versions each. The time
// is logged.
func TestRebuild100k(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	ctx := context.Background()
	dir := t.TempDir()
	m, err := store.OpenMeta(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, store.MetaFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const n = 100_000
	if _, err := db.Exec(`
		WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM i WHERE i < ?1)
		INSERT INTO paths(id, rel_path, first_seen_seq)
		SELECT i, printf('pkg%03d/sub%02d/file%06d.go', i%500, i%20, i), i FROM i`, n); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO objects(id, kind, plain_len) VALUES (zeroblob(32), 0, 1);
		WITH v(v) AS (VALUES (0), (1), (2))
		INSERT INTO versions(path_id, seq, kind, object_id, size, mode, mtime_ns, ctime_ns, inode, captured_at_ms)
		SELECT p.id, v.v * 1000000 + p.id, 0, zeroblob(32), 1, 33188, 1, 1, p.id, 0 FROM paths p, v`); err != nil {
		t.Fatal(err)
	}
	table := capture.NewTable()
	start := time.Now()
	if _, err := rebuildTable(ctx, m, table, testRegistry(t, rootExt4).log); err != nil {
		t.Fatal(err)
	}
	t.Logf("rebuilt %d paths from %d versions in %v", table.Len(), 3*n, time.Since(start))
	if table.Len() != n {
		t.Errorf("table has %d entries, want %d", table.Len(), n)
	}
}

// First review of PR #120: the tombstones of files deleted while the
// daemon was down do not wait for each other's commit, so they share group
// commits and do not hold up file capture. A group here commits only when
// it holds all of them (or after a window longer than the test waits), so
// workers that each wait for their own tombstone never fill it.
func TestDeletionsShareGroupCommits(t *testing.T) {
	const n = 100
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	name := func(i int) string { return fmt.Sprintf("d/f%03d", i) }
	for i := range n {
		writeFile(t, filepath.Join(root, name(i)), "x")
	}
	id := register(t, r, root, false)
	db := metaDB(t, r, id)
	count := func(kind int64) (k int) {
		if err := db.QueryRow(`SELECT count(*) FROM versions WHERE kind = ?`, kind).Scan(&k); err != nil {
			t.Fatal(err)
		}
		return
	}
	waitFor(t, "capture", func() bool { return count(store.VersionContent) == n })
	waitConfirmed(t, r, id)
	r.stop()
	if err := os.RemoveAll(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}

	window, maxWrites := store.GroupWindow, store.GroupMaxWrites
	store.GroupWindow, store.GroupMaxWrites = 2*captureTimeout, n
	t.Cleanup(func() { store.GroupWindow, store.GroupMaxWrites = window, maxWrites })
	startAgain(t, r, id)
	waitFor(t, "tombstone of every deleted file", func() bool { return count(store.VersionTombstone) == n })
}
