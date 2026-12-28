package daemon

// T1.4.7: file.history and object.read over the socket.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// historyRow is a versions row of a path as the database holds it.
type historyRow struct {
	id, seq, kind, action int64
	object                string // hex, lower case; "" for none
}

// dbHistory returns the versions rows of rel, in seq order.
func dbHistory(t *testing.T, db *sql.DB, rel string) []historyRow {
	t.Helper()
	rows, err := db.Query(`SELECT v.id, v.seq, v.kind, coalesce(v.action_id, 0), lower(coalesce(hex(v.object_id), ''))
		FROM versions v JOIN paths p ON p.id = v.path_id WHERE p.rel_path = ? ORDER BY v.seq`, rel)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []historyRow
	for rows.Next() {
		var h historyRow
		if err := rows.Scan(&h.id, &h.seq, &h.kind, &h.action, &h.object); err != nil {
			t.Fatal(err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// latestVersion is the id of the newest version of rel.
func latestVersion(t *testing.T, db *sql.DB, rel string) int64 {
	t.Helper()
	h := dbHistory(t, db, rel)
	if len(h) == 0 {
		t.Fatalf("no version of %s", rel)
	}
	return h[len(h)-1].id
}

// fileHistory reads every page of the history of rel, limit versions a
// page, and returns the versions, the secret flag and the page count.
func (cl *ipcClient) fileHistory(id, rel string, limit int) (versions []proto.FileVersion, secret bool, pages int) {
	cl.t.Helper()
	var before *int64
	for {
		var res proto.FileHistoryResult
		cl.must(proto.MethodFileHistory, proto.FileHistoryParams{WorkspaceID: id, Path: rel, BeforeSeq: before, Limit: limit}, &res)
		pages++
		if res.Versions == nil || len(res.Versions) > limit {
			cl.t.Fatalf("file.history %s page %d: %d versions, limit %d", rel, pages, len(res.Versions), limit)
		}
		versions = append(versions, res.Versions...)
		secret = res.Secret
		if res.NextBeforeSeq == nil {
			return versions, secret, pages
		}
		if len(res.Versions) != limit {
			cl.t.Fatalf("file.history %s page %d: %d versions and a next page", rel, pages, len(res.Versions))
		}
		before = res.NextBeforeSeq
	}
}

// readInline is object.read of a range that has to come back inline.
func (cl *ipcClient) readInline(id string, version, offset, length int64) (data []byte, res proto.ObjectReadResult) {
	cl.t.Helper()
	cl.must(proto.MethodObjectRead, proto.ObjectReadParams{WorkspaceID: id, VersionID: version, Offset: offset, Length: length}, &res)
	if res.DataB64 == nil || res.TempPath != "" {
		cl.t.Fatalf("object.read %d [%d, +%d): %+v, want data inline", version, offset, length, res)
	}
	data, err := base64.StdEncoding.DecodeString(*res.DataB64)
	if err != nil {
		cl.t.Fatal(err)
	}
	return data, res
}

// readTemp is object.read of a range that has to come back in a temp
// file under dir, mode 0600. It returns the file's content and removes it,
// as the client does.
func (cl *ipcClient) readTemp(dir, id string, version, offset, length int64) (data []byte, res proto.ObjectReadResult) {
	cl.t.Helper()
	cl.must(proto.MethodObjectRead, proto.ObjectReadParams{WorkspaceID: id, VersionID: version, Offset: offset, Length: length}, &res)
	if res.DataB64 != nil || res.TempPath == "" {
		cl.t.Fatalf("object.read %d [%d, +%d): %+v, want a temp file", version, offset, length, res)
	}
	if filepath.Dir(res.TempPath) != dir {
		cl.t.Errorf("temp file %s, want it in %s", res.TempPath, dir)
	}
	fi, err := os.Lstat(res.TempPath)
	if err != nil {
		cl.t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		cl.t.Errorf("temp file mode %v, want a regular file of mode 0600", fi.Mode())
	}
	if data, err = os.ReadFile(res.TempPath); err != nil {
		cl.t.Fatal(err)
	}
	if err := os.Remove(res.TempPath); err != nil {
		cl.t.Fatal(err)
	}
	return data, res
}

// step waits until what changed is captured, and past the second read of
// a young file, so the next change is a version of its own.
func step(t *testing.T, r *registry, id string) {
	t.Helper()
	wantOK(t, barrier(t, r, id, 10*time.Second))
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond)
}

// readable gives the registry a runtime directory for object.read temp
// files and returns it.
func readable(t *testing.T, r *registry) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "run", "tmp")
	r.mu.Lock()
	r.tmpDir = dir
	r.mu.Unlock()
	return dir
}

// T1.4.7: the history of a path over the socket, newest first, with its
// content versions, the tombstone of a rename away, a missed marker and
// the tombstone of a delete (P1-FR-44); paged, every page gives the same
// versions as one large page. Each version carries its kind, size, mode,
// times, action, object id and restorability.
func TestFileHistory(t *testing.T) {
	r, id, root := idle(t)
	readable(t, r)
	cl := newIPCClient(t, r)
	a := filepath.Join(root, "a")
	writeFile(t, a, "v1")
	step(t, r, id)
	writeFile(t, a, "v2!")
	step(t, r, id)
	if err := os.Rename(a, filepath.Join(root, "b")); err != nil {
		t.Fatal(err)
	}
	step(t, r, id)
	writeFile(t, a, "v3")
	step(t, r, id)
	c := captureOf(r, id)
	c.mark(job{w: capture.Work{Kind: capture.WorkMissed, Path: "a"}, seq: c.seq.Add(1)}, store.VersionMissed, time.Now())
	waitLatest(t, r, id, "a", version{kind: store.VersionMissed})
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	step(t, r, id)

	want := []version{content("v1"), content("v2!"), {kind: store.VersionTombstone}, content("v3"),
		{kind: store.VersionMissed}, {kind: store.VersionTombstone}}
	if got := versionsOf(t, r, id, "a"); !slices.Equal(got, want) {
		t.Fatalf("versions of a %v, want %v", got, want)
	}
	db := openDB(t, r, id)
	within(t, captureTimeout, "every version to be in an action", func() bool {
		_, ungrouped := actionsAfter(t, db, 0)
		return ungrouped == 0
	})
	rows := dbHistory(t, db, "a")
	fi, err := os.Stat(filepath.Join(root, "b"))
	if err != nil {
		t.Fatal(err)
	}
	bMode := fi.Mode()

	all, secret, pages := cl.fileHistory(id, "a", proto.FileHistoryMaxLimit)
	if pages != 1 || secret || len(all) != len(rows) {
		t.Fatalf("file.history of a: %d pages, secret %v, %d versions; want 1 page, not secret, %d versions", pages, secret, len(all), len(rows))
	}
	kinds := []string{proto.VersionKindContent, proto.VersionKindContent, proto.VersionKindTombstone, proto.VersionKindContent,
		proto.VersionKindMissed, proto.VersionKindTombstone}
	sizes := []int64{2, 3, 0, 2, 0, 0}
	for i, v := range all {
		row, k := rows[len(rows)-1-i], len(rows)-1-i // newest first
		if v.VersionID != row.id || v.Seq != row.seq || v.Kind != kinds[k] || v.ActionID != row.action || v.ObjectID != row.object {
			t.Errorf("version %d: %+v, want id %d seq %d kind %s action %d object %q", i, v, row.id, row.seq, kinds[k], row.action, row.object)
		}
		if v.Size != sizes[k] || v.CapturedAtMS == 0 {
			t.Errorf("version %d: size %d, captured at %d; want size %d and a capture time", i, v.Size, v.CapturedAtMS, sizes[k])
		}
		holds := v.Kind == proto.VersionKindContent
		if holds != (v.Mode&0o777 != 0) || holds != (v.MtimeMS != 0) || holds != (v.ObjectID != "") {
			t.Errorf("version %d: %+v; want mode, mtime and object id set only for content", i, v)
		}
		if holds && v.Mode&0o777 != int64(bMode.Perm()) {
			t.Errorf("version %d: mode %o, want %o as the file had", i, v.Mode, bMode.Perm())
		}
		wantReason := ""
		if v.Kind == proto.VersionKindMissed {
			wantReason = "missed_version"
		}
		if v.Restorable != (wantReason == "") || v.Reason != wantReason {
			t.Errorf("version %d (%s): restorable %v reason %q, want reason %q", i, v.Kind, v.Restorable, v.Reason, wantReason)
		}
		if v.ActionID == 0 {
			t.Errorf("version %d: no action, though every version is in one", i)
		}
	}
	// The rename's target holds the object of the version renamed away.
	if b := dbHistory(t, db, "b"); len(b) != 1 || len(all) == 6 && b[0].object != all[4].ObjectID {
		t.Errorf("versions of b %+v, want one with the object of a's second version", b)
	}

	for _, limit := range []int{1, 2, 4} {
		paged, _, pages := cl.fileHistory(id, "a", limit)
		if wantPages := (len(all) + limit - 1) / limit; pages != wantPages || !slices.Equal(paged, all) {
			t.Errorf("limit %d: %d pages %+v, want %d pages %+v", limit, pages, paged, wantPages, all)
		}
	}

	// The secret flag is of the path: .env is not captured here (secret
	// files are not protected), but a history kept from when they were
	// still says it is secret.
	if _, secret, _ := cl.fileHistory(id, ".env", 10); !secret {
		t.Error("file.history of .env: not secret")
	}
	// With secret files protected, .env is captured and its history read.
	// The file is written before the scope takes it in, so the scan of
	// the scope change reads it in one state: a write after the change
	// could be read empty, between its create and its write.
	writeFile(t, filepath.Join(root, ".env"), "TOKEN=x")
	step(t, r, id)
	mustSet(t, r, id, "protectSecrets", "true")
	step(t, r, id)
	if vs, secret, _ := cl.fileHistory(id, ".env", 10); !secret || len(vs) != 1 || vs[0].Kind != proto.VersionKindContent || vs[0].Size != int64(len("TOKEN=x")) {
		t.Errorf("file.history of a protected .env: secret %v, versions %+v; want secret and 1 version of %d bytes", secret, vs, len("TOKEN=x"))
	}
	if vs, secret, _ := cl.fileHistory(id, "never/there", 10); secret || len(vs) != 0 {
		t.Errorf("file.history of a path with no version: secret %v, versions %+v; want none", secret, vs)
	}

	// T1.7.10: not_protected follows the current scope of the capture.
	t.Run("not protected secret", func(t *testing.T) {
		r, id, root := idle(t)
		readable(t, r)
		cl := newIPCClient(t, r)
		writeFile(t, filepath.Join(root, ".env"), "TOKEN=x")
		writeFile(t, filepath.Join(root, "a"), "a")
		step(t, r, id)
		check := func(when, rel, want string, versions int) {
			t.Helper()
			var res proto.FileHistoryResult
			cl.must(proto.MethodFileHistory, proto.FileHistoryParams{WorkspaceID: id, Path: rel, Limit: 10}, &res)
			if res.NotProtected != want || len(res.Versions) != versions {
				t.Errorf("%s: %s not_protected %q with %d versions, want %q with %d", when, rel, res.NotProtected, len(res.Versions), want, versions)
			}
		}
		check("not opted in", ".env", proto.NotProtectedSecretFile, 0)
		check("not opted in", "a", "", 1)
		mustSet(t, r, id, "protectSecrets", "true")
		step(t, r, id)
		check("opted in", ".env", "", 1)
		mustSet(t, r, id, "protectSecrets", "false")
		step(t, r, id)
		check("opted out again", ".env", proto.NotProtectedSecretFile, 1)
		keep := true
		cl.must(proto.MethodWorkspaceUnregister, proto.WorkspaceUnregisterParams{WorkspaceID: id, KeepHistory: &keep}, nil)
		check("no capture", ".env", "", 1)
	})
}

// T1.4.7: file.history refuses a malformed or unknown workspace_id, a path
// that is absolute or has a ".." element, and a limit out of range, with
// -32602.
func TestFileHistoryRefuses(t *testing.T) {
	r, id, root := idle(t)
	writeFile(t, filepath.Join(root, "a"), "a")
	step(t, r, id)
	cl := newIPCClient(t, r)
	for _, p := range []proto.FileHistoryParams{
		{WorkspaceID: "nope", Path: "a", Limit: 10},
		{WorkspaceID: "0123456789abcdef0123456789abcdef", Path: "a", Limit: 10},
		{WorkspaceID: id, Path: "../a", Limit: 10},
		{WorkspaceID: id, Path: "x/../a", Limit: 10},
		{WorkspaceID: id, Path: "..", Limit: 10},
		{WorkspaceID: id, Path: filepath.Join(root, "a"), Limit: 10},
		{WorkspaceID: id, Path: "/a", Limit: 10},
		{WorkspaceID: id, Path: "", Limit: 10},
		{WorkspaceID: id, Path: ".", Limit: 10},
		{WorkspaceID: id, Path: "a", Limit: 0},
		{WorkspaceID: id, Path: "a", Limit: proto.FileHistoryMaxLimit + 1},
	} {
		cl.fails(proto.CodeInvalidParams, proto.MethodFileHistory, p)
	}
}

// T1.4.7: object.read returns the exact bytes of a small version, inline,
// by range, cut at its end; and of a chunked version of 3.5 MiB, inline
// for a range of at most 1 MiB and in a 0600 temp file in the runtime
// directory for a larger one, the whole content included. A symlink
// version reads as its target.
func TestObjectRead(t *testing.T) {
	r, id, root := idle(t)
	dir := readable(t, r)
	cl := newIPCClient(t, r)
	small := []byte("hello world")
	big := randomBytes(3<<20 + 512<<10)
	writeFile(t, filepath.Join(root, "small"), string(small))
	writeFile(t, filepath.Join(root, "big"), string(big))
	if err := os.Symlink("small", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	step(t, r, id)
	db := openDB(t, r, id)
	sv, bv, lv := latestVersion(t, db, "small"), latestVersion(t, db, "big"), latestVersion(t, db, "link")
	var kind int64
	if err := db.QueryRow(`SELECT o.kind FROM versions v JOIN objects o ON o.id = v.object_id WHERE v.id = ?`, bv).Scan(&kind); err != nil || kind != 1 {
		t.Fatalf("the big version's object has kind %d (%v), want a chunked manifest (1)", kind, err)
	}

	size := int64(len(small))
	for _, tc := range []struct {
		offset, length int64
		want           []byte
		eof            bool
	}{
		{0, proto.ObjectReadInlineMax, small, true},
		{0, size, small, true},
		{6, 3, []byte("wor"), false},
		{6, 100, []byte("world"), true},
		{0, 1, []byte("h"), false},
		{size, 10, []byte{}, true},
		{size + 5, 10, []byte{}, true},
	} {
		got, res := cl.readInline(id, sv, tc.offset, tc.length)
		if !bytes.Equal(got, tc.want) || res.EOF != tc.eof || res.Size != size {
			t.Errorf("small [%d, +%d): %q eof %v size %d; want %q eof %v size %d", tc.offset, tc.length, got, res.EOF, res.Size, tc.want, tc.eof, size)
		}
	}
	if got, res := cl.readInline(id, lv, 0, 100); string(got) != "small" || !res.EOF {
		t.Errorf("link: %q eof %v, want its target", got, res.EOF)
	}

	size = int64(len(big))
	for _, tc := range []struct{ offset, length int64 }{
		{0, proto.ObjectReadInlineMax},
		{3<<19 + 7, proto.ObjectReadInlineMax},
		{size - 10, proto.ObjectReadInlineMax},
		{size - proto.ObjectReadInlineMax, proto.ObjectReadInlineMax + 100},
	} {
		end := min(tc.offset+tc.length, size)
		got, res := cl.readInline(id, bv, tc.offset, tc.length)
		if !bytes.Equal(got, big[tc.offset:end]) || res.EOF != (end == size) || res.Size != size {
			t.Errorf("big [%d, +%d): %d bytes eof %v size %d; want bytes %d to %d", tc.offset, tc.length, len(got), res.EOF, res.Size, tc.offset, end)
		}
	}
	for _, tc := range []struct{ offset, length int64 }{
		{0, size},
		{0, 1 << 40},
		{1<<20 + 3, 2 << 20},
		{size - proto.ObjectReadInlineMax - 1, 1 << 30},
	} {
		end := min(tc.offset+tc.length, size)
		got, res := cl.readTemp(dir, id, bv, tc.offset, tc.length)
		if !bytes.Equal(got, big[tc.offset:end]) || res.EOF != (end == size) || res.Size != size {
			t.Errorf("big [%d, +%d) through a temp file: %d bytes eof %v size %d; want bytes %d to %d", tc.offset, tc.length, len(got), res.EOF, res.Size, tc.offset, end)
		}
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("runtime temp directory: %v %v, want mode 0700", fi, err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("temp files left after the client removed its own: %v", left)
	}
}

// flipRecordByte damages the stored record of object hexID in its pack, so
// that its check fails.
func flipRecordByte(t *testing.T, r *registry, id string, db *sql.DB, hexID string) {
	t.Helper()
	obj, err := hex.DecodeString(hexID)
	if err != nil {
		t.Fatal(err)
	}
	var seq, off, n int64
	if err := db.QueryRow(`SELECT pack_id, offset, stored_len FROM objects WHERE id = ?`, obj).Scan(&seq, &off, &n); err != nil {
		t.Fatal(err)
	}
	dir := store.PackDir(filepath.Join(r.dataDir, workspacesDir, id))
	pack := filepath.Join(dir, store.PackFileName(uint64(seq), false))
	if _, err := os.Stat(pack); err != nil {
		pack = filepath.Join(dir, store.PackFileName(uint64(seq), true))
	}
	fi, err := os.Stat(pack)
	if err != nil {
		t.Fatal(err)
	}
	chmod(t, pack, 0o600)
	f, err := os.OpenFile(pack, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 1)
	if _, err := f.ReadAt(b, off+n/2); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0xff
	if _, err := f.WriteAt(b, off+n/2); err != nil {
		t.Fatal(err)
	}
	f.Close()
	chmod(t, pack, fi.Mode().Perm())
}

// T1.4.7: object.read refuses, with -32602, an unknown version, a
// tombstone, a missed marker, a version past the retention cutoff (it and
// the next version of its path were captured before it, the rule of the
// restore plans), an object marked corrupt, one whose check fails, a
// malformed or unknown workspace_id and a bad range. file.history says why
// such a version is not restorable.
func TestObjectReadRefuses(t *testing.T) {
	r, id, root := idle(t)
	readable(t, r)
	cl := newIPCClient(t, r)
	for _, name := range []string{"e", "marked", "flipped"} {
		writeFile(t, filepath.Join(root, name), name+" 1")
		step(t, r, id)
	}
	writeFile(t, filepath.Join(root, "e"), "e 2")
	writeFile(t, filepath.Join(root, "gone"), "gone")
	step(t, r, id)
	if err := os.Remove(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}
	step(t, r, id)
	c := captureOf(r, id)
	c.mark(job{w: capture.Work{Kind: capture.WorkMissed, Path: "m"}, seq: c.seq.Add(1)}, store.VersionMissed, time.Now())
	waitLatest(t, r, id, "m", version{kind: store.VersionMissed})

	db := openDB(t, r, id)
	e := dbHistory(t, db, "e")
	if len(e) != 2 {
		t.Fatalf("versions of e %+v, want 2", e)
	}
	// Both versions of e were captured 400 days ago: the first is past
	// retention, the second is the newest version of an existing file.
	if _, err := db.Exec(`UPDATE versions SET captured_at_ms = captured_at_ms - ? WHERE id IN (?, ?)`,
		(400 * 24 * time.Hour).Milliseconds(), e[0].id, e[1].id); err != nil {
		t.Fatal(err)
	}
	marked := dbHistory(t, db, "marked")[0]
	if _, err := db.Exec(`UPDATE objects SET corrupt = 1 WHERE id = ?`, mustHex(t, marked.object)); err != nil {
		t.Fatal(err)
	}
	flipped := dbHistory(t, db, "flipped")[0]
	flipRecordByte(t, r, id, db, flipped.object)
	gone := dbHistory(t, db, "gone")
	tomb := gone[len(gone)-1]
	missed := latestVersion(t, db, "m")

	read := func(ws string, v, offset, length int64) proto.ObjectReadParams {
		return proto.ObjectReadParams{WorkspaceID: ws, VersionID: v, Offset: offset, Length: length}
	}
	for _, p := range []proto.ObjectReadParams{
		read(id, missed+1000, 0, 10),
		read(id, tomb.id, 0, 10),
		read(id, missed, 0, 10),
		read(id, e[0].id, 0, 10),
		read(id, marked.id, 0, 10),
		read(id, flipped.id, 0, 10),
		read("nope", e[1].id, 0, 10),
		read("0123456789abcdef0123456789abcdef", e[1].id, 0, 10),
		read(id, e[1].id, -1, 10),
		read(id, e[1].id, 0, 0),
		read(id, e[1].id, 0, -5),
	} {
		cl.fails(proto.CodeInvalidParams, proto.MethodObjectRead, p)
	}
	if got, _ := cl.readInline(id, e[1].id, 0, 10); string(got) != "e 2" {
		t.Errorf("the newest version of e: %q", got)
	}
	// T1.4.7 review, S2: restore.plan kind file refuses the version past
	// retention with the reason file.history gives, so they agree.
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: e[0].id})
	if len(plan.ItemsPreview) != 0 || !slices.Equal(plan.NotRestorable, []proto.RestorePath{{Path: "e", Reason: "history_expired"}}) {
		t.Errorf("restore.plan of the version past retention: items %+v, not restorable %+v; want none and e history_expired",
			plan.ItemsPreview, plan.NotRestorable)
	}

	reasonOf := func(rel string, v int64) string {
		t.Helper()
		vs, _, _ := cl.fileHistory(id, rel, 10)
		for _, fv := range vs {
			if fv.VersionID == v {
				if fv.Restorable != (fv.Reason == "") {
					t.Errorf("version %d of %s: restorable %v with reason %q", v, rel, fv.Restorable, fv.Reason)
				}
				return fv.Reason
			}
		}
		t.Fatalf("version %d not in the history of %s: %+v", v, rel, vs)
		return ""
	}
	for _, tc := range []struct {
		rel    string
		v      int64
		reason string
	}{
		{"e", e[0].id, "history_expired"},
		{"e", e[1].id, ""},
		{"marked", marked.id, "corrupt"},
		{"gone", tomb.id, ""},
		{"m", missed, "missed_version"},
	} {
		if got := reasonOf(tc.rel, tc.v); got != tc.reason {
			t.Errorf("file.history of %s, version %d: reason %q, want %q", tc.rel, tc.v, got, tc.reason)
		}
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// T1.4.7: file.history and object.read only read, so they work while
// paused, inline and through a temp file, and on a workspace unregistered
// with its history kept (T1.2.17, group A), where no capture runs.
func TestHistoryReadPausedAndKept(t *testing.T) {
	r, id, root := idle(t)
	dir := readable(t, r)
	cl := newIPCClient(t, r)
	big := randomBytes(2<<20 + 3)
	writeFile(t, filepath.Join(root, "f"), "kept")
	writeFile(t, filepath.Join(root, "big"), string(big))
	step(t, r, id)
	db := openDB(t, r, id)
	fv, bv := latestVersion(t, db, "f"), latestVersion(t, db, "big")
	check := func(when string) {
		t.Helper()
		vs, _, _ := cl.fileHistory(id, "f", 10)
		if len(vs) != 1 || vs[0].VersionID != fv {
			t.Errorf("%s: file.history of f %+v, want version %d", when, vs, fv)
		}
		if got, res := cl.readInline(id, fv, 0, 100); string(got) != "kept" || !res.EOF {
			t.Errorf("%s: object.read of f %q eof %v", when, got, res.EOF)
		}
		if got, _ := cl.readTemp(dir, id, bv, 0, 1<<30); !bytes.Equal(got, big) {
			t.Errorf("%s: object.read of big through a temp file: %d bytes, want %d", when, len(got), len(big))
		}
	}
	pause(t, r, id)
	check("paused")
	mustUnregister(t, r, id, true)
	if captureOf(r, id) != nil {
		t.Fatal("a capture runs after unregister")
	}
	check("unregistered with its history kept")
}

// T1.4.7: a temp file the client leaves is removed after objectTempTTL,
// and daemon start removes every file left in the runtime temp directory.
func TestObjectReadTempCleanup(t *testing.T) {
	old := objectTempTTL
	objectTempTTL = 300 * time.Millisecond
	t.Cleanup(func() { objectTempTTL = old })
	r, id, root := idle(t)
	dir := readable(t, r)
	cl := newIPCClient(t, r)
	writeFile(t, filepath.Join(root, "big"), string(randomBytes(2<<20)))
	step(t, r, id)
	bv := latestVersion(t, openDB(t, r, id), "big")
	var res proto.ObjectReadResult
	cl.must(proto.MethodObjectRead, proto.ObjectReadParams{WorkspaceID: id, VersionID: bv, Offset: 0, Length: 4 << 20}, &res)
	if res.TempPath == "" {
		t.Fatalf("object.read %+v, want a temp file", res)
	}
	if _, err := os.Stat(res.TempPath); err != nil {
		t.Fatalf("temp file: %v", err)
	}
	within(t, 10*time.Second, "the temp file left by the client to be removed", func() bool {
		_, err := os.Stat(res.TempPath)
		return os.IsNotExist(err)
	})

	// Daemon start removes what a stopped daemon left.
	stale := filepath.Join(dir, "object-stale")
	if err := os.WriteFile(stale, []byte("left"), 0o600); err != nil {
		t.Fatal(err)
	}
	n := newRegistry(filepath.Join(t.TempDir(), "data"), &memKeychain{items: map[string]string{}}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	n.readMounts = r.readMounts
	n.procFS = fstest.MapFS{}
	n.tmpDir = dir
	n.start(context.Background())
	t.Cleanup(n.stop)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale temp file after daemon start: %v, want it removed", err)
	}
}
