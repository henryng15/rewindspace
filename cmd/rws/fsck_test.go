package main

import (
	"bufio"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// noKeychain is a keychain that never answers, so no test reaches the
// user's real one.
type noKeychain struct{}

func (noKeychain) Get(string, string) (string, error) { return "", errors.New("no keychain in tests") }
func (noKeychain) Set(string, string, string) error   { return errors.New("no keychain in tests") }

// fsckRoot makes a directory to register and returns its real path. It
// skips the test when the temp directory is on a filesystem registration
// refuses (issue #48).
func fsckRoot(t *testing.T) string {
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

// registerRoot registers root with the running daemon of e and returns
// its workspace id.
func registerRoot(t *testing.T, e env, root string) string {
	t.Helper()
	c, err := net.Dial("unix", e.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": proto.MethodWorkspaceRegister,
		"params": proto.WorkspaceRegisterParams{Root: root}})
	if _, err := c.Write(append(req, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Result proto.WorkspaceRegisterResult `json:"result"`
		Error  json.RawMessage               `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil || resp.Error != nil || resp.Result.WorkspaceID == "" {
		t.Fatalf("register %s: %s (%v)", root, line, err)
	}
	return resp.Result.WorkspaceID
}

// registered starts a daemon, registers n new roots, stops the daemon and
// returns the workspace ids.
func registered(t *testing.T, e env, n int) []string {
	t.Helper()
	d := startDaemon(t, e)
	var ids []string
	for range n {
		ids = append(ids, registerRoot(t, e, fsckRoot(t)))
	}
	d.kill()
	return ids
}

func (e env) wsDir(id string) string { return filepath.Join(e.dataDir(), "workspaces", id) }

// storeID reads the store id from store.toml.
func storeID(t *testing.T, e env) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dataDir(), "store.toml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`store_id = "([0-9a-f]{32})"`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("no store id in store.toml:\n%s", b)
	}
	return string(m[1])
}

// putObjects stores n blobs in workspace id, in the pack directory of the
// layout (docs/02-architecture.md section 4), and returns their ids.
func putObjects(t *testing.T, e env, id string, n int) []string {
	t.Helper()
	sid := storeID(t, e)
	key, _, err := store.OpenMasterKey(e.dataDir(), sid, noKeychain{})
	if err != nil {
		t.Fatal(err)
	}
	var sidb [16]byte
	if _, err := hex.Decode(sidb[:], []byte(sid)); err != nil {
		t.Fatal(err)
	}
	m, err := store.OpenMeta(t.Context(), e.wsDir(id))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s, err := store.OpenObjectStore(t.Context(), m, filepath.Join(e.wsDir(id), "packs", "00"), sidb, store.DeriveKeys(key))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var ids []string
	for i := range n {
		oid, err := s.Put(t.Context(), fmt.Appendf(nil, "content %d of workspace %s", i, id))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, hex.EncodeToString(oid[:]))
	}
	slices.Sort(ids)
	return ids
}

// objectIDs lists the objects rows of workspace id.
func objectIDs(t *testing.T, e env, id string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(e.wsDir(id), store.MetaFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT lower(hex(id)) FROM objects ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func execSQL(t *testing.T, e env, id, q string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(e.wsDir(id), store.MetaFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// wantLine fails unless out has a line that starts with prefix.
func wantLine(t *testing.T, what string, r result, prefix string) {
	t.Helper()
	for l := range strings.SplitSeq(r.stdout, "\n") {
		if strings.HasPrefix(l, prefix) {
			return
		}
	}
	t.Errorf("%s: no line starting with %q in %+v", what, prefix, r)
}

// T1.2.13 Done when: rws fsck on a registered store reports it clean.
// The lock it takes is released, so a daemon starts after it.
func TestFsckClean(t *testing.T) {
	e := newEnv(t)
	ids := registered(t, e, 2)
	putObjects(t, e, ids[0], 3)
	r := rws(t, e, "", "fsck")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("rws fsck on a clean store: %+v, want exit 0", r)
	}
	wantLine(t, "rws fsck", r, "store "+storeID(t, e))
	for _, id := range ids {
		wantLine(t, "rws fsck", r, "workspace "+id+" ")
	}
	if strings.Count(r.stdout, ": clean") != 2 {
		t.Errorf("rws fsck: %q, want both workspaces clean", r.stdout)
	}
	if !strings.Contains(r.stdout, "3 objects") {
		t.Errorf("rws fsck: %q, want the 3 objects counted", r.stdout)
	}
	startDaemon(t, e)
}

// T1.2.13 Done when and P1-FR-36: after its objects rows are deleted,
// rws fsck --reindex restores them.
func TestFsckReindexRestoresObjects(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	want := putObjects(t, e, id, 4)
	if got := objectIDs(t, e, id); !slices.Equal(got, want) {
		t.Fatalf("objects before: %v, want %v", got, want)
	}
	execSQL(t, e, id, `DELETE FROM objects`)

	r := rws(t, e, "", "fsck", "--reindex")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("rws fsck --reindex: %+v, want exit 0", r)
	}
	if got := objectIDs(t, e, id); !slices.Equal(got, want) {
		t.Errorf("objects after reindex: %v, want %v", got, want)
	}
	t.Logf("rws fsck --reindex:\n%s", r.stdout)
	wantLine(t, "rws fsck --reindex", r, "workspace "+id+" ")
	if !strings.Contains(r.stdout, "4 rows added") || !strings.Contains(r.stdout, ": clean") {
		t.Errorf("rws fsck --reindex: %q, want 4 rows added and then clean", r.stdout)
	}
}

// T1.2.13 Done when: rws fsck while the daemon holds the store is refused,
// and writes nothing.
func TestFsckRefusedWhileDaemonRuns(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	putObjects(t, e, id, 2)
	db := filepath.Join(e.wsDir(id), store.MetaFileName)
	before, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	d := startDaemon(t, e)
	for _, args := range [][]string{{"fsck"}, {"fsck", "--reindex"}} {
		r := rws(t, e, "", args...)
		want := "rws: the store is in use by pid " + strconv.Itoa(d.cmd.Process.Pid) + " "
		if r.code != 1 || r.stdout != "" || !strings.HasPrefix(r.stderr, want) {
			t.Errorf("rws %v while the daemon runs: %+v, want exit 1 and %q", args, r, want)
		}
	}
	d.kill()
	if after, err := os.ReadFile(db); err != nil || string(after) != string(before) {
		t.Errorf("the refused rws fsck changed the workspace database (%v)", err)
	}
}

// No store yet is not a problem: there is nothing to check.
func TestFsckNoStore(t *testing.T) {
	e := newEnv(t)
	r := rws(t, e, "", "fsck")
	if r.code != 0 || r.stderr != "" || r.stdout != "no store yet\n" {
		t.Errorf("rws fsck without a store: %+v, want exit 0 and \"no store yet\"", r)
	}
	if _, err := os.Stat(e.dataDir()); err == nil {
		t.Error("rws fsck created the data directory")
	}
}

// A store whose store.toml is invalid or missing, or whose key is gone,
// is refused with the reason, and nothing in it is written.
func TestFsckDamagedStore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, e env)
		want   string
	}{
		{"store.toml invalid", func(t *testing.T, e env) {
			if err := os.WriteFile(filepath.Join(e.dataDir(), "store.toml"), []byte("format = 9\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "rws: the store is damaged: store.toml is not valid"},
		{"store.toml missing", func(t *testing.T, e env) {
			if err := os.Remove(filepath.Join(e.dataDir(), "store.toml")); err != nil {
				t.Fatal(err)
			}
		}, "rws: the store is damaged: store.toml is missing"},
		{"key missing", func(t *testing.T, e env) {
			if err := os.Remove(filepath.Join(e.dataDir(), "keys", "master.key")); err != nil {
				t.Fatal(err)
			}
		}, "rws: cannot open the master key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			id := registered(t, e, 1)[0]
			putObjects(t, e, id, 1)
			tc.damage(t, e)
			db := filepath.Join(e.wsDir(id), store.MetaFileName)
			before, err := os.ReadFile(db)
			if err != nil {
				t.Fatal(err)
			}
			r := rws(t, e, "", "fsck")
			if r.code != 1 || !strings.HasPrefix(r.stderr, tc.want) {
				t.Errorf("rws fsck: %+v, want exit 1 and %q", r, tc.want)
			}
			if after, err := os.ReadFile(db); err != nil || string(after) != string(before) {
				t.Errorf("rws fsck changed the workspace database (%v)", err)
			}
		})
	}
}

// A workspace database that cannot be read is reported, left as it is,
// and the other workspaces are still checked.
func TestFsckUnreadableWorkspace(t *testing.T) {
	e := newEnv(t)
	ids := registered(t, e, 2)
	db := filepath.Join(e.wsDir(ids[0]), store.MetaFileName)
	if err := os.Truncate(db, 0); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"fsck"}, {"fsck", "--reindex"}} {
		r := rws(t, e, "", args...)
		if r.code != 1 {
			t.Errorf("rws %v: %+v, want exit 1", args, r)
		}
		t.Logf("rws %v:\n%s", args, r.stdout)
		wantLine(t, fmt.Sprint(args), r, "workspace "+ids[0]+": cannot read its database")
		wantLine(t, fmt.Sprint(args), r, "workspace "+ids[1]+" ")
		if !strings.Contains(r.stdout, ": clean") {
			t.Errorf("rws %v: %q, want the readable workspace clean", args, r.stdout)
		}
		if fi, err := os.Stat(db); err != nil || fi.Size() != 0 {
			t.Errorf("rws %v wrote into the unreadable database (%v)", args, err)
		}
	}
}

// Damage is reported with the object it hit, and fails the run.
func TestFsckReportsCorruptObject(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	putObjects(t, e, id, 2)
	pack := filepath.Join(e.wsDir(id), "packs", "00", store.PackFileName(1, false))
	b, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 0xff // the tag of the last record
	if err := os.WriteFile(pack, b, 0o600); err != nil {
		t.Fatal(err)
	}
	r := rws(t, e, "", "fsck")
	if r.code != 1 {
		t.Errorf("rws fsck on a corrupt object: %+v, want exit 1", r)
	}
	t.Logf("rws fsck:\n%s", r.stdout)
	wantLine(t, "rws fsck", r, "workspace "+id+" ")
	if !strings.Contains(r.stdout, "1 stored copy failed verification") || !strings.Contains(r.stdout, "\n  object") {
		t.Errorf("rws fsck: %q, want the corrupt object named", r.stdout)
	}
	noDoubledPrefix(t, r)
}

// noDoubledPrefix fails when a detail line names its pack or object twice,
// as "pack 1: pack 1: ..." does (PR #85 review).
func noDoubledPrefix(t *testing.T, r result) {
	t.Helper()
	pack := regexp.MustCompile(`pack (\d+):? pack (\d+)`)
	object := regexp.MustCompile(`object ([0-9a-f]{64})\b.*\bobject ([0-9a-f]{64})\b`)
	for l := range strings.SplitSeq(r.stdout, "\n") {
		if m := pack.FindStringSubmatch(l); m != nil && m[1] == m[2] {
			t.Errorf("line names its pack twice: %q", l)
		}
		if m := object.FindStringSubmatch(l); m != nil && m[1] == m[2] {
			t.Errorf("line names its object twice: %q", l)
		}
	}
}

// flipLastByte flips the last byte of the open pack of workspace id: the
// tag of its last record.
func flipLastByte(t *testing.T, e env, id string) {
	t.Helper()
	pack := filepath.Join(e.wsDir(id), "packs", "00", store.PackFileName(1, false))
	b, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 0xff
	if err := os.WriteFile(pack, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// PR #85 review, blocking 1: with the objects rows lost, a record that
// fails authentication is an object reindex cannot restore. It fails the
// run, and the output names the pack and the offset. (The pack is the open
// one: a sealed pack with a bad record also fails Verify, which Fsck
// reports already.)
func TestFsckReindexReportsSkippedRecord(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	putObjects(t, e, id, 2)
	execSQL(t, e, id, `DELETE FROM objects`)
	flipLastByte(t, e, id)

	r := rws(t, e, "", "fsck", "--reindex")
	t.Logf("rws fsck --reindex:\n%s", r.stdout)
	if r.code != 1 || strings.Contains(r.stdout, ": clean") {
		t.Errorf("rws fsck --reindex with a damaged record: %+v, want exit 1 and no clean line", r)
	}
	if !regexp.MustCompile(`(?m)^  pack 1: .*offset \d+`).MatchString(r.stdout) {
		t.Errorf("rws fsck --reindex: %q, want a line that names pack 1 and the offset", r.stdout)
	}
	noDoubledPrefix(t, r)
}

// Issue #86: with the objects rows lost, plain rws fsck finds a damaged
// record in the open pack too, not only --reindex.
func TestFsckFindsDamagedOrphanRecord(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	putObjects(t, e, id, 2)
	execSQL(t, e, id, `DELETE FROM objects`)
	flipLastByte(t, e, id)
	for _, args := range [][]string{{"fsck"}, {"fsck", "--reindex"}} {
		r := rws(t, e, "", args...)
		t.Logf("rws %v:\n%s", args, r.stdout)
		if r.code != 1 || strings.Contains(r.stdout, ": clean") {
			t.Errorf("rws %v with a damaged unreferenced record: %+v, want exit 1 and no clean line", args, r)
		}
		if n := len(regexp.MustCompile(`(?m)^  pack 1: .*offset \d+`).FindAllString(r.stdout, -1)); n != 1 {
			t.Errorf("rws %v: %d lines for the damaged record, want 1:\n%s", args, n, r.stdout)
		}
	}
}

// PR #87 review: a record damaged before its pack was sealed passes
// Verify; plain rws fsck still finds it once its row is gone, and prints
// it once. Since issue #88 the object store no longer seals such a record
// in, so the pack is sealed through the pack layer, which has no key, as
// an older binary did.
func TestFsckFindsDamageSealedIn(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	putObjects(t, e, id, 2)
	flipLastByte(t, e, id) // the store is closed: no writer sees it
	w, err := store.OpenPackWriter(filepath.Join(e.wsDir(id), "packs", "00", store.PackFileName(1, false)), packStoreID(t, e))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Seal(); err != nil {
		t.Fatal(err)
	}
	execSQL(t, e, id, `DELETE FROM objects`)
	r := rws(t, e, "", "fsck")
	t.Logf("rws fsck:\n%s", r.stdout)
	if r.code != 1 || strings.Contains(r.stdout, ": clean") {
		t.Errorf("rws fsck with a damaged record sealed in: %+v, want exit 1 and no clean line", r)
	}
	if n := len(regexp.MustCompile(`(?m)^  pack 1: .*offset \d+`).FindAllString(r.stdout, -1)); n != 1 {
		t.Errorf("rws fsck: %d lines for the damaged record, want 1:\n%s", n, r.stdout)
	}
	if n := strings.Count(r.stdout, "message authentication failed"); n != 1 {
		t.Errorf("rws fsck: the damage is printed %d times, want once:\n%s", n, r.stdout)
	}
}

// Issue #88: a record of the open pack damaged while the store was closed
// sets the pack aside when the object store reopens it, so it is never
// sealed in, and rws fsck reports its object as corrupt, once.
func TestFsckAfterReopenSetsAsideDamage(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	putObjects(t, e, id, 2)
	flipLastByte(t, e, id)
	reopenStore(t, e, id)
	packs := filepath.Join(e.wsDir(id), "packs", "00")
	if _, err := os.Stat(filepath.Join(packs, "0000000001"+store.DamagedPackExt)); err != nil {
		t.Errorf("damaged pack 1 after reopen: %v, want it set aside", err)
	}
	if _, err := os.Stat(filepath.Join(packs, store.PackFileName(1, false))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("open pack 1 after reopen: %v, want it gone", err)
	}
	r := rws(t, e, "", "fsck")
	t.Logf("rws fsck:\n%s", r.stdout)
	if r.code != 1 || strings.Contains(r.stdout, ": clean") {
		t.Errorf("rws fsck after the set-aside: %+v, want exit 1 and no clean line", r)
	}
	if n := strings.Count(r.stdout, "message authentication failed"); n != 1 {
		t.Errorf("rws fsck: the damage is printed %d times, want once:\n%s", n, r.stdout)
	}
}

// packStoreID is the store id of e as pack headers hold it.
func packStoreID(t *testing.T, e env) [16]byte {
	t.Helper()
	var sid [16]byte
	if _, err := hex.Decode(sid[:], []byte(storeID(t, e))); err != nil {
		t.Fatal(err)
	}
	return sid
}

// reopenStore opens the object store of workspace id, as the daemon does
// at start, and closes it.
func reopenStore(t *testing.T, e env, id string) {
	t.Helper()
	key, _, err := store.OpenMasterKey(e.dataDir(), storeID(t, e), noKeychain{})
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.OpenMeta(t.Context(), e.wsDir(id))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s, err := store.OpenObjectStore(t.Context(), m, filepath.Join(e.wsDir(id), "packs", "00"), packStoreID(t, e), store.DeriveKeys(key))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// PR #87 review nit 1: a damaged record that a row references is one
// corrupt object under --reindex, not also a damaged record.
func TestFsckReindexReferencedDamageOnce(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	putObjects(t, e, id, 2)
	flipLastByte(t, e, id)
	r := rws(t, e, "", "fsck", "--reindex")
	t.Logf("rws fsck --reindex:\n%s", r.stdout)
	if r.code != 1 || strings.Contains(r.stdout, "damaged record") {
		t.Errorf("rws fsck --reindex: %+v, want exit 1 and the damage only as a corrupt object", r)
	}
	if n := strings.Count(r.stdout, "message authentication failed"); n != 1 {
		t.Errorf("rws fsck --reindex: the damage is printed %d times, want once:\n%s", n, r.stdout)
	}
}

// Issue #86: a hole in the open pack is one damaged pack, not also a
// damaged record that reindex skipped.
func TestFsckHoleReportedOnce(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	putObjects(t, e, id, 3)
	pack := filepath.Join(e.wsDir(id), "packs", "00", store.PackFileName(1, false))
	f, err := os.OpenFile(pack, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The first record starts right after the pack header.
	if _, err := f.WriteAt(make([]byte, 16), store.PackHeaderSize); err != nil {
		t.Fatal(err)
	}
	f.Close()
	r := rws(t, e, "", "fsck", "--reindex")
	t.Logf("rws fsck --reindex:\n%s", r.stdout)
	if r.code != 1 || !strings.Contains(r.stdout, "1 damaged pack") || strings.Contains(r.stdout, "damaged record") {
		t.Errorf("rws fsck --reindex with a hole: %+v, want exit 1 and the hole once, as 1 damaged pack", r)
	}
	if n := strings.Count(r.stdout, "hold no valid record"); n != 1 {
		t.Errorf("rws fsck --reindex: the hole is printed %d times, want once:\n%s", n, r.stdout)
	}
}

// A torn tail of an open pack is what a crash during an append leaves. It
// is not damage, with or without --reindex.
func TestFsckTornTailIsClean(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	want := putObjects(t, e, id, 2)
	pack := filepath.Join(e.wsDir(id), "packs", "00", store.PackFileName(1, false))
	f, err := os.OpenFile(pack, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 7)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, args := range [][]string{{"fsck"}, {"fsck", "--reindex"}} {
		r := rws(t, e, "", args...)
		if r.code != 0 || !strings.Contains(r.stdout, ": clean") || !strings.Contains(r.stdout, "1 torn tail") {
			t.Errorf("rws %v with a torn tail: %+v, want exit 0, clean and 1 torn tail", args, r)
		}
		// PR #87 review nit 2: a torn tail is not a skipped record.
		if len(args) == 2 && !strings.Contains(r.stdout, " 0 skipped)") {
			t.Errorf("rws %v with a torn tail: %q, want 0 skipped", args, r.stdout)
		}
	}
	if got := objectIDs(t, e, id); !slices.Equal(got, want) {
		t.Errorf("objects: %v, want %v", got, want)
	}
}

// A pack whose file is gone is reported as a damaged pack, with its own
// line.
func TestFsckReportsDamagedPack(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	putObjects(t, e, id, 1)
	if err := os.Remove(filepath.Join(e.wsDir(id), "packs", "00", store.PackFileName(1, false))); err != nil {
		t.Fatal(err)
	}
	r := rws(t, e, "", "fsck")
	t.Logf("rws fsck:\n%s", r.stdout)
	if r.code != 1 || !strings.Contains(r.stdout, "1 damaged pack") {
		t.Errorf("rws fsck without the pack file: %+v, want exit 1 and 1 damaged pack", r)
	}
	if !regexp.MustCompile(`(?m)^  pack 1\b`).MatchString(r.stdout) {
		t.Errorf("rws fsck: %q, want a line for pack 1", r.stdout)
	}
	noDoubledPrefix(t, r)
}

// Entries of workspaces/ that are not workspaces are skipped silently, and
// a workspace directory without its database is reported and skipped.
func TestFsckSkipsNonWorkspaces(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	ws := filepath.Join(e.dataDir(), "workspaces")
	empty := "0123456789abcdef0123456789abcdef"
	for _, d := range []string{".new-" + empty, "not-a-workspace", strings.ToUpper(empty), empty} {
		if err := os.Mkdir(filepath.Join(ws, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := rws(t, e, "", "fsck")
	if r.code != 0 {
		t.Errorf("rws fsck: %+v, want exit 0", r)
	}
	lines := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
	if len(lines) != 3 || lines[0] != "store "+storeID(t, e) ||
		!slices.Contains(lines, "workspace "+empty+": no database, skipped") {
		t.Errorf("rws fsck: %q, want the store, the workspace without a database and workspace %s, nothing else", r.stdout, id)
	}
	wantLine(t, "rws fsck", r, "workspace "+id+" ")
}

// The schema hint "open the store with the daemon first" is not given for
// a database the daemon never opens (PR #85 review).
func TestFsckUnreadableHasNoDaemonHint(t *testing.T) {
	e := newEnv(t)
	id := registered(t, e, 1)[0]
	if err := os.Truncate(filepath.Join(e.wsDir(id), store.MetaFileName), 0); err != nil {
		t.Fatal(err)
	}
	if r := rws(t, e, "", "fsck"); r.code != 1 || strings.Contains(r.stdout, "daemon first") {
		t.Errorf("rws fsck: %+v, want exit 1 and no daemon hint", r)
	}
}
