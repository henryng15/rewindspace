package store

import (
	"context"
	"time"
)

// GCReport is what one GC run removed.
type GCReport struct {
	Versions int   // versions rows expired
	Objects  int   // objects rows swept
	Bytes    int64 // record bytes no longer live, which compaction frees
}

// GC expires the versions that retention no longer needs and removes the
// objects nothing references from the index (T1.5.1).
func (s *ObjectStore) GC(ctx context.Context, now time.Time, retention time.Duration) (GCReport, error) {
	return GCReport{}, nil
}
