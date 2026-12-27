package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// report is workspace.report over the socket.
func (cl *ipcClient) report(id string) proto.WorkspaceReportResult {
	cl.t.Helper()
	var res proto.WorkspaceReportResult
	cl.must(proto.MethodWorkspaceReport, proto.WorkspaceReportParams{WorkspaceID: id}, &res)
	return res
}

// waitReport asks workspace.report until ok holds.
func waitReport(t *testing.T, cl *ipcClient, id string, what string, ok func(proto.WorkspaceReportResult) bool) proto.WorkspaceReportResult {
	t.Helper()
	deadline := time.Now().Add(captureTimeout)
	for {
		res := cl.report(id)
		if ok(res) {
			return res
		}
		if time.Now().After(deadline) {
			t.Fatalf("report never had %s: %+v, coverage %+v", what, res, res.Coverage)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func protectedIs(n int64) func(proto.WorkspaceReportResult) bool {
	return func(res proto.WorkspaceReportResult) bool {
		return res.Coverage != nil && res.Coverage.Protected != nil && *res.Coverage.Protected == n
	}
}

// T1.5.9: the report of a workspace with an excluded folder, a secret
// file, a file over the size limit and a symlink counts each where it
// belongs; a change not read yet is in scope and not protected; the gaps
// are those of the last 7 days, newest first; the last durable time is the
// newest version's.
func TestWorkspaceReport(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	writeFile(t, filepath.Join(root, "src/b.txt"), "b")
	writeFile(t, filepath.Join(root, ".env"), "SECRET=1")
	writeFile(t, filepath.Join(root, "build/out.o"), "obj")
	writeFile(t, filepath.Join(root, "big.bin"), strings.Repeat("x", 2<<20))
	if err := os.Symlink("a.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	id := register(t, r, root, false)
	mustSet(t, r, id, "exclude", `["build/"]`)
	mustSet(t, r, id, "maxFileSizeMiB", "1")
	waitLatest(t, r, id, "a.txt", content("a"))
	waitLatest(t, r, id, "src/b.txt", content("b"))
	wantOK(t, barrier(t, r, id, 10*time.Second))

	c := captureOf(r, id)
	now := time.Now()
	recent := now.Add(-3 * 24 * time.Hour).UnixMilli()
	if _, err := c.meta.OpenGap(context.Background(), recent, recent+1000, "src", "overflow"); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-8 * 24 * time.Hour).UnixMilli()
	if _, err := c.meta.OpenGap(context.Background(), old, old+1000, "", "overflow"); err != nil {
		t.Fatal(err)
	}

	cl := newIPCClient(t, r)
	res := waitReport(t, cl, id, "3 files protected", protectedIs(3))
	cov := res.Coverage
	if cov.InScope != 3 || cov.Partial || cov.MaxFileBytes != 1<<20 {
		t.Errorf("coverage %+v, want 3 files in scope (a.txt, src/b.txt, link), not partial, a limit of 1 MiB", cov)
	}
	wantExcluded := []proto.ReportExclusion{
		{Class: "excluded_secret", Rule: ".env", Files: 1},
		{Class: "excluded_user", Rule: "build/", Folders: 1},
	}
	if !slices.Equal(cov.Excluded, wantExcluded) {
		t.Errorf("excluded %+v, want %+v", cov.Excluded, wantExcluded)
	}
	if !slices.Equal(cov.Oversize, []proto.ReportFile{{Path: "big.bin", Size: 2 << 20}}) || cov.OversizeTotal != 1 {
		t.Errorf("oversize %+v of %d, want big.bin of 2 MiB", cov.Oversize, cov.OversizeTotal)
	}
	if len(cov.Unwatched) != 0 || cov.Unwatched == nil || cov.UnwatchedTotal != 0 {
		t.Errorf("unwatched %v of %d, want an empty list", cov.Unwatched, cov.UnwatchedTotal)
	}
	if last := queryInt(t, r, id, `SELECT captured_at_ms FROM versions ORDER BY id DESC LIMIT 1`); res.LastDurableMS != last || last == 0 {
		t.Errorf("last_durable_ms %d, want %d, the newest version's", res.LastDurableMS, last)
	}
	if !slices.ContainsFunc(res.Gaps, func(g proto.ReportGap) bool {
		return g == proto.ReportGap{FromMS: recent, ToMS: recent + 1000, Scope: "src", Reason: "overflow"}
	}) {
		t.Errorf("gaps %+v, want the overflow gap of 3 days ago", res.Gaps)
	}
	if slices.ContainsFunc(res.Gaps, func(g proto.ReportGap) bool { return g.FromMS == old }) {
		t.Errorf("gaps %+v hold the gap of 8 days ago", res.Gaps)
	}
	if res.GapsTotal != int64(len(res.Gaps)) || !slices.IsSortedFunc(res.Gaps, func(a, b proto.ReportGap) int {
		return int(b.FromMS - a.FromMS)
	}) {
		t.Errorf("gaps %+v of %d, want all of them, newest first", res.Gaps, res.GapsTotal)
	}

	// A change not read yet: a.txt is in scope and not protected.
	release := make(chan struct{})
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Path == "a.txt" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	writeFile(t, filepath.Join(root, "a.txt"), "changed")
	res = waitReport(t, cl, id, "2 files protected", protectedIs(2))
	if res.Coverage.InScope != 3 {
		t.Errorf("in_scope %d while a.txt is not read, want 3", res.Coverage.InScope)
	}
	close(release)
	waitLatest(t, r, id, "a.txt", content("changed"))
	waitReport(t, cl, id, "3 files protected again", protectedIs(3))
}

// T1.5.9: while paused the report has the coverage without a protected
// count, as nothing is read; on a workspace unregistered with its history
// kept (T1.2.17 group A) it has no coverage, and its open unregistered gap
// and last durable time.
func TestWorkspaceReportPausedAndKept(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	cl := newIPCClient(t, r)
	waitReport(t, cl, id, "1 file protected", protectedIs(1))

	cl.must(proto.MethodWorkspacePause, proto.WorkspacePauseParams{WorkspaceID: id}, nil)
	res := cl.report(id)
	if res.Coverage == nil || res.Coverage.Protected != nil || res.Coverage.InScope != 1 {
		t.Fatalf("paused report coverage %+v, want 1 file in scope and no protected count", res.Coverage)
	}
	cl.must(proto.MethodWorkspaceResume, proto.WorkspaceResumeParams{WorkspaceID: id}, nil)

	mustUnregister(t, r, id, true)
	res = cl.report(id)
	if res.Coverage != nil {
		t.Errorf("kept history report coverage %+v, want none", res.Coverage)
	}
	if res.LastDurableMS == 0 {
		t.Error("kept history report has no last durable time")
	}
	if !slices.ContainsFunc(res.Gaps, func(g proto.ReportGap) bool { return g.Reason == "unregistered" && g.ToMS == 0 }) {
		t.Errorf("kept history gaps %+v, want the open unregistered gap", res.Gaps)
	}
}

// T1.5.9: a folder without a watch is listed.
func TestWorkspaceReportUnwatched(t *testing.T) {
	unwatchedChild(t, "TestWorkspaceReportUnwatched", "RWS_REPORT_UNWATCHED", func(t *testing.T, root string) {
		r := testRegistry(t, rootExt4)
		id := register(t, r, root, false)
		waitLatest(t, r, id, "u/seed", content("seed"))
		cl := newIPCClient(t, r)
		res := waitReport(t, cl, id, "u/seed protected", protectedIs(1))
		if !slices.Equal(res.Coverage.Unwatched, []string{"u"}) || res.Coverage.UnwatchedTotal != 1 || res.Coverage.InScope != 1 {
			t.Errorf("coverage %+v, want u unwatched and u/seed in scope", res.Coverage)
		}
	})
}

// T1.5.9: the walk stops at its budget, and the report says its counts
// are lower bounds.
func TestWorkspaceReportBudget(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	old := reportBudget
	reportBudget = -time.Second
	t.Cleanup(func() { reportBudget = old })
	res := newIPCClient(t, r).report(id)
	if res.Coverage == nil || !res.Coverage.Partial || res.Coverage.InScope != 0 {
		t.Fatalf("coverage %+v, want partial with nothing counted", res.Coverage)
	}
}

// T1.5.9: a malformed or unknown workspace_id gets -32602 from each of the
// three methods.
func TestReportStorageRefuses(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	cl := newIPCClient(t, r)
	for _, ws := range []string{"", "nope", "0123456789abcdef0123456789abcdef", strings.ToUpper(id)} {
		cl.fails(proto.CodeInvalidParams, proto.MethodWorkspaceReport, proto.WorkspaceReportParams{WorkspaceID: ws})
		cl.fails(proto.CodeInvalidParams, proto.MethodStorageUsage, proto.StorageUsageParams{WorkspaceID: ws})
		cl.fails(proto.CodeInvalidParams, proto.MethodStorageGC, proto.StorageGCParams{WorkspaceID: ws})
	}
}

// BenchmarkReportWalk100k is the walk of workspace.report over 100k files
// in 1000 folders, each with an entry in the Path State Table: the cost
// of a report on a 100k-path workspace (T1.5.9).
func BenchmarkReportWalk100k(b *testing.B) {
	root := b.TempDir()
	table := capture.NewTable()
	for d := range 1000 {
		dir := filepath.Join(root, "pkg", "d"+strconv.Itoa(d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := range 100 {
			rel := "pkg/d" + strconv.Itoa(d) + "/f" + strconv.Itoa(f) + ".go"
			p := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.WriteFile(p, []byte("package x\n"), 0o644); err != nil {
				b.Fatal(err)
			}
			info, err := os.Lstat(p)
			if err != nil {
				b.Fatal(err)
			}
			st := statFromInfo(info)
			if err := table.Upsert(rel, func(e *capture.Entry) {
				e.Stat, e.Version, e.State = st, 1, capture.PathClean
			}); err != nil {
				b.Fatal(err)
			}
		}
	}
	scope, err := capture.NewScope(os.DirFS(root), nil, false, true)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		w := walkReport(root, scope, true, 32<<20, table, time.Minute)
		if w.inScope != 100_000 || w.protected != 100_000 || w.partial {
			b.Fatalf("walk counted %d in scope, %d protected, partial %v", w.inScope, w.protected, w.partial)
		}
	}
}

// Review of T1.5.9, finding S3: with rewindspace.protectGitDir false, the
// root .git/ folder is counted as excluded by that setting (spec 1.5), and
// nothing in it is in scope.
func TestWorkspaceReportGitDirExcluded(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	writeFile(t, filepath.Join(root, ".git/config"), "[core]")
	writeFile(t, filepath.Join(root, ".git/HEAD"), "ref: refs/heads/main")
	id := register(t, r, root, false)
	mustSet(t, r, id, "protectGitDir", "false")
	waitLatest(t, r, id, "a.txt", content("a"))
	cl := newIPCClient(t, r)
	want := []proto.ReportExclusion{{Class: "excluded_user", Rule: protectGitDirRule, Folders: 1}}
	res := waitReport(t, cl, id, ".git/ excluded by the setting", func(res proto.WorkspaceReportResult) bool {
		return res.Coverage != nil && slices.Equal(res.Coverage.Excluded, want)
	})
	if res.Coverage.InScope != 1 {
		t.Errorf("in_scope %d, want 1 (a.txt), nothing of .git/", res.Coverage.InScope)
	}
}

// Review of T1.5.9, finding S3: closed gaps the capture could not store
// yet are merged into the gap list and counted in gaps_total, when they
// ended within the last 7 days.
func TestWorkspaceReportBacklogGaps(t *testing.T) {
	onlyExplicitRefresh(t) // no refresh stores the backlog during the test
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	stored := queryInt(t, r, id, `SELECT count(*) FROM gaps`)
	c := captureOf(r, id)
	now := time.Now()
	recent := store.Gap{FromMS: now.Add(-time.Hour).UnixMilli(), ToMS: now.Add(-time.Hour).UnixMilli() + 1000, Scope: "lib", Reason: "overflow"}
	old := store.Gap{FromMS: now.Add(-9 * 24 * time.Hour).UnixMilli(), ToMS: now.Add(-8 * 24 * time.Hour).UnixMilli(), Reason: "overflow"}
	c.status.mu.Lock()
	c.status.backlog = append(c.status.backlog, old, recent)
	c.status.mu.Unlock()

	res := newIPCClient(t, r).report(id)
	want := proto.ReportGap{FromMS: recent.FromMS, ToMS: recent.ToMS, Scope: "lib", Reason: "overflow"}
	if !slices.Contains(res.Gaps, want) {
		t.Errorf("gaps %+v, want the gap not stored yet", res.Gaps)
	}
	if slices.ContainsFunc(res.Gaps, func(g proto.ReportGap) bool { return g.FromMS == old.FromMS }) {
		t.Errorf("gaps %+v hold the gap not stored yet that ended 8 days ago", res.Gaps)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM gaps`); n != stored {
		t.Fatalf("%d gaps stored during the test, want %d: the backlog was stored", n, stored)
	}
	if res.GapsTotal != int64(len(res.Gaps)) || !slices.ContainsFunc(res.Gaps, func(g proto.ReportGap) bool { return g == want }) {
		t.Errorf("gaps_total %d for %d gaps, want every gap counted once", res.GapsTotal, len(res.Gaps))
	}
}
