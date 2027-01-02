package e2e

// Scenarios of phase 1 section 8.2 about capture: S-07, S-08, S-09, S-13,
// S-14, S-17 and S-19 (T1.8.1). T1.8.9 runs the capture scenarios with
// TMPDIR on each filesystem of the allow-list.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

// S-07: an atomic-save editor (vim with backupcopy=no, which renames the
// file away and writes a new one) saving 20 times: 20 versions, and no
// tombstone or missed marker of the file. backupskip is cleared because
// its default matches $TMPDIR, where vim would write in place; the inode
// check makes sure every save is a rename-away save.
func TestS07AtomicSaves(t *testing.T) {
	lookPath(t, "vim")
	e := newEnv(t, opts{env: []string{"RWS_DEBUG_FSEVENTS=1"}})
	defer func() { t.Log(e.stderr.String()) }()
	text := "line 0\n"
	e.write("notes.txt", []byte(text))
	e.settle()
	before := len(e.history("notes.txt").Versions)
	var want []string
	for i := 1; i <= 20; i++ {
		t.Logf("save %d at %s", i, time.Now().Format("15:04:05.000000"))
		ino := e.inode("notes.txt")
		e.run("vim", "-u", "NONE", "-i", "NONE", "-N", "-n", "-es",
			"-c", "set backupcopy=no writebackup nobackup backupskip=",
			"-c", fmt.Sprintf("$put ='line %d'", i), "-c", "wq", "notes.txt")
		if e.inode("notes.txt") == ino {
			t.Fatalf("save %d kept inode %d: vim wrote in place, not a rename-away save", i, ino)
		}
		text += fmt.Sprintf("line %d\n", i)
		if got := string(e.read("notes.txt")); got != text {
			t.Fatalf("vim wrote %q, want %q", got, text)
		}
		want = append(want, text)
		e.barrier()
	}
	h := e.history("notes.txt").Versions
	var got []string
	for _, v := range h[:len(h)-before] {
		if v.Kind != proto.VersionKindContent {
			t.Errorf("version %d of notes.txt is a %s", v.VersionID, v.Kind)
			continue
		}
		got = append(got, string(e.readVersion(v.VersionID)))
	}
	slices.Reverse(got)
	if !slices.Equal(got, want) {
		t.Fatalf("%d new versions %q, want the 20 saves", len(got), got)
	}
}

// inode returns the inode number of rel.
func (e *env) inode(rel string) uint64 {
	e.t.Helper()
	fi, err := os.Stat(e.path(rel))
	e.must(err)
	return fi.Sys().(*syscall.Stat_t).Ino
}

// S-08: a 40 MiB file at the default 32 MiB limit is listed as over-size
// and has no version (L0).
func TestS08OverSize(t *testing.T) {
	e := newEnv(t, opts{})
	e.write("assets/video.bin", random(8, 40<<20))
	e.write("assets/readme.txt", []byte("small\n"))
	e.barrier()
	r := e.report()
	c := r.Coverage
	if c == nil || c.MaxFileBytes != 32<<20 || c.OversizeTotal != 1 ||
		!slices.Equal(c.Oversize, []proto.ReportFile{{Path: "assets/video.bin", Size: 40 << 20}}) {
		t.Fatalf("report coverage %+v, want assets/video.bin over 32 MiB", c)
	}
	if st := e.status(); st.Unprotected.Oversize != 1 {
		t.Errorf("status counts %d over-size files, want 1", st.Unprotected.Oversize)
	}
	if h := e.history("assets/video.bin"); len(h.Versions) != 0 {
		t.Errorf("the over-size file has versions %+v", h.Versions)
	}
	if h := e.history("assets/readme.txt"); len(h.Versions) != 1 {
		t.Errorf("the small file has versions %+v, want 1", h.Versions)
	}
}

// S-09: a .env with secrets, not opted in, then deleted: nothing of it is
// stored, its history says it is a secret file with no version, the
// report counts it as excluded by the secret rule, and no action names it.
func TestS09SecretFile(t *testing.T) {
	e := newEnv(t, opts{})
	e.write(".env", []byte("API_KEY=sk-0123456789abcdef0123456789abcdef\n"))
	e.write("app.js", []byte("console.log(process.env.API_KEY)\n"))
	e.settle()
	r := e.report()
	if r.Coverage == nil || !slices.ContainsFunc(r.Coverage.Excluded, func(x proto.ReportExclusion) bool {
		return x.Class == "excluded_secret" && x.Rule == ".env" && x.Files == 1
	}) {
		t.Fatalf("report coverage %+v, want .env excluded by the secret rule", r.Coverage)
	}
	e.run("rm", ".env", "app.js")
	e.settle()
	h := e.history(".env")
	if !h.Secret || len(h.Versions) != 0 {
		t.Errorf("file.history .env = %+v, want secret with no version", h)
	}
	if h.NotProtected != proto.NotProtectedSecretFile {
		t.Errorf("file.history .env not_protected %q, want %q", h.NotProtected, proto.NotProtectedSecretFile)
	}
	if n := e.queryInt(`SELECT count(*) FROM paths WHERE rel_path = '.env'`); n != 0 {
		t.Errorf(".env has %d paths rows", n)
	}
	deleted := false
	for _, a := range e.timeline() {
		for _, f := range e.action(a.ActionID).Files {
			if f.Path == ".env" {
				t.Errorf("action %+v names .env: %+v", a, f)
			}
			deleted = deleted || f.Path == "app.js" && f.Change == "deleted"
		}
	}
	if !deleted {
		t.Error("no action deleted app.js")
	}
}

// userNS skips the test where an unprivileged user namespace cannot run
// script as its root.
func userNS(t *testing.T, flags []string, script string) {
	t.Helper()
	lookPath(t, "unshare")
	args := append(append([]string{"--user", "--map-root-user"}, flags...), "--", "sh", "-c", script)
	if out, err := exec.Command("unshare", args...).CombinedOutput(); err != nil {
		t.Skipf("skipped: unprivileged user namespaces cannot run %q here: %v %s", script, err, out)
	}
}

// S-13: the inotify watch limit below the folder count: Degraded with
// unwatched_dirs; a barrier catches a change in an unwatched folder at
// once, and the 30 s scan catches one without a barrier. The daemon runs
// in a user namespace whose own watch limit is lowered, so no root and no
// global sysctl are needed.
func TestS13WatchLimit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("skipped: S-13 is the inotify watch limit; one FSEvents stream has no watch limit (G5)")
	}
	const limit = "/proc/sys/user/max_inotify_watches"
	userNS(t, nil, "echo 8 > "+limit)
	e := newEnv(t, opts{wrap: []string{"unshare", "--user", "--map-root-user", "--",
		"sh", "-c", `echo 8 > ` + limit + ` && exec "$0"`}})
	for i := range 30 {
		e.write(fmt.Sprintf("d%02d/f.txt", i), content("d", i))
	}
	e.barrier()
	st := e.waitStatus("Degraded by unwatched_dirs", func(st proto.WorkspaceStatusResult) bool {
		return st.State == proto.StateDegraded && hasCause(st, "unwatched_dirs")
	})
	r := e.report()
	if r.Coverage == nil || len(r.Coverage.Unwatched) == 0 || r.Coverage.UnwatchedTotal < 20 {
		t.Fatalf("report coverage %+v, status %+v: want 20 or more unwatched folders", r.Coverage, st)
	}
	dir := r.Coverage.Unwatched[len(r.Coverage.Unwatched)-1]
	var i int
	fmt.Sscanf(dir, "d%d", &i)
	// S-13 asks that the change is captured. The subtest "one version"
	// below also checks that a rescan of the unwatched folder during the
	// read stores no second version of the same content (section 5.4).
	if !e.captured(dir+"/f.txt", content("d", i)) {
		t.Fatalf("%s/f.txt, made in an unwatched folder, is not captured after a barrier: %+v", dir, e.history(dir+"/f.txt"))
	}

	e.write(dir+"/now.txt", []byte("caught by the barrier\n"))
	e.barrier()
	if !e.captured(dir+"/now.txt", []byte("caught by the barrier\n")) {
		t.Fatalf("the barrier did not capture %s/now.txt: %+v", dir, e.history(dir+"/now.txt"))
	}
	h := e.history(dir + "/f.txt").Versions
	t.Run("one version", func(t *testing.T) {
		if len(h) != 1 {
			t.Errorf("%s/f.txt has %d versions, want 1: %+v", dir, len(h), h)
		}
	})
	if testing.Short() {
		t.Log("-short: the 30 s scan of unwatched folders is not waited for")
		return
	}
	e.write(dir+"/later.txt", []byte("caught by the 30 s scan\n"))
	written := time.Now()
	deadline := written.Add(35 * time.Second)
	for !e.captured(dir+"/later.txt", []byte("caught by the 30 s scan\n")) {
		if time.Now().After(deadline) {
			t.Fatalf("%s/later.txt not captured within 30 s (and 5 s of slack)", dir)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("captured %v after the write", time.Since(written).Round(time.Millisecond))
}

// captured says whether the newest version of rel holds want.
func (e *env) captured(rel string, want []byte) bool {
	e.t.Helper()
	h := e.history(rel).Versions
	return len(h) > 0 && h[0].Kind == proto.VersionKindContent && h[0].ObjectID == fmt.Sprintf("%x", e.objectID(want))
}

// S-14: an IN_Q_OVERFLOW during a burst: the daemon is stopped with
// SIGSTOP while more events than max_queued_events queue up, so the
// kernel overflows its queue without a lowered sysctl. An overflow gap is
// recorded and the reconcile scan captures every final state.
//
// On macOS the burst is also 20,000 new files, which FSEvents drops for a
// stopped daemon (S7: about 9,000 of 10,000 files dropped for a slow one),
// so the watcher reports an overflow.
func TestS14QueueOverflow(t *testing.T) {
	// flood is the number of new files in the burst: none on Linux, where
	// the appends alone fill the queue.
	queue, flood := 0, 0
	if runtime.GOOS == "darwin" {
		flood = 20_000
	} else {
		b, err := os.ReadFile("/proc/sys/fs/inotify/max_queued_events")
		if err != nil {
			t.Skipf("skipped: %v", err)
		}
		if queue, err = strconv.Atoi(strings.TrimSpace(string(b))); err != nil || queue > 100_000 {
			t.Skipf("skipped: max_queued_events %q is too large for a burst", b)
		}
	}
	const n = 1000
	rounds := (queue+4000)/(2*n) + 1
	e := newEnv(t, opts{})
	// The scan after the overflow stores the flood too.
	wait := waitLong * time.Duration(1+flood/2_000)
	e.settleWait = wait
	files := names(n, "burst/f%04d")
	final := make([][]byte, n)
	for i, f := range files {
		final[i] = content("v1", i)
		e.write(f, final[i])
	}
	e.settle()
	// A gap keeps the reason it began with: on a slow runner the scan of
	// the registration may still run, and the overflow would join it.
	untilWithin(t, wait, "no open gap", func() bool {
		return !slices.ContainsFunc(e.report().Gaps, func(g proto.ReportGap) bool { return g.ToMS == 0 })
	}, func() string { return fmt.Sprintf("gaps %+v", e.report().Gaps) })

	stopped := time.Now()
	e.must(e.proc.Process.Signal(syscall.SIGSTOP))
	for r := range rounds {
		for i, f := range files[100:] {
			line := []byte(fmt.Sprintf("round %d\n", r))
			fd, err := os.OpenFile(e.path(f), os.O_WRONLY|os.O_APPEND, 0)
			e.must(err)
			_, err = fd.Write(line)
			e.must(err)
			e.must(fd.Close())
			final[i+100] = append(final[i+100], line...)
		}
	}
	for _, f := range files[:100] {
		e.must(os.Remove(e.path(f)))
	}
	for i := range 100 {
		e.write(fmt.Sprintf("burst/new%03d", i), content("new", i))
	}
	if flood > 0 {
		e.must(os.Mkdir(e.path("burst/flood"), 0o755))
	}
	for i := range flood {
		e.write(fmt.Sprintf("burst/flood/f%05d", i), content("flood", i))
	}
	e.must(e.proc.Process.Signal(syscall.SIGCONT))

	// A barrier during the reconcile scan may report what the overflow
	// dropped; the one after it is ok.
	untilWithin(t, wait, "a barrier ok after the overflow", func() bool {
		var res proto.CheckpointBarrierResult
		e.call(proto.MethodCheckpointBarrier, proto.CheckpointBarrierParams{WorkspaceID: e.id, TimeoutMS: waitLong.Milliseconds()}, &res)
		return res.BarrierOK
	}, func() string { return "" })
	var overflow []proto.ReportGap
	for _, g := range e.report().Gaps {
		if g.Reason == "overflow" && g.FromMS >= stopped.UnixMilli() {
			overflow = append(overflow, g)
		}
	}
	if len(overflow) == 0 {
		t.Fatalf("no overflow gap after %v: %+v", stopped, e.report().Gaps)
	}
	latest := e.latestObjects("burst")
	wrong := 0
	check := func(f string, want []byte) {
		if got, ok := latest[f]; !ok || !bytes.Equal(got, want) {
			if wrong++; wrong <= 5 {
				t.Errorf("%s: latest object %x, want %x", f, got, want)
			}
		}
	}
	for i, f := range files {
		if i < 100 {
			check(f, nil)
		} else {
			check(f, e.objectID(final[i]))
		}
	}
	for i := range 100 {
		check(fmt.Sprintf("burst/new%03d", i), e.objectID(content("new", i)))
	}
	for i := range flood {
		check(fmt.Sprintf("burst/flood/f%05d", i), e.objectID(content("flood", i)))
	}
	if wrong > 0 {
		t.Fatalf("%d of %d paths do not hold their final state", wrong, n+100+flood)
	}
}

// S-17: a 500 MiB binary edited in the middle 10 times: the store grows
// by the changed chunks only. Each edit makes at most 3 new chunk objects
// (the chunk it lands in, and a boundary it may move), and the packs grow
// by no more than the new records.
func TestS17LargeBinaryEdits(t *testing.T) {
	size := int64(500 << 20)
	if testing.Short() {
		size = 64 << 20
	}
	e := newEnv(t, opts{})
	e.setting("maxFileSizeMiB", 1024)
	f, err := os.Create(e.path("disk.img"))
	e.must(err)
	for off := int64(0); off < size; off += 1 << 20 {
		_, err := f.Write(random(uint64(off), 1<<20))
		e.must(err)
	}
	e.must(f.Close())
	e.barrier()
	usage := func() proto.StorageUsageResult {
		var u proto.StorageUsageResult
		e.call(proto.MethodStorageUsage, proto.StorageUsageParams{WorkspaceID: e.id}, &u)
		return u
	}
	newObjects := func(since int64) (chunks, others, storedLen int64) {
		rows, err := e.db().Query(`SELECT kind, coalesce(stored_len, 0) FROM objects WHERE rowid > ?`, since)
		e.must(err)
		defer rows.Close()
		for rows.Next() {
			var kind, n int64
			e.must(rows.Scan(&kind, &n))
			if kind == 2 {
				chunks++
			} else {
				others++
			}
			storedLen += n
		}
		e.must(rows.Err())
		return chunks, others, storedLen
	}
	maxRow := func() int64 { return e.queryInt(`SELECT coalesce(max(rowid), 0) FROM objects`) }

	first, u0 := maxRow(), usage()
	for i := range 10 {
		row := maxRow()
		f, err := os.OpenFile(e.path("disk.img"), os.O_WRONLY, 0)
		e.must(err)
		_, err = f.WriteAt(random(uint64(1000+i), 4096), size/3+int64(i)*(size/30)+int64(i)*4099)
		e.must(err)
		e.must(f.Close())
		e.barrier()
		if chunks, others, _ := newObjects(row); chunks > 3 || chunks == 0 || others != 1 {
			t.Errorf("edit %d stored %d chunks and %d other objects, want 1 to 3 chunks and 1 manifest", i, chunks, others)
		}
	}
	chunks, _, stored := newObjects(first)
	u1 := usage()
	if grew := u1.PackBytes - u0.PackBytes; grew > stored+1<<20 || chunks > 30 {
		t.Errorf("packs grew by %d bytes for %d new chunks of %d stored bytes", grew, chunks, stored)
	}
	if stored > chunks*(4<<20+4096)+10<<20 {
		t.Errorf("%d new chunks hold %d bytes, more than %d maximum chunks", chunks, stored, chunks)
	}
	t.Logf("10 edits of a %d MiB file: %d new chunks, %d stored bytes, packs %d -> %d", size>>20, chunks, stored, u0.PackBytes, u1.PackBytes)
	h := e.history("disk.img").Versions
	disk, err := os.ReadFile(e.path("disk.img"))
	e.must(err)
	if len(h) != 11 {
		t.Fatalf("%d versions of disk.img, want 11: %+v", len(h), h)
	}
	if h[0].ObjectID != fmt.Sprintf("%x", e.objectID(disk)) {
		t.Errorf("newest version %+v is not the file on disk", h[0])
	}
}

// S-19: the daemon down while files change (10 minutes scaled down to the
// few seconds the test takes): a daemon_stopped gap covers the downtime,
// and the reconcile scan at start stores what changed meanwhile, with no
// event of its own.
func TestS19DaemonDown(t *testing.T) {
	e := newEnv(t, opts{})
	e.write("a.txt", []byte("a before\n"))
	e.write("b.txt", []byte("b before\n"))
	e.settle()
	e.end(syscall.SIGTERM)
	changed := time.Now().UnixMilli()
	e.write("a.txt", []byte("a changed while down\n"))
	e.must(os.Remove(e.path("b.txt")))
	e.write("c.txt", []byte("c made while down\n"))
	e.start()
	e.barrier()

	var gap *proto.ReportGap
	for _, g := range e.report().Gaps {
		if g.Reason == "daemon_stopped" && g.FromMS <= changed && g.ToMS >= changed {
			gap = &g
		}
	}
	if gap == nil {
		t.Fatalf("no daemon_stopped gap covers %d: %+v", changed, e.report().Gaps)
	}
	for rel, kind := range map[string]string{"a.txt": proto.VersionKindContent, "b.txt": proto.VersionKindTombstone, "c.txt": proto.VersionKindContent} {
		h := e.history(rel).Versions
		if len(h) == 0 {
			t.Errorf("%s has no version", rel)
			continue
		}
		v := h[0]
		if v.Kind != kind || v.CapturedAtMS < gap.ToMS {
			t.Errorf("%s: newest version %+v, want a %s captured after the gap %+v", rel, v, kind, *gap)
		}
	}
	if h := e.history("a.txt").Versions; len(h) == 0 {
		t.Errorf("a.txt has no version")
	} else if got := string(e.readVersion(h[0].VersionID)); got != "a changed while down\n" {
		t.Errorf("a.txt newest version %q", got)
	}
	noEvent := e.queryInt(`SELECT count(*) FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path IN ('a.txt', 'b.txt', 'c.txt') AND v.captured_at_ms >= ? AND v.no_event = 1`, gap.ToMS)
	if noEvent != 3 {
		t.Errorf("%d of the 3 versions found at start have no event, want 3", noEvent)
	}

	// The Timeline shows the gap, and labels the actions that hold what
	// changed meanwhile (T1.7.11).
	var gaps proto.TimelineGapsResult
	e.call(proto.MethodTimelineGaps, proto.TimelineGapsParams{WorkspaceID: e.id, Limit: proto.TimelineMaxGaps}, &gaps)
	if !slices.Contains(gaps.Gaps, *gap) {
		t.Errorf("timeline.gaps %+v has no %+v", gaps.Gaps, *gap)
	}
	until(t, "a, b and c in actions labelled while not running", func() bool {
		found := map[string]bool{}
		for _, a := range e.timeline() {
			if a.WhileNotRunning {
				for _, f := range e.action(a.ActionID).Files {
					found[f.Path] = true
				}
			}
		}
		return found["a.txt"] && found["b.txt"] && found["c.txt"]
	}, func() string { return fmt.Sprintf("%+v", e.timeline()) })
}
