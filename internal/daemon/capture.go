package daemon

import (
	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/store"
)

// wsCapture runs the capture of one registered workspace (T1.2.12).
type wsCapture struct {
	objs    *store.ObjectStore
	watcher *capture.Watcher
}

// stop stops the capture of every workspace, as the daemon stops.
func (r *registry) stop() {}
