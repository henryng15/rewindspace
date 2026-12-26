//go:build failpoint

// Package fault holds the fault tests of T1.1.9: they crash the process
// (SIGKILL) or fail the step at every failpoint of the store and check
// storage invariants 1 and 2 (docs/03-engineering-standards.md section
// 2.1) after the restart. Run them with the build tag failpoint:
//
//	go test -tags failpoint ./tests/fault/
package fault

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/store"
)

// Workloads. Each one runs against a store directory that setup prepared.
const (
	// wPut puts and group-commits new content into a fresh store, with
	// small packs, so every pack and commit step runs several times.
	wPut = "put"
	// wTail reopens a store whose open pack ends in a torn record
	// (recovery cuts it), then puts more.
	wTail = "tail"
	// wHole reopens a store whose open pack has a hole in the middle
	// (the store sets it aside as damaged), then puts more.
	wHole = "hole"
	// wAuth reopens a store whose open pack has a record that fails
	// authentication but is whole in structure (the store sets the pack
	// aside as damaged, issue #88), then puts more.
	wAuth = "auth"
	// wHeader reopens a store whose open pack holds only part of its
	// header, as a crash in CreatePack leaves it (recovery rewrites it),
	// then puts more.
	wHeader = "header"
	// wSeal reopens a store whose seal stopped before its rename (a
	// crash of wPut at pack-seal-link; the open pack is read-only, and
	// recovery finishes the rename), then puts more.
	wSeal = "seal"
	// wReindex runs Reindex on a store of base items whose objects rows
	// were deleted, then puts more.
	wReindex = "reindex"
	// wCompact compacts a store of small sealed packs most of whose
	// objects were swept, then puts more.
	wCompact = "compact"
	// wCompactDamaged compacts a store whose pack 1 was set aside as
	// damaged, then puts more.
	wCompactDamaged = "compact-damaged"
)

// compactBase is how many base items wCompact puts.
const compactBase = 30

// fpCase is a failpoint, the workload that reaches it and the hits its
// cases stop at.
type fpCase struct {
	name     string
	workload string
	hits     []int
}

// failpoints is every failpoint of the store, with the workload that
// reaches it and the hits a case stops at.
var failpoints = []fpCase{
	{"pack-create-header", wPut, []int{1, 3}},
	{"pack-create-sync", wPut, []int{1, 3}},
	{"pack-create-syncdir", wPut, []int{1, 3}},
	{"pack-append", wPut, []int{1, 3}},
	{"pack-sync", wPut, []int{1, 3}},
	{"pack-seal-footer", wPut, []int{1, 3}},
	{"pack-seal-sync", wPut, []int{1, 3}},
	{"pack-seal-chmod", wPut, []int{1, 3}},
	{"pack-seal-sync-readonly", wPut, []int{1, 3}},
	{"pack-seal-link", wPut, []int{1, 3}},
	{"pack-seal-unlink", wPut, []int{1, 3}},
	{"pack-seal-syncdir", wPut, []int{1, 3}},
	{"object-commit", wPut, []int{1, 3}},
	{"object-rollover", wPut, []int{1, 3}},
	{"object-open-commit", wPut, []int{1}},
	{"pack-recover-truncate", wTail, []int{1}},
	{"pack-recover-sync", wTail, []int{1}},
	{"pack-recover-syncdir", wTail, []int{1}},
	{"object-open-commit", wTail, []int{1}},
	{"pack-damage-sync", wHole, []int{1}},
	{"pack-damage-rename", wHole, []int{1}},
	{"pack-damage-syncdir", wHole, []int{1}},
	{"object-open-commit", wHole, []int{1}},
	{"pack-damage-sync", wAuth, []int{1}},
	{"pack-damage-rename", wAuth, []int{1}},
	{"pack-damage-syncdir", wAuth, []int{1}},
	{"object-open-commit", wAuth, []int{1}},
	{"pack-mkdir", wPut, []int{1, 2}},
	{"pack-mkdir-syncdir", wPut, []int{1, 2}},
	{"pack-recover-header", wHeader, []int{1}},
	{"pack-recover-header-sync", wHeader, []int{1}},
	{"pack-finish-seal-rename", wSeal, []int{1}},
	{"pack-finish-seal-unlink", wSeal, []int{1}},
	{"pack-finish-seal-syncdir", wSeal, []int{1}},
	{"reindex-sync", wReindex, []int{1}},
	{"reindex-commit", wReindex, []int{1}},
	{"reindex-prune-commit", wReindex, []int{1}},
	{"reindex-clear-commit", wReindex, []int{1}},
	{"pack-append", wCompact, []int{1, 4}},
	{"pack-sync", wCompact, []int{1, 3}},
	{"pack-create-header", wCompact, []int{1}},
	{"pack-create-sync", wCompact, []int{1}},
	{"pack-create-syncdir", wCompact, []int{1}},
	{"pack-seal-footer", wCompact, []int{1}},
	{"pack-seal-sync", wCompact, []int{1}},
	{"pack-seal-chmod", wCompact, []int{1}},
	{"pack-seal-sync-readonly", wCompact, []int{1}},
	{"pack-seal-link", wCompact, []int{1}},
	{"pack-seal-unlink", wCompact, []int{1}},
	{"pack-seal-syncdir", wCompact, []int{1}},
	{"object-rollover", wCompact, []int{1}},
	{"compact-commit", wCompact, []int{1, 3}},
	{"compact-remove", wCompact, []int{1, 3}},
	{"compact-syncdir", wCompact, []int{1, 3}},
	{"pack-append", wCompactDamaged, []int{1, 4}},
	{"pack-sync", wCompactDamaged, []int{1}},
	{"compact-commit", wCompactDamaged, []int{1}},
	{"compact-remove", wCompactDamaged, []int{1}},
	{"compact-syncdir", wCompactDamaged, []int{1}},
}

var (
	storeID = [16]byte{0xfa, 0x17, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
	keys    = store.DeriveKeys([store.MasterKeySize]byte{0xfa, 0x17, 0x5e, 0xed})
)

// packSize is MaxPackSize in the workloads: about ten small blobs a pack.
const packSize = 16 << 10

func packsDir(dir string) string { return filepath.Join(dir, "packs", "00") }

// content is the deterministic content of item i: incompressible, mostly
// small blobs, and item 5 large enough to be chunked (each chunk is then
// a pack of its own).
func content(i int) []byte {
	n := 200 + (i*997)%3000
	if i == 5 {
		n = 5<<20 + 1234
	}
	return randBytes(uint64(i)+0xfa17, n)
}

// baseBlob is base item i of wTail, wHole and wAuth: 3000 incompressible bytes.
func baseBlob(i int) []byte { return randBytes(uint64(i)+0xba5e, 3000) }

func randBytes(seed uint64, n int) []byte {
	var s [32]byte
	binary.LittleEndian.PutUint64(s[:], seed)
	b := make([]byte, n)
	_, _ = rand.NewChaCha8(s).Read(b)
	return b
}

// Items of the workloads: wPut stores 0 to putItems-1, the base of wTail,
// wHole and wAuth is 0 to baseItems-1 (blobs of 3000 bytes, one pack), and
// each then stores 100 to 100+moreItems-1.
const (
	putItems  = 24
	baseItems = 7
	moreItems = 6
)

// damagedItems is, by workload, the base items whose records setup
// damaged: those the hole of wHole overlaps, and the one record of wAuth
// whose tag it flipped.
var damagedItems = map[string][]int{wHole: {2, 3, 4}, wAuth: {3}, wCompactDamaged: {2, 3, 4}}

// open opens the store in dir.
func open(ctx context.Context, dir string) (*store.Meta, *store.ObjectStore, error) {
	meta, err := store.OpenMeta(ctx, dir)
	if err != nil {
		return nil, nil, err
	}
	s, err := store.OpenObjectStore(ctx, meta, packsDir(dir), storeID, keys)
	if err != nil {
		meta.Close()
		return nil, nil, err
	}
	return meta, s, nil
}

// rawDB opens the metadata database of dir for the checks, past the store.
func rawDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, store.MetaFileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// prepared is what setup did to a store before its workload ran.
type prepared struct {
	base    map[int][32]byte // base items stored, by item
	acked   map[int][32]byte // wSeal: items the crashed wPut acknowledged
	damaged []byte           // wHole, wAuth: the pack bytes after the damage
}

// setup prepares dir for workload w: a paths row for the versions of
// wPut; for wTail, wHole, wAuth and wReindex a pack of base items, then the
// damage; for wHeader a cut header; for wSeal a crashed wPut. It runs
// with every failpoint disarmed.
func setup(t *testing.T, dir, w string) prepared {
	t.Helper()
	ctx := t.Context()
	meta, err := store.OpenMeta(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.Close()
	db := rawDB(t, dir)
	if _, err := db.Exec(`INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (1, 'f.txt', 0)`); err != nil {
		t.Fatal(err)
	}
	p := prepared{base: map[int][32]byte{}}
	switch w {
	case wPut:
		return p
	case wHeader: // 10 of the 29 header bytes (docs/02-architecture.md 4.1.1)
		if err := os.MkdirAll(packsDir(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		hdr := append([]byte("RWSP\x01"), storeID[:5]...)
		if err := os.WriteFile(filepath.Join(packsDir(dir), store.PackFileName(1, false)), hdr, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	case wSeal:
		p.acked = acks(t, crash(t, dir, wPut, "pack-seal-link", 1))
		fi, err := os.Stat(filepath.Join(packsDir(dir), store.PackFileName(1, false)))
		if err != nil || fi.Mode().Perm()&0o200 != 0 {
			t.Fatalf("after a crash at pack-seal-link: %v, want a read-only open pack 1", err)
		}
		return p
	case wCompact:
		// Small packs, then two of three objects swept.
		store.MaxPackSize = packSize
		meta, s, err := open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer meta.Close()
		defer s.Close()
		for i := range compactBase {
			id, err := s.Put(ctx, baseBlob(i))
			if err != nil {
				t.Fatal(err)
			}
			if i%3 == 0 {
				p.base[i] = id
				continue
			}
			if _, err := db.Exec(`DELETE FROM objects WHERE id = ?`, id[:]); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	store.MaxPackSize = 64 << 20 // every base item in pack 1
	meta, s, err := open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range baseItems {
		id, err := s.Put(ctx, baseBlob(i))
		if err != nil {
			t.Fatal(err)
		}
		p.base[i] = id
	}
	s.Close()
	meta.Close()
	path := filepath.Join(packsDir(dir), store.PackFileName(1, false))
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	off := func(i int) int64 {
		var o int64
		id := p.base[i]
		if err := db.QueryRow(`SELECT offset FROM objects WHERE id = ?`, id[:]).Scan(&o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	switch w {
	case wTail: // half of a copy of the last record: a torn write
		fi, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		last := off(baseItems - 1)
		rec := make([]byte, (fi.Size()-last)/2)
		if _, err := f.ReadAt(rec, last); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(rec, fi.Size()); err != nil {
			t.Fatal(err)
		}
	case wHole, wCompactDamaged: // from inside record 2's payload to inside record 4's header
		from := off(2) + store.RecordHeaderSize + 100
		if _, err := f.WriteAt(make([]byte, off(4)+10-from), from); err != nil {
			t.Fatal(err)
		}
		if w == wCompactDamaged {
			// Opening sets the pack aside.
			meta, s, err := open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			s.Close()
			meta.Close()
		} else if p.damaged, err = os.ReadFile(path); err != nil {
			t.Fatal(err)
		}
	case wAuth: // one bit of record 3's tag: the record stays whole
		var storedLen int64
		id := p.base[3]
		if err := db.QueryRow(`SELECT stored_len FROM objects WHERE id = ?`, id[:]).Scan(&storedLen); err != nil {
			t.Fatal(err)
		}
		at := off(3) + store.RecordHeaderSize + storedLen
		b := []byte{0}
		if _, err := f.ReadAt(b, at); err != nil {
			t.Fatal(err)
		}
		b[0] ^= 1
		if _, err := f.WriteAt(b, at); err != nil {
			t.Fatal(err)
		}
		if p.damaged, err = os.ReadFile(path); err != nil {
			t.Fatal(err)
		}
	case wReindex:
		if _, err := db.Exec(`DELETE FROM objects`); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// reindex runs store.Reindex on dir.
func reindex(ctx context.Context, dir string) error {
	meta, err := store.OpenMeta(ctx, dir)
	if err != nil {
		return err
	}
	defer meta.Close()
	_, err = store.Reindex(ctx, meta, packsDir(dir), storeID, keys)
	return err
}

// workload runs workload w on dir and reports each step: "ack <item>
// <id>" once an item is durable, "fail <item> <error>" when it is not,
// "open-failed <error>" and "done".
func workload(ctx context.Context, dir, w string, report func(string)) {
	store.MaxPackSize = packSize
	if w == wReindex {
		if err := reindex(ctx, dir); err != nil {
			report("open-failed reindex: " + err.Error())
			return
		}
	}
	meta, s, err := open(ctx, dir)
	if err != nil {
		report("open-failed " + err.Error())
		return
	}
	if compacts(w) {
		if _, err := s.Compact(ctx); err != nil {
			report("fail compact " + err.Error())
		}
	}
	c := store.NewCommitter(s)
	first, n := 0, putItems
	if w != wPut {
		first, n = 100, moreItems
	}
	for i := first; i < first+n; i++ {
		var id [32]byte
		var err error
		if i%2 == 0 || w != wPut {
			id, err = s.Put(ctx, content(i))
		} else {
			var p *store.Pending
			p, err = c.Submit(ctx, store.Write{Content: content(i), Version: &store.Version{
				PathID: 1, Seq: int64(i), Kind: store.VersionContent, CapturedAtMS: int64(i)}})
			if err == nil {
				_ = c.Flush() // the error, if any, comes from Wait
				var r store.Committed
				r, err = p.Wait(ctx)
				id = r.ObjectID
			}
		}
		if err != nil {
			report(fmt.Sprintf("fail %d %v", i, err))
			continue
		}
		report(fmt.Sprintf("ack %d %x", i, id))
	}
	c.Close()
	s.Close()
	meta.Close()
	report("done")
}

func compacts(w string) bool { return w == wCompact || w == wCompactDamaged }

// finishCompact checks, after a fault in Compact, that the next run
// finishes it and that no pack it was to retire is left.
func finishCompact(t *testing.T, dir, w string, s *store.ObjectStore, p prepared) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.Compact(ctx); err != nil {
		t.Fatalf("Compact after the fault: %v", err)
	}
	for i, id := range p.base {
		if slices.Contains(damagedItems[w], i) {
			continue
		}
		if got, err := s.Get(ctx, id); err != nil || !bytes.Equal(got, baseBlob(i)) {
			t.Errorf("base item %d after Compact: %v", i, err)
		}
	}
	if w == wCompactDamaged {
		if _, err := os.Stat(filepath.Join(packsDir(dir), "0000000001"+store.DamagedPackExt)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("damaged pack after Compact: %v, want it removed", err)
		}
		return
	}
	// Every sealed pack left is at least half live.
	db := rawDB(t, dir)
	if n := count(t, db, `SELECT count(*) FROM packs WHERE sealed = 1 AND live_bytes * 2 < size - ?`,
		store.PackHeaderSize+store.PackFooterSize); n != 0 {
		t.Errorf("%d sealed packs under half live after Compact", n)
	}
}

// acks parses the "ack" lines of a workload.
func acks(t *testing.T, lines []string) map[int][32]byte {
	t.Helper()
	m := map[int][32]byte{}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) != 3 || f[0] != "ack" {
			continue
		}
		i, err := strconv.Atoi(f[1])
		b, herr := hex.DecodeString(f[2])
		if err != nil || herr != nil || len(b) != 32 {
			t.Fatalf("bad ack line %q", l)
		}
		m[i] = [32]byte(b)
	}
	return m
}

// check reopens the store in dir after workload w stopped and checks the
// invariants: the store opens; every acknowledged item reads back (the
// durability of spec section 3); every versions row's object reads back
// and hashes to its id (invariants 1 and 2); Fsck finds no corruption
// but the damage that setup made; and the store takes new writes.
func check(t *testing.T, dir, w string, p prepared, acked map[int][32]byte) {
	t.Helper()
	ctx := t.Context()
	store.MaxPackSize = packSize
	if w == wReindex {
		// After a fault, the user runs reindex again.
		if err := reindex(ctx, dir); err != nil {
			t.Fatalf("reindex after the fault: %v", err)
		}
	}
	meta, s, err := open(ctx, dir)
	if err != nil {
		t.Fatalf("reopen after the fault: %v", err)
	}
	defer meta.Close()
	for i, id := range p.acked {
		acked[i] = id
	}
	for i, id := range acked {
		got, err := s.Get(ctx, id)
		if err != nil || !bytes.Equal(got, content(i)) {
			s.Close()
			t.Fatalf("acknowledged item %d: %d bytes, %v; want its content", i, len(got), err)
		}
	}
	if compacts(w) {
		finishCompact(t, dir, w, s, p)
	}
	inHole := map[[32]byte]bool{}
	for i, id := range p.base {
		got, err := s.Get(ctx, id)
		if slices.Contains(damagedItems[w], i) {
			inHole[id] = true
			if !errors.Is(err, store.ErrObjectCorrupt) {
				t.Errorf("damaged base item %d: %v, want ErrObjectCorrupt", i, err)
			}
			continue
		}
		if err != nil || !bytes.Equal(got, baseBlob(i)) {
			t.Errorf("base item %d: %v", i, err)
		}
	}

	db := rawDB(t, dir)
	rows, err := db.Query(`SELECT seq, object_id FROM versions`)
	if err != nil {
		t.Fatal(err)
	}
	versions := map[int64][32]byte{}
	for rows.Next() {
		var seq int64
		var obj []byte
		if err := rows.Scan(&seq, &obj); err != nil {
			t.Fatal(err)
		}
		versions[seq] = [32]byte(obj)
	}
	rows.Close()
	for seq, id := range versions {
		// Get checks the keyed BLAKE3 of what it returns against the id.
		if got, err := s.Get(ctx, id); err != nil || !bytes.Equal(got, content(int(seq))) {
			t.Errorf("versions row %d: object %x does not read back: %v", seq, id[:4], err)
		}
	}
	for i, id := range acked {
		if i < putItems && i%2 == 1 && versions[int64(i)] != id {
			t.Errorf("acknowledged version %d has no versions row with its object", i)
		}
	}

	extra := content(500)
	id, err := s.Put(ctx, extra)
	if err != nil {
		t.Fatalf("Put after the restart: %v", err)
	}
	if got, err := s.Get(ctx, id); err != nil || !bytes.Equal(got, extra) {
		t.Fatalf("Get after the restart: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	rep, err := store.Fsck(ctx, meta, packsDir(dir), storeID, keys, time.UnixMilli(1_766_600_000_000))
	if err != nil {
		t.Fatalf("Fsck: %v", err)
	}
	for _, c := range rep.Corrupt {
		if !inHole[c.ID] {
			t.Errorf("Fsck: object %x corrupt: %v", c.ID[:4], c.Err)
		}
	}
	if len(rep.Corrupt) != len(inHole) {
		t.Errorf("Fsck found %d corrupt objects, want the %d damaged ones", len(rep.Corrupt), len(inHole))
	}
	for _, pp := range rep.PackProblems {
		if w != wHole || pp.Seq != 1 {
			t.Errorf("Fsck: pack %d: %v", pp.Seq, pp.Err)
		}
	}
	if p.damaged != nil {
		got, err := os.ReadFile(filepath.Join(packsDir(dir), "0000000001"+store.DamagedPackExt))
		if err != nil || !bytes.Equal(got, p.damaged) {
			t.Errorf("damaged pack: %v; want it kept byte for byte", err)
		}
		if n := count(t, db, `SELECT count(*) FROM objects WHERE corrupt <> 0`); n != len(damagedItems[w]) {
			t.Errorf("%d objects marked corrupt, want %d", n, len(damagedItems[w]))
		}
	}
}

// TestFaultChild is the helper process of the crash tests: it runs the
// workload that RWS_FAULT_CHILD names on its directory, printing each
// step, until an armed failpoint kills it.
func TestFaultChild(t *testing.T) {
	v := os.Getenv(childEnv)
	if v == "" {
		t.Skip("helper process for the crash tests")
	}
	w, dir, _ := strings.Cut(v, ":")
	workload(context.Background(), dir, w, func(l string) { fmt.Println(l) })
}

const childEnv = "RWS_FAULT_CHILD"

// crash runs workload w on dir in a child process with failpoint name
// armed to kill it on its hit-th call, and returns the child's lines. The
// child must die by SIGKILL: a child that finishes never reached the hit.
func crash(t *testing.T, dir, w, name string, hit int) []string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFaultChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), childEnv+"="+w+":"+dir,
		fmt.Sprintf("%s=%s:%s:%d", failpoint.EnvVar, name, failpoint.Crash, hit))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	tail := lines[max(len(lines)-3, 0):]
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("child with %s at hit %d was not killed (%v), last lines %q %s", name, hit, err, tail, stderr.String())
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("child with %s at hit %d: %v, want killed by SIGKILL; last lines %q %s", name, hit, err, tail, stderr.String())
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "fail ") || strings.HasPrefix(l, "open-failed ") {
			t.Fatalf("child with %s at hit %d failed before the crash: %q", name, hit, l)
		}
	}
	return lines
}

// T1.1.9: invariants 1 and 2 hold after a SIGKILL at every failpoint.
func TestCrashAtEveryFailpoint(t *testing.T) {
	old := store.MaxPackSize
	t.Cleanup(func() { store.MaxPackSize = old })
	failpoint.Reset()
	for _, fp := range failpoints {
		for _, hit := range fp.hits {
			t.Run(fmt.Sprintf("%s/%s/%d", fp.workload, fp.name, hit), func(t *testing.T) {
				dir := t.TempDir()
				p := setup(t, dir, fp.workload)
				lines := crash(t, dir, fp.workload, fp.name, hit)
				check(t, dir, fp.workload, p, acks(t, lines))
			})
		}
	}
}

// T1.1.9: invariants 1 and 2 hold when the step at every failpoint fails
// as its system call would, in the process, and the store is reopened.
func TestErrorAtEveryFailpoint(t *testing.T) {
	old := store.MaxPackSize
	t.Cleanup(func() { store.MaxPackSize = old; failpoint.Reset() })
	for _, fp := range failpoints {
		for _, hit := range fp.hits {
			t.Run(fmt.Sprintf("%s/%s/%d", fp.workload, fp.name, hit), func(t *testing.T) {
				dir := t.TempDir()
				failpoint.Reset()
				p := setup(t, dir, fp.workload)
				if err := failpoint.Set(fp.name, failpoint.Error, hit); err != nil {
					t.Fatal(err)
				}
				var lines []string
				workload(t.Context(), dir, fp.workload, func(l string) { lines = append(lines, l) })
				hits := failpoint.Hits()[fp.name]
				failpoint.Reset()
				if hits < hit {
					t.Fatalf("%s called %d times, want at least %d", fp.name, hits, hit)
				}
				if !slices.ContainsFunc(lines, func(l string) bool {
					return strings.HasPrefix(l, "fail ") || strings.HasPrefix(l, "open-failed ")
				}) {
					t.Fatalf("no step failed with %s at hit %d: %q", fp.name, hit, lines)
				}
				check(t, dir, fp.workload, p, acks(t, lines))
			})
		}
	}
}

// Every failpoint the store calls is in the table above, and every one in
// the table is reached by its workload.
func TestFailpointTableIsComplete(t *testing.T) {
	old := store.MaxPackSize
	t.Cleanup(func() { store.MaxPackSize = old; failpoint.Reset() })
	reached := map[string]bool{}
	for _, w := range []string{wPut, wTail, wHole, wAuth, wHeader, wSeal, wReindex, wCompact, wCompactDamaged} {
		dir := t.TempDir()
		setup(t, dir, w)
		failpoint.Reset()
		var lines []string
		workload(t.Context(), dir, w, func(l string) { lines = append(lines, l) })
		if !slices.Contains(lines, "done") || slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "fail") }) {
			t.Fatalf("workload %s without a fault: %q", w, lines)
		}
		for name := range failpoint.Hits() {
			reached[name] = true
		}
		for _, fp := range failpoints {
			if fp.workload == w && failpoint.Hits()[fp.name] < slices.Max(fp.hits) {
				t.Errorf("workload %s calls %s %d times, the table stops at hit %d", w, fp.name, failpoint.Hits()[fp.name], slices.Max(fp.hits))
			}
		}
	}
	for name := range reached {
		if !slices.ContainsFunc(failpoints, func(fp fpCase) bool { return fp.name == name }) {
			t.Errorf("failpoint %s is not in the table", name)
		}
	}
	if len(reached) == 0 {
		t.Fatal("no failpoint was reached")
	}
}

// T1.1.9 Done when: a sync failpoint proves that Put syncs the pack
// before it commits the metadata. A failed or crashed sync leaves no
// objects row (and no versions row for a group), so the metadata was
// not committed first.
func TestPutSyncsPackBeforeCommit(t *testing.T) {
	old := store.MaxPackSize
	t.Cleanup(func() { store.MaxPackSize = old; failpoint.Reset() })
	ctx := t.Context()

	t.Run("error", func(t *testing.T) {
		dir := t.TempDir()
		setup(t, dir, wPut)
		meta, s, err := open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer meta.Close()
		defer s.Close()
		if err := failpoint.Set("pack-sync", failpoint.Error, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Put(ctx, content(0)); !errors.Is(err, failpoint.ErrInjected) {
			t.Fatalf("Put with a failed sync: %v, want the injected failure", err)
		}
		if n := count(t, rawDB(t, dir), `SELECT count(*) FROM objects`); n != 0 {
			t.Fatalf("%d objects rows after a failed sync, want 0", n)
		}
	})
	t.Run("group", func(t *testing.T) {
		dir := t.TempDir()
		setup(t, dir, wPut)
		meta, s, err := open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer meta.Close()
		defer s.Close()
		c := store.NewCommitter(s)
		defer c.Close()
		if err := failpoint.Set("pack-sync", failpoint.Error, 1); err != nil {
			t.Fatal(err)
		}
		p, err := c.Submit(ctx, store.Write{Content: content(1), Version: &store.Version{PathID: 1, Seq: 1, Kind: store.VersionContent}})
		if err != nil {
			t.Fatal(err)
		}
		c.Flush()
		if _, err := p.Wait(ctx); !errors.Is(err, failpoint.ErrInjected) {
			t.Fatalf("group with a failed sync: %v, want the injected failure", err)
		}
		db := rawDB(t, dir)
		if n := count(t, db, `SELECT count(*) FROM objects`) + count(t, db, `SELECT count(*) FROM versions`); n != 0 {
			t.Fatalf("%d objects and versions rows after a failed sync, want 0", n)
		}
	})
	t.Run("crash", func(t *testing.T) {
		failpoint.Reset()
		dir := t.TempDir()
		setup(t, dir, wPut)
		if lines := crash(t, dir, wPut, "pack-sync", 1); len(acks(t, lines)) != 0 {
			t.Fatalf("an item was acknowledged before the first sync: %q", lines)
		}
		if n := count(t, rawDB(t, dir), `SELECT count(*) FROM objects`); n != 0 {
			t.Fatalf("%d objects rows after a crash at the first sync, want 0", n)
		}
	})
}

// Issue #42 item 1: when the sync of the parent after the pack directory
// was created fails, the next Put syncs that parent again before it
// creates a pack there, though the directory now exists. An open store
// syncs it once: its later packs add no parent sync, and a store opened
// again syncs it once more.
func TestPackDirParentSyncedAfterFailure(t *testing.T) {
	old := store.MaxPackSize
	t.Cleanup(func() { store.MaxPackSize = old; failpoint.Reset() })
	store.MaxPackSize = packSize
	ctx := t.Context()
	const fp = "pack-mkdir-syncdir"

	// The last parent sync of the first Put into a new store follows the
	// creation of the pack directory itself.
	dry := t.TempDir()
	setup(t, dry, wPut)
	failpoint.Reset()
	meta, s, err := open(ctx, dry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, content(0)); err != nil {
		t.Fatal(err)
	}
	last := failpoint.Hits()[fp]
	s.Close()
	meta.Close()
	if last == 0 {
		t.Fatalf("the first Put called %s 0 times", fp)
	}

	dir := t.TempDir()
	setup(t, dir, wPut)
	meta, s, err = open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := failpoint.Set(fp, failpoint.Error, last); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, content(0)); !errors.Is(err, failpoint.ErrInjected) {
		t.Fatalf("Put with a failed parent sync: %v, want the injected failure", err)
	}
	if fi, err := os.Stat(packsDir(dir)); err != nil || !fi.IsDir() {
		t.Fatalf("pack directory after the failed parent sync: %v", err)
	}
	failpoint.Reset()
	if _, err := s.Put(ctx, content(0)); err != nil {
		t.Fatalf("Put after the failed parent sync: %v", err)
	}
	if n := failpoint.Hits()[fp]; n != 1 {
		t.Fatalf("the next Put synced the parent of the existing pack directory %d times, want 1", n)
	}

	failpoint.Reset()
	for i := 1; i < putItems; i++ {
		if _, err := s.Put(ctx, content(i)); err != nil {
			t.Fatal(err)
		}
	}
	if n := failpoint.Hits()["pack-create-syncdir"]; n < 2 {
		t.Fatalf("%d packs created, want at least 2", n)
	}
	if n := failpoint.Hits()[fp]; n != 0 {
		t.Fatalf("later packs of the same open synced the parent %d times, want 0", n)
	}
	s.Close()
	meta.Close()

	meta, s, err = open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	defer s.Close()
	failpoint.Reset()
	for i := 100; i < 100+moreItems*3; i++ {
		if _, err := s.Put(ctx, content(i)); err != nil {
			t.Fatal(err)
		}
	}
	if n := failpoint.Hits()["pack-create-syncdir"]; n < 2 {
		t.Fatalf("%d packs created after the reopen, want at least 2", n)
	}
	if n := failpoint.Hits()[fp]; n != 1 {
		t.Fatalf("a store opened again synced the parent of its pack directory %d times, want 1", n)
	}
}
