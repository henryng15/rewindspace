package daemon

// This file links the Git object files of a workspace into its store
// (T1.2.19, spec section 1.5). The scheduler and the scans drop paths of
// the class GitObjects, so their content never reaches the reader: a
// linker goroutine per capture takes them from the event loop instead, so
// that many objects at once do not hold up file capture.

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
)

// gitlinksDir is the folder of a workspace store that holds the hard links
// to the Git object files (architecture section 4).
const gitlinksDir = "gitlinks"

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

	wake chan struct{}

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
	st, err := capture.LinkGitObject(l.root, rel, l.dir)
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

// done forgets an earlier failure of rel.
func (l *linker) done(rel string) {
	l.mu.Lock()
	delete(l.failed, rel)
	l.mu.Unlock()
}
