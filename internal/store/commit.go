package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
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
// write's content. The caller gives every other field; PathID must name a
// paths row.
type Version struct {
	PathID int64
	// Rel, when PathID is 0, is the workspace-relative path whose paths
	// row the group's transaction finds, or inserts with first_seen_seq
	// Seq: a write of a new path then takes no transaction of its own.
	Rel     string
	Seq     int64
	Kind    int64 // VersionContent, VersionTombstone, VersionSymlink or VersionMissed
	Size    sql.NullInt64
	Mode    sql.NullInt64
	MtimeNS sql.NullInt64
	// CtimeNS and Inode complete the stat tuple the content was read
	// with; they are NULL where no stat was taken (a marker, a rename).
	CtimeNS, Inode sql.NullInt64
	// Young marks a content version whose read was young (its file
	// changed just before it): a later read that finds the same content
	// clears it with Write.Confirm.
	Young        bool
	CapturedAtMS int64
	EventID      sql.NullInt64
	ActionID     sql.NullInt64
	// NoEvent: no event of its own reported the change (versions.no_event,
	// store.Change.NoEvent).
	NoEvent bool
	// RestoreID is the restore whose pre-restore copy or own write the
	// version is (T1.4.5): 0 for a copy whose restore is not recorded
	// yet, NULL for any other version.
	RestoreID sql.NullInt64
}

// Write is one item of a group: Content to store as an object (Put) and,
// when Version is set, the versions row that references it. A tombstone
// or a missed marker has no object (object_id NULL), so its Content must
// be empty.
type Write struct {
	Content []byte
	Version *Version
	// Confirm, when set, is the id of a young versions row whose content
	// a later read found unchanged: the group's transaction clears its
	// mark. The write has nothing else.
	Confirm int64
	// Object, when set, is the id of an object stored already, by
	// ObjectStore.PutReader for content read as a stream (T1.2.12): the
	// versions row references it and nothing is staged. Content must then
	// be empty and Version a content or symlink version.
	Object *[32]byte
}

// hasObject reports whether w stores Content as an object, and refuses a
// write that the versions kinds do not allow.
func (w Write) hasObject() (bool, error) {
	if w.Confirm != 0 {
		if len(w.Content) > 0 || w.Version != nil || w.Object != nil {
			return false, errors.New("commit: a write that confirms a version has nothing else")
		}
		return false, nil
	}
	if w.Object != nil {
		switch {
		case len(w.Content) > 0:
			return false, fmt.Errorf("commit: a write of a stored object has no content, but %d bytes were given", len(w.Content))
		case w.Version == nil:
			return false, errors.New("commit: a write of a stored object needs its versions row")
		case w.Version.Kind != VersionContent && w.Version.Kind != VersionSymlink:
			return false, fmt.Errorf("commit: a version of kind %d has no object", w.Version.Kind)
		}
		return true, nil
	}
	if w.Version == nil {
		return true, nil
	}
	switch w.Version.Kind {
	case VersionContent, VersionSymlink:
		return true, nil
	case VersionTombstone, VersionMissed:
		if len(w.Content) > 0 {
			return false, fmt.Errorf("commit: a version of kind %d has no object, but %d bytes of content were given", w.Version.Kind, len(w.Content))
		}
		return false, nil
	}
	return false, fmt.Errorf("commit: unknown version kind %d", w.Version.Kind)
}

// Committed is the outcome of a durable write.
type Committed struct {
	ObjectID  [32]byte // the content's id; zero for a version without an object
	VersionID int64    // the versions row id; 0 for a write without a version
	PathID    int64    // the paths row id of the version; 0 for a write without a version
}

// Committer is the group commit coordinator of one object store (P1-FR-32,
// docs/phases/phase-1-workspace-protection.md section 5.5). Writes join
// the current group; the group commits when GroupWindow has passed since
// its first write, when it holds GroupMaxWrites writes, or at Flush or
// Close, whichever comes first.
//
// Submit stages a write at once: its records are appended to the open
// pack, without a sync. A group commits in the order of spec section 3:
// every pack its records went to is fsynced once, then one SQLite
// transaction inserts the objects, chunks and packs rows and the versions
// rows of all its writes. Only then does each write's Pending report it
// durable (L3, spec section 2). If the sync or the transaction fails,
// every write of the group gets the error and none of its rows is
// committed, so no row references bytes that were not synced; the
// appended records stay unreferenced, like those of a failed Put, and
// later groups are not affected. A failed sync also breaks the pack writer
// for good, as for Put.
//
// A COMMIT that returns an error may still have committed; its writes are
// reported failed. Submitting such a write again is safe: its content is a
// dedup hit, and its versions row, keyed by UNIQUE(path_id, seq), is not
// inserted twice; the retry reports the id of the row already there. A
// row with the same path and seq but other fields fails its group.
//
// It shares the pack writer and the stage and commit steps with
// ObjectStore.Put, and Put calls may run alongside it. It is safe for
// concurrent use; writes are staged and groups committed one at a time.
// Close it before the object store.
type Committer struct {
	s         *ObjectStore
	window    time.Duration
	maxWrites int

	mu      sync.Mutex
	b       batch      // the current group's records and rows
	waiting []*Pending // the current group's writes
	timer   *time.Timer
	gen     uint64 // counts groups, so a stale timer never commits a newer one
	closed  bool

	// afterFunc starts a group's window timer; tests replace it to fire a
	// stale timer on purpose.
	afterFunc func(time.Duration, func()) *time.Timer
}

// NewCommitter returns a coordinator that commits writes to s in groups,
// with the limits GroupWindow and GroupMaxWrites have now. It starts no
// goroutine: a group commits in the Submit that fills it, in Flush or
// Close, or in a timer when its window ends.
func NewCommitter(s *ObjectStore) *Committer {
	return &Committer{s: s, window: GroupWindow, maxWrites: max(GroupMaxWrites, 1), afterFunc: time.AfterFunc}
}

// Submit stages w into the current group and returns a Pending that
// reports when w is durable. When it returns, w's content has been
// appended to the pack (or found already stored), so the caller may reuse
// w.Content. An error from Submit concerns w alone: nothing of it joins
// the group, and the group's other writes are not affected. The Submit
// that fills a group commits it before it returns. ctx bounds the staging
// only; the group commits whatever the callers' contexts do.
func (c *Committer) Submit(ctx context.Context, w Write) (*Pending, error) {
	hasObj, err := w.hasObject()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var id [32]byte
	switch {
	case w.Object != nil:
		id = *w.Object
	case hasObj:
		id = c.s.objectID(w.Content)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrCommitterClosed
	}
	p := &Pending{done: make(chan struct{}), res: Committed{ObjectID: id}, version: -1}
	if hasObj && w.Object == nil {
		c.s.mu.Lock()
		err := c.s.stage(ctx, &c.b, id, w.Content, w.Version == nil)
		c.s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if w.Version == nil && !c.b.ids[id] {
			// Already durable, and no row to add: nothing to wait for,
			// so no group failure releases the caller's hold.
			c.b.kept = c.b.kept[:len(c.b.kept)-1]
			close(p.done)
			return p, nil
		}
	}
	if w.Confirm != 0 {
		c.b.confirms = append(c.b.confirms, w.Confirm)
	}
	if w.Version != nil {
		p.version = len(c.b.versions)
		c.b.versions = append(c.b.versions, batchVersion{v: *w.Version, obj: id, hasObj: hasObj})
	}
	c.waiting = append(c.waiting, p)
	switch {
	case len(c.waiting) >= c.maxWrites:
		_ = c.commitLocked() // the error goes to every Pending of the group
	case len(c.waiting) == 1:
		gen := c.gen
		c.timer = c.afterFunc(c.window, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.gen == gen {
				_ = c.commitLocked()
			}
		})
	}
	return p, nil
}

// Flush commits the current group at once, without waiting for its
// window, and returns its error (nil when nothing was pending). A barrier
// or a shutdown uses it (spec section 2.2, phase 1 section 5.5).
func (c *Committer) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrCommitterClosed
	}
	return c.commitLocked()
}

// Close commits the current group, like Flush, and refuses later writes
// with ErrCommitterClosed. Closing again does nothing.
func (c *Committer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.commitLocked()
}

// commitLocked commits the current group, reports the outcome to each of
// its writes and starts a new group. The caller holds c.mu.
func (c *Committer) commitLocked() error {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.gen++
	if len(c.waiting) == 0 {
		return nil
	}
	// The group's context: no one caller's cancellation may fail the
	// other writes.
	c.s.mu.Lock()
	err := c.s.commit(context.Background(), &c.b)
	c.s.mu.Unlock()
	for _, p := range c.waiting {
		switch {
		case err != nil:
			p.err = err
		case p.version >= 0:
			p.res.VersionID = c.b.versions[p.version].rowID
			p.res.PathID = c.b.versions[p.version].v.PathID
		}
		close(p.done)
	}
	c.b, c.waiting = batch{}, nil
	return err
}

// Pending is a submitted write waiting for its group to commit.
type Pending struct {
	done    chan struct{}
	res     Committed
	err     error
	version int // index of its row in the group's versions; -1 for none
}

// Wait returns when the write is durable, with its object and version
// ids, or when its group failed, with the group's error. A ctx that ends
// first returns ctx.Err(); the write still commits or fails with its
// group, and Wait may be called again.
func (p *Pending) Wait(ctx context.Context) (Committed, error) {
	select {
	case <-p.done:
	default:
		select {
		case <-p.done:
		case <-ctx.Done():
			return Committed{}, ctx.Err()
		}
	}
	if p.err != nil {
		return Committed{}, p.err
	}
	return p.res, nil
}
