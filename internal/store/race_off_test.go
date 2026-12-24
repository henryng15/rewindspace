//go:build !race

package store

// raceDetector reports whether the tests run with -race, which slows the
// store about tenfold.
const raceDetector = false
