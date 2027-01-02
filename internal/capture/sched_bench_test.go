//go:build linux

package capture

import (
	"fmt"
	"testing"
	"time"
)

// BenchmarkSchedUnstored times a read queued and dropped while 50k
// unstored paths wait and the live queue is over the high bound (issue
// #107).
func BenchmarkSchedUnstored(b *testing.B) {
	now := time.Date(2026, 12, 24, 15, 41, 55, 0, time.UTC)
	scope := &Scope{}
	s := newScheduler(b.TempDir(), scope, NewTable(), workerFunc(func(Work) bool { return false }), func() time.Time { return now })
	s.highPaths = 1 << 30 // no walk while filling
	for i := range 50_000 {
		p := fmt.Sprintf("u/f%05d", i)
		s.unstored[p] = failWrite
		s.enqueue(p, prioLive, PathDirty, time.Hour, now, 1, false, 0)
	}
	s.lowPaths, s.highPaths = 1000, 1000
	for b.Loop() {
		s.enqueue("new", prioLive, PathDirty, time.Hour, now, 1, false, 0)
		s.drop(s.pending["new"])
		s.forgive("new")
		s.table.Delete("new")
	}
}
