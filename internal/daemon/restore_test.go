package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// T1.4.3: daemon start resumes a restore a crash interrupted, does not
// resume a failed one, and removes the temporary files of both (spec
// sections 4.1 and 4.3 steps 5 and 6).
func TestDaemonStartRecoversRestores(t *testing.T) {
	r, id, root := idle(t, "d")
	ctx := context.Background()
	meta, err := store.OpenExistingMeta(ctx, filepath.Join(r.dataDir, workspacesDir, id))
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	j := &restore.MetaJournal{Meta: meta}
	begin := func(rel string) int64 {
		// The delete of a file that is gone already: done at once.
		plan := restore.Plan{Items: []restore.Item{{Path: rel, Expected: restore.State{Object: [32]byte{1}}}}}
		rid, err := j.Begin(ctx, plan, restore.PolicySkip, []restore.Snapshot{{State: restore.State{Absent: true}}})
		if err != nil {
			t.Fatal(err)
		}
		return rid
	}
	applying, failed := begin("gone"), begin("d/x")
	if err := j.Failed(ctx, failed, &restore.BatchError{End: 1}); err != nil {
		t.Fatal(err)
	}
	temps := []string{fmt.Sprintf(".gone.rws-tmp-%d", applying), fmt.Sprintf("d/.x.rws-tmp-%d", failed)}
	for _, p := range temps {
		writeFile(t, filepath.Join(root, p), "left by a crash")
	}
	restart(t, r)
	for rid, want := range map[int64]store.RestoreState{applying: store.RestoreCommitted, failed: store.RestoreFailed} {
		if rec, err := j.Load(ctx, rid); err != nil || rec.State != want {
			t.Errorf("restore %d: state %v, %v, want %v", rid, rec.State, err, want)
		}
	}
	for _, p := range temps {
		if _, err := os.Lstat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Errorf("%s left: %v", p, err)
		}
	}
}

// lockedBuffer is a log sink that the daemon goroutines and the test share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// T1.4.3 review: daemon start logs each item an automatic resume or
// rollback skipped, with its path and reason, and logs as an error an
// applying restore whose record cannot be read, which stays applying.
func TestDaemonStartLogsRestoreRecovery(t *testing.T) {
	r, id, root := idle(t, "d")
	ctx := context.Background()
	meta, err := store.OpenExistingMeta(ctx, filepath.Join(r.dataDir, workspacesDir, id))
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	j := &restore.MetaJournal{Meta: meta}
	// The checkpoint found no file; one is there now: a conflict.
	writeFile(t, filepath.Join(root, "busy"), "mine")
	plan := restore.Plan{Items: []restore.Item{{Path: "busy", Expected: restore.State{Object: [32]byte{1}}}}}
	skipped, err := j.Begin(ctx, plan, restore.PolicySkip, []restore.Snapshot{{State: restore.State{Absent: true}}})
	if err != nil {
		t.Fatal(err)
	}
	bad, err := meta.AddRestore(ctx, []byte{0}, 1)
	if err != nil {
		t.Fatal(err)
	}
	r.stop()
	var buf lockedBuffer
	n := newRegistry(r.dataDir, r.kc, slog.New(slog.NewJSONHandler(&buf, nil)))
	n.readMounts, n.procFS = r.readMounts, r.procFS
	n.start(ctx)
	t.Cleanup(n.stop)
	var item, unreadable bool
	sc := bufio.NewScanner(strings.NewReader(buf.String()))
	for sc.Scan() {
		var l map[string]any
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		rid, _ := l["restore_id"].(float64)
		switch {
		case int64(rid) == skipped && l["path"] == "busy" && l["reason"] == "conflict" && l["outcome"] == "skipped":
			item = true
		case int64(rid) == bad && l["level"] == "ERROR":
			unreadable = true
		}
	}
	if !item || !unreadable {
		t.Errorf("skipped item logged %v, unreadable record logged as an error %v; log:\n%s", item, unreadable, buf.String())
	}
	if rec, err := j.Load(ctx, skipped); err != nil || rec.State != store.RestoreCommitted {
		t.Errorf("restore %d: %v, %v", skipped, rec.State, err)
	}
	if got, ok, err := meta.ApplyingRestore(ctx); err != nil || !ok || got != bad {
		t.Errorf("applying restore %d %v %v, want %d still applying", got, ok, err, bad)
	}
	if e := readFileOr(t, filepath.Join(root, "busy")); e != "mine" {
		t.Errorf("busy = %q", e)
	}
}

func readFileOr(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return "-"
	}
	return string(b)
}
