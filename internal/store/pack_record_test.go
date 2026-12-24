package store

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/chacha20poly1305"
	"pgregory.net/rapid"
)

var update = flag.Bool("update", false, "rewrite the golden pack records in testdata")

// Fixed inputs for golden records and tamper tests. Never real keys.
var (
	testKey   = seqBytes(0x00, 32)
	testNonce = [24]byte(seqBytes(0x40, 24))
	testID    = [32]byte(seqBytes(0x80, 32))
	smallText = []byte("hello, rewindspace\n")
)

// tb is the part of testing.TB that *rapid.T also has.
type tb interface {
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

func helper(t tb) {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
}

func seqBytes(start byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = start + byte(i)
	}
	return b
}

// compressible returns n bytes of repetitive text.
func compressible(n int) []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "line %06d: the quick brown fox jumps over the lazy dog\n", i)
	}
	return b.Bytes()[:n]
}

// incompressible returns n deterministic pseudo-random bytes.
func incompressible(n int) []byte {
	b := make([]byte, n)
	src := rand.NewChaCha8([32]byte(seqBytes(0x11, 32)))
	_, _ = src.Read(b)
	return b
}

// sealRecord builds a record byte by byte from the layout in
// docs/02-architecture.md section 4.1, independently of the codec under
// test, so a drift in either one shows up.
func sealRecord(t testing.TB, key []byte, kind RecordKind, flags uint8, id [32]byte,
	plainLen uint64, storedLen uint32, nonce [24]byte, payload []byte) []byte {
	t.Helper()
	hdr := []byte("RWSR")
	hdr = append(hdr, 1, byte(kind))
	hdr = append(hdr, id[:]...)
	hdr = binary.LittleEndian.AppendUint64(hdr, plainLen)
	hdr = binary.LittleEndian.AppendUint32(hdr, storedLen)
	hdr = append(hdr, flags)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		t.Fatal(err)
	}
	ad := slices.Clone(hdr)
	rec := append(hdr, nonce[:]...)
	return aead.Seal(rec, nonce[:], payload, ad)
}

// refZstd compresses like the codec must: zstd level 3, one frame.
func refZstd(t testing.TB, plain []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(3)))
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(plain, nil)
}

func mustCodec(t testing.TB, key []byte) *RecordCodec {
	t.Helper()
	c, err := NewRecordCodec(key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// mustEncode encodes and checks the result is at least a minimal record,
// so tests can index into it.
func mustEncode(t tb, c *RecordCodec, kind RecordKind, id [32]byte, plain []byte) []byte {
	helper(t)
	rec, err := c.Encode(kind, id, plain)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if len(rec) < RecordHeaderSize+RecordTagSize {
		t.Fatalf("Encode returned %d bytes, shorter than an empty record (%d)", len(rec), RecordHeaderSize+RecordTagSize)
	}
	return rec
}

var recordErrors = []error{ErrRecordTruncated, ErrRecordMagic, ErrRecordVersion, ErrRecordMalformed, ErrRecordAuth}

// checkRejected fails unless err matches exactly one record error (want,
// if not nil) and no plaintext came back.
func checkRejected(t tb, err error, out []byte, want error) {
	helper(t)
	if err == nil {
		t.Fatalf("Decode accepted a bad record (%d bytes out)", len(out))
	}
	if out != nil {
		t.Fatalf("Decode returned %d bytes with error %v", len(out), err)
	}
	var matched []error
	for _, e := range recordErrors {
		if errors.Is(err, e) {
			matched = append(matched, e)
		}
	}
	if len(matched) != 1 {
		t.Fatalf("error %q matches %d record errors, want exactly 1", err, len(matched))
	}
	if want != nil && matched[0] != want {
		t.Fatalf("error %q, want %q", err, want)
	}
}

func TestRecordRoundTrip(t *testing.T) {
	c := mustCodec(t, testKey)
	cases := []struct {
		name     string
		kind     RecordKind
		plain    []byte
		wantZstd bool
	}{
		{"empty", KindBlob, []byte{}, false},
		{"small", KindBlob, smallText, false},
		{"small chunk", KindChunk, []byte("x"), false},
		{"compressible manifest", KindManifest, compressible(4096), true},
		{"large compressible", KindChunk, compressible(4 << 20), true},
		{"large incompressible", KindBlob, incompressible(1 << 20), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := mustEncode(t, c, tc.kind, testID, tc.plain)
			h, err := ParseRecordHeader(rec)
			if err != nil {
				t.Fatalf("ParseRecordHeader: %v", err)
			}
			if h.Size() != len(rec) {
				t.Fatalf("header size %d, record is %d bytes", h.Size(), len(rec))
			}
			if h.Kind != tc.kind || h.ObjectID != testID || h.PlainLen != uint64(len(tc.plain)) {
				t.Fatalf("header %+v does not match kind %d, id, plain_len %d", h, tc.kind, len(tc.plain))
			}
			if h.Flags&FlagEncrypted == 0 {
				t.Fatalf("flags %#x: encrypted flag missing", h.Flags)
			}
			if got := h.Flags&FlagZstd != 0; got != tc.wantZstd {
				t.Fatalf("zstd flag %v, want %v", got, tc.wantZstd)
			}
			if !tc.wantZstd && int(h.StoredLen) != len(tc.plain) {
				t.Fatalf("stored_len %d for an uncompressed %d-byte payload", h.StoredLen, len(tc.plain))
			}
			if tc.wantZstd && !worthCompressing(len(tc.plain), int(h.StoredLen)) {
				t.Fatalf("stored_len %d saves less than 5%% of %d", h.StoredLen, len(tc.plain))
			}
			h2, out, err := c.Decode(rec)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if h2 != h {
				t.Fatalf("Decode header %+v, ParseRecordHeader %+v", h2, h)
			}
			if !bytes.Equal(out, tc.plain) {
				t.Fatalf("decoded %d bytes, want the %d plaintext bytes", len(out), len(tc.plain))
			}
		})
	}
}

func TestRecordCompressionThreshold(t *testing.T) {
	cases := []struct {
		plain, comp int
		want        bool
	}{
		{100, 95, true},
		{100, 96, false},
		{20, 19, true},
		{20, 20, false},
		{1, 0, true},
		{0, 0, false},
		{math.MaxUint32, math.MaxUint32 / 20 * 19, true},
		{math.MaxUint32, math.MaxUint32 - 1, false},
	}
	for _, tc := range cases {
		if got := worthCompressing(tc.plain, tc.comp); got != tc.want {
			t.Errorf("worthCompressing(%d, %d) = %v, want %v", tc.plain, tc.comp, got, tc.want)
		}
	}
}

func TestRecordCiphertextHidesPlaintext(t *testing.T) {
	c := mustCodec(t, testKey)
	plain := []byte("secret token sk-test-0123456789 must not appear in the pack")
	rec := mustEncode(t, c, KindBlob, testID, plain)
	for _, part := range []string{"secret token", "sk-test-0123456789", "in the pack"} {
		if bytes.Contains(rec, []byte(part)) {
			t.Fatalf("record contains plaintext %q", part)
		}
	}
}

func TestRecordNoncesDiffer(t *testing.T) {
	c := mustCodec(t, testKey)
	a := mustEncode(t, c, KindBlob, testID, smallText)
	b := mustEncode(t, c, KindBlob, testID, smallText)
	ha, errA := ParseRecordHeader(a)
	hb, errB := ParseRecordHeader(b)
	if errA != nil || errB != nil {
		t.Fatalf("ParseRecordHeader: %v, %v", errA, errB)
	}
	if ha.Nonce == hb.Nonce || ha.Nonce == ([24]byte{}) {
		t.Fatalf("two encodes used nonce %x and %x, want two random nonces", ha.Nonce, hb.Nonce)
	}
}

func TestNewRecordCodecRejectsBadKeySize(t *testing.T) {
	for _, n := range []int{0, 16, 31, 33, 64} {
		if _, err := NewRecordCodec(make([]byte, n)); err == nil {
			t.Errorf("NewRecordCodec accepted a %d-byte key", n)
		}
	}
}

func TestRecordEncodeRejectsUnknownKind(t *testing.T) {
	c := mustCodec(t, testKey)
	for _, k := range []RecordKind{3, 0xff} {
		if rec, err := c.Encode(k, testID, smallText); err == nil {
			t.Errorf("Encode accepted kind %d (%d bytes)", k, len(rec))
		}
	}
}

// Header byte offsets from docs/02-architecture.md section 4.1.
const (
	offMagic     = 0
	offVersion   = 4
	offKind      = 5
	offObjectID  = 6
	offPlainLen  = 38
	offStoredLen = 46
	offFlags     = 50
	offNonce     = 51
)

func TestRecordTamperRegions(t *testing.T) {
	c := mustCodec(t, testKey)
	plainRec := mustEncode(t, c, KindBlob, testID, smallText)
	zstdRec := mustEncode(t, c, KindBlob, testID, compressible(4096))
	if zstdRec[offFlags]&FlagZstd == 0 {
		t.Fatal("compressible record is not compressed")
	}
	// A negative offset counts from the end of the record.
	cases := []struct {
		name string
		rec  []byte
		off  int
		mask byte
		want error
	}{
		{"magic first byte", plainRec, offMagic, 0x01, ErrRecordMagic},
		{"magic last byte", plainRec, offMagic + 3, 0x80, ErrRecordMagic},
		{"version 0", plainRec, offVersion, 0x01, ErrRecordVersion},
		{"version 3", plainRec, offVersion, 0x02, ErrRecordVersion},
		{"kind blob to chunk", plainRec, offKind, 0x01, ErrRecordAuth},
		{"kind unknown", plainRec, offKind, 0x80, ErrRecordMalformed},
		{"object id first byte", plainRec, offObjectID, 0x01, ErrRecordAuth},
		{"object id last byte", plainRec, offObjectID + 31, 0x80, ErrRecordAuth},
		{"plain_len differs from stored_len", plainRec, offPlainLen, 0x01, ErrRecordMalformed},
		{"plain_len of compressed record", zstdRec, offPlainLen, 0x01, ErrRecordAuth},
		{"plain_len below the cap", zstdRec, offPlainLen + 3, 0x01, ErrRecordAuth},
		{"plain_len above the cap", zstdRec, offPlainLen + 7, 0x80, ErrRecordMalformed},
		{"stored_len differs from plain_len", plainRec, offStoredLen, 0x01, ErrRecordMalformed},
		{"stored_len past the end", zstdRec, offStoredLen + 3, 0x80, ErrRecordTruncated},
		{"stored_len just past the end", zstdRec, offStoredLen + 1, 0x80, ErrRecordTruncated},
		{"zstd flag set", plainRec, offFlags, FlagZstd, ErrRecordAuth},
		{"zstd flag cleared", zstdRec, offFlags, FlagZstd, ErrRecordMalformed},
		{"encrypted flag cleared", plainRec, offFlags, FlagEncrypted, ErrRecordMalformed},
		{"unknown flag", plainRec, offFlags, 0x80, ErrRecordMalformed},
		{"nonce first byte", plainRec, offNonce, 0x01, ErrRecordAuth},
		{"nonce last byte", plainRec, offNonce + 23, 0x80, ErrRecordAuth},
		{"ciphertext first byte", plainRec, RecordHeaderSize, 0x01, ErrRecordAuth},
		{"ciphertext last byte", plainRec, -RecordTagSize - 1, 0x80, ErrRecordAuth},
		{"compressed ciphertext", zstdRec, RecordHeaderSize + 5, 0x01, ErrRecordAuth},
		{"tag first byte", plainRec, -RecordTagSize, 0x01, ErrRecordAuth},
		{"tag last byte", plainRec, -1, 0x80, ErrRecordAuth},
		{"compressed tag", zstdRec, -1, 0x01, ErrRecordAuth},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := slices.Clone(tc.rec)
			off := tc.off
			if off < 0 {
				off += len(rec)
			}
			rec[off] ^= tc.mask
			_, out, err := c.Decode(rec)
			checkRejected(t, err, out, tc.want)
		})
	}

	// Length changes that keep the record self-consistent are caught by the
	// AEAD, because the lengths are associated data.
	t.Run("stored_len shorter than the record", func(t *testing.T) {
		rec := slices.Clone(zstdRec)
		n := binary.LittleEndian.Uint32(rec[offStoredLen:])
		binary.LittleEndian.PutUint32(rec[offStoredLen:], n-1)
		_, out, err := c.Decode(rec)
		checkRejected(t, err, out, ErrRecordMalformed)
	})
	t.Run("stored_len and record shortened together", func(t *testing.T) {
		rec := slices.Clone(zstdRec)
		n := binary.LittleEndian.Uint32(rec[offStoredLen:])
		binary.LittleEndian.PutUint32(rec[offStoredLen:], n-1)
		_, out, err := c.Decode(rec[:len(rec)-1])
		checkRejected(t, err, out, ErrRecordAuth)
	})
	t.Run("plain_len and stored_len shortened together", func(t *testing.T) {
		rec := slices.Clone(plainRec)
		binary.LittleEndian.PutUint64(rec[offPlainLen:], uint64(len(smallText)-1))
		binary.LittleEndian.PutUint32(rec[offStoredLen:], uint32(len(smallText)-1))
		_, out, err := c.Decode(rec[:len(rec)-1])
		checkRejected(t, err, out, ErrRecordAuth)
	})
}

func TestRecordRejectsEveryByteFlip(t *testing.T) {
	c := mustCodec(t, testKey)
	recs := map[string][]byte{
		"empty":      mustEncode(t, c, KindBlob, testID, nil),
		"small":      mustEncode(t, c, KindChunk, testID, smallText),
		"compressed": mustEncode(t, c, KindManifest, testID, compressible(4096)),
	}
	for name, orig := range recs {
		t.Run(name, func(t *testing.T) {
			for off := range orig {
				for _, mask := range []byte{0x01, 0x80, 0xff} {
					rec := slices.Clone(orig)
					rec[off] ^= mask
					_, out, err := c.Decode(rec)
					if err == nil {
						t.Fatalf("flip %#x at offset %d accepted", mask, off)
					}
					checkRejected(t, err, out, nil)
				}
			}
		})
	}
}

func TestRecordTruncation(t *testing.T) {
	c := mustCodec(t, testKey)
	for name, orig := range map[string][]byte{
		"small":      mustEncode(t, c, KindBlob, testID, smallText),
		"compressed": mustEncode(t, c, KindBlob, testID, compressible(4096)),
	} {
		t.Run(name, func(t *testing.T) {
			for n := range len(orig) {
				_, out, err := c.Decode(orig[:n])
				if err == nil {
					t.Fatalf("prefix of %d bytes accepted", n)
				}
				checkRejected(t, err, out, ErrRecordTruncated)
				if _, err := ParseRecordHeader(orig[:min(n, RecordHeaderSize-1)]); !errors.Is(err, ErrRecordTruncated) {
					t.Fatalf("ParseRecordHeader on %d bytes: %v, want truncated", min(n, RecordHeaderSize-1), err)
				}
			}
			_, out, err := c.Decode(append(slices.Clone(orig), 0))
			checkRejected(t, err, out, ErrRecordMalformed)
		})
	}
}

func TestRecordWrongKey(t *testing.T) {
	c := mustCodec(t, testKey)
	other := mustCodec(t, seqBytes(0xa0, 32))
	for name, rec := range map[string][]byte{
		"small":      mustEncode(t, c, KindBlob, testID, smallText),
		"compressed": mustEncode(t, c, KindBlob, testID, compressible(4096)),
	} {
		t.Run(name, func(t *testing.T) {
			_, out, err := other.Decode(rec)
			checkRejected(t, err, out, ErrRecordAuth)
		})
	}
}

// An authentic record whose zstd payload expands past plain_len must not
// make Decode allocate or decode more than plain_len bytes.
func TestRecordDecompressionBombBounded(t *testing.T) {
	c := mustCodec(t, testKey)
	// Warm up the shared zstd decoder so its own buffers are not counted.
	if _, _, err := c.Decode(mustEncode(t, c, KindBlob, testID, compressible(4096))); err != nil {
		t.Fatalf("warm-up Decode: %v", err)
	}

	bomb := make([]byte, 32<<20)
	payloads := map[string][]byte{
		"frame declares its size": refZstd(t, bomb),
		"frame without size":      streamZstd(t, bomb),
	}
	for name, p := range payloads {
		var zh zstd.Header
		if err := zh.Decode(p); err != nil {
			t.Fatal(err)
		}
		if zh.HasFCS != (name == "frame declares its size") {
			t.Fatalf("%s: HasFCS %v", name, zh.HasFCS)
		}
	}

	const declared = 1024
	for name, p := range payloads {
		t.Run(name, func(t *testing.T) {
			rec := sealRecord(t, testKey, KindBlob, FlagZstd|FlagEncrypted, testID, declared, uint32(len(p)), testNonce, p)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			_, out, err := c.Decode(rec)
			runtime.ReadMemStats(&after)
			checkRejected(t, err, out, ErrRecordMalformed)
			if grew := after.TotalAlloc - before.TotalAlloc; grew > 4<<20 {
				t.Fatalf("Decode allocated %d bytes for a record declaring %d plain bytes", grew, declared)
			}
		})
	}

	t.Run("plain_len larger than the content", func(t *testing.T) {
		plain := compressible(4096)
		for name, p := range map[string][]byte{"sized": refZstd(t, plain), "unsized": streamZstd(t, plain)} {
			rec := sealRecord(t, testKey, KindBlob, FlagZstd|FlagEncrypted, testID, 8192, uint32(len(p)), testNonce, p)
			_, out, err := c.Decode(rec)
			if err == nil {
				t.Fatalf("%s: accepted %d bytes for plain_len 8192", name, len(out))
			}
			checkRejected(t, err, out, ErrRecordMalformed)
		}
	})
	t.Run("authentic payload that is not zstd", func(t *testing.T) {
		p := []byte("this is not a zstd frame at all")
		rec := sealRecord(t, testKey, KindBlob, FlagZstd|FlagEncrypted, testID, 64, uint32(len(p)), testNonce, p)
		_, out, err := c.Decode(rec)
		checkRejected(t, err, out, ErrRecordMalformed)
	})
}

// streamZstd compresses through the streaming writer, whose frame header
// carries no content size.
func streamZstd(t testing.TB, plain []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := zstd.NewWriter(&b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Golden records pin format version 1. The uncompressed one is compared
// byte for byte with sealRecord; the compressed one must keep decoding even
// if a zstd upgrade changes how new records compress.
var goldens = []struct {
	file  string
	kind  RecordKind
	plain []byte
	zstd  bool
}{
	{"pack_record_v1_blob.hex", KindBlob, smallText, false},
	{"pack_record_v1_manifest_zstd.hex", KindManifest, compressible(4096), true},
}

func goldenReference(t testing.TB, kind RecordKind, plain []byte, compressed bool) []byte {
	t.Helper()
	payload, flags := plain, FlagEncrypted
	if compressed {
		payload, flags = refZstd(t, plain), FlagEncrypted|FlagZstd
	}
	return sealRecord(t, testKey, kind, flags, testID, uint64(len(plain)), uint32(len(payload)), testNonce, payload)
}

func TestRecordGolden(t *testing.T) {
	c := mustCodec(t, testKey)
	for _, g := range goldens {
		t.Run(g.file, func(t *testing.T) {
			path := filepath.Join("testdata", g.file)
			ref := goldenReference(t, g.kind, g.plain, g.zstd)
			if *update {
				writeHex(t, path, ref)
			}
			want := readHex(t, path)
			if !g.zstd && !bytes.Equal(want, ref) {
				t.Fatalf("%s differs from the layout in docs/02-architecture.md", path)
			}

			h, err := ParseRecordHeader(want)
			if err != nil {
				t.Fatalf("ParseRecordHeader: %v", err)
			}
			wantFlags := FlagEncrypted
			if g.zstd {
				wantFlags |= FlagZstd
			}
			if h.Kind != g.kind || h.ObjectID != testID || h.PlainLen != uint64(len(g.plain)) ||
				h.Flags != wantFlags || h.Nonce != testNonce || h.Size() != len(want) {
				t.Fatalf("golden header %+v", h)
			}
			_, out, err := c.Decode(want)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if !bytes.Equal(out, g.plain) {
				t.Fatal("golden record decodes to other bytes")
			}

			got, err := c.encode(g.kind, testID, g.plain, testNonce)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if !bytes.Equal(got, ref) {
				t.Fatalf("encode with a fixed nonce:\n got %x\nwant %x", got, ref)
			}
		})
	}
}

func writeHex(t testing.TB, path string, b []byte) {
	t.Helper()
	s := hex.EncodeToString(b)
	var out strings.Builder
	for len(s) > 64 {
		out.WriteString(s[:64] + "\n")
		s = s[64:]
	}
	out.WriteString(s + "\n")
	if err := os.WriteFile(path, []byte(out.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readHex(t testing.TB, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := hex.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return b
}

func genPlaintext() *rapid.Generator[[]byte] {
	return rapid.OneOf(
		rapid.SliceOfN(rapid.Byte(), 0, 4096),
		rapid.Custom(func(t *rapid.T) []byte {
			unit := rapid.SliceOfN(rapid.Byte(), 1, 16).Draw(t, "unit")
			return bytes.Repeat(unit, rapid.IntRange(0, 2048).Draw(t, "repeat"))
		}),
	)
}

func TestRecordProperty(t *testing.T) {
	c := mustCodec(t, testKey)
	rapid.Check(t, func(t *rapid.T) {
		kind := RecordKind(rapid.IntRange(0, 2).Draw(t, "kind"))
		id := [32]byte(rapid.SliceOfN(rapid.Byte(), 32, 32).Draw(t, "id"))
		plain := genPlaintext().Draw(t, "plain")

		rec := mustEncode(t, c, kind, id, plain)
		h, out, err := c.Decode(rec)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if h.Kind != kind || h.ObjectID != id || !bytes.Equal(out, plain) {
			t.Fatalf("round trip changed the record: header %+v, %d of %d bytes", h, len(out), len(plain))
		}

		mutated := slices.Clone(rec)
		off := rapid.IntRange(0, len(rec)-1).Draw(t, "offset")
		mutated[off] ^= rapid.ByteRange(1, 0xff).Draw(t, "mask")
		_, out, err = c.Decode(mutated)
		checkRejected(t, err, out, nil)

		cut := rapid.IntRange(0, len(rec)-1).Draw(t, "cut")
		_, out, err = c.Decode(rec[:cut])
		checkRejected(t, err, out, ErrRecordTruncated)
	})
}

func TestRecordConcurrentUse(t *testing.T) {
	c := mustCodec(t, testKey)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 20 {
				plain := compressible(100 + 997*g + 31*i)
				if (g+i)%2 == 1 {
					plain = incompressible(100 + 997*g + 31*i)
				}
				rec, err := c.Encode(KindBlob, testID, plain)
				if err != nil {
					t.Errorf("Encode: %v", err)
					return
				}
				_, out, err := c.Decode(rec)
				if err != nil || !bytes.Equal(out, plain) {
					t.Errorf("goroutine %d round %d: err %v, equal %v", g, i, err, bytes.Equal(out, plain))
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestRecordDecodeRejectsSecondZstdFrame: a compressed payload is exactly
// one zstd frame (docs/02-architecture.md section 4.1), even when the
// extra frames add up to plain_len (PR #18 review).
func TestRecordDecodeRejectsSecondZstdFrame(t *testing.T) {
	c := mustCodec(t, testKey)
	a := compressible(4096)
	skippable := []byte{0x50, 0x2a, 0x4d, 0x18, 4, 0, 0, 0, 1, 2, 3, 4}
	cases := map[string]struct {
		payload  []byte
		plainLen uint64
	}{
		"two frames":                 {append(refZstd(t, a), refZstd(t, a)...), 2 * uint64(len(a))},
		"empty second frame":         {append(refZstd(t, a), refZstd(t, nil)...), uint64(len(a))},
		"trailing skippable frame":   {append(refZstd(t, a), skippable...), uint64(len(a))},
		"leading skippable frame":    {append(bytes.Clone(skippable), refZstd(t, a)...), uint64(len(a))},
		"trailing byte":              {append(refZstd(t, a), 0), uint64(len(a))},
		"streamed frame, then frame": {append(streamZstd(t, a), refZstd(t, nil)...), uint64(len(a))},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := sealRecord(t, testKey, KindBlob, FlagZstd|FlagEncrypted, testID, tc.plainLen, uint32(len(tc.payload)), testNonce, tc.payload)
			_, out, err := c.Decode(rec)
			checkRejected(t, err, out, ErrRecordMalformed)
		})
	}
	for name, p := range map[string][]byte{"sized frame": refZstd(t, a), "streamed frame": streamZstd(t, a)} {
		rec := sealRecord(t, testKey, KindBlob, FlagZstd|FlagEncrypted, testID, uint64(len(a)), uint32(len(p)), testNonce, p)
		if _, out, err := c.Decode(rec); err != nil || !bytes.Equal(out, a) {
			t.Fatalf("%s: one frame rejected: %v", name, err)
		}
	}
}
