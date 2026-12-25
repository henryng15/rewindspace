//go:build !failpoint

package failpoint

// Enabled reports whether failpoints are compiled in (build tag failpoint).
const Enabled = false

// Inject does nothing without the build tag failpoint.
func Inject(string) error { return nil }
