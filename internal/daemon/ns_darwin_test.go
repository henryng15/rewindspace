package daemon

// macOS has no user or mount namespaces: the tests that need them skip.

import "testing"

const noNamespaces = "needs Linux user and mount namespaces"

// skipNoNamespaces is a variable so that staticcheck does not see that the
// stubs below never return, and report the values set before them as unused
// (SA4006).
var skipNoNamespaces = func(t *testing.T) {
	t.Helper()
	t.Skip(noNamespaces)
}

func runInUserNS(t *testing.T, _, _, _ string) { skipNoNamespaces(t) }

func runInMountNS(t *testing.T, _, _, _ string) { skipNoNamespaces(t) }

func mountTmpfs(t *testing.T, _ string) { skipNoNamespaces(t) }

func bindMount(t *testing.T, _, _ string) { skipNoNamespaces(t) }

func umount(t *testing.T, _ string) { skipNoNamespaces(t) }
