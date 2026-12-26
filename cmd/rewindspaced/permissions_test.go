package main

// Daemon integration test of the store permission check over the socket
// (P1-FR-81, T1.6.1). The daemon runs with umask 000 (TestMain).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

func workspaceStatus(t *testing.T, c *client, id string) proto.WorkspaceStatusResult {
	t.Helper()
	r := mustCall(t, c, proto.MethodWorkspaceStatus, proto.WorkspaceStatusParams{WorkspaceID: id})
	if r.Error != nil {
		t.Fatalf("workspace.status: %+v", r.Error)
	}
	var res proto.WorkspaceStatusResult
	if err := json.Unmarshal(r.Result, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func statusCauses(res proto.WorkspaceStatusResult) []string {
	var out []string
	for _, x := range res.Reasons {
		out = append(out, x.Cause)
	}
	return out
}

// P1-FR-81: every directory and file the daemon makes while it captures a
// workspace, under umask 000, passes the check: a restarted daemon opens
// the store. A store.toml made 0644 is refused at the next start: status
// says store_permissions and registration gets store_permissions naming
// the file, whose mode is not changed. After chmod 600 it registers again.
func TestStorePermissions(t *testing.T) {
	root := workspace(t)
	for rel, m := range map[string]os.FileMode{"a.txt": 0o644, ".git/objects/ab/cdef": 0o444} {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(rel), m); err != nil {
			t.Fatal(err)
		}
	}
	e := newEnv(t)
	p := start(t, e)
	c := dial(t, e)
	id := registerID(t, c, root, false)
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		res := workspaceStatus(t, c, id)
		if res.State == proto.StateProtected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status %+v, want protected", res)
		}
	}
	stop(t, e, p)

	p = start(t, e)
	c = dial(t, e)
	if got := registerID(t, c, root, false); got != id {
		t.Errorf("registration after a restart: id %s, want %s", got, id)
	}
	if res := workspaceStatus(t, c, id); slices.Contains(statusCauses(res), "store_permissions") {
		t.Errorf("status of a store the daemon made: %+v, want no store_permissions", res)
	}
	stop(t, e, p)

	toml := filepath.Join(e.dataDir(), "store.toml")
	if err := os.Chmod(toml, 0o644); err != nil {
		t.Fatal(err)
	}
	start(t, e)
	c = dial(t, e)
	res := workspaceStatus(t, c, id)
	if res.State != proto.StateUnprotected || !slices.Equal(statusCauses(res), []string{"store_permissions"}) {
		t.Errorf("status = %+v, want unprotected with store_permissions", res)
	}
	r := register(t, c, root, false)
	if r.Error == nil || r.Error.Code != proto.CodeStorePermissions || r.Error.Message != "store_permissions" {
		t.Fatalf("register on a store with a 0644 store.toml: %s %+v, want error %d", r.Result, r.Error, proto.CodeStorePermissions)
	}
	var d proto.StorePermissionsData
	if err := json.Unmarshal(r.Error.Data, &d); err != nil || d.Path != toml {
		t.Errorf("store_permissions data %s (%v), want the path %s", r.Error.Data, err, toml)
	}
	if got := mode(t, toml); got != 0o644 {
		t.Errorf("store.toml: mode %v, want 0644 left as it is", got)
	}

	if err := os.Chmod(toml, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := registerID(t, c, root, false); got != id {
		t.Errorf("registration after chmod 600: id %s, want %s", got, id)
	}
}
