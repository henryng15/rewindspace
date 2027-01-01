//go:build !darwin

// Command s8 probes macOS filesystem and process primitives. It runs only on
// macOS; see docs/spikes/S8.md.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "s8 runs only on macOS (see .github/workflows/spike-macos-fs.yml)")
	os.Exit(2)
}
