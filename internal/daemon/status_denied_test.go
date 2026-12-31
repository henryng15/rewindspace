package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/henryng15/rewindspace/internal/proto"
)

// The read_denied gap of an unreadable file with no version ends when the
// file is deleted or moved; under its new name it has a gap of its own
// (issue #107).
func TestStatusUnreadableFileLeaves(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	for _, tc := range []struct {
		name, old, new string // new is empty for a delete
		change         func(root string) error
	}{
		{"file rename", "denied.txt", "moved.txt", func(root string) error {
			return os.Rename(filepath.Join(root, "denied.txt"), filepath.Join(root, "moved.txt"))
		}},
		{"folder rename", "dir/denied.txt", "moved/denied.txt", func(root string) error {
			return os.Rename(filepath.Join(root, "dir"), filepath.Join(root, "moved"))
		}},
		{"delete", "denied.txt", "", func(root string) error {
			return os.Remove(filepath.Join(root, "denied.txt"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastStatus(t)
			r := testRegistry(t, rootExt4)
			root := realTemp(t)
			file := filepath.Join(root, tc.old)
			writeFile(t, file, "d")
			if err := os.Chmod(file, 0); err != nil {
				t.Fatal(err)
			}
			id := register(t, r, root, false)
			waitStatus(t, r, id, func(proto.WorkspaceStatusResult) bool {
				return hasGap(gapsOf(t, r, id), "read_denied", tc.old, true)
			})
			if err := tc.change(root); err != nil {
				t.Fatal(err)
			}
			waitStatus(t, r, id, func(proto.WorkspaceStatusResult) bool {
				gaps := gapsOf(t, r, id)
				return hasGap(gaps, "read_denied", tc.old, false) && !hasGap(gaps, "read_denied", tc.old, true) &&
					(tc.new == "" || hasGap(gaps, "read_denied", tc.new, true))
			})
		})
	}
}
