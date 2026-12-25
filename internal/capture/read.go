// This file holds the reader (T1.2.7, spec section 8): it reads the
// content of one file for the write path and detects a torn read.

package capture

import (
	"errors"
	"io"
)

// ReadStatus says how ReadFile ended.
type ReadStatus uint8

const (
	// ReadDone is content read with an unchanged stat and stored.
	ReadDone ReadStatus = iota + 1
	// ReadChanged is a read during which the stat changed.
	ReadChanged
	// ReadVanished is a read that found the file gone or replaced.
	ReadVanished
	// ReadDenied is a read refused with EACCES or EPERM.
	ReadDenied
)

// ReadResult is what ReadFile reports.
type ReadResult struct {
	Status ReadStatus
	Stat   Stat
	ID     [32]byte
	Err    error
}

// ReadFile reads the file rel below root. Not implemented yet.
func ReadFile(root, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	return ReadResult{}, errors.New("capture: ReadFile not implemented")
}
