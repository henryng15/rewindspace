package store

import (
	"context"
	"errors"
)

// CompactReport is what one Compact run did.
type CompactReport struct {
	Packs int   // pack files retired and removed
	Kept  int   // packs due for compaction that were kept, to lose nothing
	Moved int   // objects whose record was copied into another pack
	Lost  int   // corrupt objects left without a record
	Bytes int64 // size of the removed pack files
}

// Compact rewrites the live records of mostly dead and damaged packs.
func (s *ObjectStore) Compact(ctx context.Context) (CompactReport, error) {
	return CompactReport{}, errors.New("compact: not implemented")
}
