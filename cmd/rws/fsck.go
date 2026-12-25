package main

import (
	"fmt"
	"io"
)

// runFsck checks every workspace store (T1.2.13 part 2, P1-FR-36).
func runFsck(reindex bool, stdout, stderr io.Writer) int {
	fmt.Fprintln(stderr, "rws: fsck: not implemented")
	return 1
}
