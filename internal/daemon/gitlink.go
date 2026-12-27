package daemon

// This file links the Git object files of a workspace into its store
// (T1.2.19, spec section 1.5). The scheduler and the scans drop paths of
// the class GitObjects, so their content never reaches the reader: a
// linker goroutine per capture takes them from the event loop instead, so
// that many objects at once do not hold up file capture.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
)

// gitlinksDir is the folder of a workspace store that holds the hard links
// to the Git object files (architecture section 4).
const gitlinksDir = "gitlinks"

// goneDir is the folder of gitlinks that holds the links whose object left
// .git/, while retention keeps them (T1.5.7).
const goneDir = ".gone"

// linkRetry is how often links that failed are tried again (provisional).
// A var so tests can shorten it.
var linkRetry = 30 * time.Second

// maxFailed bounds the failed links kept one by one. Past it the whole
// .git/ is walked again instead. A var so tests can lower it.
var maxFailed = 1000

// linker links the Git object files of one workspace.
type linker struct {
	root, dir string // the workspace and its gitlinks folder
	log       *slog.Logger
	scope     func() *capture.Scope
	unwatched func() []string // folders without a watch
	hold      func(string)    // called before each link; nil outside tests
	// releaseHold is called by release under linkMu, before it moves or
	// removes the link of rel; nil outside tests.
	releaseHold func(rel string)

	wake chan struct{}

	// linkMu is held by each link and by each check and removal of
	// release, the only writers of dir, so release never removes a link
	// made while it checked it.
	linkMu sync.Mutex

	mu sync.Mutex
	// pending holds the paths below .git to look at: files to link and
	// folders to walk.
	pending map[string]bool
	// failed holds the paths whose link failed, until a retry ends it.
	failed map[string]bool
	// asked counts the walks of .git/ asked for (walk), and walked how
	// many of them are done.
	asked, walked int
	// taken counts the batches run took, and finished those of them that
	// are done.
	taken, finished int

	// dark holds the folders of .git/ found without a watch since the last
	// tick. Only run reads and writes it.
	dark []string
	// batchFailed and batchErr count the failures of one batch, for one
	// log line. Only run reads and writes them.
	batchFailed int
	batchErr    error
}

func newLinker(root, dir string, log *slog.Logger, scope func() *capture.Scope, unwatched func() []string) *linker {
	return &linker{root: root, dir: dir, log: log, scope: scope, unwatched: unwatched,
		wake: make(chan struct{}, 1), pending: map[string]bool{}, failed: map[string]bool{}}
}

// inGitDir reports whether rel is the root .git or below it.
func inGitDir(rel string) bool { return rel == ".git" || strings.HasPrefix(rel, ".git/") }

// add queues the path rel. It never blocks.
func (l *linker) add(rel string) {
	l.mu.Lock()
	l.pending[rel] = true
	l.mu.Unlock()
	l.signal()
}

// signal wakes run, which has something pending.
func (l *linker) signal() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// walk queues a walk of the whole .git/ that the status waits for
// (walking): at start, after a rescan and after an overflow.
func (l *linker) walk() {
	l.mu.Lock()
	// Counted and queued at once: run must not take the count without
	// the walk.
	l.asked++
	l.pending[".git"] = true
	l.mu.Unlock()
	l.signal()
}

// walking reports whether a walk asked for is not done. A walk is done
// once every object in it was tried, linked or not.
func (l *linker) walking() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.walked < l.asked
}

// event queues what the watcher event e may give to link. A file is new
// under .git/ only when it is created or renamed into place; Git never
// writes an object in place. HEAD, objects/ and refs/ can complete a
// submodule Git directory, whose earlier objects are then found by walking
// it.
func (l *linker) event(e capture.Event) {
	if e.Op == capture.OpOverflow {
		l.walk()
		return
	}
	if e.Op != capture.OpCreate && e.Op != capture.OpMovedTo || !inGitDir(e.Path) {
		return
	}
	switch base := path.Base(e.Path); {
	case base == "HEAD" && !e.Dir, e.Dir && (base == "objects" || base == "refs"):
		l.add(path.Dir(e.Path))
		if e.Dir {
			return
		}
	}
	l.add(e.Path)
}

// failing reports whether a link failed and has not succeeded since.
func (l *linker) failing() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.failed) > 0
}

// run links what is queued until ctx is done, and every linkRetry tries
// the failed links again and walks the folders of .git/ without a watch.
func (l *linker) run(ctx context.Context) {
	tick := time.NewTicker(linkRetry)
	defer tick.Stop()
	for {
		var retry []string
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		case <-tick.C:
			// Also the folders that were dark at the last walk: one
			// watched again meanwhile reported nothing for that time.
			now := l.darkNow()
			retry = append(l.dark, now...)
			l.dark = now
			l.mu.Lock()
			for p := range l.failed {
				retry = append(retry, p)
			}
			l.mu.Unlock()
		}
		l.mu.Lock()
		batch, asked := l.pending, l.asked
		l.pending = map[string]bool{}
		l.taken++
		l.mu.Unlock()
		for _, p := range retry {
			batch[p] = true
		}
		if len(batch) == 0 {
			l.finish()
			continue
		}
		l.batchFailed, l.batchErr = 0, nil
		walked := false
		for rel := range batch {
			if ctx.Err() != nil {
				return
			}
			walked = l.look(ctx, rel) || walked
		}
		if ctx.Err() != nil {
			return
		}
		l.mu.Lock()
		l.walked = asked
		l.mu.Unlock()
		l.finish()
		if walked {
			l.dark = append(l.dark, l.darkNow()...)
			slices.Sort(l.dark)
			l.dark = slices.Compact(l.dark)
		}
		if l.batchFailed > 0 {
			l.log.Warn("cannot hard-link Git objects", "count", l.batchFailed, "err", l.batchErr)
		}
	}
}

func (l *linker) finish() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.finished = l.taken
}

// target returns the batch after which every path queued by now was tried,
// linked or not, for done. A link that failed leaves its object
// unprotected (spec 1.5), which the status says.
func (l *linker) target() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pending) > 0 {
		return l.taken + 1
	}
	return l.taken
}

// reached reports whether the batch target is done.
func (l *linker) reached(target int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.finished >= target
}

// darkNow returns the folders of .git/ without a watch.
func (l *linker) darkNow() []string {
	var out []string
	for _, d := range l.unwatched() {
		if d == "." {
			d = ".git"
		}
		if inGitDir(d) {
			out = append(out, d)
		}
	}
	return out
}

// look links the file rel, or every Git object file below the folder rel,
// and reports whether rel is a folder.
func (l *linker) look(ctx context.Context, rel string) bool {
	fi, err := os.Lstat(filepath.Join(l.root, filepath.FromSlash(rel)))
	if err != nil || !fi.IsDir() {
		// A path that is gone is not a failure: LinkGitObject says so.
		l.link(rel)
		return false
	}
	before := l.batchFailed
	scope := l.scope()
	// A folder that cannot be read is left to the scans, which report it.
	_ = fs.WalkDir(os.DirFS(l.root), rel, func(p string, d fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return fs.SkipAll
		case err != nil:
			return nil
		case d.IsDir():
			if scope.Decide(p, true).Class != capture.InScope {
				return fs.SkipDir
			}
		case d.Type().IsRegular():
			l.link(p)
		}
		return nil
	})
	// The folder itself is in failed only when too many files failed.
	if l.batchFailed == before && ctx.Err() == nil {
		l.done(rel)
	}
	return true
}

// link links the file rel if the scope in force gives it to Git
// protection, and keeps whether that failed.
func (l *linker) link(rel string) {
	if l.scope().Decide(rel, false).Class != capture.GitObjects {
		l.done(rel)
		return
	}
	if l.hold != nil {
		l.hold(rel)
	}
	l.linkMu.Lock()
	st, err := capture.LinkGitObject(l.root, rel, l.dir)
	l.linkMu.Unlock()
	if err == nil && st != capture.LinkUnprotected {
		l.done(rel)
		return
	}
	l.batchFailed++
	if err != nil {
		l.batchErr = err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.failed) >= maxFailed && !l.failed[rel] {
		rel = ".git"
	}
	l.failed[rel] = true
}

// errReleaseBusy stops a release: a restore is unfinished.
var errReleaseBusy = errors.New("a restore is unfinished")

// release releases the links whose object left .git/ before now less
// retention, and returns how many it removed (T1.5.7, spec 1.5). An
// object left .git/ when no file at its path is the linked file: git gc
// or git prune deleted it, Git replaced it, or a folder above it was
// renamed. When the file has no name left outside gitlinks/ (its link
// count less its names in gitlinks/, which Git's temporary names can
// make more than one), the removal of its last other name set its change
// time, so that time is when the object left or later, and the link is
// judged in place: it is removed when the time is before the cutoff. A
// folder rename changes no file below it, so a file with another name
// left (the renamed folder holds it) has a change time that can be older
// than the moment it left: its link moves to goneDir, under its path with
// "~" and its inode number appended, so two files of one path never meet,
// and that rename sets the change time. A link in goneDir whose file is
// at its path again moves back; one that changed before the cutoff is
// removed. So a link is kept for retention after its object left, or
// longer. Removing one name of a file sets the change time of its other
// names, so the verdict on a file is taken once per release, from its
// change time when first seen. A link whose path cannot be checked is
// kept, and folders are. busy, when not nil, is asked before each
// removal: when a restore is unfinished, release stops there. Each
// check, move and removal holds linkMu, as each link made by run does,
// so a link made again for an object Git wrote back is never moved or
// removed. It returns the first error that kept a link, after trying the
// others. The caller does not call it while the workspace root is gone:
// every link would look gone.
func (l *linker) release(ctx context.Context, now time.Time, retention time.Duration, busy func() bool) (int, error) {
	x := &releasePass{l: l, cutoff: now.Add(-retention), busy: busy,
		names: map[uint64]uint64{}, verdict: map[uint64]bool{}}
	gone := filepath.Join(l.dir, goneDir)
	var first error
	keep := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	// each calls f with the path, the relative path and the entry of
	// every regular file below dir, but those of skip.
	each := func(dir, skip string, f func(p, rel string, d fs.DirEntry) error) error {
		return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case err != nil:
				if !errors.Is(err, fs.ErrNotExist) {
					keep(err)
				}
				return nil
			case d.IsDir() && p == skip:
				return fs.SkipDir
			case !d.Type().IsRegular():
				return nil
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			err = f(p, rel, d)
			if errors.Is(err, errReleaseBusy) {
				return err
			}
			keep(err)
			return nil
		})
	}
	err := each(l.dir, "", func(p, rel string, d fs.DirEntry) error {
		fi, err := d.Info()
		if err != nil {
			return nil // gone meanwhile
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			x.names[st.Ino]++
		}
		return nil
	})
	if err == nil {
		err = each(l.dir, gone, func(p, rel string, _ fs.DirEntry) error {
			l.linkMu.Lock()
			defer l.linkMu.Unlock()
			return x.retire(p, rel)
		})
	}
	if err == nil {
		err = each(gone, "", func(p, rel string, _ fs.DirEntry) error {
			l.linkMu.Lock()
			defer l.linkMu.Unlock()
			return x.expire(p, rel)
		})
	}
	switch {
	case errors.Is(err, errReleaseBusy):
		return x.n, nil
	case err != nil:
		return x.n, err
	}
	return x.n, first
}

// releasePass is the state of one release.
type releasePass struct {
	l      *linker
	cutoff time.Time
	busy   func() bool
	// names counts the names in gitlinks/ of each file, by inode.
	names map[uint64]uint64
	// verdict holds whether each file seen changed before cutoff, by
	// inode, from its change time when first seen.
	verdict map[uint64]bool
	n       int // links removed
}

// old reports whether the file st changed before the cutoff, by its change
// time when this release first asked.
func (x *releasePass) old(st *unix.Stat_t) bool {
	v, ok := x.verdict[st.Ino]
	if !ok {
		v = time.Unix(st.Ctim.Unix()).Before(x.cutoff)
		x.verdict[st.Ino] = v
	}
	return v
}

// remove removes the link p of the file st, unless a restore is
// unfinished (errReleaseBusy).
func (x *releasePass) remove(p string, st *unix.Stat_t) error {
	if x.busy != nil && x.busy() {
		return errReleaseBusy
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	x.n++
	if st.Nlink <= 1 {
		// The file's last name went, so its inode number can be handed
		// to a new file in this release, which must not inherit its
		// verdict (third review of T1.5.7, should-fix 1). st was read
		// under linkMu, and with no name left nothing adds one.
		delete(x.verdict, st.Ino)
		delete(x.names, st.Ino)
		return nil
	}
	x.names[st.Ino]--
	return nil
}

// retire handles the link p of the path rel when its object left .git/:
// a file with no name left outside gitlinks/ is judged in place, and the
// link of any other moves to goneDir.
func (x *releasePass) retire(p, rel string) error {
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", p, err)
	}
	l := x.l
	if in, err := atPath(filepath.Join(l.root, rel), &st); in || err != nil {
		return err
	}
	if l.releaseHold != nil {
		l.releaseHold(filepath.ToSlash(rel))
	}
	if uint64(st.Nlink) <= x.names[st.Ino] {
		if x.old(&st) {
			return x.remove(p, &st)
		}
		return nil
	}
	dst := filepath.Join(l.dir, goneDir, rel) + "~" + strconv.FormatUint(st.Ino, 10)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if err := os.Rename(p, dst); err != nil {
		return err
	}
	// rename(2) does nothing when dst is already a name of the file; p
	// then goes, which also sets the change time.
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// expire handles the link p in goneDir, whose name there is rel: it moves
// back when its file is at its path again, and is removed when it changed
// before the cutoff.
func (x *releasePass) expire(p, rel string) error {
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", p, err)
	}
	l := x.l
	if i := strings.LastIndexByte(rel, '~'); i > 0 {
		if _, err := strconv.ParseUint(rel[i+1:], 10, 64); err == nil {
			orig := rel[:i]
			in, err := atPath(filepath.Join(l.root, orig), &st)
			if err != nil {
				return err
			}
			if in {
				return l.moveBack(p, filepath.Join(l.dir, orig), &st)
			}
		}
	}
	if x.old(&st) {
		return x.remove(p, &st)
	}
	return nil
}

// moveBack moves the link p in goneDir, of the file st, back to place. A
// link of the same file already there makes p a spare name, which goes;
// a link of another file there is left for the next release to retire
// first.
func (l *linker) moveBack(p, place string, st *unix.Stat_t) error {
	var cur unix.Stat_t
	switch err := unix.Lstat(place, &cur); {
	case errors.Is(err, unix.ENOENT):
		if err := os.MkdirAll(filepath.Dir(place), 0o700); err != nil {
			return err
		}
		return os.Rename(p, place)
	case err != nil:
		return fmt.Errorf("stat %s: %w", place, err)
	case cur.Dev == st.Dev && cur.Ino == st.Ino:
		return os.Remove(p)
	}
	return nil
}

// atPath reports whether the file at orig is the file st. A path that is
// gone, or below a file, is not; any other error is returned, and the
// link is kept.
func atPath(orig string, st *unix.Stat_t) (bool, error) {
	var cur unix.Stat_t
	switch err := unix.Lstat(orig, &cur); {
	case err == nil:
		return cur.Dev == st.Dev && cur.Ino == st.Ino, nil
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return false, nil
	default:
		return false, fmt.Errorf("stat %s: %w", orig, err)
	}
}

// done forgets an earlier failure of rel.
func (l *linker) done(rel string) {
	l.mu.Lock()
	delete(l.failed, rel)
	l.mu.Unlock()
}
