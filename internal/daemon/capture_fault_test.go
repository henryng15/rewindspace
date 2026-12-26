//go:build failpoint

package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/store"
)

// PR #99 review, finding 2: when the group commit of a rename fails, the
// failure is not hidden. The target, which got no version, is read again
// as new content, and the source gets its tombstone, so each path's
// latest version matches the disk.
func TestCaptureRenameCommitFails(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	writeFile(t, filepath.Join(root, "a.txt"), "moved")
	waitLatest(t, r, id, "a.txt", content("moved"))
	settle(t, r, id, root)

	// The next group commit is the rename's: the target's version and the
	// source's tombstone.
	if err := failpoint.Set("object-commit", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "a.txt"), filepath.Join(root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	vb := waitLatest(t, r, id, "b.txt", content("moved"))
	va := waitLatest(t, r, id, "a.txt", version{kind: store.VersionTombstone})
	t.Logf("versions of a.txt: %v, of b.txt: %v", va, vb)
	if n := failpoint.Hits()["object-commit"]; n < 2 {
		t.Errorf("object-commit hit %d times, want the failed commit and a later one", n)
	}
}

// A tombstone whose group commit fails, after its worker has moved on,
// still gets its gap record.
func TestCaptureTombstoneCommitFails(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	waitLatest(t, r, id, "a.txt", content("a"))
	settle(t, r, id, root)
	waitConfirmed(t, r, id) // no commit is left but the tombstone's

	if err := failpoint.Set("object-commit", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	db := metaDB(t, r, id)
	waitFor(t, "gap of the tombstone", func() bool {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM gaps WHERE scope = 'a.txt' AND reason = ?`, gapUnrecorded).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	})
}
