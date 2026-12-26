package daemon

// The permission check of the store (P1-FR-81, T1.6.1).

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/henryng15/rewindspace/internal/proto"
)

// errStorePermissions: an entry of the store is open to other users, is a
// symbolic link or is owned by another user (P1-FR-81).
var errStorePermissions = errors.New("store permissions too open")

// permissionError names the entry of the store that failed the check.
type permissionError struct {
	path string
	why  string
}

func (e *permissionError) Error() string { return e.path + ": " + e.why }
func (e *permissionError) Unwrap() error { return errStorePermissions }

// checkStorePermissions checks every directory and file of the store
// dataDir ($DATA_DIR) for user uid (P1-FR-81): each is owned by uid and
// has no group or other bits, so directories are at most 0700 and files at
// most 0600 (a sealed pack is 0400); a symbolic link is refused. The files
// under workspaces/<id>/gitlinks/ are hard links that share the inode and
// the mode of the user's Git objects: they are not checked. The
// directories there are. A store that does not exist yet passes; dataDir
// itself may be a symlink, and is followed. Nothing is changed: a failure
// is a *permissionError that matches errStorePermissions and names the
// first entry found, with its path under dataDir; a folder that cannot be
// read or entered cannot be checked, and fails too, and so does a dataDir
// that is not a directory. Other errors are I/O errors of
// the walk; an entry removed while the walk runs is skipped.
func checkStorePermissions(dataDir string, uid int) error {
	resolved, err := filepath.EvalSymlinks(dataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return &permissionError{dataDir, "is not a directory"}
	}
	if err := checkEntry(dataDir, fi, uid); err != nil {
		return err
	}
	return filepath.WalkDir(resolved, func(p string, d fs.DirEntry, err error) error {
		rel, rerr := filepath.Rel(resolved, p)
		if rerr != nil {
			return rerr
		}
		switch {
		case errors.Is(err, fs.ErrPermission):
			// A folder of the user's that cannot be read (mode 0000, 0300)
			// cannot be checked.
			return &permissionError{filepath.Join(dataDir, rel), "cannot be read, so it cannot be checked"}
		case errors.Is(err, fs.ErrNotExist) && p != resolved:
			return nil
		case err != nil:
			return err
		case p == resolved:
			return nil
		}
		if !d.IsDir() && underGitlinks(rel) {
			return nil
		}
		fi, err := d.Info()
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case errors.Is(err, fs.ErrPermission):
			// The folder can be listed but not entered (mode 0600,
			// 0400): it cannot be checked, so it is named.
			return &permissionError{filepath.Join(dataDir, filepath.Dir(rel)), "cannot be entered, so it cannot be checked"}
		case err != nil:
			return err
		}
		return checkEntry(filepath.Join(dataDir, rel), fi, uid)
	})
}

// underGitlinks reports whether rel, relative to $DATA_DIR, is below a
// workspaces/<id>/gitlinks/ directory.
func underGitlinks(rel string) bool {
	parts := strings.SplitN(filepath.ToSlash(rel), "/", 4)
	return len(parts) == 4 && parts[0] == workspacesDir && parts[2] == gitlinksDir
}

// checkEntry checks one entry of the store, whose path is p and whose
// Lstat information is fi.
func checkEntry(p string, fi fs.FileInfo, uid int) error {
	if fi.Mode()&fs.ModeSymlink != 0 {
		return &permissionError{p, "is a symbolic link"}
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
		return &permissionError{p, fmt.Sprintf("is owned by uid %d, not by this user", st.Uid)}
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		limit := "0600"
		if fi.IsDir() {
			limit = "0700"
		}
		return &permissionError{p, fmt.Sprintf("has mode %04o, wider than %s", perm, limit)}
	}
	return nil
}

// storePermissionsError is the store_permissions error of err, which
// matches errStorePermissions.
func storePermissionsError(err error) *rpcError {
	var data proto.StorePermissionsData
	var pe *permissionError
	var pathErr *fs.PathError
	switch {
	case errors.As(err, &pe):
		data.Path = pe.path
	case errors.As(err, &pathErr):
		data.Path = pathErr.Path
	}
	return &rpcError{Code: proto.CodeStorePermissions, Message: "store_permissions", Data: data}
}

// refuse stops using the store, which failed the permission check with
// err (errStorePermissions, or at daemon start an I/O error of the walk):
// every capture stops, each workspace that had one is sent its new
// status, and the store is opened again, as at daemon start, by the first
// registration that finds it fixed (P1-FR-81). Nothing in the store is
// changed by the check, and no mode is tightened. r.mu must be held.
func (r *registry) refuse(err error) {
	if r.refused == nil {
		r.log.Error("store refused: it failed the permission check, it is not used until a registration finds it fixed",
			"data_dir", r.dataDir, "err", err)
	}
	r.refused = err
	r.loaded = false
	for _, id := range r.stopCaptures() {
		if notify := r.notify.Load(); notify != nil {
			if res, rerr := r.statusLocked(id); rerr == nil {
				(*notify)(proto.StatusChanged(id, res))
			}
		}
	}
}
