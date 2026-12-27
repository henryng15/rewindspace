package daemon

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// isDisabled reports whether the status says protection is turned off.
func isDisabled(res proto.WorkspaceStatusResult) bool {
	return res.State == proto.StateUnprotected && slices.Contains(causes(res), causeDisabled)
}

// Review of T1.2.23, should-fix 1: turning protection off while a restore
// applies is refused as a pause is, and the restore commits.
func TestDisableRefusedDuringRestore(t *testing.T) {
	r, id, root, _, v1 := failingStore(t)
	release := make(chan struct{})
	r.holdRestore = func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	cl := newIPCClient(t, r)
	running := cl.apply(cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID, "skip")
	rerr := setSetting(r, id, "enabled", "false")
	if rerr == nil || rerr.Code != proto.CodeRestoreApplying && rerr.Code != proto.CodeRestoreInProgress {
		t.Errorf("settings.set enabled false during a restore = %+v, want restore_applying or restore_in_progress", rerr)
	}
	close(release)
	if end := cl.ended(running); end.State != proto.RestoreCommitted {
		t.Fatalf("restore ended %+v, want committed", end)
	}
	wantFile(t, filepath.Join(root, "f1"), "v1")
	if s, _ := stored(t, r, id); !s.Enabled {
		t.Error("the refused setting was stored")
	}
}

// quick fails when f takes 2 s or more: a paused or disabled capture is
// not settled, which would wait the whole drain bound (5 s) holding r.mu.
func quick(t *testing.T, what string, f func()) {
	t.Helper()
	start := time.Now()
	f()
	if d := time.Since(start); d >= 2*time.Second {
		t.Errorf("%s took %v, want well under the drain bound", what, d)
	}
}

// Review of T1.2.23, should-fix 2 and nit 10: a pause and turning
// protection off combine without waiting the drain bound. While both
// hold, the status is Unprotected with disabled; a resume
// while disabled stays disabled; enabling while paused stays paused; the
// last of the two to end makes the workspace Protected and ends both gaps.
func TestDisableAndPause(t *testing.T) {
	r, id, _ := idle(t, "d")
	quick(t, "pausing", func() { pause(t, r, id) })
	quick(t, "disabling a paused workspace", func() { mustSet(t, r, id, "enabled", "false") })
	waitStatus(t, r, id, isDisabled) // Unprotected ranks above Paused: no paused_at
	quick(t, "resuming a disabled workspace", func() { resume(t, r, id) })
	waitStatus(t, r, id, isDisabled)
	quick(t, "pausing a disabled workspace", func() { pause(t, r, id) })
	quick(t, "enabling a paused workspace", func() { mustSet(t, r, id, "enabled", "true") })
	waitStatus(t, r, id, inState(proto.StatePaused))
	resume(t, r, id)
	waitStatus(t, r, id, inState(proto.StateProtected))
	waitFor(t, "the end of the pause and disabled gaps", func() bool {
		gaps := gapsOf(t, r, id)
		return !hasGap(gaps, causeDisabled, "", true) && !hasGap(gaps, store.GapPaused, "", true) &&
			hasGap(gaps, causeDisabled, "", false) && hasGap(gaps, store.GapPaused, "", false)
	})
}

// Review of T1.2.23, should-fix 3: a maxFileSizeMiB over 1024 stored
// before the bound is applied as 1 GiB (spec 1.1).
func TestStoredMaxFileSizeClamped(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE workspace SET max_file_size_mib = 4096`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	r = restart(t, r)
	waitStatus(t, r, id, inState(proto.StateProtected))
	if got := captureOf(r, id).maxBytes.Load(); got != 1<<30 {
		t.Errorf("per-file limit %d, want 1 GiB", got)
	}
	res, rerr := r.report(context.Background(), proto.WorkspaceReportParams{WorkspaceID: id})
	if rerr != nil || res.Coverage == nil || res.Coverage.MaxFileBytes != 1<<30 {
		t.Errorf("report %+v %+v, want max_file_bytes of 1 GiB", res.Coverage, rerr)
	}
}
