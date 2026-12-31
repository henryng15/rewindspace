package daemon

// The pre-restore checkpoint (T1.4.4, spec section 4.3 step 1, phase 1
// section 5.7.8): before a restore changes anything, the current state of
// each of its paths is stored as a version, and a checkpoint row keeps
// those versions from GC once the restore is over, so Undo restore can
// put them back.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// preRestoreReason is the checkpoints.reason of a pre-restore checkpoint.
const preRestoreReason = "pre_restore"

// errSnapshotPaused: while paused the daemon reads no workspace content.
var errSnapshotPaused = errors.New("pre-restore checkpoint: the workspace is paused")

// snapshotTries is how many times a path that changes while it is read is
// read again before it is skipped as unstable.
const snapshotTries = 5

// Snapshot takes the pre-restore checkpoint of a restore of the workspace.
// It stores what is at each path now, with its mode and mtime, as a new
// version, and then a checkpoint whose seq comes right after those
// versions, so GC keeps them as the state at that checkpoint (section 5.8
// step 3). The seqs are taken before any path is read: a change made
// after a read is captured with a higher seq, so the newest version of a
// path is never older than its copy. A path that cannot be captured gets
// a reason and nothing is stored for it: a secret file not opted in or an
// excluded one, a file over the size limit, a file the quota policy
// refuses (quota_reached), a full store disk, a path in an unsupported
// subtree (unsupported_filesystem), a folder or another file
// type, a file that cannot be read or keeps changing. Any other error of
// the store takes no checkpoint.
func (c *wsCapture) Snapshot(ctx context.Context, paths []string) ([]restore.Snapshot, error) {
	if c.refusedAt() > 0 {
		return nil, errSnapshotPaused
	}
	if len(paths) == 0 {
		return nil, nil
	}
	last := c.seq.Add(int64(len(paths)) + 1)
	first := last - int64(len(paths))
	out := make([]restore.Snapshot, len(paths))
	type stored struct {
		i int
		p *store.Pending
	}
	var pending []stored
	var held [][32]byte
	defer func() {
		for _, id := range held {
			c.objs.Release(id)
		}
	}()
	settings, err := c.meta.Settings(ctx)
	if err != nil {
		return nil, fmt.Errorf("pre-restore checkpoint: %w", err)
	}
	scope, maxSize := c.currentScope(), settings.MaxFileSizeMiB<<20
	for i, rel := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s, w, err := c.snapshotOne(ctx, scope, maxSize, rel, &held)
		if err != nil {
			return nil, fmt.Errorf("pre-restore checkpoint: %s: %w", rel, err)
		}
		out[i] = s
		if w.Version == nil {
			continue
		}
		w.Version.Seq = first + int64(i)
		// The restore has no id yet: its Begin claims the copy (T1.4.5).
		w.Version.RestoreID = sql.NullInt64{Valid: true}
		p, err := c.submit(rel, w)
		if err == nil {
			pending = append(pending, stored{i, p})
		} else if !c.storeFull(err, &out[i]) {
			return nil, fmt.Errorf("pre-restore checkpoint: %s: %w", rel, err)
		}
	}
	for _, x := range pending {
		done, err := x.p.Wait(ctx)
		c.knownPath(paths[x.i], done.PathID)
		c.noteStore(err)
		switch {
		case err == nil:
			out[x.i].Copy.ID = done.VersionID
		case !c.storeFull(err, &out[x.i]):
			return nil, fmt.Errorf("pre-restore checkpoint: %s: %w", paths[x.i], err)
		}
	}
	if _, err := c.meta.AddCheckpoint(ctx, last, time.Now().UnixMilli(), preRestoreReason, false, nil); err != nil {
		return nil, fmt.Errorf("pre-restore checkpoint: %w", err)
	}
	return out, nil
}

// storeFull turns the snapshot s of a path whose write failed for a full
// store disk into one that captured nothing, and reports whether it did.
func (c *wsCapture) storeFull(err error, s *restore.Snapshot) bool {
	if !diskIsFull(err) {
		return false
	}
	*s = restore.Snapshot{Reason: restore.StoreFull}
	return true
}

// snapshotOne captures what is at rel now, following no link. A file's
// content is stored, and held in held, before it returns; w is the write
// of its version, without a seq, or has no version when nothing is to be
// stored.
func (c *wsCapture) snapshotOne(ctx context.Context, scope *capture.Scope, maxSize int64, rel string, held *[][32]byte) (restore.Snapshot, store.Write, error) {
	skip := func(why restore.Reason) (restore.Snapshot, store.Write, error) {
		return restore.Snapshot{Reason: why}, store.Write{}, nil
	}
	switch d := scope.Decide(rel, false); {
	case d.Class == capture.ExcludedSecret:
		return skip(restore.SecretFile)
	case d.Class == capture.Unsupported: // never read (spec 6.3)
		return skip(restore.UnsupportedFilesystem)
	case d.Class == capture.GitObjects:
		// A Git object is restored from its link only where nothing is
		// (T1.4.8): that is captured as absent, so the undo removes it.
		// An object file that is there is never stored.
		switch _, err := c.statBeneath(rel); {
		case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR):
			return restore.Snapshot{State: restore.State{Absent: true}}, store.Write{}, nil
		case err == nil:
			return skip(restore.Excluded) // there
		case errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM):
			return skip(restore.PermissionDenied)
		default:
			return skip(restore.CannotCheck)
		}
	case d.Class != capture.InScope:
		return skip(restore.Excluded)
	}
	for try := 0; try < snapshotTries; try++ {
		if try > 0 {
			time.Sleep(10 * time.Millisecond)
		}
		st, err := c.statBeneath(rel)
		switch {
		case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR):
			return restore.Snapshot{State: restore.State{Absent: true}}, store.Write{}, nil
		case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV):
			return skip(restore.ParentNotDirectory)
		case errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM):
			return skip(restore.PermissionDenied)
		case err != nil:
			return skip(restore.CannotCheck)
		}
		switch st.Mode & syscall.S_IFMT {
		case syscall.S_IFREG, syscall.S_IFLNK:
		case syscall.S_IFDIR:
			return skip(restore.IsDirectory)
		default:
			return skip(restore.NotAFile)
		}
		link := st.Mode&syscall.S_IFMT == syscall.S_IFLNK
		switch {
		case !link && st.Size > maxSize: // as the plan's uncovered list
			return skip(restore.OverSize)
		case c.quotaRefuses(st.Size):
			return skip(restore.QuotaReached)
		}
		var res capture.ReadResult
		var w store.Write
		var storeErr error
		if link {
			var target string
			target, res, err = capture.ReadLink(c.root, rel)
			if err == nil && res.Status == capture.ReadDone {
				w = store.Write{Content: []byte(target), Version: c.version(store.VersionSymlink, 0, res.Stat)}
				res.ID, err = c.objs.ObjectID(strings.NewReader(target))
			}
		} else {
			res, err = capture.ReadFile(c.root, rel, func(r io.Reader) ([32]byte, error) {
				id, err := c.put(c.ctx, rel, r, &storeErr)
				if err == nil {
					*held = append(*held, id)
				}
				return id, err
			})
			if err == nil && res.Status == capture.ReadDone {
				obj := res.ID
				w = store.Write{Object: &obj, Version: c.version(store.VersionContent, 0, res.Stat)}
			}
		}
		switch {
		case ctx.Err() != nil:
			return restore.Snapshot{}, store.Write{}, ctx.Err()
		case err != nil && storeErr != nil && diskIsFull(storeErr):
			c.noteStore(storeErr)
			return skip(restore.StoreFull)
		case err != nil && storeErr != nil:
			c.noteStore(storeErr)
			return restore.Snapshot{}, store.Write{}, storeErr
		case err != nil:
			return skip(restore.CannotCheck)
		case res.Status == capture.ReadDenied:
			return skip(restore.PermissionDenied)
		case res.Status != capture.ReadDone:
			continue // changed, vanished, racy or replaced: read again
		}
		v := w.Version
		return restore.Snapshot{
			State: restore.State{Symlink: link, Object: res.ID},
			Copy: &restore.Version{Symlink: link, Object: res.ID, Size: v.Size.Int64, Mode: v.Mode.Int64,
				MtimeNS: v.MtimeNS.Int64},
		}, w, nil
	}
	return skip(restore.Unstable)
}

// statBeneath is the lstat of rel below the workspace root, with no link
// followed above it.
func (c *wsCapture) statBeneath(rel string) (unix.Stat_t, error) {
	var st unix.Stat_t
	root, err := unix.Open(c.root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return st, err
	}
	defer unix.Close(root)
	fd, err := unix.Openat2(root, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return st, err
	}
	defer unix.Close(fd)
	return st, unix.Fstat(fd, &st)
}

// applier is the apply engine of the workspace, with its pre-restore
// checkpoint, its journal, and the unsupported subtrees and mount ids of
// the mount table in force: every apply, resume, rollback and undo skips
// those subtrees and any folder on another mount (spec 6.3).
func (c *wsCapture) applier() *restore.Applier {
	return &restore.Applier{Root: c.root, Objects: c.objs, GitLinks: filepath.Join(c.dir, gitlinksDir), Snapshots: c,
		Journal:     restoreJournal{MetaJournal: &restore.MetaJournal{Meta: c.meta}, c: c},
		Unsupported: c.unsupportedDirs(), Mounts: c.mountIDs(), OnSkip: c.restoreSkipped}
}

// restoreJournal is the journal of the restores of the workspace. Once a
// restore is recorded, its Begin hands the pre-restore copies to the
// timeline writer with the restore's id (store.Change.RestoreID), so they
// join the restore's action and no other source claims them (section
// 5.7.8). The restore's id is known only here, after the checkpoint. Its
// Begin and Restart tell the capture which writes are the restore's, its
// BatchDone and Failed when they are written, and its Failed and Committed
// that the restore ended (T1.4.5, section 5.7.10).
type restoreJournal struct {
	*restore.MetaJournal
	c *wsCapture
}

func (j restoreJournal) Begin(ctx context.Context, p restore.Plan, policy restore.ConflictPolicy, pre []restore.Snapshot) (int64, error) {
	id, err := j.MetaJournal.Begin(ctx, p, policy, pre)
	if err != nil {
		return id, err
	}
	j.c.restoreApplies(id, p.Items, 0)
	if j.c.timeline == nil {
		return id, nil
	}
	now := time.Now().UnixMilli()
	for i, s := range pre {
		if s.Copy == nil || s.Copy.ID == 0 {
			continue
		}
		v, ok, err := j.c.meta.Version(ctx, s.Copy.ID)
		if err != nil || !ok {
			// It stays in no action until the next start groups it.
			j.c.log.Warn("pre-restore copy not handed to the timeline", "restore_id", id, "path", p.Items[i].Path, "err", err)
			continue
		}
		j.c.timeline.add(store.Change{VersionID: s.Copy.ID, Seq: v.Seq, Path: p.Items[i].Path, AtMS: now,
			RestoreID: id, NoEvent: true})
	}
	return id, nil
}

func (j restoreJournal) Restart(ctx context.Context, id int64) error {
	rec, err := j.MetaJournal.Load(ctx, id)
	if err != nil {
		return err
	}
	if err := j.MetaJournal.Restart(ctx, id); err != nil {
		return err
	}
	j.c.restoreApplies(id, rec.Plan.Items, rec.Progress)
	return nil
}

func (j restoreJournal) BatchDone(ctx context.Context, id int64, n int) error {
	j.c.restoreWrote(id, n)
	return j.MetaJournal.BatchDone(ctx, id, n)
}

func (j restoreJournal) Failed(ctx context.Context, id int64, e *restore.BatchError) error {
	// The batch that failed may have renamed some of its items; the later
	// ones were never written.
	j.c.restoreFailed(id, e.End)
	return j.MetaJournal.Failed(ctx, id, e)
}

func (j restoreJournal) Committed(ctx context.Context, id int64) error {
	err := j.MetaJournal.Committed(ctx, id)
	j.c.restoreEnded(id)
	return err
}
