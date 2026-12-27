package daemon

import (
	"testing"

	"github.com/henryng15/rewindspace/internal/store"
)

// TestTimelineActionKeepsRisky checks that timeline.list and action.get
// pass on the risky mark of an action (T1.3.4, P1-FR-46).
func TestTimelineActionKeepsRisky(t *testing.T) {
	if got := timelineAction(store.TimelineAction{ID: 1, Risky: true}); !got.Risky {
		t.Fatalf("timelineAction dropped Risky: got %+v", got)
	}
	if got := timelineAction(store.TimelineAction{ID: 2}); got.Risky {
		t.Fatalf("timelineAction set Risky on a plain action: got %+v", got)
	}
}
