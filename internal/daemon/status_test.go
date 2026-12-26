package daemon

// Tests of the status engine (T1.2.12 part 2, P1-FR-90).

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// One test per cause id of EXPERIENCE, status reasons.
func TestEvaluateCauses(t *testing.T) {
	dirs := []string{"a", "b"}
	items := []proto.StatusItem{{Path: "a", Detail: "tmpfs"}, {Path: "b", Detail: "drvfs"}, {Path: "c", Detail: "nfs"}, {Path: "d", Detail: "nfs"}}
	for _, tc := range []struct {
		cause string
		in    statusInput
		state string
		count int64
	}{
		{"unwatched_dirs", statusInput{unwatched: dirs}, proto.StateDegraded, 2},
		{"backpressure", statusInput{scanMode: dirs}, proto.StateDegraded, 2},
		{"capture_slow", statusInput{captureSlow: true}, proto.StateDegraded, 0},
		{"user_excluded", statusInput{excludedFolders: 2}, proto.StateProtected, 2},
		{"quota_near", statusInput{storeBytes: 90, quotaBytes: 100}, proto.StateDegraded, 0},
		{"scrub_corrupt", statusInput{corrupt: 3}, proto.StateDegraded, 3},
		{"memory_ceiling", statusInput{memoryCeiling: true}, proto.StateDegraded, 0},
		{"quota_reached", statusInput{quotaReached: 12}, proto.StateUnprotected, 12},
		{"retention_shortened", statusInput{retentionDays: 3}, proto.StateProtected, 3},
		{"key_file", statusInput{keyFile: true}, proto.StateProtected, 0},
		{"git_objects_unprotected", statusInput{gitObjects: true}, proto.StateProtected, 0},
		{"store_permissions", statusInput{storePermissions: true}, proto.StateUnprotected, 0},
		{"store_disk_full", statusInput{diskFull: true}, proto.StateUnprotected, 0},
		{"store_deleted", statusInput{storeDeleted: true}, proto.StateUnprotected, 0},
		{"store_damaged", statusInput{storeDamaged: true}, proto.StateUnprotected, 0},
		{"workspace_unreadable", statusInput{unreadableDB: true}, proto.StateProtected, 0},
		{"unsupported_subtree", statusInput{unsupported: items}, proto.StateDegraded, 4},
		{"unsupported_fs", statusInput{unsupportedFS: true}, proto.StateUnprotected, 0},
		{"unregistered", statusInput{unregistered: true}, proto.StateUnprotected, 0},
	} {
		t.Run(tc.cause, func(t *testing.T) {
			state, reasons, _ := evaluate(tc.in)
			if state != tc.state || len(reasons) != 1 || reasons[0].Cause != tc.cause || reasons[0].Count != tc.count {
				t.Errorf("evaluate = %q, %+v; want %q with %s, count %d", state, reasons, tc.state, tc.cause, tc.count)
			}
			if tc.cause == "unsupported_subtree" && len(reasons) == 1 && !slices.Equal(reasons[0].Items, items[:3]) {
				t.Errorf("items = %+v, want the first 3", reasons[0].Items)
			}
		})
	}
}

func TestEvaluateStates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    statusInput
		state string
	}{
		{"nothing", statusInput{quotaBytes: 100}, proto.StateProtected},
		{"below 90%", statusInput{storeBytes: 89, quotaBytes: 100}, proto.StateProtected},
		{"reconcile", statusInput{catchingUp: true}, proto.StateCatchingUp},
		{"degraded before catching up", statusInput{catchingUp: true, scanMode: []string{"a"}}, proto.StateDegraded},
		{"paused", statusInput{pausedAt: 5, scanMode: []string{"a"}}, proto.StatePaused},
		{"unprotected before paused", statusInput{pausedAt: 5, storeDamaged: true}, proto.StateUnprotected},
		{"root gone", statusInput{rootGone: true}, proto.StateUnprotected},
		{"no capture", statusInput{notCapturing: true}, proto.StateUnprotected},
	} {
		if state, _, _ := evaluate(tc.in); state != tc.state {
			t.Errorf("%s: state %q, want %q", tc.name, state, tc.state)
		}
	}
	_, reasons, _ := evaluate(statusInput{keyFile: true, unwatched: []string{"a"}, diskFull: true})
	var got []string
	for _, x := range reasons {
		got = append(got, x.Cause)
	}
	if want := []string{"store_disk_full", "unwatched_dirs", "key_file"}; !slices.Equal(got, want) {
		t.Errorf("reasons = %q, want worst state first %q", got, want)
	}
}

// Issue #65: a folder that is both unwatched and failing its scans is
// counted once, under backpressure, whose copy (may have missed changes,
// checked until a scan succeeds) holds for it; the unwatched copy
// (checked every 30 s) does not.
func TestEvaluateUnwatchedAndFailingCountedOnce(t *testing.T) {
	_, reasons, un := evaluate(statusInput{unwatched: []string{"denied", "other"}, scanMode: []string{"denied"}})
	want := []proto.StatusReason{{Cause: "unwatched_dirs", Count: 1}, {Cause: "backpressure", Count: 1}}
	if !reflect.DeepEqual(reasons, want) || un.UnwatchedDirs != 1 {
		t.Errorf("evaluate = %+v, %+v; want %+v and 1 unwatched folder", reasons, un, want)
	}
}

func statusOf(t *testing.T, r *registry, id string) proto.WorkspaceStatusResult {
	t.Helper()
	res, rerr := r.status(context.Background(), proto.WorkspaceStatusParams{WorkspaceID: id})
	if rerr != nil {
		t.Fatalf("workspace.status: %+v", rerr)
	}
	return res
}

func waitStatus(t *testing.T, r *registry, id string, ok func(proto.WorkspaceStatusResult) bool) proto.WorkspaceStatusResult {
	t.Helper()
	deadline := time.Now().Add(captureTimeout)
	for {
		res := statusOf(t, r, id)
		if ok(res) {
			return res
		}
		if time.Now().After(deadline) {
			t.Fatalf("status after %v: %+v", captureTimeout, res)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func inState(state string) func(proto.WorkspaceStatusResult) bool {
	return func(r proto.WorkspaceStatusResult) bool { return r.State == state }
}

func causes(res proto.WorkspaceStatusResult) []string {
	var out []string
	for _, x := range res.Reasons {
		out = append(out, x.Cause)
	}
	return out
}

func gapsOf(t *testing.T, r *registry, id string) []store.Gap {
	t.Helper()
	m, err := store.OpenExistingMeta(context.Background(), filepath.Join(r.dataDir, workspacesDir, id))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	gaps, err := m.Gaps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return gaps
}

func hasGap(gaps []store.Gap, reason, scope string, open bool) bool {
	return slices.ContainsFunc(gaps, func(g store.Gap) bool {
		return g.Reason == reason && g.Scope == scope && (g.ToMS == 0) == open && g.FromMS > 0
	})
}

func fastStatus(t *testing.T) {
	t.Helper()
	tick, slow := statusTick, statusSlow
	statusTick, statusSlow = 20*time.Millisecond, 0
	t.Cleanup(func() { statusTick, statusSlow = tick, slow })
}

// A new workspace catches up, with a reconcile gap, and is then protected.
// A restart records the time the daemon was stopped.
func TestStatusProtectedAndGaps(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	res := waitStatus(t, r, id, inState(proto.StateProtected))
	waitLatest(t, r, id, "a.txt", content("a"))
	res = waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool { return res.StoreBytes > 0 && res.QueueDepth == 0 })
	if res.QuotaBytes <= 0 || res.QuotaBytes > 5<<30 || res.GapsRecent != 1 || len(res.Reasons) != 0 || res.Reasons == nil {
		t.Errorf("status = %+v; want a quota of at most 5 GiB, 1 recent gap and empty reasons", res)
	}
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "reconcile", "", false) {
		t.Errorf("gaps = %+v, want a closed reconcile gap", gaps)
	}
	r2 := restart(t, r)
	waitStatus(t, r2, id, inState(proto.StateProtected))
	if gaps := gapsOf(t, r2, id); !hasGap(gaps, "daemon_stopped", "", false) {
		t.Errorf("gaps after a restart = %+v, want a closed daemon_stopped gap", gaps)
	}
	// After a crash no daemon_stopped gap is open: the downtime starts at
	// the last capture.
	r2.stop()
	m, err := store.OpenExistingMeta(context.Background(), filepath.Join(r2.dataDir, workspacesDir, id))
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.CloseOpenGaps(context.Background(), time.Now().UnixMilli())
	if cerr := m.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}
	r3 := restart(t, r2)
	if gaps := gapsOf(t, r3, id); !hasGap(gaps, "daemon_down", "", false) {
		t.Errorf("gaps after a crash = %+v, want a daemon_down gap", gaps)
	}
}

// Three reads that take over 1 s make capture run behind (issue #106):
// the workspace is Degraded, with a gap.
func TestStatusCaptureSlow(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	r.failPut = func(rel string) error {
		if strings.HasPrefix(rel, "slow") {
			time.Sleep(1100 * time.Millisecond)
		}
		return nil
	}
	root := realTemp(t)
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	for _, name := range []string{"slow1", "slow2", "slow3"} {
		writeFile(t, filepath.Join(root, name), name)
	}
	res := waitStatus(t, r, id, inState(proto.StateDegraded))
	if got := causes(res); !slices.Equal(got, []string{"capture_slow"}) {
		t.Errorf("causes = %q, want capture_slow", got)
	}
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "capture_slow", "", true) {
		t.Errorf("gaps = %+v, want an open capture_slow gap", gaps)
	}
}

// A refused read is reported as such, so the file adds no lag sample.
func TestReadDeniedResult(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	p := filepath.Join(root, "secret")
	writeFile(t, p, "x")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	c := r.captures[id]
	r.mu.Unlock()
	res := c.read(job{w: capture.Work{Kind: capture.WorkRead, Path: "secret"}})
	if res.Outcome != capture.OutcomeChanged || !res.Denied {
		t.Errorf("read of an unreadable file = %+v, want OutcomeChanged, denied", res)
	}
}

func TestStatusUnknownWorkspace(t *testing.T) {
	r := testRegistry(t, rootExt4)
	for _, id := range []string{"x", strings.Repeat("0", 32)} {
		_, rerr := r.status(context.Background(), proto.WorkspaceStatusParams{WorkspaceID: id})
		if rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("status of %q: %+v, want invalid params", id, rerr)
		}
	}
}

// user_excluded counts a folder excluded by rewindspace.exclude and the
// root .git/ excluded by rewindspace.protectGitDir = false (spec 1.5,
// 2.2 and 7), without changing the state.
func TestStatusUserExcluded(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	for _, f := range []string{"gen/sub/a", "src/b", ".git/HEAD", ".git/refs/heads/main"} {
		writeFile(t, filepath.Join(root, f), "x")
	}
	id := register(t, r, root, false)
	mustSet(t, r, id, "exclude", `["gen/"]`)
	mustSet(t, r, id, "protectGitDir", "false")
	res := waitStatus(t, r, id, inState(proto.StateProtected))
	want := []proto.StatusReason{{Cause: "user_excluded", Count: 2}}
	if !reflect.DeepEqual(res.Reasons, want) || res.Unprotected.Excluded != 2 {
		t.Errorf("status = %+v, want %+v and 2 excluded", res, want)
	}
}

// A folder that cannot be read is in scan mode: Degraded with cause
// backpressure and a gap on that folder, closed once a scan succeeds.
func TestStatusUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	denied := filepath.Join(root, "denied")
	writeFile(t, filepath.Join(denied, "a"), "a")
	if err := os.Chmod(denied, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(denied, 0o700) })
	id := register(t, r, root, false)
	// The unreadable folder has no watch either: it shows under
	// unwatched_dirs until its first scan fails.
	res := waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		return slices.Equal(causes(res), []string{"backpressure"})
	})
	if res.State != proto.StateDegraded || res.Reasons[0].Count != 1 {
		t.Errorf("status = %+v, want degraded with one backpressure folder", res)
	}
	waitStatus(t, r, id, func(proto.WorkspaceStatusResult) bool {
		return hasGap(gapsOf(t, r, id), "backpressure", "denied", true)
	})
	if err := os.Chmod(denied, 0o700); err != nil {
		t.Fatal(err)
	}
	// Its watch comes with the next unwatched pass, run here rather than
	// after its 30 s.
	captureOf(r, id).loop.Tick()
	waitStatus(t, r, id, inState(proto.StateProtected))
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "backpressure", "denied", false) {
		t.Errorf("gaps = %+v, want the backpressure gap closed", gaps)
	}
}

// Stored copies that failed verification, and a store.toml gone while the
// capture runs.
func TestStatusStoreCauses(t *testing.T) {
	fastStatus(t)
	// 93% of the quota set below: over 110% no content would be stored.
	measureWith(t, func(string) int64 { return 1000 })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	mustSet(t, r, id, "quotaGiB", "0.000001")
	res := waitStatus(t, r, id, inState(proto.StateDegraded))
	if got := causes(res); !slices.Equal(got, []string{"quota_near"}) || res.QuotaBytes != 1073 {
		t.Errorf("status = %+v, want quota_near with a quota of 1073 bytes", res)
	}
	if err := os.Remove(filepath.Join(r.dataDir, storeFileName)); err != nil {
		t.Fatal(err)
	}
	res = waitStatus(t, r, id, inState(proto.StateUnprotected))
	if !slices.Contains(causes(res), "store_damaged") {
		t.Errorf("causes = %q, want store_damaged", causes(res))
	}
}

// status.changed reaches a client that said hello.
func TestStatusChangedNotification(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "gen/a"), "a")
	s := newServer("test", slog.New(slog.NewTextHandler(io.Discard, nil)), r)
	c := pipeConn(t, s)
	c.SetDeadline(time.Now().Add(captureTimeout))
	lines := bufio.NewScanner(c)
	send := func(format string, args ...any) {
		t.Helper()
		if _, err := fmt.Fprintf(c, format+"\n", args...); err != nil {
			t.Fatal(err)
		}
	}
	// next returns the next line that has the given method or id.
	next := func(want string) map[string]json.RawMessage {
		t.Helper()
		for lines.Scan() {
			var m map[string]json.RawMessage
			if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
				t.Fatal(err)
			}
			if string(m["id"]) == want || string(m["method"]) == want {
				return m
			}
		}
		t.Fatalf("no line with %s: %v", want, lines.Err())
		return nil
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"daemon.hello","params":{"protocol":%d,"client":"t","client_version":"0"}}`, proto.ProtocolVersion)
	next("1")
	send(`{"jsonrpc":"2.0","id":2,"method":"workspace.register","params":{"root":%q}}`, root)
	m := next(`"status.changed"`)
	var p proto.StatusChangedParams
	if err := json.Unmarshal(m["params"], &p); err != nil || len(p.WorkspaceID) != 32 || p.State == "" {
		t.Fatalf("status.changed params %s: %v", m["params"], err)
	}
	if _, ok := m["id"]; ok {
		t.Errorf("a notification has an id: %s", m["id"])
	}
}

// Issue #65: the drain at shutdown stores the notes, and records a gap for
// those it cannot store within its bound.
func TestStopDrain(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		t.Run(fmt.Sprintf("stuck=%v", stuck), func(t *testing.T) {
			bound := drainBound
			drainBound = 500 * time.Millisecond
			t.Cleanup(func() { drainBound = bound })
			r := testRegistry(t, rootExt4)
			taken := make(chan struct{}, 8)
			r.holdWork = func(ctx context.Context, w capture.Work) {
				if w.Kind != capture.WorkRename {
					return
				}
				taken <- struct{}{}
				if stuck {
					<-ctx.Done()
				} else {
					time.Sleep(100 * time.Millisecond)
				}
			}
			root := realTemp(t)
			writeFile(t, filepath.Join(root, "a"), "a")
			id := register(t, r, root, false)
			waitLatest(t, r, id, "a", content("a"))
			if err := os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-taken:
			case <-time.After(captureTimeout):
				t.Fatal("no rename work")
			}
			start := time.Now()
			r.stop()
			if d := time.Since(start); d > captureTimeout {
				t.Fatalf("stop took %v", d)
			}
			gaps := gapsOf(t, r, id)
			lost := hasGap(gaps, "unrecorded", "a", false) && hasGap(gaps, "unrecorded", "b", false)
			if lost != stuck {
				t.Errorf("gaps = %+v; unrecorded gaps for a and b: %v, want %v", gaps, lost, stuck)
			}
		})
	}
}
