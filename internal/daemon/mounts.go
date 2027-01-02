package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
)

// mountPoll is the period of the poll of the mount table (spec 6.3), so a
// change of it is acted on within 1 s (T1.2.16).
var mountPoll = 250 * time.Millisecond

// mountsIn returns the mount points inside the workspace at root that
// list has, for the scope (capture.Mounts), and the mount on top at each
// of them, by folder, "." being the mount that holds the root. A mount
// point of a refused type is an unsupported subtree (spec 6.3); so is the
// root when the mount that holds it is refused, or when no mount does.
func mountsIn(root string, list []mounts.Mount) (capture.Mounts, map[string]mounts.Mount) {
	m := capture.Mounts{Unsupported: map[string]string{}, Supported: map[string]bool{}}
	tops := map[string]mounts.Mount{}
	top, ok := mounts.For(list, root)
	if !ok || top.Class().Refused() {
		m.Unsupported["."] = top.Type
	}
	tops["."] = top
	m.IDs = map[string]int{".": top.ID}
	prefix := strings.TrimSuffix(root, "/") + "/"
	for _, x := range list {
		dir := filepath.Clean(x.Dir)
		rel, ok := strings.CutPrefix(dir, prefix)
		if _, seen := tops[rel]; !ok || seen {
			continue
		}
		top, _ := mounts.For(list, dir) // a later mount on the same folder is on top
		tops[rel] = top
		if top.Class().Refused() {
			m.Unsupported[rel] = top.Type
		} else {
			m.Supported[rel], m.IDs[rel] = true, top.ID
		}
	}
	return m, tops
}

// mountsIn is mountsIn for the workspace, without the mount ids where the
// registry says they are not those of the kernel.
func (c *wsCapture) mountsIn(list []mounts.Mount) (capture.Mounts, map[string]mounts.Mount) {
	m, tops := mountsIn(c.root, list)
	// A cloud folder inside the workspace is not entered, as a mount of a
	// refused type is not, whether it exists yet or not.
	for _, rel := range c.reg.cloudBelow(c.root) {
		m.Unsupported[rel] = cloudFolderType
		delete(m.Supported, rel)
		delete(m.IDs, rel)
	}
	if c.reg.fakeMountIDs {
		m.IDs = nil
	}
	return m, tops
}

// unsupportedSubtrees returns, sorted, the unsupported subtrees of scope
// that it does not exclude, with their filesystem types: the folders that
// the status lists under unsupported_subtree and the barrier reports as
// unsupported_filesystem (spec 6.3). Of nested ones only the topmost is
// named. The root is not one of them: it makes the workspace
// Unprotected instead (unsupported_fs). Folders under .git/ count only
// while protectGitDir is true, and a cloud folder only once it exists.
func unsupportedSubtrees(root string, scope *capture.Scope, protectGitDir bool) []proto.StatusItem {
	m := scope.Mounts()
	var dirs []string
	for rel := range m.Unsupported {
		if rel == "." || !protectGitDir && inGitDir(rel) || scope.Decide(rel, true).Class != capture.Unsupported {
			continue
		}
		if m.Unsupported[rel] == cloudFolderType {
			if _, err := os.Lstat(filepath.Join(root, rel)); errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		dirs = append(dirs, rel)
	}
	slices.Sort(dirs)
	var out []proto.StatusItem
	for _, d := range topmost(dirs) {
		out = append(out, proto.StatusItem{Path: d, Detail: m.Unsupported[d]})
	}
	return out
}

// unsupportedDirs returns, sorted, the folder of every unsupported
// subtree of the workspace, excluded or not, "." for the root: a restore
// never writes there (spec 4.3 and 6.3).
func (c *wsCapture) unsupportedDirs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Sorted(maps.Keys(c.fence.Unsupported))
}

// mountIDs returns the mount id of each mount point of the view in force
// (restore.Applier.Mounts). A table without ids gives none.
func (c *wsCapture) mountIDs() map[string]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := map[string]uint64{}
	for rel, m := range c.tops {
		if m.ID != 0 {
			ids[rel] = uint64(m.ID)
		}
	}
	return ids
}

// planner returns the restore planner of the workspace. Nothing in its
// unsupported subtrees is ever a plan item (spec 4.3 and 6.3). Git objects
// come from its gitlinks folder (T1.4.8), unprotected as the status says
// (git_objects_unprotected); with the root .git/objects gone, the root
// stands in for it to tell another filesystem.
func (c *wsCapture) planner() *restore.Planner {
	objects := filepath.Join(c.root, ".git", "objects")
	if _, err := os.Stat(objects); err != nil {
		objects = c.root
	}
	return &restore.Planner{Meta: c.meta, Objects: c.objs, Unsupported: c.unsupportedDirs(),
		GitLinks:              filepath.Join(c.dir, gitlinksDir),
		GitObjectsUnprotected: c.links.failing() || otherDevice(objects, c.dir)}
}

// mountsFile, in the workspace directory, holds the mount points inside
// the workspace and, for each, the newest version id when the mount was
// first seen there (Mounts.Since), so that a daemon start tells a mount
// made while it was stopped, which hides earlier versions, from one that
// was there before. A mount is known by its filesystem, not by its source
// path, which can change across a restart (/dev/sdX on WSL2).
const mountsFile = "mounts.json"

// fsIDOf is the filesystem id (statfs f_fsid) of the filesystem mounted
// at dir, 0 when it has none or cannot be read. For ext4 and btrfs it
// comes from the filesystem UUID, so it survives a rename of the device;
// xfs derives it from the device number, so a renamed xfs device counts as
// another filesystem. Tests replace it.
var fsIDOf = func(dir string) uint64 {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0
	}
	return uint64(uint32(st.Fsid.Val[0])) | uint64(uint32(st.Fsid.Val[1]))<<32
}

// mountRecord is one mount point of mountsFile.
type mountRecord struct {
	FS    string `json:"fs"` // mountFS
	Type  string `json:"type"`
	Root  string `json:"root"` // the folder of its filesystem mounted there
	Since int64  `json:"since"`
}

// mountFS names the filesystem of m: its f_fsid, or, when it has none, its
// device number and source (devFS). Only a supported mount is asked for
// its f_fsid: statfs could hang on a network filesystem, and the scans
// never enter a refused mount, so its Since does not count.
func mountFS(m mounts.Mount) string {
	if !m.Class().Refused() {
		if id := fsIDOf(m.Dir); id != 0 {
			return fmt.Sprintf("fsid:%016x", id)
		}
	}
	return devFS(m)
}

// devFS names the filesystem of m by its device number and source.
func devFS(m mounts.Mount) string { return "dev:" + m.MajorMinor + ":" + m.Device }

// covered reports whether a mount later in list than m is on a folder
// above the folder of m: statfs of the folder of m then resolves through
// that mount and names its filesystem, not the one of m (T1.2.21).
func covered(list []mounts.Mount, m mounts.Mount) bool {
	i := slices.Index(list, m)
	if i < 0 {
		return false
	}
	dir := filepath.Clean(m.Dir)
	for _, x := range list[i+1:] {
		up := filepath.Clean(x.Dir)
		if up != dir && (up == "/" || strings.HasPrefix(dir, up+"/")) {
			return true
		}
	}
	return false
}

// since fills fence.Since for the mount points of tops, from the mount
// table list, the records of the mount points seen before (old, nil when
// there are none or they cannot be read) and the newest version id now
// (last), and returns the records to keep. A mount point seen before with
// the same filesystem, type and folder keeps its id, whatever its source
// path; any other gets last, since the versions so far were captured
// before the mount hid them (spec 6.3). A mount covered by a later mount
// on a folder above it keeps the filesystem stored for it, as statfs of
// its folder names the covering one; one first seen covered is stored by
// devFS, which matches it once it is no longer covered (T1.2.21). Without
// earlier records a mount point counts as there from the start (0),
// unless the store has paths below it (known): then the records were
// lost, and it counts as new, so no file it may hide gets a tombstone.
// The root always counts as there from the start: as new, no file deleted
// while the daemon was stopped would get a tombstone.
func since(fence *capture.Mounts, tops map[string]mounts.Mount, list []mounts.Mount, old map[string]mountRecord, last int64, known func(rel string) bool) map[string]mountRecord {
	fence.Since = map[string]int64{}
	recs := map[string]mountRecord{}
	for rel, m := range tops {
		fs := ""
		if rel == "." || !covered(list, m) {
			fs = mountFS(m)
		}
		r, ok := old[rel]
		switch {
		case ok && r.Type == m.Type && r.Root == m.Root && (fs == "" || r.FS == fs || r.FS == devFS(m)):
			if fs != "" {
				r.FS = fs
			}
		default:
			if fs == "" {
				fs = devFS(m)
			}
			r = mountRecord{FS: fs, Type: m.Type, Root: m.Root}
			if old != nil || rel != "." && known(rel) {
				r.Since = last
			}
		}
		recs[rel], fence.Since[rel] = r, r.Since
	}
	return recs
}

// shownMounts are the mount points that one scan, run with scope, found
// to hide nothing (capture.ScanResult.Unhidden).
type shownMounts struct {
	scope *capture.Scope
	dirs  []string
}

// noteShown keeps the mount points that res, a scan run with scope, found
// to hide nothing, and asks the poll of the mount table to end their
// hidden state (show).
func (c *wsCapture) noteShown(scope *capture.Scope, res capture.ScanResult) {
	if len(res.Hidden) > 0 { // a mount made since the last poll
		c.reg.pokeMounts()
	}
	if len(res.Unhidden) == 0 {
		return
	}
	c.mu.Lock()
	c.shown = append(c.shown, shownMounts{scope, res.Unhidden})
	c.mu.Unlock()
	c.reg.pokeMounts()
}

// show ends the hidden state of the mount points that a scan found to
// hide nothing (noteShown, T1.2.21). Their Since goes to 0, in mountsFile
// and in the scope in force, which the scheduler and, through the
// rescanner, the watcher get, so a known path below one that a later scan
// does not find gets its tombstone again. A Since that moved although the
// filesystem did not change (an xfs device renamed, mountsFile lost) so
// ends at the first full scan of the mount point. A scan counts only
// while the scope it ran with is in force: a change of the mount table
// puts another in force, whose mount points it did not check. The caller
// holds r.mu.
func (c *wsCapture) show() {
	c.mu.Lock()
	var dirs []string
	for _, s := range c.shown {
		for _, d := range s.dirs {
			if s.scope == c.scope && c.fence.Since[d] > 0 && !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
	}
	c.shown = nil
	if len(dirs) == 0 || c.idle {
		c.mu.Unlock()
		return
	}
	fence, recs := c.fence, maps.Clone(c.records)
	fence.Since = maps.Clone(fence.Since)
	for _, d := range dirs {
		r := recs[d]
		r.Since, fence.Since[d] = 0, 0
		recs[d] = r
	}
	scope := c.scope.WithMounts(fence)
	c.fence, c.records, c.scope, c.want = fence, recs, scope, scope
	c.mu.Unlock()
	c.sched.SetScope(scope)
	c.saveMountRecords(recs)
	c.log.Info("mount points hide nothing: their hidden state ended", "dirs", dirs)
	select {
	case c.rescan <- struct{}{}:
	default:
	}
}

// knownUnder reports whether the store has paths below the folder rel; a
// store that cannot say counts as having some.
func (c *wsCapture) knownUnder(rel string) bool {
	ok, err := c.meta.HasPathUnder(context.Background(), rel)
	if err != nil {
		c.log.Warn("cannot look for paths under a mount point", "dir", rel, "err", err)
		return true
	}
	if ok {
		c.log.Warn("mount point counts as new: the mount points seen before are not known", "dir", rel)
	}
	return ok
}

// loadMountRecords reads mountsFile; nil when there is none or it cannot
// be read, which is logged.
func (c *wsCapture) loadMountRecords() map[string]mountRecord {
	b, err := os.ReadFile(filepath.Join(c.dir, mountsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var recs map[string]mountRecord
	if err == nil {
		err = json.Unmarshal(b, &recs)
	}
	if err != nil {
		c.log.Warn("cannot read the mount points seen before", "err", err)
		return nil
	}
	if recs == nil {
		recs = map[string]mountRecord{}
	}
	return recs
}

// saveMountRecords replaces mountsFile with recs, durably.
func (c *wsCapture) saveMountRecords(recs map[string]mountRecord) {
	b, err := json.Marshal(recs)
	p := filepath.Join(c.dir, mountsFile)
	if err == nil {
		_ = os.Remove(p + ".tmp")
		err = writeSynced(p+".tmp", b)
	}
	if err == nil {
		err = os.Rename(p+".tmp", p)
	}
	if err == nil {
		err = syncDir(c.dir)
	}
	if err != nil {
		c.log.Warn("cannot keep the mount points seen", "err", err)
	}
}

// lastVersion is the newest version id, 0 when it cannot be read: then a
// new mount hides nothing, as before T1.2.16.
func (c *wsCapture) lastVersion() int64 {
	n, err := c.meta.LastVersionID(context.Background())
	if err != nil {
		c.log.Warn("cannot read the newest version id", "err", err)
	}
	return n
}

// readFence reads the mount table and keeps the mount points inside the
// workspace, at the start of its capture, with the version id each was
// first seen at. A table that cannot be read leaves none: scans still do
// not enter a mount they do not know, and the poll tries again.
func (c *wsCapture) readFence() {
	list, err := c.reg.readMounts()
	if err != nil {
		c.log.Warn("cannot read the mount table", "err", err)
		return
	}
	c.fence, c.tops = c.mountsIn(list)
	c.records = since(&c.fence, c.tops, list, c.loadMountRecords(), c.lastVersion(), c.knownUnder)
	c.saveMountRecords(c.records)
}

// mountsChanged puts the mount points inside the workspace that list has
// in force, when they differ from those in force (spec 6.3): the scope
// gets them, the watcher walks the tree again, so it stops at each new
// unsupported subtree and watches what the others hold, and each folder
// whose mount changed and that is in scope is scanned, which reconciles a
// folder a mount no longer hides; the known paths a new mount hides keep
// their versions (Mounts.Since). It reports whether the mount that holds
// the root changed instead: then the capture is to be started again, with
// a new watch of the root. While the root cannot be reached it is not:
// the capture stays, with the root gone, and the change counts again at
// the next poll that finds the table changed, and the capture is started
// again once the root can be reached. The new view counts as in
// force (tops) only once the scope has it and its scans are asked for, so
// a barrier that waits for it waits for them too. The caller holds r.mu.
func (c *wsCapture) mountsChanged(list []mounts.Mount) (restart bool) {
	c.show()
	fence, tops := c.mountsIn(list)
	if c.rootGone.Load() && c.rootReachable() {
		// The root is back. Its new mount can have the same line as the
		// old one, as the kernel reuses mount ids.
		return true
	}
	c.mu.Lock()
	old := c.tops
	if maps.Equal(old, tops) {
		c.mu.Unlock()
		return false
	}
	if old["."] != tops["."] {
		c.mu.Unlock()
		if c.rootReachable() {
			return true
		}
		if !c.rootGone.Swap(true) {
			c.log.Warn("the workspace root is gone: its mount changed", "root", c.root)
		}
		c.stale.Store(true)
		return false
	}
	c.mu.Unlock()
	old2 := c.records
	if old2 == nil { // the table could not be read at the start
		old2 = c.loadMountRecords()
	}
	recs := since(&fence, tops, list, old2, c.lastVersion(), c.knownUnder)
	c.mu.Lock()
	for rel, m := range tops {
		if old[rel] != m {
			c.extra = append(c.extra, rel)
		}
	}
	for rel := range old {
		if _, ok := tops[rel]; !ok {
			c.extra = append(c.extra, rel)
		}
	}
	c.fence, c.records = fence, recs
	scope := c.scope
	c.mu.Unlock()
	c.saveMountRecords(recs)
	c.log.Info("mount table changed", "unsupported", len(fence.Unsupported))
	c.stale.Store(true)
	c.request(scope, false)
	c.mu.Lock()
	c.tops = tops
	c.mu.Unlock()
	return false
}

// rootReachable reports whether the workspace root is a folder that can be
// reached.
func (c *wsCapture) rootReachable() bool {
	fi, err := os.Stat(c.root)
	return err == nil && fi.IsDir()
}

// syncMounts brings the view of the mount table in force in line with the
// table as it is now, for a barrier (spec 2.2 step 1): when a fresh read
// differs from the view in force, it asks the poll to apply it at once
// and waits until it has, so the scope change and its scans count before
// the barrier's mark. It reports false when that did not happen before
// ctx ended.
func (c *wsCapture) syncMounts(ctx context.Context) bool {
	for {
		list, err := c.reg.readMounts()
		if err != nil {
			return true // unsupportedMounts reports it
		}
		fence, tops := c.mountsIn(list)
		c.mu.Lock()
		same := maps.Equal(c.tops, tops)
		rootChanged := c.tops["."] != tops["."]
		c.mu.Unlock()
		if same {
			return true
		}
		if rootChanged {
			// The poll starts this capture again; the barrier cannot wait
			// for that here. A refused root and a gone root are reported as
			// such, any other new root mount as not covered in time.
			if _, ok := fence.Unsupported["."]; ok {
				return true
			}
			if !c.rootReachable() {
				c.rootGone.Store(true)
				return true
			}
			return false
		}
		c.reg.pokeMounts()
		select {
		case <-ctx.Done():
			return false
		case <-time.After(barrierPoll):
		}
	}
}

// watchMounts starts the poll of the mount table, if it does not run. The
// caller holds r.mu.
func (r *registry) watchMounts() {
	if r.mountStop != nil {
		return
	}
	stop := make(chan struct{})
	r.mountStop = stop
	go r.pollMounts(stop)
}

// pokeMounts asks the poll of the mount table to read it at once and give
// it to every capture, changed or not.
func (r *registry) pokeMounts() {
	select {
	case r.mountPoke <- struct{}{}:
	default:
	}
}

// pollMounts reads the mount table every mountPoll, and at once when
// poked, until stop is closed, and gives each change of it to every
// running capture (spec 6.3). A capture started again for a change of the
// root's mount that could not start is tried again at each later change.
func (r *registry) pollMounts(stop chan struct{}) {
	tick := time.NewTicker(mountPoll)
	defer tick.Stop()
	var last []mounts.Mount
	failed, poked := false, false
	retry := map[string]bool{}
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			poked = false
		case <-r.mountPoke:
			poked = true
		}
		list, err := r.readMounts()
		if err != nil {
			if !failed {
				r.log.Warn("cannot read the mount table", "err", err)
			}
			failed = true
			continue
		}
		failed = false
		if slices.Equal(list, last) && !poked {
			continue
		}
		last = list
		r.mu.Lock()
		select {
		case <-stop:
			r.mu.Unlock()
			return
		default:
		}
		ctx := context.Background()
		for _, id := range slices.Collect(maps.Keys(r.captures)) {
			if c := r.captures[id]; c != nil && c.mountsChanged(list) {
				c.log.Info("the mount that holds the root changed: capture started again")
				r.restartCapture(ctx, id)
				if r.captures[id] == nil {
					retry[id] = true
				}
			}
		}
		if len(retry) > 0 {
			r.startListings()
		}
		for id := range retry {
			if r.captures[id] == nil && slices.Contains(slices.Collect(maps.Values(r.roots)), id) {
				r.captureRegistered(ctx, id)
			}
			if r.captures[id] != nil || !slices.Contains(slices.Collect(maps.Values(r.roots)), id) {
				delete(retry, id)
			}
		}
		r.mu.Unlock()
	}
}

// stopMounts stops the poll of the mount table. The caller holds r.mu.
func (r *registry) stopMounts() {
	if r.mountStop != nil {
		close(r.mountStop)
		r.mountStop = nil
	}
}
