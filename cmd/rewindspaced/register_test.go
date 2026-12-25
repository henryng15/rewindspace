package main

// Daemon integration tests of registration over the socket (T1.2.13):
// the real daemon, a temp $DATA_DIR and temp workspaces. The crash cases
// need the failpoint build tag and are in tests/fault.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

var idPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// workspace makes a new workspace directory and returns its real path. It
// skips the test when the temp directory is not on a filesystem
// registration accepts (issue #48): set TMPDIR to an ext4, btrfs or xfs
// folder to run it.
func workspace(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rwsws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("/proc/self/mounts")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	list, err := mounts.Parse(f)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := mounts.For(list, dir); !ok || m.Class().Refused() {
		t.Skipf("registration test skipped: the temp directory %s is on %q, which registration refuses; set TMPDIR to an ext4, btrfs or xfs folder", dir, m.Type)
	}
	return dir
}

func register(t *testing.T, c *client, root string, protect bool) rpcReply {
	t.Helper()
	return mustCall(t, c, proto.MethodWorkspaceRegister, proto.WorkspaceRegisterParams{Root: root, ProtectSecrets: protect})
}

// registerID registers root and returns its workspace id.
func registerID(t *testing.T, c *client, root string, protect bool) string {
	t.Helper()
	r := register(t, c, root, protect)
	if r.Error != nil {
		t.Fatalf("register %s: %+v", root, r.Error)
	}
	var res proto.WorkspaceRegisterResult
	if err := json.Unmarshal(r.Result, &res); err != nil {
		t.Fatal(err)
	}
	if !idPattern.MatchString(res.WorkspaceID) {
		t.Fatalf("register %s: workspace id %q, want 32 lowercase hex digits", root, res.WorkspaceID)
	}
	return res.WorkspaceID
}

// wantStoreDamaged fails unless r is a store_damaged error with reason.
func wantStoreDamaged(t *testing.T, r rpcReply, reason string) {
	t.Helper()
	if r.Error == nil || r.Error.Code != proto.CodeStoreDamaged {
		t.Fatalf("got %s %+v, want error %d", r.Result, r.Error, proto.CodeStoreDamaged)
	}
	var d proto.StoreDamagedData
	if err := json.Unmarshal(r.Error.Data, &d); err != nil || d.Reason != reason {
		t.Errorf("store_damaged data %s (%v), want reason %s", r.Error.Data, err, reason)
	}
}

// stop shuts the daemon down over the socket and waits for its exit.
func stop(t *testing.T, e env, p *proc) {
	t.Helper()
	mustCall(t, dial(t, e), proto.MethodShutdown, nil)
	if code := p.wait(t); code != 0 {
		t.Fatalf("daemon exited %d\n%s", code, p.stderr)
	}
}

// snapshot describes every file and directory under dir: name, mode,
// size, modification time and a hash of the content.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		desc := fmt.Sprintf("%v %d %d", fi.Mode(), fi.Size(), fi.ModTime().UnixNano())
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			desc += " " + hex.EncodeToString(sum[:])
		}
		out[p] = desc
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameSnapshot(t *testing.T, what string, before, after map[string]string) {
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

// workspaceDirs lists the entries of $DATA_DIR/workspaces.
func workspaceDirs(t *testing.T, e env) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(e.dataDir(), "workspaces"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range entries {
		names = append(names, d.Name())
	}
	return names
}

// storeID reads the store id from the store.toml (or another file) at p.
func storeID(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^store_id = "([0-9a-f]{32})"$`).FindSubmatch(b)
	if m == nil || !regexp.MustCompile(`(?m)^format = 1$`).Match(b) || !regexp.MustCompile(`(?m)^created_at_ms = [0-9]+$`).Match(b) {
		t.Fatalf("%s holds %q, want format = 1, a store_id and created_at_ms", p, b)
	}
	return string(m[1])
}

// workspaceRow reads the workspace row of a registered workspace.
func workspaceRow(t *testing.T, e env, id string) store.WorkspaceInfo {
	t.Helper()
	m, err := store.OpenMeta(context.Background(), filepath.Join(e.dataDir(), "workspaces", id))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	info, ok, err := m.Workspace(context.Background())
	if err != nil || !ok {
		t.Fatalf("workspace %s: row %+v, %v, %v", id, info, ok, err)
	}
	return info
}

// T1.2.13 Done when: register an ext4 directory, the same directory again
// (same id, new protect_secrets), through a symlink (same id) and after a
// daemon restart (same id). The first registration creates $DATA_DIR
// (0700), store.toml (0600) and the key; the daemon inherits umask 000.
func TestRegister(t *testing.T) {
	root := workspace(t)
	e := newEnv(t)
	p := start(t, e)
	c := dial(t, e)

	id := registerID(t, c, root, false)
	for _, m := range []struct {
		path string
		want os.FileMode
	}{
		{e.dataDir(), os.ModeDir | 0o700},
		{filepath.Join(e.dataDir(), "store.toml"), 0o600},
		{filepath.Join(e.dataDir(), store.KeysDirName), os.ModeDir | 0o700},
		{filepath.Join(e.dataDir(), store.KeysDirName, store.KeyFileName), 0o600},
		{filepath.Join(e.dataDir(), "workspaces"), os.ModeDir | 0o700},
		{filepath.Join(e.dataDir(), "workspaces", id), os.ModeDir | 0o700},
		{filepath.Join(e.dataDir(), "workspaces", id, store.MetaFileName), 0o600},
	} {
		if got := mode(t, m.path); got != m.want {
			t.Errorf("%s: mode %v, want %v", m.path, got, m.want)
		}
	}
	sid := storeID(t, filepath.Join(e.dataDir(), "store.toml"))
	if _, _, err := store.OpenMasterKey(e.dataDir(), sid, noKeychain{}); err != nil {
		t.Errorf("OpenMasterKey after the first registration: %v", err)
	}
	for _, leftover := range []string{"store.toml.new", "store.toml.new.tmp"} {
		if _, err := os.Lstat(filepath.Join(e.dataDir(), leftover)); !os.IsNotExist(err) {
			t.Errorf("%s left behind: %v", leftover, err)
		}
	}
	if got := workspaceRow(t, e, id); got != (store.WorkspaceInfo{Root: root, ProtectSecrets: false}) {
		t.Errorf("workspace row %+v", got)
	}

	if again := registerID(t, c, root, true); again != id {
		t.Errorf("second registration: id %s, want %s", again, id)
	}
	if got := workspaceRow(t, e, id); !got.ProtectSecrets {
		t.Errorf("protect_secrets not stored by the second registration: %+v", got)
	}
	link := filepath.Join(e.root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if viaLink := registerID(t, c, link+"/", true); viaLink != id {
		t.Errorf("registration through a symlink: id %s, want %s", viaLink, id)
	}
	other := registerID(t, c, workspace(t), false)
	if other == id {
		t.Error("another root got the same id")
	}

	stop(t, e, p)
	start(t, e)
	c = dial(t, e)
	if after := registerID(t, c, root, false); after != id {
		t.Errorf("registration after a restart: id %s, want %s", after, id)
	}
	if got := workspaceRow(t, e, id); got.ProtectSecrets {
		t.Errorf("protect_secrets not turned off after the restart: %+v", got)
	}
	if got := storeID(t, filepath.Join(e.dataDir(), "store.toml")); got != sid {
		t.Errorf("store id changed from %s to %s", sid, got)
	}
	if dirs := workspaceDirs(t, e); len(dirs) != 2 {
		t.Errorf("workspaces: %v, want the two registered roots", dirs)
	}
}

// noKeychain is a keychain that never answers, as in the daemons of these
// tests.
type noKeychain struct{}

func (noKeychain) Get(string, string) (string, error) { return "", fmt.Errorf("no keychain") }
func (noKeychain) Set(string, string, string) error   { return fmt.Errorf("no keychain") }

// T1.2.13 Done when: a missing path and a file get -32602, as do an empty
// and a relative path; nothing is created under $DATA_DIR.
func TestRegisterRefusesBadRoots(t *testing.T) {
	root := workspace(t)
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	start(t, e)
	c := dial(t, e)
	for _, bad := range []string{filepath.Join(root, "missing"), file, "", "relative"} {
		for _, method := range []string{proto.MethodWorkspaceRegister, proto.MethodWorkspaceProbe} {
			r := mustCall(t, c, method, map[string]any{"root": bad})
			if r.Error == nil || r.Error.Code != proto.CodeInvalidParams {
				t.Errorf("%s %q: %s %+v, want error %d", method, bad, r.Result, r.Error, proto.CodeInvalidParams)
			}
		}
	}
	if _, err := os.Lstat(e.dataDir()); !os.IsNotExist(err) {
		t.Errorf("a refused registration created $DATA_DIR: %v", err)
	}
}

// P1-FR-02 over the socket: /proc is never ext4, btrfs or xfs, so it is
// refused with its type and copy, and nothing is written.
func TestRegisterRefusesUnsupportedFilesystem(t *testing.T) {
	e := newEnv(t)
	start(t, e)
	c := dial(t, e)
	r := register(t, c, "/proc", false)
	if r.Error == nil || r.Error.Code != proto.CodeUnsupportedFilesystem {
		t.Fatalf("register /proc: %s %+v, want error %d", r.Result, r.Error, proto.CodeUnsupportedFilesystem)
	}
	var d proto.UnsupportedFilesystemData
	if err := json.Unmarshal(r.Error.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.Root != "/proc" || d.FSType != "proc" || !strings.HasPrefix(d.Reason, "Rewindspace has not been tested on proc ") {
		t.Errorf("unsupported_filesystem data %+v", d)
	}
	pr := mustCall(t, c, proto.MethodWorkspaceProbe, proto.WorkspaceProbeParams{Root: "/proc"})
	var res proto.WorkspaceProbeResult
	if pr.Error != nil || json.Unmarshal(pr.Result, &res) != nil {
		t.Fatalf("probe /proc: %s %+v", pr.Result, pr.Error)
	}
	if res.Supported || res.FSType != "proc" || res.Reason != d.Reason || res.Estimate != nil || res.Watches != nil {
		t.Errorf("probe /proc = %+v", res)
	}
	if _, err := os.Lstat(e.dataDir()); !os.IsNotExist(err) {
		t.Errorf("a refused registration created $DATA_DIR: %v", err)
	}
}

// T1.2.13 Done when: two concurrent registrations of one root get one id.
func TestRegisterConcurrent(t *testing.T) {
	root := workspace(t)
	e := newEnv(t)
	start(t, e)
	const n = 4
	clients := make([]*client, n)
	for i := range clients {
		clients[i] = dial(t, e)
	}
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, c := range clients {
		wg.Go(func() {
			r, _, err := c.call(proto.MethodWorkspaceRegister, proto.WorkspaceRegisterParams{Root: root})
			if err == nil && r.Error != nil {
				err = fmt.Errorf("%+v", r.Error)
			}
			if err == nil {
				var res proto.WorkspaceRegisterResult
				err = json.Unmarshal(r.Result, &res)
				ids[i] = res.WorkspaceID
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] == "" || ids[i] != ids[0] {
			t.Errorf("registration %d: id %q, %v; want one id for all (%q)", i, ids[i], errs[i], ids[0])
		}
	}
	if dirs := workspaceDirs(t, e); len(dirs) != 1 {
		t.Errorf("workspaces: %v, want one", dirs)
	}
}

// T1.2.13 Done when: a torn store.toml.new is replaced, and a leftover
// store.toml.new.tmp is removed (issue #80).
func TestRegisterReplacesTornStoreTOMLNew(t *testing.T) {
	root := workspace(t)
	e := newEnv(t)
	if err := os.MkdirAll(e.dataDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	torn := "format = 1\nstore_id = \"0123456789ab"
	if err := os.WriteFile(filepath.Join(e.dataDir(), "store.toml.new"), []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dataDir(), "store.toml.new.tmp"), []byte("format = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start(t, e)
	registerID(t, dial(t, e), root, false)
	sid := storeID(t, filepath.Join(e.dataDir(), "store.toml"))
	if strings.HasPrefix(sid, "0123456789ab") {
		t.Errorf("store id %s comes from the torn file", sid)
	}
	if _, _, err := store.OpenMasterKey(e.dataDir(), sid, noKeychain{}); err != nil {
		t.Errorf("OpenMasterKey: %v", err)
	}
	for _, leftover := range []string{"store.toml.new", "store.toml.new.tmp"} {
		if _, err := os.Lstat(filepath.Join(e.dataDir(), leftover)); !os.IsNotExist(err) {
			t.Errorf("%s left behind: %v", leftover, err)
		}
	}
}

// T1.2.13 Done when, issue #80 item 1: store.toml deleted from a
// registered store makes registration fail with store_damaged, for a
// registered root too (the store check runs before the lookup), and
// nothing under $DATA_DIR changes. After a restart the daemon does not
// open the store either: start writes nothing, not even the removal of a
// leftover .new-<id> directory.
func TestRegisterStoreTOMLDeleted(t *testing.T) {
	root := workspace(t)
	e := newEnv(t)
	p := start(t, e)
	c := dial(t, e)
	registerID(t, c, root, false)
	if err := os.Remove(filepath.Join(e.dataDir(), "store.toml")); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, e.dataDir())
	wantStoreDamaged(t, register(t, c, root, false), proto.StoreTOMLMissing)
	wantStoreDamaged(t, register(t, c, workspace(t), true), proto.StoreTOMLMissing)
	sameSnapshot(t, "registration on a damaged store", before, snapshot(t, e.dataDir()))

	stop(t, e, p)
	leftover := filepath.Join(e.dataDir(), "workspaces", ".new-0123456789abcdef0123456789abcdef")
	if err := os.Mkdir(leftover, 0o700); err != nil {
		t.Fatal(err)
	}
	before = snapshot(t, e.dataDir())
	start(t, e)
	c = dial(t, e)
	wantStoreDamaged(t, register(t, c, root, false), proto.StoreTOMLMissing)
	sameSnapshot(t, "daemon start on a damaged store", before, snapshot(t, e.dataDir()))
}

// T1.2.13 Done when: a store.toml with an unknown format is refused and
// left unchanged; an invalid store.toml in an empty store is store_damaged
// too (issue #80 item 1).
func TestRegisterRefusesInvalidStoreTOML(t *testing.T) {
	for name, content := range map[string]string{
		"unknown format": "format = 2\nstore_id = \"0123456789abcdef0123456789abcdef\"\ncreated_at_ms = 1\n",
		"no store id":    "format = 1\ncreated_at_ms = 1\n",
		"upper case id":  "format = 1\nstore_id = \"0123456789ABCDEF0123456789ABCDEF\"\n",
		"not toml":       "\x00\x01garbage",
	} {
		t.Run(name, func(t *testing.T) {
			root := workspace(t)
			e := newEnv(t)
			if err := os.MkdirAll(e.dataDir(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(e.dataDir(), "store.toml"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			before := snapshot(t, e.dataDir())
			start(t, e)
			wantStoreDamaged(t, register(t, dial(t, e), root, false), proto.StoreTOMLInvalid)
			sameSnapshot(t, "registration on an invalid store.toml", before, snapshot(t, e.dataDir()))
		})
	}
}

// T1.2.13 Done when: a leftover .new-<id> directory is removed at start
// and its root is not registered.
func TestLeftoverNewDirRemovedAtStart(t *testing.T) {
	kept, lost := workspace(t), workspace(t)
	e := newEnv(t)
	p := start(t, e)
	keptID := registerID(t, dial(t, e), kept, false)
	stop(t, e, p)

	const lostID = "0123456789abcdef0123456789abcdef"
	leftover := filepath.Join(e.dataDir(), "workspaces", ".new-"+lostID)
	m, err := store.OpenMeta(context.Background(), leftover)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetWorkspace(context.Background(), lost, false); err != nil {
		t.Fatal(err)
	}
	m.Close()

	start(t, e)
	if _, err := os.Lstat(leftover); !os.IsNotExist(err) {
		t.Fatalf("leftover %s not removed at start: %v", leftover, err)
	}
	c := dial(t, e)
	if id := registerID(t, c, lost, false); id == lostID {
		t.Error("the root of a leftover .new directory kept its id")
	}
	if id := registerID(t, c, kept, false); id != keptID {
		t.Errorf("registered root: id %s, want %s", id, keptID)
	}
}

// T1.2.13: workspace.probe over the socket counts the default scope and
// the watch budget, and writes nothing under $DATA_DIR.
func TestProbe(t *testing.T) {
	root := workspace(t)
	for name, data := range map[string]string{"a.txt": "hello", "sub/b.txt": "goodbye", ".env": "TOKEN=x"} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := newEnv(t)
	start(t, e)
	r := mustCall(t, dial(t, e), proto.MethodWorkspaceProbe, proto.WorkspaceProbeParams{Root: root})
	var res proto.WorkspaceProbeResult
	if r.Error != nil || json.Unmarshal(r.Result, &res) != nil {
		t.Fatalf("probe: %s %+v", r.Result, r.Error)
	}
	if !res.Supported || res.FSType == "" || res.Reason != "" || res.Estimate == nil {
		t.Fatalf("probe = %+v", res)
	}
	if want := (proto.ProbeEstimate{Files: 2, Bytes: 12, Dirs: 2}); *res.Estimate != want {
		t.Errorf("estimate %+v, want %+v", *res.Estimate, want)
	}
	if res.Watches == nil || res.Watches.Max <= 0 || res.Watches.InUse < 0 {
		t.Errorf("watches %+v, want the user's count and limit", res.Watches)
	}
	if _, err := os.Lstat(e.dataDir()); !os.IsNotExist(err) {
		t.Errorf("probe created $DATA_DIR: %v", err)
	}
}

// PR #81 review, blocking: a workspace database that does not open at
// start keeps its root's id. Registering that root fails with
// store_damaged (workspace_unreadable) and adds no workspaces/ entry,
// while a root whose database opens registers as usual. After the
// database is restored and the daemon restarts, the root gets its old id.
func TestRegisterUnreadableWorkspaceDB(t *testing.T) {
	root, other := workspace(t), workspace(t)
	e := newEnv(t)
	p := start(t, e)
	c := dial(t, e)
	id := registerID(t, c, root, false)
	otherID := registerID(t, c, other, false)
	stop(t, e, p)

	db := filepath.Join(e.dataDir(), "workspaces", id, store.MetaFileName)
	good, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	junk := []byte(strings.Repeat("not a database ", 512))
	if err := os.WriteFile(db, junk, 0o600); err != nil {
		t.Fatal(err)
	}

	p = start(t, e)
	c = dial(t, e)
	before := snapshot(t, e.dataDir())
	wantStoreDamaged(t, register(t, c, root, false), proto.WorkspaceUnreadable)
	wantStoreDamaged(t, register(t, c, workspace(t), false), proto.WorkspaceUnreadable)
	sameSnapshot(t, "registration while a workspace database does not open", before, snapshot(t, e.dataDir()))
	if got := registerID(t, c, other, false); got != otherID {
		t.Errorf("registered root with a readable database: id %s, want %s", got, otherID)
	}
	stop(t, e, p)

	if err := os.WriteFile(db, good, 0o600); err != nil {
		t.Fatal(err)
	}
	start(t, e)
	if got := registerID(t, dial(t, e), root, false); got != id {
		t.Errorf("registration after the database was restored: id %s, want %s", got, id)
	}
	if dirs := workspaceDirs(t, e); len(dirs) != 2 {
		t.Errorf("workspaces: %v, want the two registered roots only", dirs)
	}
}

// sqlExec runs statements on a workspace database past the store, to
// damage it the way a bug or a crash elsewhere could.
func sqlExec(t *testing.T, db string, stmts ...string) {
	t.Helper()
	conn, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, q := range stmts {
		if _, err := conn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// Issue #82: a workspace database that gives no root is unreadable, like
// one that does not open. Start writes nothing into it, its root and new
// roots get store_damaged (workspace_unreadable), and a registered root
// keeps its id.
func TestRegisterWorkspaceDBWithoutRoot(t *testing.T) {
	v1, err := os.ReadFile("../../internal/store/testdata/meta_v1.sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, db string)
	}{
		{"empty file", func(t *testing.T, db string) {
			if err := os.Truncate(db, 0); err != nil {
				t.Fatal(err)
			}
		}},
		{"no workspace row", func(t *testing.T, db string) {
			sqlExec(t, db, `DELETE FROM workspace`)
		}},
		{"NULL root", func(t *testing.T, db string) {
			sqlExec(t, db, `UPDATE workspace SET root = NULL`)
		}},
		{"empty root", func(t *testing.T, db string) {
			sqlExec(t, db, `UPDATE workspace SET root = ''`)
		}},
		{"relative root", func(t *testing.T, db string) {
			sqlExec(t, db, `UPDATE workspace SET root = 'app'`)
		}},
		{"root not clean", func(t *testing.T, db string) {
			sqlExec(t, db, `UPDATE workspace SET root = root || '/'`)
		}},
		{"schema v1 database", func(t *testing.T, db string) {
			if err := os.WriteFile(db, v1, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, other := workspace(t), workspace(t)
			e := newEnv(t)
			p := start(t, e)
			c := dial(t, e)
			id := registerID(t, c, root, false)
			otherID := registerID(t, c, other, false)
			stop(t, e, p)

			db := filepath.Join(e.dataDir(), "workspaces", id, store.MetaFileName)
			tc.damage(t, db)
			damaged, err := os.ReadFile(db)
			if err != nil {
				t.Fatal(err)
			}
			unchanged := func(when string) {
				t.Helper()
				now, err := os.ReadFile(db)
				if err != nil || string(now) != string(damaged) {
					t.Errorf("%s: the damaged database changed from %d to %d bytes (%v)", when, len(damaged), len(now), err)
				}
			}

			start(t, e)
			unchanged("after start")
			c = dial(t, e)
			wantStoreDamaged(t, register(t, c, root, false), proto.WorkspaceUnreadable)
			wantStoreDamaged(t, register(t, c, workspace(t), false), proto.WorkspaceUnreadable)
			if got := registerID(t, c, other, false); got != otherID {
				t.Errorf("registered root with a readable database: id %s, want %s", got, otherID)
			}
			unchanged("after the registrations")
			if dirs := workspaceDirs(t, e); len(dirs) != 2 {
				t.Errorf("workspaces: %v, want the two registered roots only", dirs)
			}
		})
	}
}
