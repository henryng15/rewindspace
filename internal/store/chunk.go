package store

// FastCDC parameters (docs/02-architecture.md section 4.1.2).
const (
	chunkThreshold = 1 << 20
	chunkMin       = 256 << 10
	chunkAvg       = 1 << 20
	chunkMax       = 4 << 20
)

// gear is the FastCDC gear table. Stub until T1.1.5 is implemented.
var gear [256]uint64

// chunkEnds cuts content into chunks and returns the end offset of each.
// Stub until T1.1.5 is implemented: one chunk.
func chunkEnds(content []byte) []int {
	if len(content) == 0 {
		return nil
	}
	return []int{len(content)}
}
