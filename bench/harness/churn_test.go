package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

// The plan of C-CHURN: 100 writes/s for 50 s, sizes in range, every
// file rewritten no sooner than 500 ms after its last write, in place and
// atomic saves both, and the same plan every time.
func TestChurnPlan(t *testing.T) {
	s := cChurn
	ops, err := s.plan()
	if err != nil {
		t.Fatal(err)
	}
	if want := 5000; len(ops) != want {
		t.Fatalf("%d writes, want %d", len(ops), want)
	}
	last := map[int]time.Duration{}
	atomic, inPlace := 0, 0
	used := map[int]bool{}
	for k, op := range ops {
		if want := time.Duration(k) * time.Second / time.Duration(s.Rate); op.At != want {
			t.Fatalf("write %d at %v, want %v", k, op.At, want)
		}
		if op.File < 0 || op.File >= s.Files {
			t.Fatalf("write %d of file %d", k, op.File)
		}
		if op.Size < s.MinSize || op.Size > s.MaxSize {
			t.Errorf("write %d: %d bytes", k, op.Size)
		}
		if at, ok := last[op.File]; ok && op.At-at < s.MinGap {
			t.Fatalf("file %d rewritten %v after its last write, want %v or more", op.File, op.At-at, s.MinGap)
		}
		last[op.File] = op.At
		used[op.File] = true
		if op.Atomic != (op.File%2 == 1) {
			t.Errorf("write %d of file %d: atomic %v", k, op.File, op.Atomic)
		}
		if op.Atomic {
			atomic++
		} else {
			inPlace++
		}
	}
	if len(used) != s.Files || atomic < len(ops)/3 || inPlace < len(ops)/3 {
		t.Errorf("%d files used, %d atomic saves, %d in place", len(used), atomic, inPlace)
	}
	again, err := s.plan()
	if err != nil || !reflect.DeepEqual(ops, again) {
		t.Error("two plans of the same spec differ")
	}
}

// A spec whose files cannot keep the rate with the gap is refused: 100
// writes/s with 500 ms between two writes of a file needs 50 files.
func TestChurnPlanRefuses(t *testing.T) {
	s := cChurn
	s.Files = 49
	if _, err := s.plan(); err == nil {
		t.Error("plan with 49 files: no error")
	}
	s.Files = 50
	if _, err := s.plan(); err != nil {
		t.Errorf("plan with 50 files: %v", err)
	}
}

// The workload writes each file in place or by a rename, records its
// size and mtime, and leaves no temp file.
func TestRunChurn(t *testing.T) {
	s := churnSpec{Files: 4, MinSize: 4 << 10, MaxSize: 32 << 10, Rate: 200, Duration: 50 * time.Millisecond, MinGap: 10 * time.Millisecond, Seed: 3}
	ws := t.TempDir()
	if err := generateChurnSeed(ws, s); err != nil {
		t.Fatal(err)
	}
	ops, err := s.plan()
	if err != nil {
		t.Fatal(err)
	}
	var inodes [4]uint64
	for i := range 4 {
		p := filepath.Join(ws, churnPath(i))
		inodes[i] = inode(t, p)
		// A second link keeps the first inode taken, so no later file
		// gets its number again.
		if err := os.Link(p, filepath.Join(t.TempDir(), "keep")); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	writes, err := runChurn(context.Background(), ws, s, ops)
	if err != nil {
		t.Fatal(err)
	}
	if len(writes) != len(ops) {
		t.Fatalf("%d writes, want %d", len(writes), len(ops))
	}
	lastOf := map[string]churnWrite{}
	for k, w := range writes {
		if w.Path != churnPath(ops[k].File) || w.Size != ops[k].Size {
			t.Errorf("write %d: %+v, want %s of %d bytes", k, w, churnPath(ops[k].File), ops[k].Size)
		}
		if w.DoneMS < start.UnixMilli() || w.DoneMS > time.Now().UnixMilli() {
			t.Errorf("write %d done at %d, outside the run", k, w.DoneMS)
		}
		lastOf[w.Path] = w
	}
	for i := range 4 {
		p := filepath.Join(ws, churnPath(i))
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if w, ok := lastOf[churnPath(i)]; ok {
			if info.Size() != w.Size || info.ModTime().UnixNano()/1e6 != w.MtimeMS {
				t.Errorf("%s: size %d mtime %d, recorded %+v", churnPath(i), info.Size(), info.ModTime().UnixMilli(), w)
			}
			// An atomic save replaces the inode; a write in place keeps it.
			if changed := inode(t, p) != inodes[i]; changed != (i%2 == 1) {
				t.Errorf("%s: inode changed %v", churnPath(i), changed)
			}
		}
		if _, err := os.Lstat(p + ".tmp"); !os.IsNotExist(err) {
			t.Errorf("temp file of %s left: %v", churnPath(i), err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := runChurn(ctx, ws, s, ops); err == nil {
		t.Error("runChurn with an ended context: no error")
	}
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return reflect.ValueOf(info.Sys()).Elem().FieldByName("Ino").Uint()
}

// A write matches the earliest content version of its path with its
// size and mtime; a write with none is unstored; the missed markers of
// every path given count.
func TestMatchVersions(t *testing.T) {
	writes := []churnWrite{
		{Path: "churn/f000.bin", Size: 100, MtimeMS: 1000, DoneMS: 1001},
		{Path: "churn/f000.bin", Size: 200, MtimeMS: 1600, DoneMS: 1600},
		{Path: "churn/f001.bin", Size: 300, MtimeMS: 1000, DoneMS: 1002},
		{Path: "churn/f001.bin", Size: 400, MtimeMS: 2000, DoneMS: 2003}, // never stored
	}
	hist := map[string][]proto.FileVersion{
		"churn/f000.bin": {
			{Kind: proto.VersionKindContent, Size: 200, MtimeMS: 1600, CapturedAtMS: 1900},
			{Kind: proto.VersionKindContent, Size: 100, MtimeMS: 1000, CapturedAtMS: 1300}, // a second read
			{Kind: proto.VersionKindContent, Size: 100, MtimeMS: 1000, CapturedAtMS: 1051},
			{Kind: proto.VersionKindContent, Size: 999, MtimeMS: 10, CapturedAtMS: 20}, // the ingest
		},
		"churn/f001.bin": {
			{Kind: proto.VersionKindMissed},
			{Kind: proto.VersionKindTombstone},
			{Kind: proto.VersionKindContent, Size: 300, MtimeMS: 1000, CapturedAtMS: 1502},
			{Kind: proto.VersionKindSymlink, Size: 400, MtimeMS: 2000, CapturedAtMS: 2100}, // not content
		},
		"churn/f001.bin.tmp": {{Kind: proto.VersionKindMissed}},
	}
	m := matchVersions(writes, hist)
	slices.Sort(m.Latencies)
	if want := []float64{50, 300, 500}; !slices.Equal(m.Latencies, want) {
		t.Errorf("latencies %v, want %v", m.Latencies, want)
	}
	if m.Unstored != 1 || m.Missed != 2 {
		t.Errorf("unstored %d, missed %d; want 1 and 2", m.Unstored, m.Missed)
	}
}

// A write written over before it was read still has a latency: to the
// first content version of its path at least as new as it, the version
// that covers it. A lagging daemon then shows in the p99 (review of
// T1.8.3, should-fix 1).
func TestMatchVersionsUnstoredLatency(t *testing.T) {
	writes := []churnWrite{
		{Path: "churn/f000.bin", Size: 100, MtimeMS: 1000, DoneMS: 1000}, // written over
		{Path: "churn/f000.bin", Size: 200, MtimeMS: 1600, DoneMS: 1600},
		{Path: "churn/f000.bin", Size: 300, MtimeMS: 2200, DoneMS: 2200}, // written over
		{Path: "churn/f000.bin", Size: 400, MtimeMS: 2800, DoneMS: 2800},
	}
	hist := map[string][]proto.FileVersion{
		"churn/f000.bin": {
			{Kind: proto.VersionKindContent, Size: 400, MtimeMS: 2800, CapturedAtMS: 5800},
			// The second write's version covers the first write too.
			{Kind: proto.VersionKindContent, Size: 200, MtimeMS: 1600, CapturedAtMS: 3100},
			{Kind: proto.VersionKindContent, Size: 999, MtimeMS: 10, CapturedAtMS: 1700}, // the ingest
		},
	}
	m := matchVersions(writes, hist)
	slices.Sort(m.Latencies)
	if want := []float64{1500, 2100, 3000, 3600}; !slices.Equal(m.Latencies, want) {
		t.Errorf("latencies %v, want %v", m.Latencies, want)
	}
	if m.Unstored != 2 || m.Uncovered != 0 {
		t.Errorf("unstored %d, uncovered %d; want 2 and 0", m.Unstored, m.Uncovered)
	}
	if err := m.check(); err != nil {
		t.Errorf("check: %v", err)
	}
}

// A run whose match has no latency, or a write no version covers, fails
// instead of reporting a p99 of 0.
func TestChurnMatchCheck(t *testing.T) {
	for name, m := range map[string]churnMatch{
		"no latency": {Unstored: 3},
		"uncovered":  {Latencies: []float64{10}, Uncovered: 1},
	} {
		if err := m.check(); err == nil {
			t.Errorf("%s: check passed %+v", name, m)
		}
	}
	m := matchVersions([]churnWrite{{Path: "a", Size: 1, MtimeMS: 50, DoneMS: 50}}, map[string][]proto.FileVersion{
		"a": {{Kind: proto.VersionKindContent, Size: 1, MtimeMS: 10, CapturedAtMS: 20}},
	})
	if m.Uncovered != 1 || len(m.Latencies) != 0 || m.check() == nil {
		t.Errorf("a write with only older versions: %+v", m)
	}
}

// A write that is late still waits MinGap after the last write of its
// file, so a catch-up after a stall keeps the gap of P1-NFR-04 (review
// of T1.8.3, nit 1).
func TestRunChurnKeepsGapWhenLate(t *testing.T) {
	s := churnSpec{Files: 2, MinSize: 4 << 10, MaxSize: 8 << 10, Rate: 100, Duration: time.Second, MinGap: 80 * time.Millisecond, Seed: 9}
	ws := t.TempDir()
	if err := generateChurnSeed(ws, s); err != nil {
		t.Fatal(err)
	}
	// Every write is due at once, as after a stall.
	ops := []churnOp{{File: 0, Size: 4096}, {File: 1, Size: 4096, Atomic: true}, {File: 0, Size: 5000}, {File: 0, Size: 6000}}
	before := time.Now()
	writes, err := runChurn(context.Background(), ws, s, ops)
	if err != nil {
		t.Fatal(err)
	}
	var f0 []time.Time
	for k, w := range writes {
		if ops[k].File == 0 {
			f0 = append(f0, time.UnixMilli(w.DoneMS))
		}
	}
	for i := 1; i < len(f0); i++ {
		// DoneMS is cut to the ms, so allow 1 ms.
		if gap := f0[i].Sub(f0[i-1]); gap < s.MinGap-time.Millisecond {
			t.Errorf("file 0 written again %v after its last write, want %v or more", gap, s.MinGap)
		}
	}
	if took := time.Since(before); took < 2*s.MinGap {
		t.Errorf("the run took %v, want at least two gaps", took)
	}
}

// The rate of the writes is 0, not +Inf, when they took no time, so the
// result still encodes (review of T1.8.3, nit 2).
func TestChurnRate(t *testing.T) {
	writes := []churnWrite{{DoneMS: 1000}, {DoneMS: 1500}, {DoneMS: 2000}}
	if r := churnRate(writes, 0); r != 1.5 {
		t.Errorf("3 writes in 2 s: rate %v, want 1.5", r)
	}
	for _, w := range [][]churnWrite{nil, {{DoneMS: 7}}} {
		if r := churnRate(w, 7); r != 0 {
			t.Errorf("%d writes in no time: rate %v, want 0", len(w), r)
		}
	}
}

// P1-NFR-04 wants no write lost: neither one behind a missed marker nor
// one with no version of its own (T1.2.24).
func TestNFR04Met(t *testing.T) {
	for _, c := range []struct {
		unstored, missed int
		want             bool
	}{{0, 0, true}, {1, 0, false}, {0, 1, false}} {
		if got := nfr04Met(Metrics{UnstoredWrites: &c.unstored, MissedVersions: &c.missed}); got != c.want {
			t.Errorf("unstored %d, missed %d: met %v, want %v", c.unstored, c.missed, got, c.want)
		}
	}
}
