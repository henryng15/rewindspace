package store

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// TestZstdCodecMemory is T1.5.11 (1) and (2): the encoder has a window of
// at most 4 MiB, the codec concurrency is 2, and the encoder keeps little
// memory once it has compressed chunks of 4 MiB.
func TestZstdCodecMemory(t *testing.T) {
	if codecConcurrency != 2 {
		t.Errorf("codecConcurrency = %d, want 2", codecConcurrency)
	}
	chunk := compressible(chunkMax)
	enc, err := newZstdEncoder()
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	var h zstd.Header
	if err := h.Decode(enc.EncodeAll(compressible(chunkMax+1<<20), nil)); err != nil {
		t.Fatal(err)
	}
	window := h.WindowSize
	if h.SingleSegment { // the window is the whole content
		window = h.FrameContentSize
	}
	if window > 4<<20 {
		t.Errorf("window %d bytes, want at most 4 MiB", window)
	}

	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	before := heap()
	enc2, err := newZstdEncoder()
	if err != nil {
		t.Fatal(err)
	}
	defer enc2.Close()
	dst := make([]byte, 0, 2*chunkMax)
	before += int64(cap(dst))
	for range 4 { // one after the other, so every encoder of the pool works
		enc2.EncodeAll(chunk, dst)
	}
	kept := heap() - before
	runtime.KeepAlive(chunk)
	runtime.KeepAlive(dst)
	runtime.KeepAlive(enc2)
	t.Logf("kept %.1f MiB", float64(kept)/(1<<20))
	if kept > 12<<20 {
		t.Errorf("the encoder keeps %.1f MiB after 4 MiB chunks, want at most 12 MiB", float64(kept)/(1<<20))
	}
}

// TestDecodeEightMiBWindow: packs written before T1.5.11 have frames with
// a window of 8 MiB, which still decode.
func TestDecodeEightMiBWindow(t *testing.T) {
	plain := compressible(9 << 20)
	var b bytes.Buffer
	w, err := zstd.NewWriter(&b, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(3)), zstd.WithWindowSize(8<<20))
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range bytes.Lines(plain) {
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var h zstd.Header
	if err := h.Decode(b.Bytes()); err != nil {
		t.Fatal(err)
	}
	if h.WindowSize != 8<<20 {
		t.Fatalf("window %d bytes, want 8 MiB", h.WindowSize)
	}
	id := [32]byte{1}
	rec := sealRecord(t, testKey, KindManifest, FlagEncrypted|FlagZstd, id,
		uint64(len(plain)), uint32(b.Len()), testNonce, b.Bytes())
	_, got, err := mustCodec(t, testKey).Decode(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Error("decoded content differs")
	}
}
