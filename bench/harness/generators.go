package main

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"
)

// rng is a xorshift64 generator. The generated corpora and the churn
// workload take their numbers from it, not from math/rand, whose output
// may change between Go releases, so the same spec always gives the same
// names, sizes and bytes.
type rng uint64

func (x *rng) next() uint64 {
	if *x == 0 {
		*x = 0x9e3779b97f4a7c15 // xorshift never leaves 0
	}
	*x ^= *x << 13
	*x ^= *x >> 7
	*x ^= *x << 17
	return uint64(*x)
}

// fill fills b from x: random bytes, or, when compressible, bytes of a
// 16 letter alphabet (4 bits of entropy each, about half of them saved by
// compression).
func fill(b []byte, x *rng, compressible bool) {
	var word [8]byte
	for i := 0; i < len(b); i += 8 {
		binary.LittleEndian.PutUint64(word[:], x.next())
		n := copy(b[i:], word[:])
		if compressible {
			for j := i; j < i+n; j++ {
				b[j] = 'a' + b[j]&15
			}
		}
	}
}

// binarySpec is the C-BINARY corpus of engineering standards section 3.2:
// Files files under bin/, of MinSize to MaxSize bytes, log-uniform, each a
// multiple of 4 KiB; the even ones compressible, the odd ones random.
type binarySpec struct {
	Files            int
	MinSize, MaxSize int64
}

// cBinary is the spec of C-BINARY: 200 files of 1 to 100 MiB, 4.3 GiB
// (the "about 5 GiB" of section 3.2).
var cBinary = binarySpec{Files: 200, MinSize: 1 << 20, MaxSize: 100 << 20}

// sizes returns the size of each file of s.
func (s binarySpec) sizes() []int64 {
	x := rng(0xb1a2c3d4e5f60718)
	ratio := float64(s.MaxSize) / float64(s.MinSize)
	sizes := make([]int64, s.Files)
	for i := range sizes {
		u := float64(x.next()>>11) / (1 << 53) // [0, 1)
		n := int64(math.Round(float64(s.MinSize)*math.Pow(ratio, u)/4096)) * 4096
		sizes[i] = min(max(n, s.MinSize), s.MaxSize)
	}
	return sizes
}

// generateBinary writes the files of s under dir/bin.
func generateBinary(dir string, s binarySpec) error {
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	for i, size := range s.sizes() {
		x := rng(uint64(i+1) * 0x9e3779b97f4a7c15)
		f, err := os.Create(filepath.Join(dir, "bin", fmt.Sprintf("b%03d.dat", i)))
		if err != nil {
			return err
		}
		for left := size; left > 0; {
			b := buf[:min(left, int64(len(buf)))]
			fill(b, &x, i%2 == 0)
			if _, err := f.Write(b); err != nil {
				f.Close()
				return err
			}
			left -= int64(len(b))
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

// churnSpec is the C-CHURN workload of engineering standards section 3.2:
// Files files under churn/, rewritten at Rate writes per second for
// Duration, each write of MinSize to MaxSize random bytes (uniform), a
// file rewritten no sooner than MinGap after its last write (P1-NFR-04).
// The odd files are saved atomically (a temp file renamed over them),
// the even ones written in place. Seed picks the numbers.
type churnSpec struct {
	Files            int
	MinSize, MaxSize int64
	Rate             int
	Duration         time.Duration
	MinGap           time.Duration
	Seed             uint64
}

// cChurn is the spec of C-CHURN (P1-NFR-03, P1-NFR-04, P1-NFR-08): 100
// changes/s of 4 KiB to 1 MiB over 100 files for 50 s, each file
// rewritten no faster than every 500 ms.
var cChurn = churnSpec{Files: 100, MinSize: 4 << 10, MaxSize: 1 << 20, Rate: 100,
	Duration: 50 * time.Second, MinGap: 500 * time.Millisecond, Seed: 0x2545f4914f6cdd1d}

// generateChurnSeed writes the first content of each file of s, the
// corpus that the workload rewrites, under dir/churn.
func generateChurnSeed(dir string, s churnSpec) error {
	if err := os.MkdirAll(filepath.Join(dir, "churn"), 0o755); err != nil {
		return err
	}
	x := rng(s.Seed ^ 0x5eed)
	for i := range s.Files {
		b := make([]byte, s.size(&x))
		fill(b, &x, false)
		if err := os.WriteFile(filepath.Join(dir, churnPath(i)), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// size draws the size of one write of s from x, uniform.
func (s churnSpec) size(x *rng) int64 {
	return s.MinSize + int64(x.next()%uint64(s.MaxSize-s.MinSize+1))
}

// generatorVersion goes into the fetch stamp of a generator corpus. Raise
// it with any change to the bytes a generator writes, so a corpus
// generated before is made again, not reused from the cache.
var generatorVersion = 1

// generateCorpus writes generator corpus c into dir.
func generateCorpus(c Corpus, dir string) error {
	switch c.Generator {
	case "binary":
		return generateBinary(dir, cBinary)
	case "churn":
		return generateChurnSeed(dir, cChurn)
	}
	return fmt.Errorf("corpus %s: unknown generator %q", c.ID, c.Generator)
}
