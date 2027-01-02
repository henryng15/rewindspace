//go:build linux

package capture

import (
	"fmt"
	"reflect"
	"testing"
)

// TestSchedReleasesMaps is T1.5.11 (3): the maps that hold the ingest and
// its debts are released once empty, and kept while they hold entries.
func TestSchedReleasesMaps(t *testing.T) {
	h := newSched(t)
	h.w.room = 0
	st := Stat{Mode: 0o100600, Size: 1, Inode: 1}
	const n = 1000
	for i := range n {
		h.s.Ingest(fmt.Sprintf("f%d", i), IngestClean, st)
	}
	maps := func() map[string]uintptr {
		ptr := func(m any) uintptr { return reflect.ValueOf(m).Pointer() }
		return map[string]uintptr{"pending": ptr(h.s.pending), "ingest": ptr(h.s.ingest), "debts": ptr(h.s.debts)}
	}
	peak := maps()
	h.s.Stats()
	for name, p := range maps() {
		if p != peak[name] {
			t.Errorf("%s was replaced while it holds entries", name)
		}
	}
	h.w.room = -1
	h.s.Advance()
	for i := range n {
		h.s.Complete(read(fmt.Sprintf("f%d", i)), durableResult(st, int64(i+1)))
	}
	if got := h.s.Stats(); got.IngestLeft != 0 || got.Pending != 0 {
		t.Fatalf("Stats after the reads = %+v, want nothing left", got)
	}
	for name, p := range maps() {
		if p == peak[name] {
			t.Errorf("%s is empty and was not released", name)
		}
	}
	h.ledger()
	// The new maps work.
	h.s.Ingest("again", IngestClean, st)
	if got := h.s.Stats(); got.IngestLeft != 1 {
		t.Errorf("Stats after another ingest = %+v, want 1 left", got)
	}
}
