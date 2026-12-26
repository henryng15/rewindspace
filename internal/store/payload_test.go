package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"
)

var (
	payloadKey = [MasterKeySize]byte{1, 2, 3}
	payloadWS  = [16]byte{4, 5, 6}
	payloadRow = EventRow{Seq: 7, Source: 2, AtMS: 1_700_000_000_000}
)

const payloadPlain = "export API_TOKEN=hunter2-hunter2-hunter2"

func newPayloadCipher(t *testing.T, key [MasterKeySize]byte, ws [16]byte) *PayloadCipher {
	t.Helper()
	c, err := NewPayloadCipher(key, ws)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func sealPayload(t *testing.T, c *PayloadCipher, plain string) []byte {
	t.Helper()
	sealed, err := c.Seal(payloadRow, []byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// P1-FR-82: what reaches the database files is not the plaintext.
func TestPayloadStoredEncrypted(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	meta, err := OpenMeta(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	c := newPayloadCipher(t, payloadKey, payloadWS)
	sealed := sealPayload(t, c, payloadPlain)
	if _, err := meta.db.ExecContext(ctx, "INSERT INTO events(seq, source, at_ms, payload) VALUES (?, ?, ?, ?)",
		payloadRow.Seq, payloadRow.Source, payloadRow.AtMS, sealed); err != nil {
		t.Fatal(err)
	}

	files, err := filepath.Glob(filepath.Join(dir, MetaFileName+"*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("database files %v: %v", files, err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte("hunter2")) {
			t.Errorf("%s holds the plaintext", filepath.Base(f))
		}
	}

	var stored []byte
	if err := meta.db.QueryRowContext(ctx, "SELECT payload FROM events").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	got, err := c.Open(payloadRow, stored)
	if err != nil || string(got) != payloadPlain {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

// The layout and the associated data of architecture section 4.2.
func TestPayloadFormat(t *testing.T) {
	sealed := sealPayload(t, newPayloadCipher(t, payloadKey, payloadWS), payloadPlain)
	const head = 1 + chacha20poly1305.NonceSizeX
	if len(sealed) != head+len(payloadPlain)+chacha20poly1305.Overhead || sealed[0] != 1 {
		t.Fatalf("sealed = %x", sealed)
	}
	ad := append([]byte("RWSE\x01"), payloadWS[:]...)
	for _, v := range []int64{payloadRow.Seq, payloadRow.Source, payloadRow.AtMS} {
		ad = binary.LittleEndian.AppendUint64(ad, uint64(v))
	}
	aead, err := chacha20poly1305.NewX(payloadKey[:])
	if err != nil {
		t.Fatal(err)
	}
	got, err := aead.Open(nil, sealed[1:head], sealed[head:], ad)
	if err != nil || string(got) != payloadPlain {
		t.Fatalf("decrypt by hand = %q, %v", got, err)
	}
}

func TestPayloadRoundTrip(t *testing.T) {
	c := newPayloadCipher(t, payloadKey, payloadWS)
	for _, plain := range []string{"", "x", payloadPlain} {
		got, err := c.Open(payloadRow, sealPayload(t, c, plain))
		if err != nil || string(got) != plain {
			t.Errorf("Open(Seal(%q)) = %q, %v", plain, got, err)
		}
	}
	a, b := sealPayload(t, c, payloadPlain), sealPayload(t, c, payloadPlain)
	if bytes.Equal(a[1:1+chacha20poly1305.NonceSizeX], b[1:1+chacha20poly1305.NonceSizeX]) {
		t.Error("the same nonce twice")
	}
}

func TestPayloadRejected(t *testing.T) {
	c := newPayloadCipher(t, payloadKey, payloadWS)
	sealed := sealPayload(t, c, payloadPlain)
	check := func(name string, c *PayloadCipher, row EventRow, payload []byte, want error) {
		t.Helper()
		got, err := c.Open(row, payload)
		if !errors.Is(err, want) || got != nil {
			t.Errorf("%s: Open = %q, %v, want %v", name, got, err, want)
		}
	}
	for i := range sealed {
		bad := bytes.Clone(sealed)
		bad[i] ^= 1
		want := ErrPayloadAuth
		if i == 0 {
			want = ErrPayloadMalformed
		}
		check("flipped byte", c, payloadRow, bad, want)
	}
	check("nil", c, payloadRow, nil, ErrPayloadMalformed)
	check("too short", c, payloadRow, sealed[:chacha20poly1305.NonceSizeX+chacha20poly1305.Overhead], ErrPayloadMalformed)
	check("truncated", c, payloadRow, sealed[:len(sealed)-1], ErrPayloadAuth)
	check("appended", c, payloadRow, append(bytes.Clone(sealed), 0), ErrPayloadAuth)
	check("other key", newPayloadCipher(t, [MasterKeySize]byte{9}, payloadWS), payloadRow, sealed, ErrPayloadAuth)
	check("other workspace", newPayloadCipher(t, payloadKey, [16]byte{9}), payloadRow, sealed, ErrPayloadAuth)
	for name, row := range map[string]EventRow{
		"other seq":    {payloadRow.Seq + 1, payloadRow.Source, payloadRow.AtMS},
		"other source": {payloadRow.Seq, payloadRow.Source + 1, payloadRow.AtMS},
		"other time":   {payloadRow.Seq, payloadRow.Source, payloadRow.AtMS + 1},
	} {
		check(name, c, row, sealed, ErrPayloadAuth)
	}
}
