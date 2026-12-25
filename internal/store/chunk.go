package store

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/zeebo/blake3"
)

// FastCDC parameters (docs/02-architecture.md section 4.1.2). They and
// the gear table fix every chunk boundary, so they never change: another
// value would cut the same content into other chunks and lose the dedup
// with everything stored before.
const (
	// chunkThreshold: content of at least this many bytes is chunked
	// (P1-FR-35); shorter content is one blob record.
	chunkThreshold = 1 << 20
	chunkMin       = 256 << 10 // no cut point before this many bytes
	chunkAvg       = 1 << 20   // the normal size: the harder mask applies before it
	chunkMax       = 4 << 20   // a chunk is cut here at the latest

	// Normalized chunking, level 2: 2 more mask bits than log2(chunkAvg)
	// before chunkAvg, 2 fewer after it. The masks take the top bits of
	// the gear hash, which depend on the last 64 bytes; the low bits depend
	// on only the last few.
	maskS uint64 = (1<<22 - 1) << (64 - 22)
	maskL uint64 = (1<<18 - 1) << (64 - 18)

	// gearSeed is hashed (unkeyed BLAKE3, extended output) into the gear
	// table: entry i is the little-endian uint64 at bytes 8i to 8i+7.
	gearSeed = "rewindspace fastcdc gear v1"
)

// gear is the FastCDC gear table, derived from gearSeed.
var gear = func() (g [256]uint64) {
	h := blake3.New()
	h.WriteString(gearSeed)
	var b [256 * 8]byte
	if _, err := h.Digest().Read(b[:]); err != nil {
		panic(err) // the extended output of a hash never fails
	}
	for i := range g {
		g[i] = binary.LittleEndian.Uint64(b[8*i:])
	}
	return g
}()

// fastcdcCut returns the length of the first chunk of src (FastCDC with
// cut-point skipping and normalized chunking).
func fastcdcCut(src []byte) int {
	n := len(src)
	if n <= chunkMin {
		return n
	}
	n = min(n, chunkMax)
	normal := min(n, chunkAvg)
	var fp uint64
	i := chunkMin
	for ; i < normal; i++ {
		fp = fp<<1 + gear[src[i]]
		if fp&maskS == 0 {
			return i + 1
		}
	}
	for ; i < n; i++ {
		fp = fp<<1 + gear[src[i]]
		if fp&maskL == 0 {
			return i + 1
		}
	}
	return n
}

// chunkEnds cuts content into chunks and returns the end offset of each.
func chunkEnds(content []byte) []int {
	var ends []int
	for off := 0; off < len(content); {
		off += fastcdcCut(content[off:])
		ends = append(ends, off)
	}
	return ends
}

// A manifest record's plaintext lists the chunks of one object in order:
// chunk_id (32 bytes) | chunk_len (u32, little-endian), back to back.
const manifestEntrySize = 32 + 4

type manifestEntry struct {
	id  [32]byte
	len int
}

func encodeManifest(entries []manifestEntry) []byte {
	b := make([]byte, 0, len(entries)*manifestEntrySize)
	for _, e := range entries {
		b = append(b, e.id[:]...)
		b = binary.LittleEndian.AppendUint32(b, uint32(e.len))
	}
	return b
}

// decodeManifest parses a manifest plaintext. A manifest lists at least
// two chunks, none empty and none longer than chunkMax: content that is
// one chunk is stored as a blob, and FastCDC cuts at chunkMax at the
// latest.
func decodeManifest(b []byte) ([]manifestEntry, error) {
	if len(b)%manifestEntrySize != 0 || len(b) < 2*manifestEntrySize {
		return nil, fmt.Errorf("manifest of %d bytes", len(b))
	}
	entries := make([]manifestEntry, len(b)/manifestEntrySize)
	for i := range entries {
		e := b[i*manifestEntrySize:]
		entries[i] = manifestEntry{id: [32]byte(e[:32]), len: int(binary.LittleEndian.Uint32(e[32:]))}
		if entries[i].len == 0 || entries[i].len > chunkMax {
			return nil, fmt.Errorf("manifest chunk %d has %d bytes", i, entries[i].len)
		}
	}
	return entries, nil
}

// chunkRecords returns the records that store content, whose id is new:
// the chunks that FastCDC cuts it into, except those already stored (as a
// blob or a chunk, or in b), plus a manifest, and the manifest's entries.
// Content that is one chunk is one blob record, since a one-chunk
// manifest would share its chunk's id.
//
// A chunk is never equal to the content of a manifest: cutting starts
// afresh at each chunk boundary, so content that FastCDC cuts into
// several chunks is cut at the same points inside any larger content.
// The caller holds s.mu.
func (s *ObjectStore) chunkRecords(ctx context.Context, b *batch, id [32]byte, content []byte) ([]newRecord, []manifestEntry, error) {
	ends := chunkEnds(content)
	if len(ends) < 2 {
		return []newRecord{{id: id, kind: KindBlob, plain: content}}, nil, nil
	}
	entries := make([]manifestEntry, len(ends))
	var recs []newRecord
	seen := map[[32]byte]bool{}
	start := 0
	for i, end := range ends {
		c := content[start:end]
		start = end
		cid := s.objectID(c)
		entries[i] = manifestEntry{id: cid, len: len(c)}
		if seen[cid] || b.ids[cid] {
			continue
		}
		seen[cid] = true
		known, corrupt, err := s.lookup(ctx, cid)
		if err != nil {
			return nil, nil, err
		}
		if !known || corrupt {
			recs = append(recs, newRecord{id: cid, kind: KindChunk, plain: c, replace: corrupt})
		}
	}
	recs = append(recs, newRecord{id: id, kind: KindManifest, plain: encodeManifest(entries), objLen: int64(len(content))})
	return recs, entries, nil
}

// getManifest reassembles object id from the manifest plaintext m and
// checks the result against the id. plainLen is the objects row's length
// of the whole content.
func (s *ObjectStore) getManifest(ctx context.Context, id [32]byte, plainLen int64, m []byte) ([]byte, error) {
	corrupt := func(format string, args ...any) error {
		return fmt.Errorf("%w: object %x: %s", ErrObjectCorrupt, id, fmt.Sprintf(format, args...))
	}
	entries, err := decodeManifest(m)
	if err != nil {
		return nil, corrupt("%v", err)
	}
	var total int64
	for _, e := range entries {
		total += int64(e.len)
	}
	if total != plainLen {
		return nil, corrupt("manifest chunks hold %d bytes, objects row says %d", total, plainLen)
	}
	out := make([]byte, 0, total)
	for i, e := range entries {
		c, err := s.get(ctx, e.id, true)
		if errors.Is(err, ErrObjectNotFound) {
			// A known id with a missing chunk is damaged, not unknown: it
			// must not match ErrObjectNotFound.
			return nil, corrupt("chunk %d: %v", i, err)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: object %x: chunk %d: %w", ErrObjectCorrupt, id, i, err)
		}
		if len(c) != e.len {
			return nil, corrupt("chunk %d has %d bytes, manifest says %d", i, len(c), e.len)
		}
		out = append(out, c...)
	}
	if s.objectID(out) != id {
		return nil, corrupt("reassembled content does not hash to the id")
	}
	return out, nil
}
