package e2e

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

// T1.10.6, spec 2.1 and section 8 on macOS (G2): young files deleted with no
// barrier first, while their second read is pending. The undo of the delete
// lists each of them as missed_version and restores the other files, whose
// second read had run.
func TestUndoDeleteDuringSecondRead(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("skipped: only macOS counts every path as exposed (G2); on a watched Linux path the first read stays")
	}
	// young is N, the young-file delay of section 8.
	const young = 2 * time.Second
	e := newEnv(t, opts{})
	old, fresh := names(10, "d/old%02d.txt"), names(10, "d/young%02d.txt")
	for i, n := range old {
		e.write(n, content("old", i))
	}
	e.settle()

	written := time.Now()
	for i, n := range fresh {
		e.write(n, content("young", i))
	}
	until(t, "a first version of each young file", func() bool {
		return !slices.ContainsFunc(fresh, func(n string) bool { return len(e.history(n).Versions) == 0 })
	}, func() string { return fmt.Sprintf("%v after the write", time.Since(written)) })
	e.command("t1106.1", "rm -rf d", func() { e.must(os.RemoveAll(e.path("d"))) })
	if took := time.Since(written); took >= young {
		t.Fatalf("the delete came %v after the write, not while every second read was pending", took)
	}

	a := e.waitAction("the delete", func(a proto.TimelineAction) bool { return a.Deleted > 0 })
	plan, end, _ := e.undo(a.ActionID)
	var want []proto.RestorePath
	for _, n := range fresh {
		want = append(want, proto.RestorePath{Path: n, Reason: "missed_version"})
	}
	if !slices.Equal(plan.NotRestorable, want) || len(end.Skipped) != 0 {
		t.Errorf("not restorable %+v, skipped %+v; want each young file as missed_version", plan.NotRestorable, end.Skipped)
	}
	e.wantFiles(old, func(i int) []byte { return content("old", i) })
	for _, n := range fresh {
		if got := e.read(n); got != nil {
			t.Errorf("%s holds %q after the undo, want it left absent", n, got)
		}
	}
}
