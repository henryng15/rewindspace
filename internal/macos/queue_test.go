package macos

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func mustRead(t *testing.T, q *queue) []Record {
	t.Helper()
	got, err := q.read()
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestQueueFullYieldsOverflow(t *testing.T) {
	q := newQueue(2)
	a, b := Record{Path: "/a", ID: 1}, Record{Path: "/b", ID: 2}
	q.put(a)
	q.put(b)
	q.put(Record{Path: "/c", ID: 3})
	q.put(Record{Path: "/d", ID: 4})
	lost := Record{Flags: MustScanSubDirs | UserDropped}
	if got, want := mustRead(t, q), []Record{a, b, lost}; !slices.Equal(got, want) {
		t.Fatalf("read = %+v, want %+v", got, want)
	}
	// The mark is given once, and the queue takes records again.
	q.put(a)
	if got, want := mustRead(t, q), []Record{a}; !slices.Equal(got, want) {
		t.Fatalf("read after overflow = %+v, want %+v", got, want)
	}
}

func TestQueueReadWaitsAndCloses(t *testing.T) {
	q := newQueue(4)
	got := make(chan []Record)
	go func() {
		r, _ := q.read()
		got <- r
	}()
	select {
	case r := <-got:
		t.Fatalf("read of an empty queue returned %+v", r)
	case <-time.After(20 * time.Millisecond):
	}
	q.put(Record{Path: "/a"})
	if r := <-got; len(r) != 1 || r[0].Path != "/a" {
		t.Fatalf("read = %+v", r)
	}

	// Records queued before close are still read; then ErrClosed.
	q.put(Record{Path: "/b"})
	q.close()
	q.put(Record{Path: "/late"})
	if r := mustRead(t, q); len(r) != 1 || r[0].Path != "/b" {
		t.Fatalf("read after close = %+v", r)
	}
	if _, err := q.read(); !errors.Is(err, ErrClosed) {
		t.Fatalf("read of a closed queue: %v", err)
	}
	blocked := newQueue(1)
	done := make(chan error)
	go func() {
		_, err := blocked.read()
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	blocked.close()
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("blocked read after close: %v", err)
	}
}
