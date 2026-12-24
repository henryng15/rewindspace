//go:build failpoint

package failpoint

import "errors"

// Enabled reports whether failpoints are compiled in (build tag failpoint).
const Enabled = true

// Actions of an armed failpoint.
const (
	Crash = "crash" // kill the process with SIGKILL
	Error = "error" // return an error matching ErrInjected
)

// Set arms failpoint name: its hit-th call from now on, counted from 1,
// takes action (Crash or Error). Later calls pass. It resets the counts.
func Set(name, action string, hit int) error { return errors.New("not implemented") }

// Reset disarms every failpoint and clears the counts.
func Reset() {}

// Hits returns how many times each failpoint was called since the last
// Set or Reset.
func Hits() map[string]int { return nil }

// Inject counts a call of failpoint name and takes its action when this
// is the armed hit.
func Inject(name string) error { return nil }
