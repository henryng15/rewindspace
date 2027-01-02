package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// T1.10.7: the daemon turns off the materialization of dataless files when
// it starts (on Linux the call does nothing).
func TestMaterializeOff(t *testing.T) {
	// Short: a socket path has a low limit.
	dir, err := os.MkdirTemp("", "rws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	defer func(old func() error) { materializeOff = old }(materializeOff)
	var calls int
	materializeOff = func() error { calls++; return nil }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := Paths{StateDir: filepath.Join(dir, "state"), LogDir: filepath.Join(dir, "logs"), DataDir: filepath.Join(dir, "data")}
	if err := Run(ctx, p, "test"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("Run turned off materialization %d times, want 1", calls)
	}
}
