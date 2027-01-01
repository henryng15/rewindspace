//go:build darwin && !cgo

package macos

import (
	"errors"
	"time"
)

// Stream is the FSEvents stream, which needs cgo. This build has none.
type Stream struct{}

// Open always fails: this build has no cgo.
func Open(paths []string, latency time.Duration, queueLen int) (*Stream, error) {
	return nil, errors.New("macos: FSEvents needs a build with cgo (CGO_ENABLED=1)")
}

// Read returns ErrClosed.
func (s *Stream) Read() ([]Record, error) { return nil, ErrClosed }

// Close does nothing.
func (s *Stream) Close() error { return nil }
