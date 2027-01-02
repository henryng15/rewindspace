package macos

import "sync"

// queue holds the records between the FSEvents callback and Read. It never
// blocks the writer: a record that does not fit is dropped and the loss is
// marked at that place in the queue.
type queue struct {
	mu      sync.Mutex
	ready   sync.Cond // records, a loss or close
	records []Record
	max     int
	lost    bool
	closed  bool
}

func newQueue(max int) *queue {
	q := &queue{max: max}
	q.ready.L = &q.mu
	return q
}

// put appends r, or marks the loss when the queue is full.
func (q *queue) put(r Record) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case q.closed:
		return
	case len(q.records) < q.max:
		q.records = append(q.records, r)
	default:
		q.lost = true
	}
	q.ready.Signal()
}

// read blocks until there are records, and returns all of them. After a loss
// the last one is a lost record (empty Path).
func (q *queue) read() ([]Record, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.records) == 0 && !q.closed {
		q.ready.Wait()
	}
	if len(q.records) == 0 {
		return nil, ErrClosed
	}
	got := q.records
	if q.lost {
		got = append(got, Record{Flags: MustScanSubDirs | UserDropped})
	}
	q.records, q.lost = nil, false
	return got, nil
}

func (q *queue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.ready.Broadcast()
}
