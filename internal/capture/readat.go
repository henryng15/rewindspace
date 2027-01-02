package capture

import "io"

// ReadFileAt is ReadFile below the folder handle dir.
func ReadFileAt(dir int, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	panic("not implemented")
}

// ReadLinkAt is ReadLink below the folder handle dir.
func ReadLinkAt(dir int, rel string) (string, ReadResult, error) {
	panic("not implemented")
}
