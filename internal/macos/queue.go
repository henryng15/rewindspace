package macos

// queue holds the records between the FSEvents callback and Read. It never
// blocks the writer.
type queue struct{}

func newQueue(max int) *queue { panic("not implemented") }

// put appends r, or marks the loss when the queue is full.
func (q *queue) put(r Record) { panic("not implemented") }

// read blocks until there are records, and returns all of them.
func (q *queue) read() ([]Record, error) { panic("not implemented") }

func (q *queue) close() { panic("not implemented") }
