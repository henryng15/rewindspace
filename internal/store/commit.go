package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Group commit limits (spike S3, docs/spikes/S3.md): a group commits when
// GroupWindow has passed since its first write or when it holds
// GroupMaxWrites writes, whichever comes first. They are variables for
// tests; NewCommitter reads them once.
var (
	GroupWindow    = 20 * time.Millisecond
	GroupMaxWrites = 256
)

// ErrCommitterClosed: Submit or Flush after Close.
var ErrCommitterClosed = errors.New("commit: closed")

// versions.kind values (docs/02-architecture.md section 4.2).
const (
	VersionContent   int64 = 0
	VersionTombstone int64 = 1
	VersionSymlink   int64 = 2
	VersionMissed    int64 = 3
)

// Version is a versions row (docs/02-architecture.md section 4.2) without
// its id, which SQLite assigns, and its object_id, which is the id of the
// write's content. The caller gives every other field.
type Version struct {
	PathID       int64 // a paths row
	Seq          int64
	Kind         int64 // VersionContent, VersionTombstone, VersionSymlink or VersionMissed
	Size         sql.NullInt64
	Mode         sql.NullInt64
	MtimeNS      sql.NullInt64
	CapturedAtMS int64
	EventID      sql.NullInt64
	ActionID     sql.NullInt64
}

// Write is one item of a group: content to store as an object and, when
// Version is set, the versions row that references it. A tombstone or a
// missed marker has no object, so its Content must be nil.
type Write struct {
	Content []byte
	Version *Version
}

// Committed is the outcome of a durable write.
type Committed struct {
	ObjectID  [32]byte // the content's id; zero for a version without an object
	VersionID int64    // the versions row id; 0 for a write without a version
}

// Committer is the group commit coordinator (P1-FR-32, T1.1.6).
type Committer struct {
	s *ObjectStore
}

// NewCommitter returns a coordinator that commits writes to s in groups.
func NewCommitter(s *ObjectStore) *Committer {
	return &Committer{s: s}
}

// Submit stages w into the current group and returns a Pending that
// reports when w is durable.
func (c *Committer) Submit(ctx context.Context, w Write) (*Pending, error) {
	return nil, errors.New("not implemented")
}

// Flush commits the current group at once.
func (c *Committer) Flush() error {
	return errors.New("not implemented")
}

// Close commits the current group and refuses later writes.
func (c *Committer) Close() error {
	return errors.New("not implemented")
}

// Pending is a submitted write waiting for its group to commit.
type Pending struct {
	done chan struct{}
	res  Committed
	err  error
}

// Wait returns when the write is durable or its group failed.
func (p *Pending) Wait(ctx context.Context) (Committed, error) {
	return Committed{}, errors.New("not implemented")
}
