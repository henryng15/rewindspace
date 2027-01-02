package capture

import (
	"os"
	"path/filepath"
	"testing"
)

// T1.2.12: SetScope watches the folders the new scope brings in and drops
// the watches of those it takes out.
func TestWatcherSetScope(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a", "b/c")
	w := startWatcher(t, root, []string{"b/"}, nil)
	equal(t, "watched", w.watchedDirs(), []string{".", "a"})

	w.SetScope(scopeFor(t, root, "a/"))
	equal(t, "watched after the change", w.watchedDirs(), []string{".", "b", "b/c"})
	if got := kernelWatches(t, w); got != 3 {
		t.Errorf("kernel holds %d watches after the change, want 3", got)
	}
	writeFile(t, filepath.Join(root, "b/c/f"))
	next(t, w, is(OpCloseWrite, "b/c/f"))
	if err := os.WriteFile(filepath.Join(root, "a/g"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "b/c/h"))
	// Events come in order: the one of b/c/h comes after any of a/g.
	_, before := next(t, w, is(OpCloseWrite, "b/c/h"))
	for _, e := range before {
		if e.Path == "a/g" {
			t.Errorf("event %+v from a folder the new scope excludes", e)
		}
	}
}
