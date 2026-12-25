// Package failpoint marks the durability steps of the store, so fault
// tests can crash or fail the process at each one (docs/03-engineering-
// standards.md section 2, T1.1.9).
//
// Each step calls Inject with its name right before it runs. In a build
// without the tag failpoint, Inject is an empty function that the
// compiler inlines and removes, so release builds pay nothing. With the
// tag, the environment variable RWS_FAILPOINT=<name>:<action>:<hit> arms
// one failpoint when the process starts: on its hit-th call (counted from
// 1), action crash kills the process with SIGKILL and action error makes
// Inject return an error matching ErrInjected, which the caller handles
// as the failure of the step's system call. Tests in the same process arm
// failpoints with Set.
package failpoint

import "errors"

// EnvVar is the environment variable that arms a failpoint at start.
const EnvVar = "RWS_FAILPOINT"

// ErrInjected is the error an armed failpoint with action error returns.
var ErrInjected = errors.New("failpoint: injected failure")
