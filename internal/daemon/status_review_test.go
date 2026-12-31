package daemon

// Regression tests of the PR #105 review.

import (
	"bufio"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
	"golang.org/x/sys/unix"
)

// holder holds the work items that match, one release channel each.
func holder(r *registry, match func(capture.Work) bool) <-chan chan struct{} {
	taken := make(chan chan struct{}, 64)
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if !match(w) {
			return
		}
		release := make(chan struct{})
		taken <- release
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	return taken
}

func take(t *testing.T, taken <-chan chan struct{}) chan struct{} {
	t.Helper()
	select {
	case c := <-taken:
		return c
	case <-time.After(captureTimeout):
		t.Fatal("no work item")
		return nil
	}
}

// scansDone waits until the scans request asked for have reported.
func scansDone(t *testing.T, c *wsCapture) {
	t.Helper()
	deadline := time.Now().Add(captureTimeout)
	for {
		c.mu.Lock()
		busy := c.rescanPending || c.rescanBusy
		c.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the scan did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// onlyExplicitRefresh stops the status loop from refreshing on its own.
func onlyExplicitRefresh(t *testing.T) {
	t.Helper()
	tick, slow := statusTick, statusSlow
	statusTick, statusSlow = time.Hour, 0
	t.Cleanup(func() { statusTick, statusSlow = tick, slow })
}

// Finding 1: the workspace catches up, with its gap open, until the files
// the scan found are stored, not only until their reads are handed out.
func TestStatusCatchingUpWhileReading(t *testing.T) {
	onlyExplicitRefresh(t)
	r := testRegistry(t, rootExt4)
	taken := holder(r, func(w capture.Work) bool { return w.Kind == capture.WorkRead })
	root := realTemp(t)
	for i := range 20 {
		writeFile(t, filepath.Join(root, "f"+strconv.Itoa(i)), "x")
	}
	id := register(t, r, root, false)
	take(t, taken)
	scansDone(t, captureOf(r, id))
	res := statusOf(t, r, id)
	if res.State != proto.StateCatchingUp || res.QueueDepth != 20 {
		t.Errorf("status while the files are read = %+v, want catching_up with 20 queued", res)
	}
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "reconcile", "", true) {
		t.Errorf("gaps = %+v, want the reconcile gap open", gaps)
	}
}

// Finding 7: a file that cannot be read does not keep the workspace
// catching up; it gets a gap of its own until it is read.
func TestStatusUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	file := filepath.Join(root, "denied.txt")
	writeFile(t, file, "d")
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "read_denied", "denied.txt", true) {
		t.Errorf("gaps = %+v, want an open read_denied gap on the file", gaps)
	}
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "denied.txt", content("d"))
	waitStatus(t, r, id, func(proto.WorkspaceStatusResult) bool {
		return hasGap(gapsOf(t, r, id), "read_denied", "denied.txt", false)
	})
}

// Finding 2: a watcher that stopped is not healthy: Unprotected, with a
// gap.
func TestStatusWatcherFailed(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	id := register(t, r, realTemp(t), false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	if err := captureOf(r, id).watcher.Close(); err != nil { // its event stream ends
		t.Fatal(err)
	}
	waitStatus(t, r, id, inState(proto.StateUnprotected))
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "watcher_failed", "", true) {
		t.Errorf("gaps = %+v, want an open watcher_failed gap", gaps)
	}
}

// Finding 5 and P1-FR-18: the overflow period lasts until the scan of the
// latest overflow is done.
func TestStatusOverflow(t *testing.T) {
	onlyExplicitRefresh(t)
	r := testRegistry(t, rootExt4)
	var hold atomic.Bool
	held := holder(r, func(w capture.Work) bool { return hold.Load() && w.Kind == capture.WorkScan })
	root := realTemp(t)
	id := register(t, r, root, false)
	c := captureOf(r, id)
	scansDone(t, c)
	waitStatus(t, r, id, inState(proto.StateProtected))
	hold.Store(true) // no work is out: the next item is the overflow's scan
	overflow := capture.Event{Op: capture.OpOverflow}
	c.event(overflow)
	first := take(t, held)
	c.event(overflow)
	take(t, held) // the second scan stays held
	if res := statusOf(t, r, id); res.State != proto.StateCatchingUp {
		t.Errorf("status after an overflow = %+v, want catching_up", res)
	}
	close(first)
	// One worker is held, so this file is read by the worker of the first
	// scan, after that scan is reported.
	writeFile(t, filepath.Join(root, "after"), "a")
	waitLatest(t, r, id, "after", content("a"))
	res := statusOf(t, r, id)
	if res.State != proto.StateCatchingUp {
		t.Errorf("status after the first scan = %+v, want catching_up", res)
	}
	if gaps := gapsOf(t, r, id); !hasGap(gaps, "overflow", "", true) {
		t.Errorf("gaps = %+v, want the overflow gap open", gaps)
	}
}

// Finding 6: a reconcile that starts while the status is evaluated is not
// taken for the one that ended.
func TestStatusReconcileDuringRefresh(t *testing.T) {
	onlyExplicitRefresh(t)
	r := testRegistry(t, rootExt4)
	var during func()
	r.holdRefresh = func() {
		if f := during; f != nil {
			during = nil
			f()
		}
	}
	id := register(t, r, realTemp(t), false)
	c := captureOf(r, id)
	scansDone(t, c)
	during = func() { c.request(nil, true) }
	c.refresh()
	c.mu.Lock()
	reason := c.catchReason
	c.mu.Unlock()
	if reason != gapReconcile {
		t.Errorf("the reconcile that started during refresh is lost: reason %q", reason)
	}
}

// Finding 8: a full store disk clears when there is room again or a write
// succeeds, not on another error.
func TestStatusDiskFull(t *testing.T) {
	fastStatus(t)
	free := diskFree
	var room atomic.Int64
	diskFree = func(string) (int64, bool) { return room.Load(), true }
	t.Cleanup(func() { diskFree = free })
	r := testRegistry(t, rootExt4)
	id := register(t, r, realTemp(t), false)
	c := captureOf(r, id)
	c.noteStore(syscall.ENOSPC)
	c.noteStore(syscall.EIO)
	res := statusOf(t, r, id)
	if !slices.Contains(causes(res), "store_disk_full") {
		t.Errorf("status after another error = %+v, want store_disk_full", res)
	}
	room.Store(1 << 30)
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		return !slices.Contains(causes(res), "store_disk_full")
	})
}

// Finding 9: after a crash the downtime starts when the daemon was last
// running, not at the last captured version; also with no version at all.
func TestStatusCrashGapStartsWhenLastAlive(t *testing.T) {
	for _, withFile := range []bool{true, false} {
		t.Run("file="+strconv.FormatBool(withFile), func(t *testing.T) {
			fastStatus(t)
			r := testRegistry(t, rootExt4)
			root := realTemp(t)
			if withFile {
				writeFile(t, filepath.Join(root, "a"), "a")
			}
			start := time.Now().UnixMilli()
			id := register(t, r, root, false)
			waitStatus(t, r, id, inState(proto.StateProtected))
			if withFile {
				waitLatest(t, r, id, "a", content("a"))
			}
			r.stop()
			dir := filepath.Join(r.dataDir, workspacesDir, id)
			db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, store.MetaFileName))
			if err != nil {
				t.Fatal(err)
			}
			// The last version is three days old, and no daemon_stopped
			// gap is left, as after a crash.
			for _, q := range []string{`UPDATE versions SET captured_at_ms = captured_at_ms - 259200000`,
				`DELETE FROM gaps`} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			r2 := restart(t, r)
			gaps := gapsOf(t, r2, id)
			i := slices.IndexFunc(gaps, func(g store.Gap) bool { return g.Reason == "daemon_down" })
			if i < 0 || gaps[i].FromMS < start || gaps[i].ToMS < gaps[i].FromMS {
				t.Errorf("gaps = %+v, want a daemon_down gap from after the start", gaps)
			}
		})
	}
}

// greet returns a connection of s that said hello, and its reader.
func greet(t *testing.T, s *server) (net.Conn, *bufio.Reader) {
	t.Helper()
	c := pipeConn(t, s)
	in := bufio.NewReader(c)
	send(t, c, `{"jsonrpc":"2.0","id":1,"method":"daemon.hello","params":{"protocol":`+
		strconv.Itoa(proto.ProtocolVersion)+`,"client":"t","client_version":"0"}}`)
	if _, err := in.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	// The server marks the client greeted after the reply; a second
	// request is answered after that.
	send(t, c, `{"jsonrpc":"2.0","id":2,"method":"daemon.status"}`)
	if _, err := in.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	return c, in
}

func send(t *testing.T, c net.Conn, line string) {
	t.Helper()
	if _, err := io.WriteString(c, line+"\n"); err != nil {
		t.Fatal(err)
	}
}

func quietServer() *server {
	return newServer("test", slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
}

// notifies sends n notifications and fails when that blocks.
func notifies(t *testing.T, s *server, n int) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range n {
			s.notifyStatus(proto.StatusChangedParams{})
		}
	}()
	select {
	case <-done:
	case <-time.After(captureTimeout):
		t.Fatal("sending a notification blocked on a client that does not read")
	}
}

// Finding 4: a client that does not read its reply does not block the
// sender of a notification, which holds the registry's lock.
func TestNotifyWhileReplyBlocked(t *testing.T) {
	s := quietServer()
	c, in := greet(t, s)
	send(t, c, `{"jsonrpc":"2.0","id":3,"method":"daemon.status"}`)
	// One byte, past the empty buffer of in: the server is left writing
	// the rest of the reply.
	if _, err := c.Read(make([]byte, 1)); err != nil || in.Buffered() != 0 {
		t.Fatal(err)
	}
	notifies(t, s, 1)
}

// Finding 10: a client that does not read loses its connection, and one
// that did not say hello gets no notification.
func TestNotifyClients(t *testing.T) {
	s := quietServer()
	slow, _ := greet(t, s)
	silent := pipeConn(t, s)
	silentIn := bufio.NewReader(silent)
	send(t, silent, `{"jsonrpc":"2.0","id":1,"method":"daemon.status"}`)
	if _, err := silentIn.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	notifies(t, s, 1000)
	// A write to the slow client fails once the server closed it.
	deadline := time.Now().Add(captureTimeout)
	for {
		slow.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		_, err := io.WriteString(slow, "\n")
		if err == io.ErrClosedPipe {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slow client is still connected: %v", err)
		}
	}
	send(t, silent, `{"jsonrpc":"2.0","id":2,"method":"daemon.status"}`)
	if line, err := silentIn.ReadString('\n'); err != nil || !strings.Contains(line, `"id":2`) {
		t.Errorf("a client that did not say hello got %q, %v; want its reply", line, err)
	}
}

// Finding 10: a stored copy marked corrupt gives scrub_corrupt.
func TestStatusScrubCorrupt(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a", content("a"))
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE objects SET corrupt = 1`); err != nil {
		t.Fatal(err)
	}
	res := waitStatus(t, r, id, inState(proto.StateDegraded))
	if !slices.Equal(causes(res), []string{"scrub_corrupt"}) || res.Reasons[0].Count != 1 {
		t.Errorf("status = %+v, want scrub_corrupt of 1 copy", res)
	}
}

// A full store disk stays full while it has no free inode, whatever the
// free bytes are. A filesystem that reports no inode count has no limit.
func TestStatusDiskFullInodes(t *testing.T) {
	fastStatus(t)
	real := statfs
	var files, free atomic.Uint64
	files.Store(1 << 20)
	statfs = func(_ string, st *unix.Statfs_t) error {
		*st = unix.Statfs_t{Bsize: 4096, Blocks: 1 << 30, Bavail: 1 << 30, Files: files.Load(), Ffree: free.Load()}
		return nil
	}
	t.Cleanup(func() { statfs = real })
	r := testRegistry(t, rootExt4)
	id := register(t, r, realTemp(t), false)
	c := captureOf(r, id)
	scansDone(t, c)
	full := func(res proto.WorkspaceStatusResult) bool {
		return slices.Contains(causes(res), "store_disk_full")
	}
	for _, tc := range []struct {
		name        string
		files, free uint64
	}{{"inodes free again", 1 << 20, 1 << 19}, {"no inode count", 0, 0}} {
		files.Store(1 << 20)
		free.Store(0)
		c.noteStore(syscall.ENOSPC)
		for range 3 {
			time.Sleep(2 * statusSlow)
			if res := statusOf(t, r, id); !full(res) {
				t.Fatalf("%s: status with no free inode = %+v, want store_disk_full", tc.name, res)
			}
		}
		files.Store(tc.files)
		free.Store(tc.free)
		waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool { return !full(res) })
	}
}
