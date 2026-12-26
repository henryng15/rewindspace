//go:build failpoint

package daemon

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/mounts"
)

// noKeychain refuses, so the master key goes to a file that a second
// process can read.
type noKeychain struct{}

func (noKeychain) Get(string, string) (string, error) { return "", os.ErrPermission }
func (noKeychain) Set(string, string, string) error   { return os.ErrPermission }

func fileKeyRegistry(t *testing.T, dataDir string) *registry {
	r := newRegistry(dataDir, noKeychain{}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	r.readMounts = func() ([]mounts.Mount, error) { return rootExt4, nil }
	r.procFS = fstest.MapFS{}
	return r
}

// Test (2): the daemon is killed in the middle of the ingest. The next
// start reads only what was not stored yet.
func TestIngestResumeAfterKill(t *testing.T) {
	// The files are new: without this, each would be read a second time.
	old := youngAge
	youngAge = 0
	t.Cleanup(func() { youngAge = old })
	const files = 40
	name := func(i int) string { return fmt.Sprintf("d%d/f%02d.txt", i%4, i) }

	if root := os.Getenv("RWS_INGEST_CHILD"); root != "" {
		r := fileKeyRegistry(t, os.Getenv("RWS_INGEST_DATA"))
		r.start(context.Background())
		register(t, r, root, false)
		time.Sleep(captureTimeout)
		t.Fatal("not killed")
	}
	root, data := realTemp(t), filepath.Join(realTemp(t), "data")
	for i := range files {
		writeFile(t, filepath.Join(root, name(i)), name(i))
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestIngestResumeAfterKill$", "-test.count=1")
	cmd.Env = append(os.Environ(), "RWS_INGEST_CHILD="+root, "RWS_INGEST_DATA="+data,
		failpoint.EnvVar+"=object-commit:crash:8")
	out, err := cmd.CombinedOutput()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("child was not killed: %v\n%s", err, out)
	}

	r := fileKeyRegistry(t, data)
	log := &readLog{}
	r.holdWork = func(_ context.Context, w capture.Work) {
		if w.Kind == capture.WorkRead {
			log.mu.Lock()
			log.paths = append(log.paths, w.Path)
			log.mu.Unlock()
			if !w.Ingest {
				t.Errorf("%s is not read as part of the ingest", w.Path)
			}
		}
	}
	// What the killed daemon stored.
	ids, err := os.ReadDir(filepath.Join(data, workspacesDir))
	if err != nil || len(ids) != 1 {
		t.Fatalf("workspaces = %v, %v", ids, err)
	}
	id := ids[0].Name()
	stored := map[string]bool{}
	for _, p := range captureOrder(t, r, id) {
		stored[p] = true
	}
	if len(stored) == 0 || len(stored) >= files {
		t.Fatalf("%d of %d files stored at the kill, want some", len(stored), files)
	}
	if _, err := os.Stat(filepath.Join(data, workspacesDir, id, ingestedName)); err == nil {
		t.Fatal("the killed ingest is recorded as done")
	}
	r.start(context.Background())
	t.Cleanup(r.stop)
	waitCaughtUp(t, r, id)
	for i := range files {
		p, want := name(i), 1
		if stored[p] {
			want = 0
		}
		if n := log.count(p); n != want {
			t.Errorf("%s read %d times after the restart, want %d (stored before: %v)", p, n, want, stored[p])
		}
		if rows := rowsOf(t, r, id, p); len(rows) != 1 {
			t.Errorf("%s has %d versions, want 1", p, len(rows))
		}
	}
	captureOf(r, id).refresh()
	if _, err := os.Stat(filepath.Join(data, workspacesDir, id, ingestedName)); err != nil {
		t.Errorf("no record that the ingest is done: %v", err)
	}
}
