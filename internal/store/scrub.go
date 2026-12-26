package store

import (
	"context"
	"time"
)

// ScrubReport is what one Scrub run did.
type ScrubReport struct {
	Packs   int // packs checked and stamped
	Objects int // objects rows of those packs that were checked
	// Corrupt lists the objects that failed verification twice; Scrub set
	// their objects.corrupt to 1.
	Corrupt []ObjectProblem
	// PackProblems lists damage to a pack itself.
	PackProblems []PackProblem
}

// Scrub is not implemented yet.
func (s *ObjectStore) Scrub(ctx context.Context, now time.Time, maxAge time.Duration) (ScrubReport, error) {
	return ScrubReport{}, nil
}
