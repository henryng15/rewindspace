//go:build failpoint

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/henryng15/rewindspace/internal/capture"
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

	// The next group commit is the rename's: the target's version alone,
	// as the source's tombstone follows it once it is stored.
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

// Review of the rename-away fix, nit 4: when the source's tombstone fails
// to commit after the rename was stored, no content is lost (b.txt has
// it), the source keeps its content as latest version, and the failure
// gets its gap record; the tombstone is not retried (spec section 8).
func TestCaptureRenameTombstoneFails(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r := testRegistry(t, rootExt4)
	var armed atomic.Bool
	r.holdWork = func(_ context.Context, w capture.Work) {
		// The tombstone's commit is the next one once its worker takes it.
		if w.Kind == capture.WorkTombstone && w.Path == "a.txt" && armed.CompareAndSwap(true, false) {
			if err := failpoint.Set("object-commit", failpoint.Error, 1); err != nil {
				t.Error(err)
			}
		}
	}
	root := realTemp(t)
	id := register(t, r, root, false)
	writeFile(t, filepath.Join(root, "a.txt"), "moved")
	waitLatest(t, r, id, "a.txt", content("moved"))
	settle(t, r, id, root)
	waitConfirmed(t, r, id)

	armed.Store(true)
	if err := os.Rename(filepath.Join(root, "a.txt"), filepath.Join(root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "b.txt", content("moved"))
	db := metaDB(t, r, id)
	waitFor(t, "gap of the tombstone", func() bool {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM gaps WHERE scope = 'a.txt' AND reason = ?`, gapUnrecorded).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	})
	if vs := versionsOf(t, r, id, "a.txt"); !slices.Equal(vs, []version{content("moved")}) {
		t.Errorf("versions of a.txt: %v, want its content only", vs)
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
