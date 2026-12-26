//go:build failpoint

package fault

// Crash tests of workspace.unregister with delete (T1.2.17, P1-FR-08):
// the real daemon, built with the failpoint tag, is killed just after it
// moves the workspace store to a .new-* name, before it removes it.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/proto"
)

// T1.2.17 Done when: a crash during the delete, after the rename, is
// finished at the next start on a store that is not damaged; on a damaged
// store the moved directory is left as it is.
func TestUnregisterDeleteCrash(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		name := map[bool]string{false: "store", true: "damaged store"}[damaged]
		t.Run(name, func(t *testing.T) {
			e := newRegEnv(t)
			p := startDaemon(t, e, "remove-store:"+failpoint.Crash+":1")
			root, id := purgeWorkspace(t, e)
			keep := false
			if r, err := call(t, e, proto.MethodWorkspaceUnregister, proto.WorkspaceUnregisterParams{WorkspaceID: id, KeepHistory: &keep}); err == nil {
				t.Fatalf("workspace.unregister answered %s %+v before the crash", r.Result, r.Error)
			}
			p.killed(t)
			if l := newEntries(t, e); len(l) != 1 {
				t.Fatalf("leftovers after the crash: %v, want one .new-*", l)
			}
			if _, err := os.Lstat(filepath.Join(e.dataDir(), "workspaces", id)); !os.IsNotExist(err) {
				t.Fatalf("workspace store still at its name after the crash: %v", err)
			}

			if damaged {
				if err := os.WriteFile(filepath.Join(e.dataDir(), "store.toml"), []byte("not a store file"), 0o600); err != nil {
					t.Fatal(err)
				}
				startDaemon(t, e, "")
				if l := newEntries(t, e); len(l) != 1 {
					t.Errorf("a start on a damaged store changed the leftovers: %v, want the one .new-*", l)
				}
				return
			}
			startDaemon(t, e, "")
			if l := newEntries(t, e); len(l) != 0 {
				t.Errorf("leftovers after the restart: %v", l)
			}
			if got := registerOK(t, e, root); got == id {
				t.Errorf("register after the restart gave the deleted id %s", id)
			}
		})
	}
}
