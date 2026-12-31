package daemon

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Issue #107: a refresh writes the read_denied gaps of all files in one
// transaction, and so does a stop. A trigger refuses the row of one file:
// written one by one, the rows of the other files would still be stored.
func TestStatusDeniedGapsOneTransaction(t *testing.T) {
	r, id, _ := deniedWorkspace(t, "a", "b", "c")
	db := metaDB(t, r, id)
	execSQL(t, db, `CREATE TRIGGER refuse_b BEFORE INSERT ON gaps WHEN NEW.scope = 'b'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	statusOf(t, r, id)
	if n := queryInt(t, r, id, `SELECT count(*) FROM gaps WHERE reason = 'read_denied'`); n != 0 {
		t.Errorf("%d read_denied gaps stored by the refresh that failed, want 0: they are not written in one transaction", n)
	}
	execSQL(t, db, `DROP TRIGGER refuse_b`)
	statusOf(t, r, id)
	const open = `SELECT count(*) FROM gaps WHERE reason = 'read_denied' AND to_ms IS NULL`
	if n := queryInt(t, r, id, open); n != 3 {
		t.Fatalf("%d open read_denied gaps, want 3", n)
	}

	execSQL(t, db, `CREATE TRIGGER refuse_b BEFORE UPDATE ON gaps WHEN OLD.scope = 'b'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	r.stop()
	if n := queryInt(t, r, id, open); n != 3 {
		t.Errorf("%d read_denied gaps open after the stop that failed, want 3: they are not ended in one transaction", n)
	}
	execSQL(t, db, `DROP TRIGGER refuse_b`)
}

// deniedWorkspace registers a workspace in which the files of names cannot
// be read, and returns once every one of them was refused. Only explicit
// calls refresh the status, so no gap of theirs is recorded yet.
func deniedWorkspace(t *testing.T, names ...string) (r *registry, id, root string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	onlyExplicitRefresh(t)
	r = testRegistry(t, rootExt4)
	root = realTemp(t)
	writeFile(t, filepath.Join(root, "ready"), "x")
	id = register(t, r, root, false)
	waitLatest(t, r, id, "ready", content("x"))
	for _, p := range names {
		if err := os.WriteFile(filepath.Join(root, p), []byte("x"), 0); err != nil {
			t.Fatal(err)
		}
	}
	waitRefused(t, captureOf(r, id), len(names))
	return r, id, root
}

// waitRefused waits until the capture has n refused files.
func waitRefused(t *testing.T, c *wsCapture, n int) {
	t.Helper()
	deadline := time.Now().Add(captureTimeout)
	for len(c.sched.DeniedSince()) != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d files refused, want %d", len(c.sched.DeniedSince()), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func execSQL(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}
