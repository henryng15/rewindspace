package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/henryng15/rewindspace/internal/daemon"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// runFsck checks every workspace store of $DATA_DIR with store.Fsck, after
// store.Reindex when reindex is set (T1.2.13 part 2, P1-FR-36). It holds
// the daemon lock for the whole run, so no daemon writes the store, and
// refuses while a daemon holds it. It returns 0 when every workspace is
// clean and 1 when one is not, cannot be read, or the run fails
// (docs/02-architecture.md section 4, "Fsck and reindex").
func runFsck(reindex bool, stdout, stderr io.Writer) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "rws: "+format+"\n", a...)
		return 1
	}
	paths, err := daemon.DefaultPaths(os.Getenv)
	if err == nil && paths.DataDir == "" {
		err = errors.New("cannot find the data directory: set HOME or XDG_DATA_HOME")
	}
	if err != nil {
		return fail("%v", err)
	}
	lock, err := daemon.Lock(paths.StateDir)
	var running *daemon.AlreadyRunningError
	if errors.As(err, &running) {
		pid := "an unknown pid"
		if running.PID > 0 {
			pid = fmt.Sprint("pid ", running.PID)
		}
		return fail("the store is in use by %s (the daemon or another rws fsck): stop it before rws fsck", pid)
	}
	if err != nil {
		return fail("%v", err)
	}
	defer lock.Close()

	id, reason, err := daemon.CheckStore(paths.DataDir)
	switch {
	case err != nil:
		return fail("cannot check the store: %v", err)
	case reason == proto.StoreTOMLInvalid:
		return fail("the store is damaged: store.toml is not valid (%s)", filepath.Join(paths.DataDir, "store.toml"))
	case reason == proto.StoreTOMLMissing:
		return fail("the store is damaged: store.toml is missing, but %s holds data", paths.DataDir)
	case id == "":
		fmt.Fprintln(stdout, "no store yet")
		return 0
	}
	var sid [16]byte
	if _, err := hex.Decode(sid[:], []byte(id)); err != nil {
		return fail("store id %q: %v", id, err)
	}
	master, _, err := store.OpenMasterKey(paths.DataDir, id, store.OSKeychain{})
	if err != nil {
		return fail("cannot open the master key: %v", err)
	}
	keys := store.DeriveKeys(master)

	wsDir := filepath.Join(paths.DataDir, store.WorkspacesDirName)
	entries, err := os.ReadDir(wsDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail("%v", err)
	}
	fmt.Fprintln(stdout, "store", id)
	code := 0
	ctx := context.Background()
	for _, e := range entries {
		if !e.IsDir() || !daemon.ValidHexID(e.Name()) {
			continue // a .new-* registration in progress, or not a workspace
		}
		if !checkWorkspace(ctx, stdout, filepath.Join(wsDir, e.Name()), e.Name(), sid, keys, reindex) {
			code = 1
		}
	}
	return code
}

// checkWorkspace runs Reindex (when reindex is set) and Fsck on one
// workspace store and prints the result. It returns false when the
// workspace is not clean or cannot be checked. A database that the
// daemon's lookup would call unreadable is reported and never opened for
// writing.
func checkWorkspace(ctx context.Context, w io.Writer, dir, id string, sid [16]byte, keys store.DerivedKeys, reindex bool) bool {
	info, ok, err := store.ReadWorkspace(ctx, dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		fmt.Fprintf(w, "workspace %s: no database, skipped\n", id)
		return true
	case err != nil:
		fmt.Fprintf(w, "workspace %s: cannot read its database: %v\n", id, err)
		return false
	case !ok:
		fmt.Fprintf(w, "workspace %s: cannot read its database: no workspace row, or its root is not an absolute clean path\n", id)
		return false
	}
	name := "workspace " + id + " " + info.Root
	m, err := store.OpenMeta(ctx, dir)
	if err != nil {
		fmt.Fprintf(w, "%s: cannot open its database: %v\n", name, err)
		return false
	}
	defer m.Close()
	packs := store.PackDir(dir)
	// skipped are the records Reindex could not index: objects that cannot
	// be restored. Bytes that hold no valid record (a *BadRegion) are left
	// to Fsck, which reports a hole as a damaged pack and a torn tail as
	// harmless, so neither is counted twice (issue #86).
	var skipped []store.PackProblem
	if reindex {
		rep, err := store.Reindex(ctx, m, packs, sid, keys)
		if err != nil {
			fmt.Fprintf(w, "%s: reindex failed: %v\n", name, err)
			return false
		}
		for _, p := range rep.Skipped {
			var region *store.BadRegion
			if !errors.As(p.Err, &region) {
				skipped = append(skipped, p)
			}
		}
		fmt.Fprintf(w, "%s: reindexed (%s, %s, %s added, %d repaired, %s cleared, %d skipped)\n",
			name, count(rep.Packs, "pack"), count(rep.Records, "record"), count(rep.Added, "row"),
			rep.Repaired, count(rep.Cleared, "corrupt mark"), len(rep.Skipped))
	}
	rep, err := store.Fsck(ctx, m, packs, sid, keys, time.Now())
	if err != nil {
		fmt.Fprintf(w, "%s: check failed: %v\n", name, err)
		return false
	}
	// Fsck checks the records of a pack without a footer as Reindex does,
	// so a record both skipped is reported once, as Fsck's (issue #86).
	skipped = slices.DeleteFunc(skipped, func(s store.PackProblem) bool {
		return slices.ContainsFunc(rep.PackProblems, func(p store.PackProblem) bool {
			return p.Seq == s.Seq && p.Err.Error() == s.Err.Error()
		})
	})
	counts := count(rep.Packs, "pack") + ", " + count(rep.Records, "record") + ", " + count(rep.Objects, "object")
	if rep.Orphans > 0 {
		counts += fmt.Sprintf(", %s (%d bytes)", count(rep.Orphans, "orphan record"), rep.OrphanBytes)
	}
	if rep.TornTails > 0 {
		counts += ", " + count(rep.TornTails, "torn tail")
	}
	if len(rep.Unindexed) > 0 {
		counts += ", " + count(len(rep.Unindexed), "pack") + " without an index row"
	}
	if rep.OK() && len(skipped) == 0 {
		fmt.Fprintf(w, "%s: clean (%s)\n", name, counts)
		return true
	}
	var parts []string
	switch n := len(rep.Corrupt); {
	case n == 1:
		parts = append(parts, "1 stored copy failed verification and cannot be restored")
	case n > 1:
		parts = append(parts, fmt.Sprintf("%d stored copies failed verification and cannot be restored", n))
	}
	if n := len(rep.PackProblems); n > 0 {
		parts = append(parts, count(n, "damaged pack"))
	}
	if n := len(skipped); n > 0 {
		parts = append(parts, count(n, "damaged record")+" that reindex could not restore")
	}
	fmt.Fprintf(w, "%s: %s (%s)\n", name, strings.Join(parts, ", "), counts)
	for _, o := range rep.Corrupt {
		// The error names the object already, as "object <id>: ..." or
		// "... object <id> in pack ...".
		msg := o.Err.Error()
		if !strings.Contains(msg, hex.EncodeToString(o.ID[:])) {
			msg = fmt.Sprintf("object %x: %s", o.ID, msg)
		}
		fmt.Fprintf(w, "  %s\n", msg)
	}
	for _, p := range append(rep.PackProblems, skipped...) {
		msg, seq := p.Err.Error(), fmt.Sprintf("pack %d", p.Seq)
		if !strings.HasPrefix(msg, seq+":") && !strings.HasPrefix(msg, seq+" ") {
			msg = seq + ": " + msg
		}
		fmt.Fprintf(w, "  %s\n", msg)
	}
	return false
}

// count is n and noun, with an s for any n but 1.
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
