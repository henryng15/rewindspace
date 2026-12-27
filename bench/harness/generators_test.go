package main

import (
	"bytes"
	"compress/flate"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// ratio is the size of b compressed with flate over its size.
func ratio(t *testing.T, b []byte) float64 {
	t.Helper()
	var out bytes.Buffer
	w, err := flate.NewWriter(&out, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(b)
	w.Close()
	return float64(out.Len()) / float64(len(b))
}

func TestFill(t *testing.T) {
	a, b := make([]byte, 64<<10), make([]byte, 64<<10)
	x, y := rng(7), rng(7)
	fill(a, &x, false)
	fill(b, &y, false)
	if !bytes.Equal(a, b) {
		t.Error("two fills from the same seed differ")
	}
	if r := ratio(t, a); r < 0.98 {
		t.Errorf("random fill compresses to %.2f, want about 1", r)
	}
	fill(a, &x, true)
	if r := ratio(t, a); r < 0.4 || r > 0.75 {
		t.Errorf("compressible fill compresses to %.2f, want about 0.5 to 0.7", r)
	}
	for _, c := range a {
		if c < 'a' || c > 'p' {
			t.Fatalf("compressible fill holds %q, want letters a to p", c)
		}
	}
}

// C-BINARY has 200 files of 1 to 100 MiB, multiples of 4 KiB, whose
// counts bench/corpora.toml pins, so the fetch checks them.
func TestBinarySizes(t *testing.T) {
	sizes := cBinary.sizes()
	if len(sizes) != 200 {
		t.Fatalf("%d sizes, want 200", len(sizes))
	}
	var total int64
	small, big := 0, 0
	for i, n := range sizes {
		if n < 1<<20 || n > 100<<20 || n%4096 != 0 {
			t.Errorf("file %d: %d bytes, want 1 to 100 MiB in 4 KiB steps", i, n)
		}
		if n < 10<<20 {
			small++
		} else {
			big++
		}
		total += n
	}
	// Log-uniform: about half the files under 10 MiB.
	if small < 70 || big < 70 {
		t.Errorf("%d files under 10 MiB and %d over: not log-uniform", small, big)
	}
	if total < 3<<30 || total > 6<<30 {
		t.Errorf("C-BINARY holds %d bytes, want about 5 GiB", total)
	}
	c := repoCorpus(t, "C-BINARY")
	if c.Files != int64(len(sizes)) || c.Bytes != total {
		t.Errorf("bench/corpora.toml says %d files of %d bytes, the generator makes %d files of %d bytes", c.Files, c.Bytes, len(sizes), total)
	}
}

func TestGenerateBinary(t *testing.T) {
	s := binarySpec{Files: 4, MinSize: 4 << 10, MaxSize: 64 << 10}
	a, b := t.TempDir(), t.TempDir()
	for _, dir := range []string{a, b} {
		if err := generateBinary(dir, s); err != nil {
			t.Fatal(err)
		}
	}
	sizes := s.sizes()
	for i, n := range sizes {
		rel := filepath.Join("bin", fmt.Sprintf("b%03d.dat", i))
		x, err := os.ReadFile(filepath.Join(a, rel))
		if err != nil {
			t.Fatal(err)
		}
		y, err := os.ReadFile(filepath.Join(b, rel))
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(x)) != n || !bytes.Equal(x, y) {
			t.Errorf("%s: %d bytes, want %d, the same in two runs", rel, len(x), n)
		}
		if r := ratio(t, x); (i%2 == 0) != (r < 0.8) {
			t.Errorf("%s compresses to %.2f: want the even files compressible and the odd ones random", rel, r)
		}
	}
	files, _, err := countTree(a)
	if err != nil || files != 4 {
		t.Errorf("%d files, %v; want 4", files, err)
	}
}

// The seed of C-CHURN is one file per churn path, its counts pinned in
// bench/corpora.toml.
func TestChurnSeed(t *testing.T) {
	s := cChurn
	dir := t.TempDir()
	if err := generateChurnSeed(dir, s); err != nil {
		t.Fatal(err)
	}
	files, size, err := countTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if files != int64(s.Files) {
		t.Errorf("%d files, want %d", files, s.Files)
	}
	for i := range s.Files {
		info, err := os.Stat(filepath.Join(dir, churnPath(i)))
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() < s.MinSize || info.Size() > s.MaxSize {
			t.Errorf("%s: %d bytes, want %d to %d", churnPath(i), info.Size(), s.MinSize, s.MaxSize)
		}
	}
	c := repoCorpus(t, "C-CHURN")
	if c.Files != files || c.Bytes != size {
		t.Errorf("bench/corpora.toml says %d files of %d bytes, the seed is %d files of %d bytes", c.Files, c.Bytes, files, size)
	}
	again := t.TempDir()
	if err := generateChurnSeed(again, s); err != nil {
		t.Fatal(err)
	}
	for i := range s.Files {
		x, _ := os.ReadFile(filepath.Join(dir, churnPath(i)))
		y, _ := os.ReadFile(filepath.Join(again, churnPath(i)))
		if !bytes.Equal(x, y) {
			t.Fatalf("%s differs between two runs", churnPath(i))
		}
	}
}

// fetch makes a generator corpus in the cache, checks its counts and
// reuses it; a generator it does not know fails.
func TestFetchGenerator(t *testing.T) {
	saved := cBinary
	t.Cleanup(func() { cBinary = saved })
	cBinary = binarySpec{Files: 3, MinSize: 4 << 10, MaxSize: 16 << 10}
	var total int64
	for _, n := range cBinary.sizes() {
		total += n
	}
	cache := t.TempDir()
	c := Corpus{ID: "C-BIN", Generator: "binary", Files: 3, Bytes: total}
	dir, err := fetch(c, cache)
	if err != nil {
		t.Fatal(err)
	}
	if files, size, err := countTree(dir); err != nil || files != 3 || size != total {
		t.Errorf("fetched %d files of %d bytes, %v; want 3 of %d", files, size, err, total)
	}
	if again, err := fetch(c, cache); err != nil || again != dir {
		t.Errorf("second fetch = %s, %v; want %s", again, err, dir)
	}
	bad := c
	bad.ID, bad.Bytes = "C-BIN-BAD", total+1
	if _, err := fetch(bad, cache); err == nil {
		t.Error("fetch with wrong counts: no error")
	}
	if _, err := fetch(Corpus{ID: "C-X", Generator: "nope", Files: 1, Bytes: 1}, cache); err == nil {
		t.Error("fetch of an unknown generator: no error")
	}
}

// repoCorpus returns corpus id of the repository's bench/corpora.toml.
func repoCorpus(t *testing.T, id string) Corpus {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "corpora.toml"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	list, err := parseCorpora(f)
	if err != nil {
		t.Fatal(err)
	}
	c, err := findCorpus(list, id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A generator corpus made by an older generator version is made again,
// even when its counts still match (review of T1.8.3, nit 5).
func TestFetchGeneratorVersion(t *testing.T) {
	savedSpec, savedVersion := cBinary, generatorVersion
	t.Cleanup(func() { cBinary, generatorVersion = savedSpec, savedVersion })
	cBinary = binarySpec{Files: 1, MinSize: 4 << 10, MaxSize: 4 << 10}
	cache := t.TempDir()
	c := Corpus{ID: "C-BIN", Generator: "binary", Files: 1, Bytes: 4 << 10}
	dir, err := fetch(c, cache)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "bin", "b000.dat")
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// Bytes as an older generator wrote them: the same size.
	if err := os.WriteFile(file, make([]byte, len(want)), 0o644); err != nil {
		t.Fatal(err)
	}
	generatorVersion++
	if _, err := fetch(c, cache); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, want) {
		t.Errorf("after a new generator version the corpus holds the old bytes (%v)", err)
	}
}
