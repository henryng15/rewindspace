//go:build race

package main

// raceEnabled builds the daemon under test with -race when the tests run
// with -race, so the race detector also watches the real process.
const raceEnabled = true
