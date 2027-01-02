package capture

import (
	"context"
	"slices"
	"testing"
	"time"
)

// T1.10.2: the periodic scan starts every max(30 s, 100 x the time of the
// last one), at most 5 min apart, measured from start to start.
func TestFullScanPacing(t *testing.T) {
	for last, want := range map[time.Duration]time.Duration{
		0:                       30 * time.Second,
		100 * time.Millisecond:  30 * time.Second,
		670 * time.Millisecond:  67 * time.Second,
		1710 * time.Millisecond: 171 * time.Second,
		4 * time.Second:         5 * time.Minute,
		10 * time.Minute:        5 * time.Minute,
	} {
		if got := FullScanDelay(last); got != want {
			t.Errorf("FullScanDelay(%v) = %v, want %v", last, got, want)
		}
	}

	// The loop waits what is left of the delay after each scan.
	took := []time.Duration{time.Second, 100 * time.Millisecond, 6 * time.Minute, time.Second}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := t0
	l := NewFullScanLoop(func() {
		now = now.Add(took[0])
		took = took[1:]
		if len(took) == 0 {
			cancel()
		}
	})
	l.now = func() time.Time { return now }
	l.After = func(d time.Duration) <-chan time.Time {
		waits = append(waits, d)
		c := make(chan time.Time, 1)
		if ctx.Err() == nil {
			c <- now
		}
		return c
	}
	l.Run(ctx)
	want := []time.Duration{30 * time.Second, 99 * time.Second, 30*time.Second - 100*time.Millisecond, 0}
	if got := waits[:min(len(waits), len(want))]; !slices.Equal(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}
}
