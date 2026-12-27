// Package powerloss holds the power-loss suite of T1.8.2: a store runs
// on a LazyFS mount (a FUSE filesystem that keeps written data in memory
// until it is fsynced), LazyFS loses the unsynced data at a chosen step
// or persists only some writes, and the store is then reopened on what
// reached the disk. The checks are the durability of spec section 3
// and storage invariants 1 and 2 (docs/03-engineering-standards.md
// section 2.1). The tests skip unless RWS_LAZYFS names a lazyfs binary
// (docs/spikes/S6.md):
//
//	tests/fault/powerloss/build-lazyfs.sh
//	RWS_LAZYFS=~/.cache/rewindspace-dev/lazyfs/bin/lazyfs go test ./tests/fault/powerloss/
package powerloss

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
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/store"
)

var (
	storeID = [16]byte{0x9a, 0x55, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
	keys    = store.DeriveKeys([store.MasterKeySize]byte{0x9a, 0x55, 0x5e, 0xed})
)

// Workloads. Each one puts groups items into a fresh store, groupSize
// items a group: the group's records are appended without a sync, then
// the group commits (one pack fsync, one SQLite transaction).
const (
	// wOne keeps every record in pack 1.
	wOne = "one"
	// wSmall uses small packs, so pack 1 is sealed during the workload.
	wSmall = "small"
)

const (
	groups    = 6
	groupSize = 3
	// smallPack is MaxPackSize in wSmall: five items a pack.
	smallPack = 16 << 10
)

// content is the deterministic content of item i: 3000 incompressible
// bytes.
func content(i int) []byte {
	var s [32]byte
	binary.LittleEndian.PutUint64(s[:], uint64(i)+0x9a55)
	b := make([]byte, 3000)
	_, _ = rand.NewChaCha8(s).Read(b)
	return b
}

func packsDir(dir string) string { return filepath.Join(dir, "packs", "00") }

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

// setup makes the store's metadata database in dir, with the paths row
// the versions of the workloads use. It runs on the disk, before LazyFS
// is mounted, so it is durable.
func setup(t *testing.T, dir string) {
	t.Helper()
	meta, err := store.OpenMeta(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.Close()
	db := rawDB(t, dir)
	if _, err := db.Exec(`INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (1, 'f.txt', 0)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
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

// workload runs workload w on the store in dir and reports each step:
// "ack <item> <id>" once an item is durable, "fail <item> <error>" when
// it is not (the workload stops there: the disk is gone), "open-failed
// <error>" and "done".
func workload(ctx context.Context, dir, w string, report func(string)) {
	store.GroupWindow = time.Hour // a group commits when it is full
	store.GroupMaxWrites = groupSize
	store.MaxPackSize = 64 << 20
	if w == wSmall {
		store.MaxPackSize = smallPack
	}
	meta, s, err := open(ctx, dir)
	if err != nil {
		report("open-failed " + err.Error())
		return
	}
	c := store.NewCommitter(s)
	for g := range groups {
		var ps []*store.Pending
		for j := range groupSize {
			i := g*groupSize + j
			p, err := c.Submit(ctx, store.Write{Content: content(i), Version: &store.Version{
				PathID: 1, Seq: int64(i), Kind: store.VersionContent, CapturedAtMS: int64(i)}})
			if err != nil {
				report(fmt.Sprintf("fail %d %v", i, err))
				return
			}
			ps = append(ps, p)
		}
		for j, p := range ps {
			i := g*groupSize + j
			r, err := p.Wait(ctx)
			if err != nil {
				report(fmt.Sprintf("fail %d %v", i, err))
				return
			}
			report(fmt.Sprintf("ack %d %x", i, r.ObjectID))
		}
	}
	if err := c.Close(); err != nil {
		report("fail close " + err.Error())
		return
	}
	s.Close()
	meta.Close()
	report("done")
}

const childEnv = "RWS_POWERLOSS_CHILD"

// TestPowerLossChild is the helper process of the power-loss tests: it
// runs the workload that RWS_POWERLOSS_CHILD names on its directory,
// printing each step.
func TestPowerLossChild(t *testing.T) {
	v := os.Getenv(childEnv)
	if v == "" {
		t.Skip("helper process for the power-loss tests")
	}
	w, dir, _ := strings.Cut(v, ":")
	workload(context.Background(), dir, w, func(l string) { fmt.Println(l) })
}

// runChild runs workload w on dir in a child process and returns its
// lines. The child ends by itself when its disk goes away.
func runChild(t *testing.T, dir, w string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPowerLossChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), childEnv+"="+w+":"+dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		t.Fatalf("child did not end in 2 minutes: %s %s", out, stderr.String())
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if err != nil {
		t.Fatalf("child: %v; lines %q %s", err, lines, stderr.String())
	}
	return lines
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

// plCase is one power loss: a workload and the LazyFS fault that stops
// it. In injection, {pack} is the path of pack 1 (open) on the disk and
// {wal} the path of the SQLite WAL.
type plCase struct {
	name      string
	workload  string
	injection string
	// minAcked and maxAcked bound how many items the workload
	// acknowledged before the fault, so a case that stops elsewhere than
	// it means to fails.
	minAcked, maxAcked int
	// damaged: the fault leaves a hole or a record that fails
	// authentication in pack 1, so the reopen sets it aside (T1.1.9,
	// issue #88). Otherwise no pack is set aside.
	damaged bool
}

// clearAt is a configured clear-cache with a crash: a power loss. LazyFS
// counts "before" from 0, so "before" occurrence k is the (k+1)-th call
// and "after" occurrence k the k-th (docs/spikes/S6.md).
func clearAt(timing, op, from string, occurrence int) string {
	return fmt.Sprintf("[[injection]]\ntype=\"clear-cache\"\nfrom=%q\ntiming=%q\nop=%q\noccurrence=%d\ncrash=true\n",
		from, timing, op, occurrence)
}

// tornSeq persists only the writes persist of the occurrence-th run of
// consecutive writes to file without an fsync between them, then
// crashes LazyFS.
func tornSeq(file string, persist []int, occurrence int) string {
	return fmt.Sprintf("[[injection]]\ntype=\"torn-seq\"\nop=\"write\"\nfile=%q\npersist=%s\noccurrence=%d\n",
		file, ints(persist), occurrence)
}

// tornOp splits the occurrence-th write to file into parts equal parts,
// persists only the parts persist, then crashes LazyFS.
func tornOp(file string, parts int, persist []int, occurrence int) string {
	return fmt.Sprintf("[[injection]]\ntype=\"torn-op\"\nfile=%q\nparts=%d\npersist=%s\noccurrence=%d\n",
		file, parts, ints(persist), occurrence)
}

func ints(v []int) string {
	s := make([]string, len(v))
	for i, n := range v {
		s[i] = strconv.Itoa(n)
	}
	return "[" + strings.Join(s, ",") + "]"
}

// Paths in the injections, replaced per case.
const (
	pack = "{pack}"
	wal  = "{wal}"
)

// What reaches LazyFS (recorded with its log_all_operations, S6): the
// kernel splits each write at page boundaries, so an item's record of
// 3091 bytes is one or two FUSE writes. Pack 1 gets its header (write 1,
// then fsync 1); group 1 is items 0 to 2 (writes 2 to 6, fsync 2); group
// 2 is items 3 (writes 7 and 8), 4 (write 9) and 5 (writes 10 and 11),
// fsync 3; and so on. The WAL is fsynced once for its header, then once
// per commit: group g commits with WAL fsync g+1. In wSmall, item 5 does
// not fit in pack 1: the seal writes the footer and fsyncs pack 1 twice
// (fsyncs 3 and 4: the footer, then the read-only file) before it links
// the sealed name.
var cases = []plCase{
	// Spec section 3 step 1: a power loss before the pack fsync of a
	// group loses the group; after it, the records are durable but no
	// row references them until the commit.
	{"clear-before-pack-sync/group-1", wOne, clearAt("before", "fsync", pack, 1), 0, 0, false},
	{"clear-before-pack-sync/group-3", wOne, clearAt("before", "fsync", pack, 3), 6, 6, false},
	{"clear-after-pack-sync/group-1", wOne, clearAt("after", "fsync", pack, 2), 0, 0, false},
	{"clear-after-pack-sync/group-4", wOne, clearAt("after", "fsync", pack, 5), 9, 9, false},
	// Step 3: a power loss before the WAL fsync of a commit loses the
	// commit; after it, the commit is durable though the workload saw
	// its fsync fail, so its items may or may not be acknowledged.
	{"clear-before-wal-sync/group-2", wOne, clearAt("before", "fsync", wal, 2), 3, 3, false},
	{"clear-before-wal-sync/group-4", wOne, clearAt("before", "fsync", wal, 4), 9, 9, false},
	{"clear-after-wal-sync/group-2", wOne, clearAt("after", "fsync", wal, 3), 3, 6, false},
	{"clear-after-wal-sync/group-4", wOne, clearAt("after", "fsync", wal, 5), 9, 12, false},
	// The seal of pack 1 in wSmall: a power loss before its footer is
	// durable, after it (an open pack that ends in a footer), and after
	// the read-only fsync (the seal stopped before its rename).
	{"small/clear-before-seal-sync", wSmall, clearAt("before", "fsync", pack, 2), 3, 3, false},
	{"small/clear-after-seal-sync", wSmall, clearAt("after", "fsync", pack, 3), 3, 3, false},
	{"small/clear-after-seal-readonly-sync", wSmall, clearAt("after", "fsync", pack, 4), 3, 3, false},
	// The LazyFS variant of the T1.1.9 damaged open pack test: of the
	// unsynced writes of group 2, only some reach the disk, so the pack
	// has a hole (item 4, or items 3 and 4) before the whole record of
	// item 5. The store sets pack 1 aside and keeps every byte; group 1
	// stays readable from it.
	{"torn-seq/group-2/hole-item-4", wOne, tornSeq(pack, []int{1, 2, 4, 5}, 2), 3, 3, true},
	{"torn-seq/group-2/hole-items-3-4", wOne, tornSeq(pack, []int{4, 5}, 2), 3, 3, true},
	// The record of item 0 (write 2, one FUSE write) torn in three: with
	// its last part on the disk it is whole in length but fails
	// authentication (issue #88), so pack 1 is set aside; with only its
	// first part it is a torn tail, cut at the reopen.
	{"torn-op/item-0/parts-1-3", wOne, tornOp(pack, 3, []int{1, 3}, 2), 0, 0, true},
	{"torn-op/item-0/part-1", wOne, tornOp(pack, 3, []int{1}, 2), 0, 0, false},
}

// T1.8.2: after a power loss at each step of the store's writes, the
// store reopens, every acknowledged item reads back, every row
// references durable bytes that verify, and the store takes new writes.
func TestPowerLoss(t *testing.T) {
	lazyfsBin(t)
	oldPack, oldWindow, oldMax := store.MaxPackSize, store.GroupWindow, store.GroupMaxWrites
	t.Cleanup(func() { store.MaxPackSize, store.GroupWindow, store.GroupMaxWrites = oldPack, oldWindow, oldMax })
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "store")
			setup(t, dir)
			packPath := filepath.Join(packsDir(dir), store.PackFileName(1, false))
			inj := strings.NewReplacer(pack, packPath, wal, filepath.Join(dir, store.MetaFileName+"-wal")).Replace(c.injection)
			l := mountLazyFS(t, root, inj)
			lines := runChild(t, filepath.Join(l.mnt, "store"), c.workload)
			select {
			case <-l.exited:
			case <-time.After(5 * time.Second):
				t.Fatalf("the fault never stopped LazyFS: %q\n%s", lines, l.logs())
			}
			l.unmount(t)
			acked := acks(t, lines)
			if n := len(acked); n < c.minAcked || n > c.maxAcked {
				t.Fatalf("%d items acknowledged before the fault, want %d to %d: %q", n, c.minAcked, c.maxAcked, lines)
			}
			if slices.Contains(lines, "done") {
				t.Fatalf("the workload finished before the fault: %q", lines)
			}
			before, err := os.ReadFile(packPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			check(t, dir, c, acked, before)
		})
	}
}

// check reopens the store in dir on the disk after the power loss and
// checks the invariants. pack1 is what pack 1 (open) held on the disk
// before the reopen.
func check(t *testing.T, dir string, c plCase, acked map[int][32]byte, pack1 []byte) {
	t.Helper()
	ctx := t.Context()
	store.MaxPackSize = 64 << 20
	meta, s, err := open(ctx, dir)
	if err != nil {
		t.Fatalf("reopen after the power loss: %v", err)
	}
	defer meta.Close()
	// Durability (spec section 3): what was acknowledged survives.
	for i, id := range acked {
		if got, err := s.Get(ctx, id); err != nil || !bytes.Equal(got, content(i)) {
			s.Close()
			t.Fatalf("acknowledged item %d: %d bytes, %v; want its content", i, len(got), err)
		}
	}
	// Invariants 1 and 2: every versions row's object reads back, and
	// Get checks its keyed BLAKE3 against the id.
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
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for seq, id := range versions {
		if got, err := s.Get(ctx, id); err != nil || !bytes.Equal(got, content(int(seq))) {
			t.Errorf("versions row %d: object %x does not read back: %v", seq, id[:4], err)
		}
	}
	for i, id := range acked {
		if versions[int64(i)] != id {
			t.Errorf("acknowledged item %d has no versions row with its object", i)
		}
	}

	damagedPath := filepath.Join(packsDir(dir), "0000000001"+store.DamagedPackExt)
	got, err := os.ReadFile(damagedPath)
	switch {
	case c.damaged && err != nil:
		t.Errorf("pack 1 was not set aside: %v", err)
	case c.damaged && !bytes.Equal(got, pack1):
		t.Errorf("damaged pack 1: %d bytes, want the %d bytes of the disk kept byte for byte", len(got), len(pack1))
	case !c.damaged && !errors.Is(err, os.ErrNotExist):
		t.Errorf("pack 1 set aside as damaged (%v): want only a torn tail cut, if any", err)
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

	// No objects row references bytes that were not durable: Fsck reads
	// every row's record and finds none corrupt.
	rep, err := store.Fsck(ctx, meta, packsDir(dir), storeID, keys, time.UnixMilli(1_766_600_000_000))
	if err != nil {
		t.Fatalf("Fsck: %v", err)
	}
	for _, p := range rep.Corrupt {
		t.Errorf("Fsck: object %x corrupt: %v", p.ID[:4], p.Err)
	}
	for _, pp := range rep.PackProblems {
		if !c.damaged || pp.Seq != 1 {
			t.Errorf("Fsck: pack %d: %v", pp.Seq, pp.Err)
		}
	}
}
