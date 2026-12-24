package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/henryng15/rewindspace/internal/doctor"
)

// runDoctor prints the environment report for path (P0-FR-09). It returns
// 1 when a check fails or finds a problem, such as a drvfs path.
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
