package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/henryng15/rewindspace/internal/daemon"
	"github.com/henryng15/rewindspace/internal/doctor"
	"github.com/henryng15/rewindspace/internal/store"
)

// runDoctor prints the environment report for path (P0-FR-09), then the
// keychain and store directory checks (T1.1.7). It returns 1 when a check
// fails or finds a problem, such as a drvfs path.
func runDoctor(path string, stdout, stderr io.Writer) int {
	// Resolve symlinks first: a link in ~ may point into /mnt/c.
	abs, err := filepath.Abs(path)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		fmt.Fprintln(stderr, "rws:", err)
		return 1
	}
	items := doctor.Collect(os.DirFS("/"), abs)
	items = append(items, doctor.Keychain(store.OSKeychain{}.Probe()))
	paths, err := daemon.DefaultPaths(os.Getenv)
	if err == nil && paths.DataDir == "" {
		err = errors.New("cannot find the data directory: set HOME or XDG_DATA_HOME")
	}
	if err != nil {
		items = append(items, doctor.Item{Name: "store", Value: "unknown (" + err.Error() + ")", Problem: true})
	} else {
		items = append(items, doctor.StoreDir(paths.DataDir, os.Getuid()))
	}
	items = append(items, doctor.Integrity(context.Background(), paths.DataDir), doctor.Daemon(version, "", nil))
	if err := doctor.Write(stdout, items); err != nil {
		fmt.Fprintln(stderr, "rws:", err)
		return 1
	}
	for _, it := range items {
		if it.Problem {
			return 1
		}
	}
	return 0
}
