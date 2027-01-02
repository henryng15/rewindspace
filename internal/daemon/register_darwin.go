package daemon

import "github.com/henryng15/rewindspace/internal/mounts"

func readMountTable() ([]mounts.Mount, error) { return mounts.Table() }
