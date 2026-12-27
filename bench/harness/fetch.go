package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// stamp records what a fetched corpus folder holds, next to it as
// <id>.json; the folder is reused only while it matches.
type stamp struct {
	Generator string `json:"generator,omitempty"`
	// GeneratorVersion is generatorVersion for a generator corpus.
	GeneratorVersion int    `json:"generator_version,omitempty"`
	Commit           string `json:"commit"`
	Path             string `json:"path"`
	GenerateFiles    int    `json:"generate_files"`
	Files            int64  `json:"files"`
	Bytes            int64  `json:"bytes"`
}

// fetch makes corpus c ready under cache/corpora/<id> and returns that
// folder. A corpus fetched before, whose stamp matches c and whose counts
// still match, is reused without the network. The git objects are kept
// in cache/git/<id>, a bare repository holding the pinned commit only. A
// generator corpus is generated there instead (generateCorpus), its
// counts checked as those of a git corpus.
func fetch(c Corpus, cache string) (string, error) {
	if err := c.check(); err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "corpora", c.ID)
	stampPath := dir + ".json"
	st := stamp{Generator: c.Generator, Commit: c.GitCommit, Path: c.GitPath, GenerateFiles: c.GenerateFiles, Files: c.Files, Bytes: c.Bytes}
	if c.Generator != "" {
		st.GeneratorVersion = generatorVersion
	}
	want, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	if have, err := os.ReadFile(stampPath); err == nil && bytes.Equal(have, want) {
		if files, size, err := countTree(dir); err == nil && files == c.Files && size == c.Bytes {
			return dir, nil
		}
	}

	repo := filepath.Join(cache, "git", c.ID)
	if c.Generator == "" {
		if err := gitFetch(repo, c.GitURL, c.GitCommit); err != nil {
			return "", fmt.Errorf("fetch %s: %w", c.ID, err)
		}
	}
	tmp := dir + ".tmp"
	for _, p := range []string{tmp, stampPath} {
		if err := os.RemoveAll(p); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return "", err
	}
	fail := func(err error) (string, error) {
		os.RemoveAll(tmp)
		return "", fmt.Errorf("fetch %s: %w", c.ID, err)
	}
	if c.Generator != "" {
		if err := generateCorpus(c, tmp); err != nil {
			return fail(err)
		}
	} else {
		treeish := c.GitCommit
		if c.GitPath != "" {
			treeish += ":" + c.GitPath
		}
		if err := extract(repo, treeish, tmp); err != nil {
			return fail(err)
		}
		if err := generate(tmp, c.GenerateFiles); err != nil {
			return fail(err)
		}
	}
	files, size, err := countTree(tmp)
	if err != nil {
		return fail(err)
	}
	if files != c.Files || size != c.Bytes {
		return fail(fmt.Errorf("got %d files of %d bytes, bench/corpora.toml says %d files of %d bytes", files, size, c.Files, c.Bytes))
	}
	if err := os.RemoveAll(dir); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp, dir); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(stampPath, want, 0o644); err != nil {
		return "", err
	}
	return dir, nil
}

// gitFetch makes sure the bare repository repo holds commit, fetching it
// alone from url when it does not.
func gitFetch(repo, url, commit string) error {
	if _, err := os.Stat(filepath.Join(repo, "HEAD")); err != nil {
		if err := os.MkdirAll(repo, 0o755); err != nil {
			return err
		}
		if _, err := git(repo, "init", "-q", "--bare"); err != nil {
			return err
		}
	}
	if _, err := git(repo, "cat-file", "-e", commit+"^{commit}"); err == nil {
		return nil
	}
	if _, err := git(repo, "fetch", "-q", "--depth", "1", url, commit); err != nil {
		return err
	}
	_, err := git(repo, "cat-file", "-e", commit+"^{commit}")
	return err
}

// extract writes the tree treeish of repo into dir, through git archive
// and tar.
func extract(repo, treeish, dir string) error {
	archive := exec.Command("git", "-C", repo, "archive", "--format=tar", treeish)
	var archiveErr, tarErr bytes.Buffer
	archive.Stderr = &archiveErr
	out, err := archive.StdoutPipe()
	if err != nil {
		return err
	}
	untar := exec.Command("tar", "-x", "-f", "-", "-C", dir)
	untar.Stdin, untar.Stderr = out, &tarErr
	if err := archive.Start(); err != nil {
		return err
	}
	if err := untar.Run(); err != nil {
		archive.Process.Kill()
		archive.Wait()
		return fmt.Errorf("tar: %w: %s", err, strings.TrimSpace(tarErr.String()))
	}
	if err := archive.Wait(); err != nil {
		return fmt.Errorf("git archive %s: %w: %s", treeish, err, strings.TrimSpace(archiveErr.String()))
	}
	return nil
}

// git runs git -C dir args and returns its output.
func git(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// generate writes n generated text files under dir/generated, spread
// over 20 folders, each of 1 to 8 KiB. The same n always gives the same
// names and bytes: the numbers come from a fixed xorshift generator, not
// from math/rand, whose output may change between Go releases.
func generate(dir string, n int) error {
	x := uint64(0x9e3779b97f4a7c15)
	next := func() uint64 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		return x
	}
	for i := range n {
		path := filepath.Join(dir, "generated", fmt.Sprintf("pkg%02d", i%20), fmt.Sprintf("mod%04d.ts", i))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		size := 1024 + int(next()%7168)
		var b bytes.Buffer
		fmt.Fprintf(&b, "// Generated by bench/harness for a benchmark corpus: file %d.\n", i)
		for line := 0; b.Len() < size; line++ {
			fmt.Fprintf(&b, "export const v%04d_%04d = 0x%016x;\n", i, line, next())
		}
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// countTree counts the regular files and symlinks under dir and their
// bytes, a symlink counting the length of its target.
func countTree(dir string) (files, bytes int64, err error) {
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return nil
		case d.Type().IsRegular(), d.Type()&fs.ModeSymlink != 0:
			info, err := d.Info()
			if err != nil {
				return err
			}
			files++
			bytes += info.Size()
			return nil
		}
		return errors.New(p + ": not a file, folder or symlink")
	})
	return files, bytes, err
}
