package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// oversizeIs reports whether the status counts n over-size files.
func oversizeIs(n int64) func(proto.WorkspaceStatusResult) bool {
	return func(res proto.WorkspaceStatusResult) bool { return res.Unprotected.Oversize == n }
}

// wantOversize waits until the status counts n over-size files, and checks
// that workspace.report lists as many.
func wantOversize(t *testing.T, r *registry, id string, n int64) {
	t.Helper()
	waitStatus(t, r, id, oversizeIs(n))
	res, rerr := r.report(context.Background(), proto.WorkspaceReportParams{WorkspaceID: id})
	if rerr != nil {
		t.Fatalf("workspace.report: %+v", rerr)
	}
	if res.Coverage == nil || res.Coverage.OversizeTotal != n {
		t.Fatalf("report coverage %+v, want %d over-size files as the status counts", res.Coverage, n)
	}
}

// sizes describes vs by kind and content size, for a message: the content
// of a large file is not printed.
func sizes(vs []version) string {
	var b strings.Builder
	for _, v := range vs {
		fmt.Fprintf(&b, "[kind %d, %d bytes]", v.kind, len(v.content))
	}
	return b.String()
}

// T1.2.23 (P1-FR-05, spec 1.1): at the default limit of 32 MiB, a 33 MiB
// file is not read and is counted as over-size, and a 31 MiB file is
// read. A file that shrinks under the limit is read again; one that grows
// over it keeps its version, with no tombstone and no new version, also
// after a restart; once it is deleted it gets its tombstone and is no
// longer counted. A barrier does not wait for it.
func TestCaptureOverSize(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	big := strings.Repeat("b", 33<<20)
	fits := strings.Repeat("f", 31<<20)
	writeFile(t, filepath.Join(root, "big.bin"), big)
	writeFile(t, filepath.Join(root, "fits.bin"), fits)
	id := register(t, r, root, false)
	waitLatest(t, r, id, "fits.bin", content(fits))
	wantOK(t, barrier(t, r, id, 10*time.Second))
	if vs := versionsOf(t, r, id, "big.bin"); len(vs) != 0 {
		t.Fatalf("versions of a 33 MiB file: %d, want none", len(vs))
	}
	wantOversize(t, r, id, 1)

	writeFile(t, filepath.Join(root, "big.bin"), "small now")
	waitLatest(t, r, id, "big.bin", content("small now"))
	wantOversize(t, r, id, 0)

	writeFile(t, filepath.Join(root, "big.bin"), strings.Repeat("c", 33<<20))
	wantOK(t, barrier(t, r, id, 10*time.Second))
	kept := []version{content("small now")}
	if vs := versionsOf(t, r, id, "big.bin"); !slices.Equal(vs, kept) {
		t.Fatalf("versions of a file grown over the limit: %s, want only the small one", sizes(vs))
	}
	wantOversize(t, r, id, 1)

	r = restart(t, r)
	settle(t, r, id, root)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	if vs := versionsOf(t, r, id, "big.bin"); !slices.Equal(vs, kept) {
		t.Fatalf("versions of the over-size file after a restart: %s, want only the small one", sizes(vs))
	}
	wantOversize(t, r, id, 1)

	if err := os.Remove(filepath.Join(root, "big.bin")); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "big.bin", version{kind: store.VersionTombstone})
	wantOversize(t, r, id, 0)
}

// T1.2.23: settings.set maxFileSizeMiB applies at once. Lowering it counts
// a stored file now over it, whose next change is not read; raising it
// reads the files that were over the old limit and fit the new one.
func TestCaptureOverSizeSetting(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	m1, m2 := strings.Repeat("1", 2<<20), strings.Repeat("2", 2<<20)
	big := strings.Repeat("b", 3<<20)
	writeFile(t, filepath.Join(root, "mid.bin"), m1)
	id := register(t, r, root, false)
	waitLatest(t, r, id, "mid.bin", content(m1))
	wantOversize(t, r, id, 0)

	mustSet(t, r, id, "maxFileSizeMiB", "1")
	wantOversize(t, r, id, 1)
	writeFile(t, filepath.Join(root, "mid.bin"), m2)
	writeFile(t, filepath.Join(root, "big.bin"), big)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	if vs := versionsOf(t, r, id, "mid.bin"); !slices.Equal(vs, []version{content(m1)}) {
		t.Fatalf("versions of mid.bin changed over a lowered limit: %d, want only the first", len(vs))
	}
	if vs := versionsOf(t, r, id, "big.bin"); len(vs) != 0 {
		t.Fatalf("versions of a 3 MiB file over a 1 MiB limit: %d, want none", len(vs))
	}
	wantOversize(t, r, id, 2)

	mustSet(t, r, id, "maxFileSizeMiB", "4")
	waitLatest(t, r, id, "mid.bin", content(m2))
	waitLatest(t, r, id, "big.bin", content(big))
	wantOversize(t, r, id, 0)
}

// T1.2.23 (owner decision of 2026-12-27, in chat): rewindspace.enabled
// false stops capture as a pause does, and the status is Unprotected with
// the cause disabled and no paused_at; a disabled gap is open while it
// lasts, also across a restart. Barriers, checkpoints and restores are
// refused with workspace_paused, and no action is recorded. true starts a
// full capture again, whose reconcile stores what changed meanwhile, and
// ends the gap.
func TestCaptureDisabled(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	for i := range 25 {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("f%d", i)), "f")
	}
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	waitLatest(t, r, id, "d/f24", content("f"))
	wantOK(t, barrier(t, r, id, 10*time.Second))
	v := queryInt(t, r, id, `SELECT max(id) FROM versions`)
	cl := newIPCClient(t, r)
	copyPlan := func(dest string) string {
		return cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindToCopy, VersionID: v, Dest: dest}).PlanID
	}
	restored := cl.applied(copyPlan("copy1"))
	pending := copyPlan("copy2")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	v = queryInt(t, r, id, `SELECT max(id) FROM versions`)

	disabled := func(res proto.WorkspaceStatusResult) bool {
		return res.State == proto.StateUnprotected && slices.Contains(causes(res), causeDisabled) && res.PausedAt == 0
	}
	mustSet(t, r, id, "enabled", "false")
	waitStatus(t, r, id, disabled)
	if gaps := gapsOf(t, r, id); !hasGap(gaps, causeDisabled, "", true) {
		t.Fatalf("gaps %+v, want an open disabled gap", gaps)
	}
	actions := queryInt(t, r, id, `SELECT count(*) FROM actions`)
	writeFile(t, filepath.Join(root, "a.txt"), "changed")
	writeFile(t, filepath.Join(root, "b.txt"), "b")
	if err := os.RemoveAll(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	for _, call := range []struct {
		method string
		params any
	}{
		{proto.MethodCheckpointBarrier, proto.CheckpointBarrierParams{WorkspaceID: id}},
		{proto.MethodCheckpointCreate, proto.CheckpointCreateParams{WorkspaceID: id, Label: "x"}},
		{proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v}},
		{proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: pending, ConflictPolicy: "skip"}},
		{proto.MethodRestoreUndo, proto.RestoreUndoParams{WorkspaceID: id, RestoreID: restored}},
	} {
		cl.fails(proto.CodeWorkspacePaused, call.method, call.params)
	}
	time.Sleep(2 * time.Second) // what a capture would have read by now
	if n := queryInt(t, r, id, `SELECT max(id) FROM versions`); n != v {
		t.Fatalf("newest version %d while disabled, want %d", n, v)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM actions`); n != actions {
		t.Fatalf("%d actions while disabled, want %d", n, actions)
	}

	r = restart(t, r)
	waitStatus(t, r, id, disabled)
	if gaps := gapsOf(t, r, id); !hasGap(gaps, causeDisabled, "", true) {
		t.Fatalf("gaps %+v after a restart, want the disabled gap still open", gaps)
	}

	mustSet(t, r, id, "enabled", "true")
	waitLatest(t, r, id, "a.txt", content("changed"))
	waitLatest(t, r, id, "b.txt", content("b"))
	waitLatest(t, r, id, "d/f0", version{kind: store.VersionTombstone})
	waitStatus(t, r, id, inState(proto.StateProtected))
	waitFor(t, "the end of the disabled gap", func() bool {
		gaps := gapsOf(t, r, id)
		return hasGap(gaps, causeDisabled, "", false) && !hasGap(gaps, causeDisabled, "", true)
	})
}

// Review of T1.2.23, nit 6: a read stops once the content passes the
// limit, so a file that grows during the read is not stored whole.
func TestLimitReader(t *testing.T) {
	l := &limitReader{r: strings.NewReader(strings.Repeat("x", 10)), left: 4}
	b, err := io.ReadAll(l)
	if !errors.Is(err, errOverSize) || len(b) > 10 {
		t.Fatalf("read %d bytes, err %v; want errOverSize", len(b), err)
	}
	l = &limitReader{r: strings.NewReader("1234"), left: 4}
	if b, err := io.ReadAll(l); err != nil || string(b) != "1234" {
		t.Fatalf("read %q, err %v; want the content at the limit", b, err)
	}
}
