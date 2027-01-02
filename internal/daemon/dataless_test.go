package daemon

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
)

// datalessFolder makes capture take the folder dir for one that is not
// downloaded.
func datalessFolder(t *testing.T, dir string) {
	t.Helper()
	var want unix.Stat_t
	if err := unix.Lstat(dir, &want); err != nil {
		t.Fatal(err)
	}
	old := capture.IsDataless
	capture.IsDataless = func(st *unix.Stat_t) bool { return st.Ino == want.Ino }
	t.Cleanup(func() { capture.IsDataless = old })
}

// T1.10.7: the access probe takes a dataless root, and a listing that the
// policy refuses, for a folder that may not be read.
func TestListDirDataless(t *testing.T) {
	root := t.TempDir()
	t.Run("flag", func(t *testing.T) {
		datalessFolder(t, root)
		if err := listDir(root); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("listDir = %v, want a permission error", err)
		}
	})
	t.Run("refused", func(t *testing.T) {
		defer func(e error, l func(*os.File, int) ([]string, error)) {
			capture.RefusedErrno, listNames = e, l
		}(capture.RefusedErrno, listNames)
		capture.RefusedErrno = unix.EDEADLK
		listNames = func(*os.File, int) ([]string, error) { return nil, unix.EDEADLK }
		if err := listDir(root); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("listDir = %v, want a permission error", err)
		}
	})
}

// T1.10.7: the registration estimate does not list a dataless folder.
func TestEstimateDataless(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "d")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "b.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	datalessFolder(t, sub)
	if est, _ := estimate(root, nil, time.Minute); est.Files != 0 || !est.Partial {
		t.Errorf("estimate = %+v, want the folder not counted", est)
	}
}
