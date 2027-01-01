//go:build darwin && cgo

package macos

import (
	"runtime/cgo"
	"time"
)

// Stream is one FSEvents stream over one or more paths.
type Stream struct {
	handle cgo.Handle
}

// Open starts a stream on paths.
func Open(paths []string, latency time.Duration, queueLen int) (*Stream, error) {
	panic("not implemented")
}

// Read blocks until there are records and returns them.
func (s *Stream) Read() ([]Record, error) { panic("not implemented") }

// Close stops the stream.
func (s *Stream) Close() error { panic("not implemented") }
