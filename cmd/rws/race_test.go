//go:build race

package main

// raceEnabled builds the binaries under test with -race when the tests run
// with -race, so the race detector also watches the real processes.
const raceEnabled = true
