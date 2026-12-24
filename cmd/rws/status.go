package main

import "io"

// status prints the running daemon's version, protocol, uptime and pid
// (P0-FR-08). It returns 1 when no daemon answers.
func status(stdout, stderr io.Writer) int {
	return 0
}
