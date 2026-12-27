package daemon

// Tests of the store permission check (P1-FR-81, T1.6.1).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

const permWS = "0123456789abcdef0123456789abcdef"

// permStore builds a store under a new data directory as the daemon lays
// it out (architecture section 4): directories 0700, files 0600, a sealed
// pack 0400, and Git links that keep the modes of their objects.
func permStore(t *testing.T) string {
	t.Helper()
	data := filepath.Join(t.TempDir(), "data")
	ws := "workspaces/" + permWS + "/"
	for _, e := range []struct {
		rel  string
		mode fs.FileMode
	}{
		{"", fs.ModeDir | 0o700},
		{"store.toml", 0o600},
		{"keys", fs.ModeDir | 0o700},
		{"keys/master.key", 0o600},
		{"workspaces", fs.ModeDir | 0o700},
		{ws, fs.ModeDir | 0o700},
		{ws + "meta.sqlite3", 0o600},
		{ws + "meta.sqlite3-wal", 0o600},
		{ws + "alive", 0o600},
		{ws + "packs", fs.ModeDir | 0o700},
		{ws + "packs/00", fs.ModeDir | 0o700},
		{ws + "packs/00/0000000001.pack", 0o400},
		{ws + "packs/00/0000000002.pack.open", 0o600},
		{ws + "gitlinks", fs.ModeDir | 0o700},
		{ws + "gitlinks/.git", fs.ModeDir | 0o700},
		{ws + "gitlinks/.git/objects", fs.ModeDir | 0o700},
		{ws + "gitlinks/.git/objects/ab", fs.ModeDir | 0o700},
		{ws + "gitlinks/.git/objects/ab/cdef", 0o444},
		{ws + "gitlinks/.git/objects/ab/0123", 0o644},
		{ws + "gitlinks/.git/objects/info", fs.ModeDir | 0o700},
		{ws + "gitlinks/.git/objects/info/commit-graph", 0o666},
		{ws + "gitlinks/.gone", fs.ModeDir | 0o700},
		{ws + "gitlinks/.gone/.git", fs.ModeDir | 0o700},
		{ws + "gitlinks/.gone/.git/objects", fs.ModeDir | 0o700},
		{ws + "gitlinks/.gone/.git/objects/ab", fs.ModeDir | 0o700},
		{ws + "gitlinks/.gone/.git/objects/ab/4567~42", 0o644},
	} {
		p := filepath.Join(data, e.rel)
		var err error
		if e.mode.IsDir() {
			err = os.Mkdir(p, 0o700)
		} else {
			err = os.WriteFile(p, []byte(e.rel), 0o600)
		}
		if err == nil {
			err = os.Chmod(p, e.mode.Perm())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return data
}

// writeStoreFile writes a file into the store as the daemon would, with
// its missing folders 0700 and the file 0600, so the permission check
// (P1-FR-81) passes.
func writeStoreFile(t *testing.T, p, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// storeModes describes every entry under dir: mode, size and modification
// time.
func storeModes(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if errors.Is(err, fs.ErrPermission) { // in a folder that cannot be entered
			out[p] = "cannot be entered"
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err != nil {
			return err
		}
		out[p] = fmt.Sprintf("%v %d %d", fi.Mode(), fi.Size(), fi.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameModes(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	for p, d := range before {
		if after[p] != d {
			t.Errorf("%s changed %s: %q, now %q", what, p, d, after[p])
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			t.Errorf("%s created %s", what, p)
		}
	}
}

// A store laid out as the daemon makes it passes, whatever the modes of
// the files under gitlinks/, and the check changes no mode. A store that
// does not exist yet passes too.
func TestStorePermissionsAccepted(t *testing.T) {
	data := permStore(t)
	before := storeModes(t, data)
	if err := checkStorePermissions(data, os.Getuid()); err != nil {
		t.Errorf("check of a 0700/0600 store: %v", err)
	}
	sameModes(t, "the check", before, storeModes(t, data))

	if err := checkStorePermissions(filepath.Join(t.TempDir(), "none"), os.Getuid()); err != nil {
		t.Errorf("check of a store not created yet: %v", err)
	}

	// A data directory that is a symlink is followed, and what it holds
	// is checked.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	if err := checkStorePermissions(link, os.Getuid()); err != nil {
		t.Errorf("check through a symlinked data directory: %v", err)
	}
	if err := os.Chmod(filepath.Join(data, "store.toml"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkStorePermissions(link, os.Getuid()); !errors.Is(err, errStorePermissions) ||
		!strings.Contains(err.Error(), filepath.Join(link, "store.toml")) {
		t.Errorf("check through a symlinked data directory with a 0644 store.toml: %v, want errStorePermissions naming it", err)
	}
}

// P1-FR-81: a directory wider than 0700, a file wider than 0600 (group or
// other bits), or a symbolic link anywhere in the store is refused, naming
// the entry, and its mode is not changed. The directories under gitlinks/
// are checked.
func TestStorePermissionsRefused(t *testing.T) {
	ws := "workspaces/" + permWS + "/"
	for _, c := range []struct {
		rel  string
		mode fs.FileMode // 0: make rel a symlink instead
	}{
		{"", 0o755},
		{"", 0o710},
		{"store.toml", 0o644},
		{"keys", 0o750},
		{"keys/master.key", 0o640},
		{"workspaces", 0o701},
		{ws, 0o770},
		{ws + "meta.sqlite3", 0o604},
		{ws + "meta.sqlite3-wal", 0o644},
		{ws + "alive", 0o620},
		{ws + "packs/00", 0o711},
		{ws, 0o600},              // listed, not entered: lstat of a child fails
		{ws + "packs/00", 0o400}, // the same, read only
		{ws + "packs/00/0000000001.pack", 0o444},
		{ws + "packs/00/0000000002.pack.open", 0o660},
		{ws + "gitlinks", 0o755},
		{ws + "gitlinks/.git/objects/ab", 0o750},
		{ws + "packs/00/link", 0},
		{"workspaces/fedcba9876543210fedcba9876543210", 0},
	} {
		name := fmt.Sprintf("%s %04o", c.rel, c.mode)
		t.Run(name, func(t *testing.T) {
			data := permStore(t)
			p := filepath.Join(data, c.rel)
			if c.mode == 0 {
				if err := os.Symlink(t.TempDir(), p); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Chmod(p, c.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(p, 0o700) }) // so the temp dir can be removed
			before := storeModes(t, data)
			err := checkStorePermissions(data, os.Getuid())
			if !errors.Is(err, errStorePermissions) {
				t.Fatalf("check: %v, want errStorePermissions", err)
			}
			var pe *permissionError
			if !errors.As(err, &pe) || pe.path != filepath.Clean(p) {
				t.Errorf("check: %v, want the path %s", err, filepath.Clean(p))
			}
			sameModes(t, "the check", before, storeModes(t, data))
		})
	}
}

// An entry owned by another user is refused. The check runs as uid + 1, so
// every entry is another user's.
func TestStorePermissionsOwner(t *testing.T) {
	data := permStore(t)
	err := checkStorePermissions(data, os.Getuid()+1)
	if !errors.Is(err, errStorePermissions) || !strings.Contains(err.Error(), "owned by uid") ||
		!strings.Contains(err.Error(), data) {
		t.Errorf("check as another user: %v, want errStorePermissions naming the owner of %s", err, data)
	}
}

// wantStorePermissions fails unless rerr is a store_permissions error that
// names path.
func wantStorePermissions(t *testing.T, what string, rerr *rpcError, path string) {
	t.Helper()
	if rerr == nil || rerr.Code != proto.CodeStorePermissions || rerr.Message != "store_permissions" {
		t.Errorf("%s: error %+v, want %d store_permissions", what, rerr, proto.CodeStorePermissions)
		return
	}
	if d, ok := rerr.Data.(proto.StorePermissionsData); !ok || d.Path != path {
		t.Errorf("%s: error data %+v, want the path %s", what, rerr.Data, path)
	}
}

func wantRefusedStatus(t *testing.T, r *registry, id string) {
	t.Helper()
	res := statusOf(t, r, id)
	if res.State != proto.StateUnprotected || !slices.Equal(causes(res), []string{causeStorePermissions}) {
		t.Errorf("status of %s = %+v, want unprotected with only store_permissions", id, res)
	}
}

// P1-FR-81 at daemon start: a store with a directory wider than 0700 is
// not opened. No capture starts and nothing under $DATA_DIR changes;
// status says store_permissions; registration, settings.set,
// workspace.pause, workspace.resume and timeline.list are refused naming
// the directory. Once the mode is
// fixed, a registration opens the store, and the Git link, whose 0644 mode
// is its object's, was never changed.
func TestStartRefusesOpenStore(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	const obj = ".git/objects/ab/cdef"
	writeFile(t, filepath.Join(root, obj), "object")
	if err := os.Chmod(filepath.Join(root, obj), 0o644); err != nil {
		t.Fatal(err)
	}
	id := register(t, r, root, false)
	waitLinked(t, r, id, root, obj)
	settle(t, r, id, root)
	r.stop()

	wsDir := filepath.Join(r.dataDir, workspacesDir, id)
	if err := os.Chmod(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	before := storeModes(t, r.dataDir)
	n := restart(t, r)
	if captureOf(n, id) != nil {
		t.Error("a capture runs on a store with a 0755 workspace directory")
	}
	wantRefusedStatus(t, n, id)
	ctx := context.Background()
	for _, rt := range []string{root, realTemp(t)} {
		_, rerr := n.register(ctx, proto.WorkspaceRegisterParams{Root: rt})
		wantStorePermissions(t, "register "+rt, rerr, wsDir)
	}
	wantStorePermissions(t, "settings.set", setSetting(n, id, "exclude", `["dist/"]`), wsDir)
	_, rerr := n.pause(ctx, proto.WorkspacePauseParams{WorkspaceID: id})
	wantStorePermissions(t, "workspace.pause", rerr, wsDir)
	_, rerr = n.resume(ctx, proto.WorkspaceResumeParams{WorkspaceID: id})
	wantStorePermissions(t, "workspace.resume", rerr, wsDir)
	_, rerr = n.timeline(ctx, proto.TimelineListParams{WorkspaceID: id, Limit: 10})
	wantStorePermissions(t, "timeline.list", rerr, wsDir)
	if captureOf(n, id) != nil {
		t.Error("a capture started on the refused store")
	}
	sameModes(t, "a daemon on a refused store", before, storeModes(t, n.dataDir))

	if err := os.Chmod(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := register(t, n, root, false); got != id {
		t.Errorf("registration after the fix: id %s, want %s", got, id)
	}
	settle(t, n, id, root)
	if fi, err := os.Lstat(linkPath(n, id, obj)); err != nil || fi.Mode() != 0o644 {
		t.Errorf("Git link: %v, %v; want mode 0644, never changed", fi, err)
	}
}

// P1-FR-81 at registration: a store that becomes too open while the
// daemon runs is refused at the next registration. Every capture stops and
// status says store_permissions, also in a status.changed. Once the mode
// is fixed, a registration opens the store again and every registered
// workspace is captured, including a change made while it was refused.
func TestRegisterRefusesOpenStoreWhileRunning(t *testing.T) {
	r := testRegistry(t, rootExt4)
	a, b := realTemp(t), realTemp(t)
	idA, idB := register(t, r, a, false), register(t, r, b, false)
	settle(t, r, idA, a)
	settle(t, r, idB, b)

	var mu sync.Mutex
	last := map[string]proto.StatusChangedParams{}
	notify := func(p proto.StatusChangedParams) {
		mu.Lock()
		defer mu.Unlock()
		last[p.WorkspaceID] = p
	}
	r.notify.Store(&notify)

	toml := filepath.Join(r.dataDir, storeFileName)
	if err := os.Chmod(toml, 0o644); err != nil {
		t.Fatal(err)
	}
	_, rerr := r.register(context.Background(), proto.WorkspaceRegisterParams{Root: a})
	wantStorePermissions(t, "register", rerr, toml)
	for _, id := range []string{idA, idB} {
		if captureOf(r, id) != nil {
			t.Errorf("capture of %s still runs on a refused store", id)
		}
		wantRefusedStatus(t, r, id)
		mu.Lock()
		p := last[id]
		mu.Unlock()
		if p.State != proto.StateUnprotected || len(p.Reasons) != 1 || p.Reasons[0].Cause != causeStorePermissions {
			t.Errorf("last status.changed of %s = %+v, want unprotected with store_permissions", id, p)
		}
	}
	if fi, err := os.Stat(toml); err != nil || fi.Mode() != 0o644 {
		t.Errorf("store.toml: %v, %v; want mode 0644 left as it is", fi, err)
	}
	writeFile(t, filepath.Join(b, "while-refused.txt"), "refused")

	if err := os.Chmod(toml, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := register(t, r, a, false); got != idA {
		t.Errorf("registration after the fix: id %s, want %s", got, idA)
	}
	if captureOf(r, idB) == nil {
		t.Fatal("the other workspace is not captured after the store opened again")
	}
	waitLatest(t, r, idB, "while-refused.txt", content("refused"))
	settle(t, r, idA, a)
}

// P1-FR-81 exemption: the files under gitlinks/ keep the modes of their
// Git objects (0444, 0644, 0666 here); the store opens at start and at
// registration, and those modes are never changed. A directory under
// gitlinks/ wider than 0700 is refused.
func TestGitlinkFilesExempt(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	objs := map[string]fs.FileMode{
		".git/objects/ab/cdef":           0o444,
		".git/objects/pack/pack-1.pack":  0o644,
		".git/objects/info/commit-graph": 0o666,
	}
	var rels []string
	for rel, m := range objs {
		writeFile(t, filepath.Join(root, rel), rel)
		if err := os.Chmod(filepath.Join(root, rel), m); err != nil {
			t.Fatal(err)
		}
		rels = append(rels, rel)
	}
	id := register(t, r, root, false)
	waitLinked(t, r, id, root, rels...)
	settle(t, r, id, root)
	n := restart(t, r)
	if captureOf(n, id) == nil {
		t.Fatalf("no capture after a restart on a store whose Git links are 0444, 0644 and 0666; status %+v", statusOf(t, n, id))
	}
	if got := register(t, n, root, false); got != id {
		t.Errorf("registration: id %s, want %s", got, id)
	}
	for rel, m := range objs {
		if fi, err := os.Lstat(linkPath(n, id, rel)); err != nil || fi.Mode() != m {
			t.Errorf("link of %s: %v, %v; want mode %04o, never changed", rel, fi, err, m)
		}
	}

	dir := filepath.Dir(linkPath(n, id, ".git/objects/ab/cdef"))
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, rerr := n.register(context.Background(), proto.WorkspaceRegisterParams{Root: root})
	wantStorePermissions(t, "register with a 0755 folder under gitlinks/", rerr, dir)
}

// Review of 3b61ef4, blocking 1: history.purge.prepare and history.purge
// on a refused store are refused too. They hand out no token, delete
// nothing and do not load the store (which removes .new-* folders), so a
// registration that finds the store fixed captures every workspace again.
func TestPurgeRefusedStore(t *testing.T) {
	r := testRegistry(t, rootExt4)
	a, b := realTemp(t), realTemp(t)
	idA, idB := register(t, r, a, false), register(t, r, b, false)
	settle(t, r, idA, a)
	settle(t, r, idB, b)
	tok := prepare(t, r, proto.HistoryPurgePrepareParams{All: true})

	ctx := context.Background()
	toml := filepath.Join(r.dataDir, storeFileName)
	if err := os.Chmod(toml, 0o644); err != nil {
		t.Fatal(err)
	}
	_, rerr := r.register(ctx, proto.WorkspaceRegisterParams{Root: a})
	wantStorePermissions(t, "register", rerr, toml)
	leftover := filepath.Join(r.dataDir, workspacesDir, ".new-"+permWS)
	if err := os.Mkdir(leftover, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []proto.HistoryPurgePrepareParams{{Root: b}, {WorkspaceID: idB}, {All: true}} {
		res, rerr := r.purgePrepare(ctx, p)
		wantStorePermissions(t, fmt.Sprintf("history.purge.prepare %+v", p), rerr, toml)
		if res.ConfirmToken != "" {
			t.Errorf("history.purge.prepare %+v on a refused store gave a token", p)
		}
	}
	wantStorePermissions(t, "history.purge", purge(r, proto.HistoryPurgeParams{All: true, ConfirmToken: tok.ConfirmToken}), toml)
	for _, d := range []string{leftover, filepath.Join(r.dataDir, workspacesDir, idA), filepath.Join(r.dataDir, workspacesDir, idB)} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s after purge calls on a refused store: %v", d, err)
		}
	}

	if err := os.Chmod(toml, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := register(t, r, a, false); got != idA {
		t.Errorf("registration after the fix: id %s, want %s", got, idA)
	}
	if captureOf(r, idB) == nil {
		t.Fatal("after the fix, workspace B has no capture")
	}
	settle(t, r, idB, b)
}

// Review of 3b61ef4, nit 1: a folder of the store that cannot be read
// (mode 0000) cannot be checked. At start the store is refused as for a
// wider mode: status says store_permissions, and settings.set,
// workspace.pause and workspace.resume are refused naming the folder, which
// is not changed. After chmod 700 a registration opens the store.
func TestStartRefusesUnreadableStoreFolder(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	settle(t, r, id, root)
	r.stop()

	packs := filepath.Join(r.dataDir, workspacesDir, id, "packs")
	if err := os.Chmod(packs, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(packs, 0o700) })
	n := restart(t, r)
	if captureOf(n, id) != nil {
		t.Error("a capture runs on a store with a folder that cannot be read")
	}
	wantRefusedStatus(t, n, id)
	ctx := context.Background()
	wantStorePermissions(t, "settings.set", setSetting(n, id, "exclude", `["dist/"]`), packs)
	_, rerr := n.pause(ctx, proto.WorkspacePauseParams{WorkspaceID: id})
	wantStorePermissions(t, "workspace.pause", rerr, packs)
	_, rerr = n.resume(ctx, proto.WorkspaceResumeParams{WorkspaceID: id})
	wantStorePermissions(t, "workspace.resume", rerr, packs)
	_, rerr = n.register(ctx, proto.WorkspaceRegisterParams{Root: root})
	wantStorePermissions(t, "register", rerr, packs)
	if fi, err := os.Lstat(packs); err != nil || fi.Mode().Perm() != 0 {
		t.Errorf("packs: %v, %v; want mode 0000 left as it is", fi, err)
	}

	if err := os.Chmod(packs, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := register(t, n, root, false); got != id {
		t.Errorf("registration after the fix: id %s, want %s", got, id)
	}
	settle(t, n, id, root)
}

// Review of 1e5e1f1, should-fix 1: a store folder that can be listed but
// not entered (mode 0600) cannot be checked. A registration that finds it
// refuses with store_permissions naming the folder and stops the
// captures; a daemon started on it names the folder too, not a file in
// it.
func TestRegisterRefusesUnenterableStoreFolder(t *testing.T) {
	r := testRegistry(t, rootExt4)
	a, b := realTemp(t), realTemp(t)
	idA, idB := register(t, r, a, false), register(t, r, b, false)
	settle(t, r, idA, a)
	settle(t, r, idB, b)

	wsDir := filepath.Join(r.dataDir, workspacesDir, idA)
	if err := os.Chmod(wsDir, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(wsDir, 0o700) })
	_, rerr := r.register(context.Background(), proto.WorkspaceRegisterParams{Root: b})
	wantStorePermissions(t, "register", rerr, wsDir)
	for _, id := range []string{idA, idB} {
		if captureOf(r, id) != nil {
			t.Errorf("capture of %s still runs on a refused store", id)
		}
	}

	n := restart(t, r)
	wantRefusedStatus(t, n, idB)
	wantStorePermissions(t, "settings.set after a restart", setSetting(n, idB, "exclude", `["dist/"]`), wsDir)

	if err := os.Chmod(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := register(t, n, b, false); got != idB {
		t.Errorf("registration after the fix: id %s, want %s", got, idB)
	}
	settle(t, n, idA, a)
}

// Review of 1e5e1f1, nit 1: a $DATA_DIR that is a regular file fails with
// a permissionError, so the store_permissions data names it.
func TestStorePermissionsDataDirNotADirectory(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(data, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := checkStorePermissions(data, os.Getuid())
	var pe *permissionError
	if !errors.As(err, &pe) || pe.path != data {
		t.Errorf("check of a file: %v, want a permissionError naming %s", err, data)
	}
	if d := storePermissionsError(err).Data.(proto.StorePermissionsData); d.Path != data {
		t.Errorf("store_permissions data %+v, want the path %s", d, data)
	}
}

// Review of 1e5e1f1, nit 2: history.purge {all} on a refused store whose
// only target has no root (a workspace folder without a database, which
// purge removes with removeStore) is refused and removes nothing.
func TestPurgeAllRefusedStoreWithoutRoots(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	settle(t, r, id, root)
	r.stop()
	wsDir := filepath.Join(r.dataDir, workspacesDir, id)
	for _, name := range []string{store.MetaFileName, store.MetaFileName + "-wal", store.MetaFileName + "-shm"} {
		if err := os.Remove(filepath.Join(wsDir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	n := restart(t, r)
	tok := prepare(t, n, proto.HistoryPurgePrepareParams{All: true})
	if len(tok.Workspaces) != 1 || tok.Workspaces[0].WorkspaceID != id || tok.Workspaces[0].Root != "" {
		t.Fatalf("prepare all: %+v, want only %s without a root", tok.Workspaces, id)
	}

	toml := filepath.Join(n.dataDir, storeFileName)
	if err := os.Chmod(toml, 0o644); err != nil {
		t.Fatal(err)
	}
	_, rerr := n.register(context.Background(), proto.WorkspaceRegisterParams{Root: root})
	wantStorePermissions(t, "register", rerr, toml)
	wantStorePermissions(t, "history.purge all", purge(n, proto.HistoryPurgeParams{All: true, ConfirmToken: tok.ConfirmToken}), toml)
	if _, err := os.Stat(wsDir); err != nil {
		t.Errorf("%s after history.purge on a refused store: %v", wsDir, err)
	}
}
