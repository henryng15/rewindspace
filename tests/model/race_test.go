//go:build race

package model

// raceEnabled says the test runs with the race detector, so the daemon
// it starts is built with it too.
const raceEnabled = true
