package daemon

// Denied and cloud folders (T1.10.5), with the checks of macOS injected.

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
)

// fastListing shortens the time limit of a listing of a root.
func fastListing(t *testing.T) {
	t.Helper()
	d := listTimeout
	listTimeout = 100 * time.Millisecond
	t.Cleanup(func() { listTimeout = d })
}

// checkedRegistry is a started registry on dataDir whose listing of a root
// is list.
func checkedRegistry(t *testing.T, dataDir string, kc *memKeychain, list func(string) error) *registry {
	t.Helper()
	r := newRegistry(dataDir, kc, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	r.readMounts = func() ([]mounts.Mount, error) { return rootExt4, nil }
	r.fakeMountIDs = true
	r.listRoot = list
	r.start(context.Background())
	t.Cleanup(r.stop)
	return r
}

func wantDenied(t *testing.T, what, root string, rerr *rpcError) {
	t.Helper()
	if rerr == nil || rerr.Code != proto.CodeFolderAccessDenied || rerr.Data != (proto.FolderAccessDeniedData{Root: root}) {
		t.Fatalf("%s = %+v, want folder_access_denied for %s", what, rerr, root)
	}
}

func deniedStatus(res proto.WorkspaceStatusResult) bool {
	return res.State == proto.StateUnprotected && slices.Contains(causes(res), "folder_access_denied")
}

func TestRootDeniedUnprotected(t *testing.T) {
	for _, how := range []string{"EPERM", "blocked open"} {
		t.Run(how, func(t *testing.T) {
			fastStatus(t)
			fastListing(t)
			var deny atomic.Bool
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			var allowed atomic.Pointer[chan struct{}]
			ch := make(chan struct{})
			allowed.Store(&ch)
			list := func(dir string) error {
				if !deny.Load() {
					return nil
				}
				if how == "EPERM" {
					return &os.PathError{Op: "open", Path: dir, Err: syscall.EPERM}
				}
				select { // the user does not answer the prompt
				case <-*allowed.Load():
				case <-release:
				}
				return nil
			}
			allow := func() {
				deny.Store(false)
				close(*allowed.Load())
			}
			dataDir, kc := filepath.Join(t.TempDir(), "data"), &memKeychain{items: map[string]string{}}
			root := realTemp(t)
			ctx := context.Background()
			params := proto.WorkspaceRegisterParams{Root: root}

			// A denied folder is not registered.
			r := checkedRegistry(t, dataDir, kc, list)
			deny.Store(true)
			start := time.Now()
			_, rerr := r.probe(ctx, proto.WorkspaceProbeParams{Root: root})
			wantDenied(t, "probe", root, rerr)
			_, rerr = r.register(ctx, params)
			wantDenied(t, "register", root, rerr)
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("probe and register took %v", d)
			}
			if len(r.roots) != 0 {
				t.Fatalf("roots = %v, want none", r.roots)
			}

			// A later denial makes the workspace Unprotected.
			allow()
			res, rerr := r.register(ctx, params)
			// A held listing answers a moment after the user does.
			for end := time.Now().Add(captureTimeout); rerr != nil && time.Now().Before(end); {
				time.Sleep(10 * time.Millisecond)
				res, rerr = r.register(ctx, params)
			}
			if rerr != nil {
				t.Fatalf("register: %+v", rerr)
			}
			id := res.WorkspaceID
			waitStatus(t, r, id, inState(proto.StateProtected))
			next := make(chan struct{})
			allowed.Store(&next)
			deny.Store(true)
			waitStatus(t, r, id, deniedStatus)
			if gaps := gapsOf(t, r, id); !hasGap(gaps, "folder_access_denied", "", true) {
				t.Errorf("gaps = %+v, want an open folder_access_denied gap", gaps)
			}
			b, rerr := r.barrier(ctx, proto.CheckpointBarrierParams{WorkspaceID: id, TimeoutMS: 5000})
			if rerr != nil || b.BarrierOK || !slices.Contains(b.Gaps, proto.BarrierGap{Path: ".", Reason: proto.BarrierPermissionDenied}) {
				t.Errorf("barrier = %+v, %+v; want not ok with permission_denied", b, rerr)
			}
			allow()
			waitStatus(t, r, id, inState(proto.StateProtected))

			// A daemon that starts while the folder is denied does not
			// capture it, keeps the id, and starts once it may read it.
			r.stop()
			next = make(chan struct{})
			allowed.Store(&next)
			deny.Store(true)
			r = checkedRegistry(t, dataDir, kc, list)
			res, rerr = r.register(ctx, params)
			if rerr != nil || res.WorkspaceID != id {
				t.Fatalf("register of a registered denied root = %+v, %+v; want %s", res, rerr, id)
			}
			if st := statusOf(t, r, id); !deniedStatus(st) {
				t.Fatalf("status = %+v, want unprotected with folder_access_denied", st)
			}
			allow()
			waitStatus(t, r, id, inState(proto.StateProtected))
		})
	}
}

func TestCloudRootRefused(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	r.cloudRoot = func(p string) bool { return p == root }
	r.listRoot = func(dir string) error {
		t.Errorf("a cloud folder was listed: %s", dir)
		return nil
	}
	ctx := context.Background()
	pr, rerr := r.probe(ctx, proto.WorkspaceProbeParams{Root: root})
	if rerr != nil || pr.Supported || pr.Reason != mounts.CloudReason || pr.Estimate != nil {
		t.Errorf("probe = %+v, %+v; want unsupported with the cloud copy", pr, rerr)
	}
	_, rerr = r.register(ctx, proto.WorkspaceRegisterParams{Root: root})
	want := proto.UnsupportedFilesystemData{Root: root, FSType: "ext4", Reason: mounts.CloudReason}
	if rerr == nil || rerr.Code != proto.CodeUnsupportedFilesystem || rerr.Data != want {
		t.Errorf("register = %+v, want unsupported_filesystem with %+v", rerr, want)
	}
	if len(r.roots) != 0 {
		t.Errorf("roots = %v, want none", r.roots)
	}
}

// listDir is the listing of macOS: it needs only the permission to read.
func TestListDir(t *testing.T) {
	dir := t.TempDir()
	if err := listDir(dir); err != nil {
		t.Errorf("empty folder: %v", err)
	}
	if err := listDir(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing folder: %v", err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	closed := filepath.Join(dir, "closed")
	if err := os.Mkdir(closed, 0); err != nil {
		t.Fatal(err)
	}
	if err := listDir(closed); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("closed folder: %v", err)
	}
}

// Review of PR 237, nit 1: the wait for a denied folder ends when its
// workspace is unregistered.
func TestAwaitAccessEndsWithWorkspace(t *testing.T) {
	fastStatus(t)
	var deny atomic.Bool
	var listed atomic.Int64
	list := func(dir string) error {
		listed.Add(1)
		if deny.Load() {
			return &os.PathError{Op: "open", Path: dir, Err: syscall.EPERM}
		}
		return nil
	}
	dataDir, kc := filepath.Join(t.TempDir(), "data"), &memKeychain{items: map[string]string{}}
	root := realTemp(t)
	ctx := context.Background()
	r := checkedRegistry(t, dataDir, kc, list)
	id := register(t, r, root, false)
	r.stop()
	deny.Store(true)
	r = checkedRegistry(t, dataDir, kc, list)
	keep := false
	if _, rerr := r.unregister(ctx, proto.WorkspaceUnregisterParams{WorkspaceID: id, KeepHistory: &keep}); rerr != nil {
		t.Fatalf("unregister: %+v", rerr)
	}
	within(t, 5*time.Second, "the wait for the folder ended", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.awaiting) == 0
	})
	n := listed.Load()
	time.Sleep(5 * statusTick)
	if got := listed.Load(); got != n {
		t.Errorf("the folder was listed %d times after the wait ended", got-n)
	}
}

// Review of PR 237, nit 2: a finished listing of a folder that is not
// registered is not kept.
func TestFinishedListingsDropped(t *testing.T) {
	fastListing(t)
	release := make(chan struct{})
	held := realTemp(t)
	denied := realTemp(t)
	r := testRegistry(t, rootExt4)
	r.listRoot = func(dir string) error {
		switch dir {
		case denied:
			return &os.PathError{Op: "open", Path: dir, Err: syscall.EPERM}
		case held:
			<-release
		}
		return nil
	}
	for _, root := range []string{realTemp(t), denied, held} {
		r.probe(context.Background(), proto.WorkspaceProbeParams{Root: root})
	}
	close(release)
	within(t, 5*time.Second, "no listing kept", func() bool {
		r.access.mu.Lock()
		defer r.access.mu.Unlock()
		return len(r.access.last) == 0
	})
}

// T1.10.5, owner decision of 2027-01-02: a cloud folder inside a registered
// root, here the home folder, is not entered, and is reported as an
// unsupported subtree.
func TestCloudFolderInsideRootSkipped(t *testing.T) {
	fastStatus(t)
	home := realTemp(t)
	const inDrive = "Library/Mobile Documents/doc/f.txt"
	const inStorage = "Library/CloudStorage/Dropbox/g.txt"
	writeFile(t, filepath.Join(home, "a.txt"), "a")
	writeFile(t, filepath.Join(home, "Library/keep.txt"), "keep")
	writeFile(t, filepath.Join(home, inDrive), "cloud")
	r := testRegistry(t, rootExt4)
	r.cloudDirs = mounts.CloudDirs(home)
	ctx := context.Background()

	pr, rerr := r.probe(ctx, proto.WorkspaceProbeParams{Root: home})
	if rerr != nil || !pr.Supported || pr.Estimate == nil || pr.Estimate.Files != 2 {
		t.Errorf("probe = %+v, %+v; want supported with 2 files", pr, rerr)
	}
	id := register(t, r, home, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	waitLatest(t, r, id, "Library/keep.txt", content("keep"))

	// CloudStorage does not exist yet, so it is not reported.
	drive := proto.StatusItem{Path: "Library/Mobile Documents", Detail: "cloud folder"}
	storage := proto.StatusItem{Path: "Library/CloudStorage", Detail: "cloud folder"}
	waitStatus(t, r, id, listsOnly(drive))

	// One made later is not entered either.
	writeFile(t, filepath.Join(home, inStorage), "cloud")
	writeFile(t, filepath.Join(home, inDrive), "cloud again")
	waitStatus(t, r, id, listsOnly(storage, drive))
	b, rerr := r.barrier(ctx, proto.CheckpointBarrierParams{WorkspaceID: id, TimeoutMS: 5000})
	for _, it := range []proto.StatusItem{storage, drive} {
		gap := proto.BarrierGap{Path: it.Path, Reason: proto.BarrierUnsupportedFilesystem, FSType: it.Detail}
		if rerr != nil || !slices.Contains(b.Gaps, gap) {
			t.Errorf("barrier = %+v, %+v; want the gap %+v", b, rerr, gap)
		}
	}
	for _, rel := range []string{inDrive, inStorage} {
		if vs := versionsOf(t, r, id, rel); len(vs) != 0 {
			t.Errorf("versions of %s = %v, want none", rel, vs)
		}
	}
}
