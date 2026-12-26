//go:build failpoint

package fault

// Crash and error tests of history.purge (T1.6.3, P1-FR-83): the real
// daemon, built with the failpoint tag, is killed or fails just before and
// just after it swaps the history of a workspace for an empty one. After
// the restart the workspace has either its old history or the empty one,
// never neither, it keeps its id, and no leftover stays on disk.

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// call sends one request on a new connection. It returns an error when
// the connection ends without a reply.
func call(t *testing.T, e regEnv, method string, params any) (regReply, error) {
	t.Helper()
	c, err := net.Dial("unix", e.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return regReply{}, err
	}
	var r regReply
	if err := json.Unmarshal(line, &r); err != nil {
		t.Fatalf("reply %q: %v", line, err)
	}
	return r, nil
}

// versionCount is the number of versions of rel in workspace id; -1 while
// the database cannot be read.
func versionCount(t *testing.T, e regEnv, id, rel string) int {
	t.Helper()
	p := filepath.Join(e.dataDir(), "workspaces", id, store.MetaFileName)
	db, err := sql.Open("sqlite", "file:"+p+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	err = db.QueryRow(`SELECT count(*) FROM versions v JOIN paths p ON p.id = v.path_id WHERE p.rel_path = ?`, rel).Scan(&n)
	if err != nil {
		return -1
	}
	return n
}

// waitVersions waits until rel has at least n versions.
func waitVersions(t *testing.T, e regEnv, id, rel string, n int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for versionCount(t, e, id, rel) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s has %d versions after 15 s, want %d", rel, versionCount(t, e, id, rel), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// purgeWorkspace registers a root with a captured file, gone.txt, that is
// then deleted, so its versions are history the disk no longer has. It
// returns the root and the workspace id.
func purgeWorkspace(t *testing.T, e regEnv) (string, string) {
	t.Helper()
	root := regWorkspace(t)
	for _, name := range []string{"gone.txt", "keep.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	id := registerOK(t, e, root)
	waitVersions(t, e, id, "gone.txt", 1)
	waitVersions(t, e, id, "keep.txt", 1)
	if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	waitVersions(t, e, id, "gone.txt", 2) // its tombstone
	return root, id
}

// purgeCall asks for a token for workspace id and purges with it.
func purgeCall(t *testing.T, e regEnv, id string) (regReply, error) {
	t.Helper()
	r, err := call(t, e, proto.MethodHistoryPurgePrepare, proto.HistoryPurgePrepareParams{WorkspaceID: id})
	if err != nil || r.Error != nil {
		t.Fatalf("history.purge.prepare: %v %+v", err, r.Error)
	}
	var res proto.HistoryPurgePrepareResult
	if err := json.Unmarshal(r.Result, &res); err != nil || res.ConfirmToken == "" {
		t.Fatalf("history.purge.prepare result %s: %v", r.Result, err)
	}
	return call(t, e, proto.MethodHistoryPurge, proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: res.ConfirmToken})
}

// newEntries lists the .new-* entries of workspaces/.
func newEntries(t *testing.T, e regEnv) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(e.dataDir(), "workspaces", ".new-*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// T1.6.3 Done when: a crash before the swap leaves the old history, a
// crash after it the empty one; either way the next start removes the
// leftover, the root keeps its id and its files are captured.
func TestPurgeCrash(t *testing.T) {
	for _, tc := range []struct {
		failpoint string
		kept      bool // the old history is still there after the restart
	}{
		{"purge-swap", true},
		{"purge-remove", false},
	} {
		t.Run(tc.failpoint, func(t *testing.T) {
			e := newRegEnv(t)
			p := startDaemon(t, e, tc.failpoint+":"+failpoint.Crash+":1")
			root, id := purgeWorkspace(t, e)
			if r, err := purgeCall(t, e, id); err == nil {
				t.Fatalf("history.purge answered %s %+v before the crash", r.Result, r.Error)
			}
			p.killed(t)
			if l := newEntries(t, e); len(l) != 1 {
				t.Fatalf("leftovers after the crash: %v, want one .new-*", l)
			}

			startDaemon(t, e, "")
			if l := newEntries(t, e); len(l) != 0 {
				t.Errorf("leftovers after the restart: %v", l)
			}
			if got := registerOK(t, e, root); got != id {
				t.Fatalf("register after the restart gave %s, want %s", got, id)
			}
			if kept := versionCount(t, e, id, "gone.txt") > 0; kept != tc.kept {
				t.Errorf("old history kept: %v, want %v", kept, tc.kept)
			}
			waitVersions(t, e, id, "keep.txt", 1)
		})
	}
}

// T1.6.3 Done when: a purge that fails before the swap deletes nothing,
// leaves nothing behind, and the folder stays protected.
func TestPurgeErrorBeforeSwap(t *testing.T) {
	e := newRegEnv(t)
	startDaemon(t, e, "purge-swap:"+failpoint.Error+":1")
	root, id := purgeWorkspace(t, e)
	r, err := purgeCall(t, e, id)
	if err != nil || r.Error == nil || r.Error.Code != proto.CodeInternalError {
		t.Fatalf("history.purge with a failing swap: %v %s %+v, want error %d", err, r.Result, r.Error, proto.CodeInternalError)
	}
	if versionCount(t, e, id, "gone.txt") < 2 {
		t.Error("a failed purge deleted history")
	}
	if l := newEntries(t, e); len(l) != 0 {
		t.Errorf("leftovers after a failed purge: %v", l)
	}
	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitVersions(t, e, id, "new.txt", 1)
	if strings.Contains(r.Error.Message, "still on disk") {
		t.Errorf("a purge that deleted nothing says history is still on disk: %s", r.Error.Message)
	}
}
