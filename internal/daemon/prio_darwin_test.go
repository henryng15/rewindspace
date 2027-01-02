package daemon

import "testing"

// threadPrio is not written for macOS yet (T1.10.6).
func threadPrio(t *testing.T) prio {
	t.Error("threadPrio: not implemented on darwin")
	return prio{}
}
