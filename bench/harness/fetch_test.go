package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateIsDeterministic(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, dir := range []string{a, b} {
		if err := generate(dir, 25); err != nil {
			t.Fatal(err)
		}
	}
	files, size, err := countTree(a)
	if err != nil {
		t.Fatal(err)
	}
	if files != 25 || size == 0 {
		t.Fatalf("generated %d files of %d bytes, want 25 files", files, size)
	}
	err = filepath.WalkDir(a, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasPrefix(p, filepath.Join(a, "generated")+string(filepath.Separator)) {
			t.Errorf("%s is not under generated/", p)
		}
		rel, _ := filepath.Rel(a, p)
		x, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		y, err := os.ReadFile(filepath.Join(b, rel))
		if err != nil {
			return err
		}
		if !bytes.Equal(x, y) {
			t.Errorf("%s differs between two runs", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCountTree(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a"), "12345")
	writeFile(t, filepath.Join(dir, "sub", "b"), "123")
	if err := os.Symlink("../a", filepath.Join(dir, "sub", "l")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	files, size, err := countTree(dir)
	if err != nil || files != 3 || size != 5+3+4 {
		t.Errorf("countTree = %d files, %d bytes, %v; want 3 files, 12 bytes", files, size, err)
	}
}

// fetch takes a pinned commit from a local repository, keeps only
// git_path, adds the generated files, checks the counts, and reuses the
// fetched corpus afterwards without the source.
func TestFetchLocalRepo(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "top.txt"), "top")
	writeFile(t, filepath.Join(repo, "pkg", "a.txt"), "hello")
	writeFile(t, filepath.Join(repo, "pkg", "deep", "b.txt"), "hi")
	if err := os.Symlink("a.txt", filepath.Join(repo, "pkg", "link")); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "init", "-q")
	gitT(t, repo, "add", ".")
	gitT(t, repo, "commit", "-q", "-m", "c")
	commit := strings.TrimSpace(gitT(t, repo, "rev-parse", "HEAD"))
	writeFile(t, filepath.Join(repo, "pkg", "later.txt"), "not at the pinned commit")
	gitT(t, repo, "add", ".")
	gitT(t, repo, "commit", "-q", "-m", "later")

	gen := t.TempDir()
	if err := generate(gen, 4); err != nil {
		t.Fatal(err)
	}
	_, genBytes, err := countTree(gen)
	if err != nil {
		t.Fatal(err)
	}
	c := Corpus{ID: "C-TEST", GitURL: "file://" + repo, GitCommit: commit, GitPath: "pkg",
		GenerateFiles: 4, Files: 3 + 4, Bytes: 5 + 2 + 5 + genBytes}

	cache := t.TempDir()
	dir, err := fetch(c, cache)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != "hello" {
		t.Errorf("a.txt = %q, %v", got, err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "link")); err != nil || target != "a.txt" {
		t.Errorf("link -> %q, %v", target, err)
	}
	for _, gone := range []string{"top.txt", "later.txt", ".git"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s is in the corpus: %v", gone, err)
		}
	}
	if !strings.HasPrefix(dir, cache) {
		t.Errorf("corpus at %s, not under the cache %s", dir, cache)
	}

	// Counts that do not match fail and leave no corpus behind.
	bad := c
	bad.ID, bad.Files = "C-BAD", c.Files+1
	if got, err := fetch(bad, cache); err == nil {
		t.Errorf("fetch with wrong counts = %s, no error", got)
	}
	if _, err := os.Stat(filepath.Join(cache, "corpora", "C-BAD")); !os.IsNotExist(err) {
		t.Errorf("a corpus with wrong counts was kept: %v", err)
	}

	// Reused without the source.
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	if again, err := fetch(c, cache); err != nil || again != dir {
		t.Errorf("second fetch = %s, %v; want %s", again, err, dir)
	}
}

func TestFetchRefusesGenerator(t *testing.T) {
	if _, err := fetch(Corpus{ID: "C-CHURN", Generator: "churn"}, t.TempDir()); err == nil {
		t.Error("fetch of a generator corpus: no error")
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gitT runs git in dir with no user or system config.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}
