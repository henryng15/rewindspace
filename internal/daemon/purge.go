package daemon

// This file is history.purge.prepare and history.purge (T1.6.3,
// P1-FR-83). prepare says what a purge would delete and gives a token
// for it; purge deletes with that token. A purge of a workspace replaces
// its store with an empty one that keeps the workspace row (root,
// protect_secrets, settings, pause), so the folder stays registered under
// its id and protected; the files of the folder are never touched.
//
// The swap is crash-safe: the empty store is made under
// workspaces/.new-<x>, then one renameat2(RENAME_EXCHANGE) swaps it with
// workspaces/<id>, so the old store is then .new-<x>. A crash at any
// point leaves workspaces/<id> with either the old history or the empty
// one, and at most one .new-* directory, which the next start removes.

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// purgeTTL is how long a confirmation token is good for, and purgeNow is
// its clock. Vars so tests can expire one.
var (
	purgeTTL = 5 * time.Minute
	purgeNow = time.Now
)

// maxPurgeTokens bounds the tokens kept at a time; a new one drops the
// oldest.
const maxPurgeTokens = 16

// purgeToken is a confirmation: good for one history.purge of exactly
// the workspaces ids (sorted), until expires.
type purgeToken struct {
	token   string
	all     bool
	ids     []string
	expires time.Time
}

// purgeTarget is one workspace a purge deletes the history of, with the
// workspace row its new store keeps. remove is set for a workspace folder
// that no registered root uses, or that was unregistered with its history
// kept: its store is removed entirely.
type purgeTarget struct {
	id, root       string
	remove         bool
	protectSecrets bool
	settings       store.Settings
	pausedAt       int64
}

// purgePrepare is history.purge.prepare. It deletes nothing.
func (r *registry) purgePrepare(ctx context.Context, p proto.HistoryPurgePrepareParams) (proto.HistoryPurgePrepareResult, *rpcError) {
	var none proto.HistoryPurgePrepareResult
	n := 0
	for _, set := range []bool{p.WorkspaceID != "", p.Root != "", p.All} {
		if set {
			n++
		}
	}
	if n != 1 {
		return none, invalidParams(errors.New("give exactly one of workspace_id, root and all"))
	}
	// The root is resolved before the lock: resolveRoot opens it, which
	// can block on a folder macOS protects (T1.10.5).
	var root string
	if p.Root != "" {
		var rerr *rpcError
		if root, rerr = resolveRoot(p.Root); rerr != nil {
			// A folder that was deleted keeps its history: its path is
			// looked up cleaned, with the symlinks of its nearest existing
			// parent resolved (roots are clean real paths).
			if _, err := os.Lstat(p.Root); !filepath.IsAbs(p.Root) || !errors.Is(err, fs.ErrNotExist) {
				return none, rerr
			}
			root = goneRoot(p.Root)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id := p.WorkspaceID
	if p.Root != "" {
		present, rerr := r.openStore(ctx)
		if rerr != nil {
			return none, rerr
		}
		if id = r.roots[root]; !present || id == "" {
			return none, invalidParams(fmt.Errorf("%s is not a protected folder", root))
		}
	}
	ws, rerr := r.purgeScope(ctx, id, p.All)
	if rerr != nil {
		return none, rerr
	}
	res := proto.HistoryPurgePrepareResult{ConfirmToken: newID(), Workspaces: ws}
	ids := make([]string, len(ws))
	for i, w := range ws {
		ids[i] = w.WorkspaceID
		res.Bytes += dirBytes(filepath.Join(r.dataDir, workspacesDir, w.WorkspaceID))
	}
	now := purgeNow()
	r.purgeTokens = slices.DeleteFunc(r.purgeTokens, func(t purgeToken) bool { return !now.Before(t.expires) })
	if len(r.purgeTokens) >= maxPurgeTokens {
		r.purgeTokens = slices.Delete(r.purgeTokens, 0, len(r.purgeTokens)-maxPurgeTokens+1)
	}
	r.purgeTokens = append(r.purgeTokens, purgeToken{token: res.ConfirmToken, all: p.All, ids: ids, expires: now.Add(purgeTTL)})
	r.log.Info("purge prepared", "workspaces", ids, "all", p.All, "bytes", res.Bytes)
	return res, nil
}

// goneRoot is the path p of a folder that does not exist, as a registered
// root would hold it: clean, with the symlinks of its nearest existing
// parent resolved.
func goneRoot(p string) string {
	p = filepath.Clean(p)
	tail := ""
	for dir := p; ; {
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		tail = filepath.Join(filepath.Base(dir), tail)
		if real, err := filepath.EvalSymlinks(parent); err == nil {
			return filepath.Join(real, tail)
		}
		dir = parent
	}
}

// openStore checks the store and loads it, as a registration does.
// present is false when there is no store yet, so no workspace. r.mu
// must be held.
func (r *registry) openStore(ctx context.Context) (present bool, rerr *rpcError) {
	if r.dataDir == "" {
		return false, internalError(errors.New("cannot find the data directory: set HOME or XDG_DATA_HOME"))
	}
	if r.refused != nil {
		return false, storePermissionsError(r.refused) // not loaded, nothing deleted (P1-FR-81)
	}
	present, reason, err := r.checkStore()
	switch {
	case err != nil:
		return false, r.purgeFailed(err)
	case reason != "":
		return false, &rpcError{Code: proto.CodeStoreDamaged, Message: "store_damaged", Data: proto.StoreDamagedData{Reason: reason}}
	case present && !r.loaded:
		if err := r.load(ctx); err != nil {
			return false, r.purgeFailed(err)
		}
	}
	return present, nil
}

// purgeScope returns the workspaces a purge of id, or of all, deletes,
// sorted by id. For all, that is every registered workspace and every
// unregistered one (T1.2.17), and with an empty root every other
// workspace folder: one whose database cannot be read, one without a
// database (also of a registered root, whose database went away while the
// daemon runs), and the second folder of a root that two databases give.
// r.mu must be held.
func (r *registry) purgeScope(ctx context.Context, id string, all bool) ([]proto.PurgeWorkspace, *rpcError) {
	if !all && !ValidHexID(id) {
		return nil, invalidParams(fmt.Errorf("workspace_id %q is not a workspace id", id))
	}
	present, rerr := r.openStore(ctx)
	if rerr != nil {
		return nil, rerr
	}
	ws := []proto.PurgeWorkspace{}
	switch {
	case !present && !all:
		return nil, invalidParams(fmt.Errorf("workspace_id %s is not registered", id))
	case !present:
	case all:
		if len(r.unreadable) > 0 {
			r.retryUnreadable(ctx)
		}
		known := map[string]bool{}
		for root, id := range r.roots {
			known[id] = true
			_, err := os.Lstat(filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName))
			if errors.Is(err, fs.ErrNotExist) {
				root = "" // no history to keep a workspace row of: removed
			}
			ws = append(ws, proto.PurgeWorkspace{WorkspaceID: id, Root: root})
		}
		for id, root := range r.unregistered {
			known[id] = true
			ws = append(ws, proto.PurgeWorkspace{WorkspaceID: id, Root: root, Unregistered: true})
		}
		entries, err := os.ReadDir(filepath.Join(r.dataDir, workspacesDir))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, r.purgeFailed(err)
		}
		for _, e := range entries {
			if e.IsDir() && ValidHexID(e.Name()) && !known[e.Name()] {
				ws = append(ws, proto.PurgeWorkspace{WorkspaceID: e.Name()})
			}
		}
	default:
		if root, ok := r.unregistered[id]; ok {
			ws = append(ws, proto.PurgeWorkspace{WorkspaceID: id, Root: root, Unregistered: true})
		}
		for root, wid := range r.roots {
			if wid == id {
				ws = append(ws, proto.PurgeWorkspace{WorkspaceID: id, Root: root})
			}
		}
		if len(ws) == 0 && slices.Contains(r.unreadable, id) {
			return nil, &rpcError{Code: proto.CodeStoreDamaged, Message: "store_damaged", Data: proto.StoreDamagedData{Reason: proto.WorkspaceUnreadable}}
		}
		if len(ws) == 0 {
			return nil, invalidParams(fmt.Errorf("workspace_id %s is not registered", id))
		}
	}
	slices.SortFunc(ws, func(a, b proto.PurgeWorkspace) int { return cmp.Compare(a.WorkspaceID, b.WorkspaceID) })
	return ws, nil
}

// takeToken removes the token tok from the tokens kept and reports
// whether it was there and not expired. A token is used once: also by a
// purge that is then refused. r.mu must be held.
func (r *registry) takeToken(tok string) (purgeToken, bool) {
	now := purgeNow()
	var found purgeToken
	ok := false
	r.purgeTokens = slices.DeleteFunc(r.purgeTokens, func(t purgeToken) bool {
		if subtle.ConstantTimeCompare([]byte(t.token), []byte(tok)) == 1 {
			found, ok = t, now.Before(t.expires)
			return true
		}
		return !now.Before(t.expires)
	})
	return found, ok
}

// purge is history.purge. Any doubt about the token or the scope is
// invalid params, and nothing is deleted.
func (r *registry) purge(ctx context.Context, p proto.HistoryPurgeParams) (proto.HistoryPurgeResult, *rpcError) {
	var none proto.HistoryPurgeResult
	r.mu.Lock()
	defer r.mu.Unlock()
	tok, ok := r.takeToken(p.ConfirmToken)
	switch {
	case p.ConfirmToken == "" || !ok:
		return none, invalidParams(errors.New("confirm_token is not valid or has expired: ask history.purge.prepare again"))
	case (p.WorkspaceID != "") == p.All:
		return none, invalidParams(errors.New("give exactly one of workspace_id and all"))
	case p.All != tok.all || (!p.All && (len(tok.ids) != 1 || tok.ids[0] != p.WorkspaceID)):
		return none, invalidParams(errors.New("confirm_token was given for another scope"))
	}
	ws, rerr := r.purgeScope(ctx, p.WorkspaceID, p.All)
	if rerr != nil {
		return none, rerr
	}
	ids := make([]string, len(ws))
	for i, w := range ws {
		ids[i] = w.WorkspaceID
	}
	if !slices.Equal(ids, tok.ids) {
		return none, invalidParams(errors.New("the protected folders changed since history.purge.prepare: ask it again"))
	}

	// Every target is checked before anything is deleted.
	targets := make([]purgeTarget, 0, len(ws))
	for _, w := range ws {
		t := purgeTarget{id: w.WorkspaceID, root: w.Root, remove: w.Root == "" || w.Unregistered}
		if !t.remove {
			if rerr := r.readTarget(ctx, &t); rerr != nil {
				return none, rerr
			}
		}
		targets = append(targets, t)
	}
	var errs []error
	for _, t := range targets {
		var err error
		if t.remove {
			_, err = r.removeStore(t.id)
		} else {
			err = r.purgeWorkspace(ctx, t)
		}
		if err != nil {
			r.log.Error("purge failed", "workspace_id", t.id, "err", err)
			errs = append(errs, err)
			continue
		}
		r.log.Info("history purged", "workspace_id", t.id, "root", t.root)
	}
	if len(errs) > 0 {
		return none, internalError(errors.Join(errs...))
	}
	return none, nil
}

// readTarget reads the workspace row of t from its database, and refuses
// the purge while a restore of the workspace is being applied: it needs
// its copies. r.mu must be held.
func (r *registry) readTarget(ctx context.Context, t *purgeTarget) *rpcError {
	meta, rerr := r.openRegistered(ctx, t.id)
	if rerr != nil {
		return rerr
	}
	defer meta.Close()
	restore, applying, err := meta.ApplyingRestore(ctx)
	if err != nil {
		return r.purgeFailed(err)
	}
	if applying {
		return &rpcError{Code: proto.CodeRestoreApplying, Message: "restore_applying",
			Data: proto.RestoreApplyingData{WorkspaceID: t.id, RestoreID: restore}}
	}
	if rerr := r.restoreRunning(t.id); rerr != nil {
		return rerr
	}
	info, ok, err := meta.Workspace(ctx)
	if err == nil && (!ok || info.Root != t.root) {
		err = fmt.Errorf("workspace database gives the root %q, want %q", info.Root, t.root)
	}
	if err != nil {
		return r.purgeFailed(err)
	}
	t.protectSecrets = info.ProtectSecrets
	if t.settings, err = meta.Settings(ctx); err != nil {
		return r.purgeFailed(err)
	}
	if t.pausedAt, err = meta.PausedAt(ctx); err != nil {
		return r.purgeFailed(err)
	}
	return nil
}

func (r *registry) purgeFailed(err error) *rpcError {
	r.log.Error("purge failed", "err", err)
	return internalError(err)
}

// storeDir is workspaces/<id>, for a valid id only: nothing outside the
// workspaces directory of the store is ever removed.
func (r *registry) storeDir(id string) (string, error) {
	if r.dataDir == "" || !ValidHexID(id) {
		return "", fmt.Errorf("%q is not a workspace id", id)
	}
	return filepath.Join(r.dataDir, workspacesDir, id), nil
}

// purgeWorkspace replaces the store of the registered workspace t with an
// empty one, then removes the old one. Its capture stops for the swap and
// starts again after it, on whichever store is in place. r.mu must be
// held.
func (r *registry) purgeWorkspace(ctx context.Context, t purgeTarget) error {
	dir, err := r.storeDir(t.id)
	if err != nil {
		return err
	}
	tmp, err := r.emptyStore(ctx, t)
	if err != nil {
		return fmt.Errorf("purge %s: nothing was deleted: %w", t.root, err)
	}
	// Everything that uses the store stops: the watcher, the scheduler,
	// the writers and the barriers.
	r.stopCapture(t.id)
	err = failpoint.Inject("purge-swap")
	if err == nil {
		err = unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, dir, unix.RENAME_EXCHANGE)
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) {
			err = fmt.Errorf("the filesystem of the data directory cannot swap two directories (renameat2 RENAME_EXCHANGE): %w", err)
		}
	}
	if err != nil {
		r.captureRegistered(ctx, t.id)
		if rerr := os.RemoveAll(tmp); rerr != nil {
			r.log.Error("cannot remove an unused empty store", "dir", tmp, "err", rerr)
		}
		return fmt.Errorf("purge %s: nothing was deleted: %w", t.root, err)
	}
	// tmp holds the old history now.
	r.summaries.drop(t.id)
	syncErr := syncDir(filepath.Dir(dir))
	if err := failpoint.Inject("purge-remove"); err != nil {
		r.captureRegistered(ctx, t.id)
		return stillOnDisk(t.root, tmp, err)
	}
	r.captureRegistered(ctx, t.id)
	if err := os.RemoveAll(tmp); err != nil {
		return stillOnDisk(t.root, tmp, err)
	}
	if syncErr != nil {
		return fmt.Errorf("purge %s: the history was deleted, but the swap may not survive a crash: %w", t.root, syncErr)
	}
	return nil
}

func stillOnDisk(root, dir string, err error) error {
	return fmt.Errorf("the history of %s was replaced by an empty one, but the old history is still on disk in %s, which the next daemon start removes: %w", root, dir, err)
}

// emptyStore makes workspaces/.new-<x>/ holding a database with the
// workspace row of t and no history, and returns its path. On an error it
// removes it.
func (r *registry) emptyStore(ctx context.Context, t purgeTarget) (dir string, err error) {
	dir = filepath.Join(r.dataDir, workspacesDir, newPrefix+newID())
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			if rerr := os.RemoveAll(dir); rerr != nil {
				r.log.Error("cannot remove an unfinished empty store", "dir", dir, "err", rerr)
			}
		}
	}()
	m, err := store.OpenMeta(ctx, dir)
	if err != nil {
		return "", err
	}
	err = m.SetWorkspace(ctx, t.root, t.protectSecrets)
	if err == nil {
		err = m.SetSettings(ctx, t.settings)
	}
	if err == nil && t.pausedAt > 0 {
		err = m.Pause(ctx, t.pausedAt)
	}
	if cerr := m.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return dir, syncDir(dir)
}

// removeStore removes entirely the store of workspace id: one no
// registered root uses (its database cannot be read or is missing, or it
// gives a root another workspace has), one unregistered with its history
// kept, or that of a workspace being unregistered without it (T1.2.17).
// Its capture stops, and it is renamed to a .new-* name first, so a crash
// leaves it either whole or for the next start to remove. moved reports
// that the store is no longer at its name (renamed, or gone already): the
// workspace is then out of every map. r.mu must be held.
func (r *registry) removeStore(id string) (moved bool, err error) {
	dir, err := r.storeDir(id)
	if err != nil {
		return false, err
	}
	r.stopCapture(id)
	r.stopGC(id) // a storage.gc run no longer uses the store
	tmp := filepath.Join(r.dataDir, workspacesDir, newPrefix+newID())
	err = os.Rename(dir, tmp)
	if errors.Is(err, fs.ErrNotExist) {
		// The folder is gone already: nothing is left to delete (T1.2.17
		// review).
		r.forget(id)
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("remove the history %s: nothing was deleted: %w", id, err)
	}
	r.forget(id)
	syncErr := syncDir(filepath.Dir(dir))
	if err := failpoint.Inject("remove-store"); err != nil {
		return true, fmt.Errorf("the history %s is still on disk in %s, which the next daemon start removes: %w", id, tmp, err)
	}
	if err := os.RemoveAll(tmp); err != nil {
		return true, fmt.Errorf("the history %s is still on disk in %s, which the next daemon start removes: %w", id, tmp, err)
	}
	if syncErr != nil {
		return true, fmt.Errorf("remove the history %s: the removal may not survive a crash: %w", id, syncErr)
	}
	return true, nil
}

// forget takes workspace id out of every map of the registry, once its
// store is gone. r.mu must be held.
func (r *registry) forget(id string) {
	r.unreadable = slices.DeleteFunc(r.unreadable, func(u string) bool { return u == id })
	r.unreadableCount.Store(int32(len(r.unreadable)))
	for root, wid := range r.roots {
		if wid == id {
			delete(r.roots, root)
		}
	}
	delete(r.unregistered, id)
	delete(r.states, id)
	delete(r.captureErrs, id)
}
