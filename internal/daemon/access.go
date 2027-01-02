package daemon

// Folder permissions (T1.10.5, spec section 7). On macOS the system may
// refuse an open of a protected folder, or hold it while it asks the user, so
// a root is listed on its own goroutine, with a time limit.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
)

// listTimeout is how long a listing of a root may take before the folder
// counts as denied. A var so tests can shorten it.
var listTimeout = 5 * time.Second

// startListTimeout is listTimeout at daemon start, which holds the socket
// back: a client waits 5 s for it. A folder that answers later is captured
// then (awaitAccess).
var startListTimeout = time.Second

// errFolderDenied is why a capture was not started: the daemon may not read
// its root.
var errFolderDenied = errors.New("the daemon may not read the folder")

// listNames is a variable so a test can replace it.
var listNames = (*os.File).Readdirnames

// listDir reads one name of the folder dir. A folder that is not
// downloaded, which is not listed, and a listing that the materialization
// policy refuses are permission errors (T1.10.7).
func listDir(dir string) (err error) {
	defer func() {
		if capture.Refused(err) {
			err = fmt.Errorf("%w: %w", fs.ErrPermission, err)
		}
	}()
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if capture.DatalessFD(int(f.Fd())) {
		return fmt.Errorf("%w: %w", fs.ErrPermission, capture.ErrDataless)
	}
	if _, err := listNames(f, 1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// listing is one listing of a root; err is set once done is closed.
type listing struct {
	since time.Time
	done  chan struct{}
	err   error
}

// folderAccess keeps at most one listing per root in progress, so a held
// open costs one goroutine however often it is asked about.
type folderAccess struct {
	mu   sync.Mutex
	last map[string]*listing
}

// get returns the listing of root in progress, or starts one. With fresh, a
// listing that is done already is not returned: its answer may be old.
func (a *folderAccess) get(list func(string) error, root string, fresh bool) *listing {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l := a.last[root]; l != nil {
		select {
		case <-l.done:
			if !fresh {
				delete(a.last, root)
				return l
			}
		default:
			return l
		}
	}
	l := &listing{since: time.Now(), done: make(chan struct{})}
	if a.last == nil {
		a.last = map[string]*listing{}
	}
	a.last[root] = l
	keep := listTimeout
	go func() {
		l.err = list(root)
		close(l.done)
		// Dropped when nobody asks for it: a poll comes far sooner.
		time.AfterFunc(keep, func() { a.drop(root, l) })
	}()
	return l
}

// drop forgets l, when it is still the listing of root.
func (a *folderAccess) drop(root string, l *listing) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.last[root] == l {
		delete(a.last, root)
	}
}

// denied lists root and waits for the answer until limit after the listing
// began.
func (a *folderAccess) denied(list func(string) error, root string, limit time.Duration) bool {
	l := a.get(list, root, true)
	t := time.NewTimer(time.Until(l.since.Add(limit)))
	defer t.Stop()
	select {
	case <-l.done:
		return errors.Is(l.err, fs.ErrPermission)
	case <-t.C:
		return true
	}
}

// poll is denied without waiting: known is false while the answer is not in
// and the time limit has not passed.
func (a *folderAccess) poll(list func(string) error, root string) (denied, known bool) {
	l := a.get(list, root, false)
	select {
	case <-l.done:
		return errors.Is(l.err, fs.ErrPermission), true
	default:
		late := time.Since(l.since) >= listTimeout
		return late, late
	}
}

// startListings lists every registered root at once, before their captures
// start one after another, so the time limit is spent once and not once per
// held folder. The caller holds r.mu.
func (r *registry) startListings() {
	if r.listRoot == nil {
		return
	}
	for root, id := range r.roots {
		if r.captures[id] == nil {
			r.access.get(r.listRoot, root, true)
		}
	}
}

// resolveAccess is resolveRoot with the checks of macOS: the root is listed
// before its names are read, which opens it. denied is true when the daemon
// may not read it. A cloud folder is not opened at all.
func (r *registry) resolveAccess(root string) (real string, cloud, denied bool, rerr *rpcError) {
	real, rerr = resolveRootIf(root, func(dir string) bool {
		if r.inCloud(dir) {
			cloud = true
			return false
		}
		denied = r.listRoot != nil && r.access.denied(r.listRoot, dir, listTimeout)
		return !denied
	})
	return real, cloud, denied, rerr
}

// cloudFolderType is the type under which a cloud folder inside a workspace
// is listed as an unsupported subtree (spec 6.3).
const cloudFolderType = "cloud folder"

// inCloud reports whether dir is, or is inside, a cloud folder.
func (r *registry) inCloud(dir string) bool {
	return slices.ContainsFunc(r.cloudDirs, func(cloud string) bool {
		_, ok := mounts.Below(dir, cloud)
		return ok
	})
}

// cloudBelow returns the cloud folders inside root, relative to it, whether
// they exist or not.
func (r *registry) cloudBelow(root string) []string {
	var out []string
	for _, cloud := range r.cloudDirs {
		if rel, ok := mounts.Below(cloud, root); ok && rel != "" {
			out = append(out, rel)
		}
	}
	return out
}

func folderAccessError(root string) *rpcError {
	return &rpcError{Code: proto.CodeFolderAccessDenied, Message: "folder_access_denied", Data: proto.FolderAccessDeniedData{Root: root}}
}

// awaitAccess starts the capture of the workspace id once the daemon may
// read root: the user may answer the prompt of macOS after the time limit.
// It ends when the workspace goes away or the daemon stops, which waits for
// it. The caller holds r.mu.
func (r *registry) awaitAccess(id, root string) {
	if r.stopping || r.awaiting[id] {
		return
	}
	if r.awaiting == nil {
		r.awaiting = map[string]bool{}
	}
	r.awaiting[id] = true
	tick := statusTick
	r.fills.Add(1)
	go func() {
		defer r.fills.Done()
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-r.fillCtx.Done(): // the daemon stops
				return
			case <-t.C:
			}
			if r.retryDenied(id, root) {
				return
			}
		}
	}()
}

// retryDenied starts the capture of id if root can be read now, and
// reports whether the wait for it is over.
func (r *registry) retryDenied(id, root string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.stopping && r.roots[root] == id {
		if denied, known := r.access.poll(r.listRoot, root); denied || !known {
			return false
		}
		// Not while the store is refused, or when a later start went past
		// the permission.
		if r.refused == nil && errors.Is(r.captureErrs[id], errFolderDenied) {
			r.captureRegistered(context.Background(), id)
		}
	}
	delete(r.awaiting, id)
	return true
}
