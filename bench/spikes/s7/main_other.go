//go:build !darwin

// Command s7 is the spike S7 probe of macOS file watching. It runs on macOS
// only. See docs/spikes/S7.md.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "s7 runs on macOS only")
	os.Exit(2)
}
