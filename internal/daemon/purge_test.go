package daemon

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// workspaceWithHistory registers a root with one deleted and one live file
// captured, so the history holds content the disk no longer has.
func workspaceWithHistory(t *testing.T, r *registry) (id, root string) {
	t.Helper()
	root = realTemp(t)
	writeFile(t, filepath.Join(root, "old.txt"), "old content")
	writeFile(t, filepath.Join(root, "keep.txt"), "keep content")
	id = register(t, r, root, true)
	waitLatest(t, r, id, "old.txt", content("old content"))
	waitLatest(t, r, id, "keep.txt", content("keep content"))
	if err := os.Remove(filepath.Join(root, "old.txt")); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "old.txt", version{kind: store.VersionTombstone})
	return id, root
}

func prepare(t *testing.T, r *registry, p proto.HistoryPurgePrepareParams) proto.HistoryPurgePrepareResult {
	t.Helper()
	res, rerr := r.purgePrepare(context.Background(), p)
	if rerr != nil {
		t.Fatalf("history.purge.prepare %+v: %+v", p, rerr)
	}
	if res.ConfirmToken == "" {
		t.Fatalf("history.purge.prepare %+v: no token", p)
	}
	return res
}

func purge(r *registry, p proto.HistoryPurgeParams) *rpcError {
	_, rerr := r.purge(context.Background(), p)
	return rerr
}

// hasOld reports whether the history of id still has the deleted file.
func hasOld(t *testing.T, r *registry, id string) bool {
	t.Helper()
	return len(rowsOf(t, r, id, "old.txt")) > 0
}

// wantFiles checks that the workspace files are what they were.
func wantFiles(t *testing.T, root string) {
	t.Helper()
	var got []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(root, p)
			b, rerr := os.ReadFile(p)
			got, err = append(got, rel+"="+string(b)), rerr
		}
		return err
	})
	if err != nil || strings.Join(got, ",") != "keep.txt=keep content" {
		t.Errorf("workspace files after a purge: %v, %v", got, err)
	}
}

func leftovers(t *testing.T, r *registry) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(r.dataDir, workspacesDir, newPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// T1.6.3: a purge deletes the history of one workspace, not its files, its
// settings, or another workspace; the folder stays protected.
func TestPurgeWorkspace(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	other, otherRoot := workspaceWithHistory(t, r)
	mustSet(t, r, id, "exclude", `["gen/"]`)

	res := prepare(t, r, proto.HistoryPurgePrepareParams{Root: root})
	if len(res.Workspaces) != 1 || res.Workspaces[0] != (proto.PurgeWorkspace{WorkspaceID: id, Root: root}) || res.Bytes <= 0 {
		t.Fatalf("prepare: %+v", res)
	}
	if !hasOld(t, r, id) {
		t.Fatal("prepare deleted history")
	}
	if rerr := purge(r, proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge: %+v", rerr)
	}

	if hasOld(t, r, id) {
		t.Error("the deleted file is still in the history")
	}
	if l := leftovers(t, r); len(l) != 0 {
		t.Errorf("left on disk: %v", l)
	}
	if !hasOld(t, r, other) {
		t.Error("another workspace lost its history")
	}
	wantFiles(t, root)
	wantFiles(t, otherRoot)

	// Still registered and protected, with its settings.
	if got := register(t, r, root, true); got != id {
		t.Errorf("re-register gave %s, want %s", got, id)
	}
	waitLatest(t, r, id, "keep.txt", content("keep content"))
	st, err := r.workspaceState(context.Background(), id)
	if err != nil || len(st.settings.Exclude) != 1 || !st.protectSecrets {
		t.Errorf("settings after a purge: %+v, %v", st, err)
	}
}

// A paused workspace stays paused, and nothing is copied again.
func TestPurgePaused(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	if _, rerr := r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: id}); rerr != nil {
		t.Fatalf("pause: %+v", rerr)
	}
	res := prepare(t, r, proto.HistoryPurgePrepareParams{WorkspaceID: id})
	if rerr := purge(r, proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge: %+v", rerr)
	}
	if got := r.stateNow(id); got != proto.StatePaused {
		t.Errorf("state after a purge: %s, want paused", got)
	}
	if hasOld(t, r, id) || len(rowsOf(t, r, id, "keep.txt")) != 0 {
		t.Error("history of a paused workspace after a purge")
	}
	wantFiles(t, root)
}

// Without the token of exactly this scope nothing is deleted, and a token
// works once, for a short time.
func TestPurgeToken(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, _ := workspaceWithHistory(t, r)
	other, _ := workspaceWithHistory(t, r)
	token := func() string {
		return prepare(t, r, proto.HistoryPurgePrepareParams{WorkspaceID: id}).ConfirmToken
	}
	refused := func(name string, p proto.HistoryPurgeParams) {
		t.Helper()
		if rerr := purge(r, p); rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("%s: %+v, want invalid params", name, rerr)
		}
		if !hasOld(t, r, id) || !hasOld(t, r, other) {
			t.Fatalf("%s: history was deleted", name)
		}
	}
	refused("no token", proto.HistoryPurgeParams{WorkspaceID: id})
	refused("made-up token", proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: newID()})
	tok := token()
	refused("another workspace", proto.HistoryPurgeParams{WorkspaceID: other, ConfirmToken: tok})
	refused("a token used once", proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: tok})
	refused("all with a token for one", proto.HistoryPurgeParams{All: true, ConfirmToken: token()})
	refused("both scopes", proto.HistoryPurgeParams{WorkspaceID: id, All: true, ConfirmToken: token()})
	refused("no scope", proto.HistoryPurgeParams{ConfirmToken: token()})

	tok = token()
	t.Cleanup(func() { purgeNow = time.Now })
	purgeNow = func() time.Time { return time.Now().Add(purgeTTL + time.Second) }
	refused("expired token", proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: tok})
}

func TestPurgePrepareRefuses(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]proto.HistoryPurgePrepareParams{
		"no scope":          {},
		"two scopes":        {WorkspaceID: id, All: true},
		"unknown id":        {WorkspaceID: newID()},
		"not an id":         {WorkspaceID: "../x"},
		"a folder inside":   {Root: filepath.Join(root, "sub")},
		"a parent folder":   {Root: filepath.Dir(root)},
		"a relative folder": {Root: "app"},
		"a gone folder":     {Root: filepath.Join(filepath.Dir(root), "gone")},
	} {
		if _, rerr := r.purgePrepare(context.Background(), p); rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("%s: %+v, want invalid params", name, rerr)
		}
	}
}

func TestPurgeAll(t *testing.T) {
	r := testRegistry(t, rootExt4)
	a, rootA := workspaceWithHistory(t, r)
	b, _ := workspaceWithHistory(t, r)

	// A folder registered after the confirmation was not part of it.
	res := prepare(t, r, proto.HistoryPurgePrepareParams{All: true})
	c, _ := workspaceWithHistory(t, r)
	if rerr := purge(r, proto.HistoryPurgeParams{All: true, ConfirmToken: res.ConfirmToken}); rerr == nil {
		t.Fatal("purge of all went ahead with a workspace the user did not see")
	}
	if !hasOld(t, r, a) || !hasOld(t, r, c) {
		t.Fatal("a refused purge deleted history")
	}

	res = prepare(t, r, proto.HistoryPurgePrepareParams{All: true})
	if len(res.Workspaces) != 3 {
		t.Fatalf("prepare all: %+v", res.Workspaces)
	}
	if rerr := purge(r, proto.HistoryPurgeParams{All: true, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge all: %+v", rerr)
	}
	for _, id := range []string{a, b, c} {
		if hasOld(t, r, id) {
			t.Errorf("workspace %s still has history", id)
		}
	}
	wantFiles(t, rootA)
}

// A history whose database cannot be read is removed entirely by --all.
func TestPurgeAllUnreadable(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, _ := workspaceWithHistory(t, r)
	bad := newID()
	dir := filepath.Join(r.dataDir, workspacesDir, bad)
	writeStoreFile(t, filepath.Join(dir, store.MetaFileName), "not a database")
	n := restart(t, r)
	res := prepare(t, n, proto.HistoryPurgePrepareParams{All: true})
	if len(res.Workspaces) != 2 {
		t.Fatalf("prepare all: %+v", res.Workspaces)
	}
	if rerr := purge(n, proto.HistoryPurgeParams{All: true, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge all: %+v", rerr)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("unreadable history still on disk: %v", err)
	}
	if hasOld(t, n, id) || len(n.unreadable) != 0 {
		t.Errorf("after purge all: unreadable %v", n.unreadable)
	}
}

// A restore that is being applied needs its copies: nothing is deleted.
func TestPurgeRestoreApplying(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, _ := workspaceWithHistory(t, r)
	other, _ := workspaceWithHistory(t, r)
	res := prepare(t, r, proto.HistoryPurgePrepareParams{All: true})
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO restores(id, state, plan, created_at_ms) VALUES (7, 1, x'00', 1)`); err != nil {
		t.Fatal(err)
	}
	rerr := purge(r, proto.HistoryPurgeParams{All: true, ConfirmToken: res.ConfirmToken})
	if rerr == nil || rerr.Code != proto.CodeRestoreApplying {
		t.Fatalf("purge during a restore: %+v", rerr)
	}
	if !hasOld(t, r, id) || !hasOld(t, r, other) {
		t.Error("history was deleted during a restore")
	}
}

// History that could not be removed is not reported as deleted, and the
// next start removes it.
func TestPurgeRemovalFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only folder")
	}
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	stuck := filepath.Join(r.dataDir, workspacesDir, id, "stuck")
	writeStoreFile(t, filepath.Join(stuck, "file"), "x")
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	unstick := func() {
		m, _ := filepath.Glob(filepath.Join(r.dataDir, workspacesDir, newPrefix+"*", "stuck"))
		for _, p := range m {
			os.Chmod(p, 0o700)
		}
	}
	t.Cleanup(unstick)
	res := prepare(t, r, proto.HistoryPurgePrepareParams{WorkspaceID: id})
	rerr := purge(r, proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: res.ConfirmToken})
	if rerr == nil || rerr.Code != proto.CodeInternalError || !strings.Contains(rerr.Message, "still on disk") {
		t.Fatalf("purge that cannot remove: %+v", rerr)
	}
	if len(leftovers(t, r)) != 1 {
		t.Fatalf("leftovers: %v", leftovers(t, r))
	}

	// A start with the leftover still stuck protects the folders anyway.
	n := restart(t, r)
	if got := register(t, n, root, true); got != id {
		t.Fatalf("register gave %s, want %s", got, id)
	}
	unstick()
	n = restart(t, n)
	if l := leftovers(t, n); len(l) != 0 {
		t.Errorf("left after the next start: %v", l)
	}
}

// Purges run one at a time with the other calls that change a workspace:
// two purges, a registration, a pause and a resume at once leave the
// workspace registered under its id, with no leftover.
func TestPurgeConcurrent(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	tokens := []string{
		prepare(t, r, proto.HistoryPurgePrepareParams{WorkspaceID: id}).ConfirmToken,
		prepare(t, r, proto.HistoryPurgePrepareParams{Root: root}).ConfirmToken,
	}
	ctx := context.Background()
	errs := make(chan *rpcError, 5)
	for _, tok := range tokens {
		go func() { errs <- purge(r, proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: tok}) }()
	}
	go func() {
		_, rerr := r.register(ctx, proto.WorkspaceRegisterParams{Root: root, ProtectSecrets: true})
		errs <- rerr
	}()
	go func() {
		_, rerr := r.pause(ctx, proto.WorkspacePauseParams{WorkspaceID: id})
		if rerr == nil {
			_, rerr = r.resume(ctx, proto.WorkspaceResumeParams{WorkspaceID: id})
		}
		errs <- rerr
	}()
	go func() {
		_, rerr := r.status(ctx, proto.WorkspaceStatusParams{WorkspaceID: id})
		errs <- rerr
	}()
	for range 5 {
		if rerr := <-errs; rerr != nil {
			t.Errorf("concurrent call: %+v", rerr)
		}
	}
	if hasOld(t, r, id) {
		t.Error("the deleted file is still in the history")
	}
	if l := leftovers(t, r); len(l) != 0 {
		t.Errorf("left on disk: %v", l)
	}
	if got := register(t, r, root, true); got != id {
		t.Errorf("re-register gave %s, want %s", got, id)
	}
	waitLatest(t, r, id, "keep.txt", content("keep content"))
	wantFiles(t, root)
}

// T1.6.3 review: a folder that was deleted keeps its history, and a purge
// by its path still finds it.
func TestPurgeGoneRoot(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	res := prepare(t, r, proto.HistoryPurgePrepareParams{Root: root + "/"})
	if len(res.Workspaces) != 1 || res.Workspaces[0] != (proto.PurgeWorkspace{WorkspaceID: id, Root: root}) {
		t.Fatalf("prepare of a gone folder: %+v", res)
	}
	if rerr := purge(r, proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge of a gone folder: %+v", rerr)
	}
	if hasOld(t, r, id) {
		t.Error("the deleted file is still in the history")
	}
}

// T1.6.3 review: --all also removes the workspace folders that no
// registered root uses: one without a database, and the second folder of
// a root that two databases give. Entries that are not workspace folders
// are left alone.
func TestPurgeAllOrphans(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	ws := filepath.Join(r.dataDir, workspacesDir)
	noDB := newID()
	writeStoreFile(t, filepath.Join(ws, noDB, "packs", "00", "0000000001.pack"), "old pack")
	r.stop()
	dup := newID()
	for _, name := range []string{store.MetaFileName, store.MetaFileName + "-wal"} {
		b, err := os.ReadFile(filepath.Join(ws, id, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		writeStoreFile(t, filepath.Join(ws, dup, name), string(b))
	}
	writeStoreFile(t, filepath.Join(ws, "not-a-workspace", "file"), "x")
	n := restart(t, r)
	used := register(t, n, root, true)
	extra := map[string]string{id: dup, dup: id}[used]
	if extra == "" {
		t.Fatalf("register gave %s, want %s or %s", used, id, dup)
	}

	res := prepare(t, n, proto.HistoryPurgePrepareParams{All: true})
	got := map[string]string{}
	for _, w := range res.Workspaces {
		got[w.WorkspaceID] = w.Root
	}
	want := map[string]string{used: root, extra: "", noDB: ""}
	if len(got) != len(want) || got[used] != root || got[extra] != "" || got[noDB] != "" {
		t.Fatalf("prepare all: %+v, want %v", res.Workspaces, want)
	}
	if rerr := purge(n, proto.HistoryPurgeParams{All: true, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge all: %+v", rerr)
	}
	for _, d := range []string{extra, noDB} {
		if _, err := os.Lstat(filepath.Join(ws, d)); !os.IsNotExist(err) {
			t.Errorf("workspace folder %s still on disk: %v", d, err)
		}
	}
	if _, err := os.Stat(filepath.Join(ws, "not-a-workspace", "file")); err != nil {
		t.Errorf("an entry that is not a workspace folder was touched: %v", err)
	}
	if hasOld(t, n, used) {
		t.Error("the registered workspace still has its history")
	}
	if got := register(t, n, root, true); got != used {
		t.Errorf("re-register gave %s, want %s", got, used)
	}
	if l := leftovers(t, n); len(l) != 0 {
		t.Errorf("left on disk: %v", l)
	}
}

// T1.6.3 review (ee5d612), should-fix 1: a registered workspace whose
// database is gone while the daemon runs is an orphan for --all: listed
// with no root and removed, and its root leaves the map and its capture
// stops, as register does on the same condition. A second purge does not
// fail on it.
func TestPurgeAllGoneDatabase(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	other, otherRoot := workspaceWithHistory(t, r)
	ws := filepath.Join(r.dataDir, workspacesDir)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(filepath.Join(ws, id, store.MetaFileName+suffix)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	res := prepare(t, r, proto.HistoryPurgePrepareParams{All: true})
	got := map[string]string{}
	for _, w := range res.Workspaces {
		got[w.WorkspaceID] = w.Root
	}
	if len(got) != 2 || got[id] != "" || got[other] != otherRoot {
		t.Fatalf("prepare all: %+v, want %s with no root and %s", res.Workspaces, id, other)
	}
	if rerr := purge(r, proto.HistoryPurgeParams{All: true, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge all: %+v", rerr)
	}
	if _, err := os.Lstat(filepath.Join(ws, id)); !os.IsNotExist(err) {
		t.Errorf("workspace folder without a database still on disk: %v", err)
	}
	if _, ok := r.roots[root]; ok || r.captures[id] != nil {
		t.Errorf("the removed workspace is still registered (%v) or captured", ok)
	}
	if hasOld(t, r, other) {
		t.Error("the other workspace still has its history")
	}
	res = prepare(t, r, proto.HistoryPurgePrepareParams{All: true})
	if rerr := purge(r, proto.HistoryPurgeParams{All: true, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("second purge all: %+v", rerr)
	}
	if got := register(t, r, root, true); got == id {
		t.Errorf("register gave the removed id %s", id)
	}
	if l := leftovers(t, r); len(l) != 0 {
		t.Errorf("left on disk: %v", l)
	}
}

// T1.6.3 review (ee5d612), nit 1: a deleted folder named through a
// symlinked parent is found: the nearest existing parent is resolved.
func TestPurgeGoneRootSymlink(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	link := filepath.Join(realTemp(t), "link")
	if err := os.Symlink(filepath.Dir(root), link); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	res := prepare(t, r, proto.HistoryPurgePrepareParams{Root: filepath.Join(link, filepath.Base(root))})
	if len(res.Workspaces) != 1 || res.Workspaces[0] != (proto.PurgeWorkspace{WorkspaceID: id, Root: root}) {
		t.Fatalf("prepare of a gone folder through a symlink: %+v", res)
	}
}

// T1.2.17 review (f8d5990), should-fix 1: when the whole folder of a
// workspace is gone, registered or unregistered with its history kept,
// purge --all has nothing left to delete for it: it succeeds, the id
// leaves the maps, and a second purge succeeds too.
func TestPurgeAllGoneStoreFolder(t *testing.T) {
	for _, keep := range []bool{false, true} {
		name := map[bool]string{false: "registered", true: "unregistered with history kept"}[keep]
		t.Run(name, func(t *testing.T) {
			r := testRegistry(t, rootExt4)
			id, root := workspaceWithHistory(t, r)
			other, _ := workspaceWithHistory(t, r)
			if keep {
				mustUnregister(t, r, id, true)
			} else {
				r.mu.Lock()
				r.stopCapture(id) // nothing writes into the folder once it is gone
				r.mu.Unlock()
			}
			if err := os.RemoveAll(filepath.Join(r.dataDir, workspacesDir, id)); err != nil {
				t.Fatal(err)
			}
			for round := 1; round <= 2; round++ {
				res := prepare(t, r, proto.HistoryPurgePrepareParams{All: true})
				if rerr := purge(r, proto.HistoryPurgeParams{All: true, ConfirmToken: res.ConfirmToken}); rerr != nil {
					t.Fatalf("purge all, round %d: %+v", round, rerr)
				}
			}
			if _, ok := r.roots[root]; ok {
				t.Error("the gone workspace is still registered")
			}
			if _, ok := r.unregistered[id]; ok {
				t.Error("the gone workspace is still listed as unregistered")
			}
			if hasOld(t, r, other) {
				t.Error("the other workspace still has its history")
			}
			if l := leftovers(t, r); len(l) != 0 {
				t.Errorf("left on disk: %v", l)
			}
		})
	}
}

// resolveRoot opens the root, which can block on a folder macOS protects,
// so history.purge.prepare does it before it takes the registry lock.
func TestPurgePrepareResolvesOutsideLock(t *testing.T) {
	r := testRegistry(t, rootExt4)
	old := realPath
	t.Cleanup(func() { realPath = old })
	called := false
	realPath = func(p string) (string, error) {
		called = true
		if r.mu.TryLock() {
			r.mu.Unlock()
		} else {
			t.Error("the root is resolved while r.mu is held")
		}
		return p, nil
	}
	r.purgePrepare(context.Background(), proto.HistoryPurgePrepareParams{Root: t.TempDir()})
	if !called {
		t.Error("the root was not resolved")
	}
}
