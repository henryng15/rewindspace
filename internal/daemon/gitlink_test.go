package daemon

// Tests of the Git object links of the capture (T1.2.19, issue #116).

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
)

func linkPath(r *registry, id, rel string) string {
	return filepath.Join(r.dataDir, workspacesDir, id, gitlinksDir, filepath.FromSlash(rel))
}

// linkedNow reports whether the link of rel is the file at root/rel.
func linkedNow(r *registry, id, root, rel string) bool {
	a, errA := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	b, errB := os.Lstat(linkPath(r, id, rel))
	return errA == nil && errB == nil && os.SameFile(a, b)
}

func waitLinked(t *testing.T, r *registry, id, root string, rels ...string) {
	t.Helper()
	end := time.Now().Add(captureTimeout)
	for _, rel := range rels {
		for !linkedNow(r, id, root, rel) {
			if time.Now().After(end) {
				t.Fatalf("%s is not linked", rel)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// Objects there at registration, and objects made while the daemon was
// down, are linked; they get no version.
func TestGitObjectsLinkedAtRegistrationAndStart(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	first := []string{".git/objects/ab/cdef", ".git/objects/pack/pack-1.pack", ".git/modules/libs/foo/objects/cd/ef"}
	for _, d := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(root, ".git/modules/libs/foo", d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(root, ".git/modules/libs/foo/HEAD"), "ref: refs/heads/main\n")
	for _, rel := range first {
		writeFile(t, filepath.Join(root, rel), rel)
	}
	id := register(t, r, root, false)
	waitLinked(t, r, id, root, first...)
	settle(t, r, id, root)
	for _, rel := range first {
		if vs := versionsOf(t, r, id, rel); len(vs) != 0 {
			t.Errorf("versions of %s: %v, want none", rel, vs)
		}
	}

	r.stop()
	const down = ".git/objects/12/3456"
	writeFile(t, filepath.Join(root, down), "made while down")
	n := restart(t, r)
	waitLinked(t, n, id, root, down)
}

// Objects that appear while the capture runs are linked: a .git made after
// registration, new folders, many files at once, and temporary files that
// Git renames into place.
func TestGitObjectsLinkedAsCreated(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	settle(t, r, id, root)

	var rels []string
	for i := range 300 {
		rel := fmt.Sprintf(".git/objects/%02x/%04d", i%7, i)
		writeFile(t, filepath.Join(root, rel), rel)
		rels = append(rels, rel)
	}
	waitLinked(t, r, id, root, rels...)

	const tmp, pack = ".git/objects/pack/tmp_pack_x", ".git/objects/pack/pack-2.pack"
	writeFile(t, filepath.Join(root, tmp), "PACK")
	if err := os.Rename(filepath.Join(root, tmp), filepath.Join(root, pack)); err != nil {
		t.Fatal(err)
	}
	waitLinked(t, r, id, root, pack)

	// A commit-graph rewritten through a rename replaces its link.
	const graph = ".git/objects/info/commit-graph"
	writeFile(t, filepath.Join(root, graph), "one")
	waitLinked(t, r, id, root, graph)
	writeFile(t, filepath.Join(root, ".git/objects/info/graph.lock"), "two")
	if err := os.Rename(filepath.Join(root, ".git/objects/info/graph.lock"), filepath.Join(root, graph)); err != nil {
		t.Fatal(err)
	}
	waitLinked(t, r, id, root, graph)
}

// A real repository: the linked objects keep their bytes after git gc
// --prune=now deletes or repacks the originals, and the new pack is linked.
func TestGitObjectsSurviveGC(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	objects := func() []string {
		t.Helper()
		var out []string
		err := fs.WalkDir(os.DirFS(root), ".git/objects", func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && p != ".git/objects/info/packs" {
				out = append(out, p)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	git("init", "-q")
	id := register(t, r, root, false)
	for i := range 3 {
		writeFile(t, filepath.Join(root, "a.txt"), fmt.Sprintf("version %d", i))
		git("add", "a.txt")
		git("commit", "-q", "-m", "c")
	}
	loose := objects()
	waitLinked(t, r, id, root, loose...)
	want := map[string][]byte{}
	for _, p := range loose {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		want[p] = b
	}
	git("gc", "-q", "--prune=now")
	waitLinked(t, r, id, root, objects()...)
	gone := 0
	for p, b := range want {
		if _, err := os.Lstat(filepath.Join(root, p)); errors.Is(err, fs.ErrNotExist) {
			gone++
		}
		if got, err := os.ReadFile(linkPath(r, id, p)); err != nil || !bytes.Equal(got, b) {
			t.Errorf("link of %s after git gc: %v", p, err)
		}
	}
	if gone == 0 {
		t.Error("git gc deleted no object; the test proves nothing")
	}
}

// protectGitDir = false links nothing; setting it back links what was made
// meanwhile.
func TestGitObjectsProtectGitDir(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	mustSet(t, r, id, "protectGitDir", "false")
	settle(t, r, id, root)
	const rel = ".git/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	settle(t, r, id, root)
	if _, err := os.Lstat(linkPath(r, id, rel)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("protectGitDir = false linked %s: %v", rel, err)
	}
	mustSet(t, r, id, "protectGitDir", "true")
	waitLinked(t, r, id, root, rel)
}

// Objects written before their submodule Git directory passes
// is_git_directory are linked once it does.
func TestGitObjectsSubmoduleCompletedLater(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	const gitDir = ".git/modules/m"
	const rel = gitDir + "/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	settle(t, r, id, root)
	writeFile(t, filepath.Join(root, gitDir, "HEAD"), "ref: refs/heads/main\n")
	if err := os.Mkdir(filepath.Join(root, gitDir, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	waitLinked(t, r, id, root, rel)
}

// A link that cannot be made gives git_objects_unprotected, which changes
// no state, and is tried again.
func TestGitObjectsLinkFailureInStatus(t *testing.T) {
	fastStatus(t)
	old := linkRetry
	linkRetry = 50 * time.Millisecond
	t.Cleanup(func() { linkRetry = old })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	// A file where the gitlinks folder belongs makes every link fail.
	blocker := linkPath(r, id, ".")
	writeFile(t, blocker, "")
	const rel = ".git/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	has := func(res proto.WorkspaceStatusResult) bool {
		return slices.Contains(causes(res), capture.GitObjectsUnprotected)
	}
	res := waitStatus(t, r, id, has)
	if res.State == proto.StateUnprotected || strings.Contains(strings.Join(causes(res), " "), "store_") {
		t.Errorf("status = %+v, want only the Git objects cause", res)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	waitLinked(t, r, id, root, rel)
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool { return !has(res) })
}

// A link costs no store space while its original exists (spec 1.5); after
// that the file counts once, however many links of it the store holds.
func TestStoreBytesCountsDeletedObjects(t *testing.T) {
	dir, outside := t.TempDir(), filepath.Join(t.TempDir(), "obj")
	writeFile(t, outside, strings.Repeat("x", 1000))
	writeFile(t, filepath.Join(dir, "other"), "12345")
	links := filepath.Join(dir, gitlinksDir, ".git", "objects")
	if err := os.MkdirAll(links, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tmp_obj", "obj"} {
		if err := os.Link(outside, filepath.Join(links, name)); err != nil {
			t.Fatal(err)
		}
	}
	if n := dirBytes(dir); n != 5 {
		t.Errorf("dirBytes with the original there = %d, want 5", n)
	}
	if err := os.Remove(outside); err != nil {
		t.Fatal(err)
	}
	if n := dirBytes(dir); n != 1005 {
		t.Errorf("dirBytes with the original deleted = %d, want 1005", n)
	}
}
