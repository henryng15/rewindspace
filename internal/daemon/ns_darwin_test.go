package daemon

// macOS has no user or mount namespaces: the tests that need them skip.

import "testing"

const noNamespaces = "needs Linux user and mount namespaces"

func runInUserNS(t *testing.T, _, _, _ string) { t.Skip(noNamespaces) }

func runInMountNS(t *testing.T, _, _, _ string) { t.Skip(noNamespaces) }

func mountTmpfs(t *testing.T, _ string) { t.Skip(noNamespaces) }

func bindMount(t *testing.T, _, _ string) { t.Skip(noNamespaces) }

func umount(t *testing.T, _ string) { t.Skip(noNamespaces) }
