package daemon

import (
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/store"
)

// T1.4.6 review 2, should-fix 3: a kept summary holds for its stamp until
// the workspace is dropped (GC, purge), and is read again while the
// retention cutoff crosses the action.
func TestSummaryCache(t *testing.T) {
	var c summaryCache
	now := time.Now().UnixMilli()
	st := summaryStamp{since: 5, retentionDays: 30}
	a := store.TimelineAction{ID: 7, StartedAtMS: now - 1000, EndedAtMS: now - 500}
	if _, _, ok := c.get("w", st, a); ok {
		t.Fatal("empty cache gave a summary")
	}
	_, gen, _ := c.get("w", st, a)
	c.put("w", gen, st, a, 3, st.cutoffMS(), a.StartedAtMS, a.EndedAtMS)
	if n, _, ok := c.get("w", st, a); !ok || n != 3 {
		t.Fatalf("kept summary %d, %v; want 3", n, ok)
	}
	if _, _, ok := c.get("w", summaryStamp{since: 6, retentionDays: 30}, a); ok {
		t.Fatal("a summary held for another stamp")
	}
	if _, _, ok := c.get("other", st, a); ok {
		t.Fatal("a summary held for another workspace")
	}

	// A drop between get and put keeps the stale summary out.
	_, gen, _ = c.get("w", st, a)
	c.drop("w")
	if _, _, ok := c.get("w", st, a); ok {
		t.Fatal("a summary held after a drop")
	}
	c.put("w", gen, st, a, 9, st.cutoffMS(), a.StartedAtMS, a.EndedAtMS)
	if _, _, ok := c.get("w", st, a); ok {
		t.Fatal("a put from before the drop was kept")
	}
	_, gen, _ = c.get("w", st, a)
	c.put("w", gen, st, a, 4, st.cutoffMS(), a.StartedAtMS, a.EndedAtMS)
	if n, _, ok := c.get("w", st, a); !ok || n != 4 {
		t.Fatalf("summary after the drop %d, %v; want 4", n, ok)
	}

	// The cutoff passed the action's start but was before its end when
	// the summary was made: read again. Once made with the cutoff past
	// its end, it holds.
	old := store.TimelineAction{ID: 8, StartedAtMS: st.cutoffMS() - 1000, EndedAtMS: st.cutoffMS() + 60_000}
	c.put("w", gen, st, old, 1, st.cutoffMS(), old.StartedAtMS, old.EndedAtMS)
	if _, _, ok := c.get("w", st, old); ok {
		t.Fatal("a summary held while the cutoff crosses the action")
	}
	past := store.TimelineAction{ID: 9, StartedAtMS: st.cutoffMS() - 2000, EndedAtMS: st.cutoffMS() - 1000}
	c.put("w", gen, st, past, 2, st.cutoffMS(), past.StartedAtMS, past.EndedAtMS)
	if n, _, ok := c.get("w", st, past); !ok || n != 2 {
		t.Fatalf("summary of an action past the cutoff %d, %v; want 2", n, ok)
	}

	// T1.3.8 review, should-fix 2: the summary of an action taken while
	// paused, made before its resumed_seq was set, is computed again once
	// it is (the missed_version check).
	paused := store.TimelineAction{ID: 10, StartedAtMS: now, EndedAtMS: now, PausedRow: true}
	c.put("w", gen, st, paused, 5, st.cutoffMS(), 0, 0)
	if n, _, ok := c.get("w", st, paused); !ok || n != 5 {
		t.Fatalf("summary of a paused action %d, %v; want 5", n, ok)
	}
	paused.ResumedSeq = 21
	if _, _, ok := c.get("w", st, paused); ok {
		t.Fatal("a summary made before the resume held after it")
	}
}

// T1.4.6 review 3, nit 3: the rule compares the retention cutoff with the
// capture times of the action's versions, which come after its change
// times: a summary made while the cutoff lies between the action's end
// and its last capture is computed again.
func TestSummaryCacheCaptureTimes(t *testing.T) {
	var c summaryCache
	st := summaryStamp{since: 5, retentionDays: 30}
	cut := st.cutoffMS()
	// Changed before the cutoff, captured after it (capture lag).
	a := store.TimelineAction{ID: 1, StartedAtMS: cut - 5000, EndedAtMS: cut - 4000}
	_, gen, _ := c.get("w", st, a)
	c.put("w", gen, st, a, 2, cut, cut-3000, cut+60_000)
	if _, _, ok := c.get("w", st, a); ok {
		t.Fatal("a summary held while the cutoff lies within the action's capture times")
	}
	// Captured wholly before the cutoff when made: it holds.
	b := store.TimelineAction{ID: 2, StartedAtMS: cut - 5000, EndedAtMS: cut - 4000}
	c.put("w", gen, st, b, 3, cut, cut-3500, cut-3000)
	if n, _, ok := c.get("w", st, b); !ok || n != 3 {
		t.Fatalf("summary of an action captured before the cutoff %d, %v; want 3", n, ok)
	}
}
