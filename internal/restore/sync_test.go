package restore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// fallback makes the apply sync as on a system without syncfs, or not.
func fallback(t *testing.T, on bool) {
	old := noSyncfs
	t.Cleanup(func() { noSyncfs = old })
	noSyncfs = on
}

// nameOf is the workspace path of the file or folder open as fd.
func (e *env) nameOf(fd int) string {
	e.t.Helper()
	var want unix.Stat_t
	e.must(unix.Fstat(fd, &want))
	name := "?"
	e.must(filepath.WalkDir(e.root, func(p string, _ fs.DirEntry, err error) error {
		var st unix.Stat_t
		if err == nil && unix.Lstat(p, &st) == nil && st.Ino == want.Ino && st.Dev == want.Dev {
			name, err = filepath.Rel(e.root, p)
		}
		return err
	}))
	return filepath.ToSlash(name)
}

// syncLog records every sync and change of an apply, in order.
func syncLog(t *testing.T, e *env) *[]string {
	t.Helper()
	log := &[]string{}
	add := func(s ...string) { *log = append(*log, strings.Join(s, " ")) }
	oldSyncfs, oldFsync, oldRename, oldNoReplace, oldUnlink := syncfs, fsync, renameat, renameNoReplace, unlinkat
	t.Cleanup(func() {
		syncfs, fsync, renameat, renameNoReplace, unlinkat = oldSyncfs, oldFsync, oldRename, oldNoReplace, oldUnlink
	})
	syncfs = func(fd int) error { add("syncfs", e.nameOf(fd)); return oldSyncfs(fd) }
	fsync = func(fd int) error { add("fsync", e.nameOf(fd)); return oldFsync(fd) }
	renameat = func(fd int, from string, dirfd int, to string) error {
		add("rename", to)
		return oldRename(fd, from, dirfd, to)
	}
	renameNoReplace = func(dir int, from, to string) error {
		add("rename", to)
		return oldNoReplace(dir, from, to)
	}
	unlinkat = func(fd int, name string, flags int) error {
		add("unlink", name)
		return oldUnlink(fd, name, flags)
	}
	return log
}

// sortSyncs sorts each run of syncfs calls: a batch syncs its folders in
// no set order.
func sortSyncs(log []string) []string {
	for i := 0; i < len(log); {
		j := i
		for j < len(log) && strings.HasPrefix(log[j], "syncfs ") {
			j++
		}
		slices.Sort(log[i:j])
		i = max(j, i+1)
	}
	return log
}

type syncJournal struct {
	*fake
	log *[]string
}

func (j syncJournal) BatchDone(ctx context.Context, id int64, n int) error {
	*j.log = append(*j.log, "batch done")
	return j.fake.BatchDone(ctx, id, n)
}

// T1.9.5, spec 4.3 step 3. With syncfs: the temporary files, syncfs, the
// renames and deletes, syncfs, then the record of the batch. Without it:
// each temporary file and each touched folder, and each file whose mode or
// mtime is set again, is synced before the step that relies on it.
func TestApplySyncOrder(t *testing.T) {
	run := func(t *testing.T) []string {
		e := newEnv(t)
		a, f := e.applier()
		e.must(os.MkdirAll(filepath.Join(e.root, "e"), 0o755))
		items := []Item{e.write("d/a", "old", "new"), e.write("e/new/b", "", "made"), e.write("f", "old", "new"), e.remove("z", "bye")}
		e.disk("f", "new") // done: only its mode and mtime are set
		log := syncLog(t, e)
		a.Journal = syncJournal{f, log}
		wantOutcomes(t, e.apply(a, PolicySkip, items...),
			map[string]string{"d/a": "applied", "e/new/b": "applied", "f": "done", "z": "applied"})
		e.noTemps()
		return sortSyncs(*log)
	}
	check := func(t *testing.T, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	t.Run("syncfs", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("no syncfs")
		}
		fallback(t, false)
		got := run(t)
		// One call for the one filesystem, on whichever folder came first.
		for i, s := range got {
			if strings.HasPrefix(s, "syncfs ") {
				got[i] = "syncfs"
			}
		}
		check(t, got, []string{"syncfs", "rename a", "rename b", "unlink z", "syncfs", "batch done"})
	})
	t.Run("fallback", func(t *testing.T) {
		fallback(t, true)
		check(t, run(t), []string{
			"fsync d/.a.rws-tmp-7",
			"fsync e", // the folder that gets the new folder
			"fsync e/new/.b.rws-tmp-7",
			"fsync .f.rws-tmp-7",
			"syncfs .", "syncfs d", "syncfs e/new",
			"rename a", "rename b",
			"fsync f",
			"unlink z",
			"syncfs .", "syncfs d", "syncfs e/new",
			"batch done",
		})
	})
}

// Without syncfs a failed sync of one temporary file fails the batch, which
// a resume writes again.
func TestApplyFallbackTempSyncError(t *testing.T) {
	fallback(t, true)
	e := newEnv(t)
	a, f := e.applier()
	items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new")}
	old := fsync
	t.Cleanup(func() { fsync = old })
	fsync = func(int) error { return unix.EIO }
	_, err := a.Apply(context.Background(), Plan{Items: items}, PolicySkip)
	var be *BatchError
	if !errors.As(err, &be) || !be.Redo || !errors.Is(err, unix.EIO) || f.failed != be || f.done {
		t.Fatalf("err %v, journal %+v", err, f)
	}
	if e.read("a") != "old" || e.read("b") != "old" {
		t.Errorf("content: %q %q", e.read("a"), e.read("b"))
	}
	e.noTemps()
}

// A name too long for a temporary name is cut between two characters: APFS
// takes only UTF-8.
func TestTempNameKeepsCharactersWhole(t *testing.T) {
	long := strings.Repeat("\u00e9", 127)
	r := &run{id: 10, items: []Item{{Path: "d/" + long}}}
	if name := r.tempName(0); !utf8.ValidString(name) || len(name) > 255 {
		t.Errorf("temporary name %q: %d bytes, valid UTF-8 %v", name, len(name), utf8.ValidString(name))
	}
}

// The long name is item 10, so that its temporary name is cut at an odd
// byte, inside a character if the cut does not look.
func TestApplyLongNonASCIIName(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	long := strings.Repeat("\u00e9", 127)
	var items []Item
	want := map[string]string{long: "applied"}
	for i := range 10 {
		name := fmt.Sprintf("a%d", i)
		items = append(items, e.write(name, "old", "new"))
		want[name] = "applied"
	}
	wantOutcomes(t, e.apply(a, PolicySkip, append(items, e.write(long, "old", "new"))...), want)
	if e.read(long) != "new" {
		t.Error("wrong content")
	}
	e.noTemps()
}
