package store

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

// The CBOR of architecture section 4.2: a definite map of text keys in the
// order of its table, each value text or an integer in its shortest form.
func TestEventDataCBOR(t *testing.T) {
	tests := []struct {
		name string
		data EventData
		hex  string
	}{
		{"empty", EventData{}, "a0"},
		{"editor", EventData{Path: "a.go"}, "a1" + "6470617468" + "64612e676f"},
		{"terminal start", EventData{CommandID: "c1", Line: "ls", Cwd: ".", StartMS: 1766677201000},
			"a4" + "626964" + "626331" + "646c696e65" + "626c73" + "63637764" + "612e" +
				"6873746172745f6d73" + "1b0000019b562ac068"},
		{"terminal end", EventData{CommandID: "c1", StartMS: 23, EndMS: 24, ExitCode: ptr[int64](-1)},
			"a4" + "626964" + "626331" + "6873746172745f6d73" + "17" + "66656e645f6d73" + "1818" +
				"69657869745f636f6465" + "20"},
		{"exit code 0 is written", EventData{CommandID: "c1", StartMS: 1, EndMS: 2, ExitCode: ptr[int64](0)},
			"a4" + "626964" + "626331" + "6873746172745f6d73" + "01" + "66656e645f6d73" + "02" + "69657869745f636f6465" + "00"},
		{"git", EventData{Repo: ".", Branch: "main", Commit: "ab"},
			"a3" + "647265706f" + "612e" + "666272616e6368" + "646d61696e" + "66636f6d6d6974" + "626162"},
		{"git op", EventData{FirstMS: 256, LastMS: 65536, Label: "commit: x"},
			"a3" + "686669727374" + "5f6d73" + "190100" + "676c6173745f6d73" + "1a00010000" + "656c6162656c" + "69636f6d6d69743a2078"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := encodeEventData(tt.data)
			if h := hex.EncodeToString(got); h != tt.hex {
				t.Fatalf("encode = %s, want %s", h, tt.hex)
			}
			back, err := decodeEventData(got)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back, tt.data) {
				t.Fatalf("decode = %+v, want %+v", back, tt.data)
			}
		})
	}
}

func TestEventDataRoundTrip(t *testing.T) {
	for _, d := range []EventData{
		{Path: "src/é/main.go"},
		{CommandID: "x-1", Line: "echo \"a\"\nb", Cwd: "sub/dir", StartMS: math.MaxInt64, EndMS: math.MaxInt64, ExitCode: ptr[int64](math.MinInt64)},
		{CommandID: "x-2", StartMS: 1, EndMS: 1, ExitCode: ptr[int64](math.MaxInt64)},
		{CommandID: "x-3", Line: strings.Repeat("y", 70000), StartMS: 255, EndMS: 65535, ExitCode: ptr[int64](-25)},
		{Repo: "", Branch: "feature/x", Commit: strings.Repeat("f", 40)},
		{FirstMS: 1, LastMS: 4294967296, Label: "checkout: moving from main to fix"},
	} {
		got, err := decodeEventData(encodeEventData(d))
		if err != nil {
			t.Fatalf("%+v: %v", d, err)
		}
		if !reflect.DeepEqual(got, d) {
			t.Fatalf("round trip = %+v, want %+v", got, d)
		}
	}
}

// A reader ignores keys it does not know and rejects anything outside the
// subset: it never guesses.
func TestEventDataDecode(t *testing.T) {
	unknown, err := decodeEventData(mustHex(t, "a2"+"6470617468"+"6161"+"636e6577"+"03"))
	if err != nil || unknown != (EventData{Path: "a"}) {
		t.Fatalf("unknown key: %+v, %v", unknown, err)
	}
	// Integers and lengths in a longer form than needed are still read.
	long, err := decodeEventData(mustHex(t, "b801"+"780470617468"+"7801"+"61"))
	if err != nil || long != (EventData{Path: "a"}) {
		t.Fatalf("long forms: %+v, %v", long, err)
	}

	bad := map[string]string{
		"nothing":              "",
		"not a map":            "6470617468",
		"indefinite map":       "bf6470617468616aff",
		"reserved length":      "bc",
		"truncated key":        "a16470",
		"truncated value":      "a16470617468",
		"truncated text":       "a164706174686461",
		"truncated integer":    "a1" + "6873746172745f6d73" + "1a0001",
		"trailing byte":        "a000",
		"integer key":          "a10101",
		"nested map":           "a1" + "6470617468" + "a0",
		"array value":          "a1" + "6470617468" + "80",
		"byte string":          "a1" + "6470617468" + "4161",
		"float":                "a1" + "6873746172745f6d73" + "f93c00",
		"tag":                  "a1" + "6873746172745f6d73" + "c001",
		"true":                 "a1" + "636e6577" + "f5",
		"text for an integer":  "a1" + "6873746172745f6d73" + "6131",
		"integer for a text":   "a1" + "6470617468" + "01",
		"duplicate key":        "a2" + "6470617468" + "6161" + "6470617468" + "6162",
		"invalid UTF-8":        "a1" + "6470617468" + "62c328",
		"invalid UTF-8 key":    "a1" + "62c328" + "01",
		"uint over int64":      "a1" + "6873746172745f6d73" + "1b8000000000000000",
		"negative under int64": "a1" + "69657869745f636f6465" + "3b8000000000000000",
		"text longer than all": "a1" + "6470617468" + "7b7fffffffffffffff",
		"map longer than all":  "bb7fffffffffffffff",
	}
	for name, h := range bad {
		t.Run(name, func(t *testing.T) {
			got, err := decodeEventData(mustHex(t, h))
			if !errors.Is(err, ErrPayloadMalformed) {
				t.Fatalf("decode = %+v, %v; want ErrPayloadMalformed", got, err)
			}
		})
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func testEvents() []Event {
	return []Event{
		{Seq: 11, Source: SourceEditor, AtMS: 1000, Data: EventData{Path: "src/main.go"}},
		{Seq: 12, Source: SourceTerminal, AtMS: 2000, Data: EventData{CommandID: "w-1", Line: "export TOKEN=hunter2-hunter2", Cwd: ".", StartMS: 2000}},
		{Seq: 13, Source: SourceTerminal, AtMS: 2500, Data: EventData{CommandID: "w-1", Line: "export TOKEN=hunter2-hunter2", Cwd: ".", StartMS: 2000, EndMS: 2500, ExitCode: ptr[int64](0)}},
		{Seq: 14, Source: SourceGit, AtMS: 3000, Data: EventData{Repo: ".", Branch: "fix", Commit: strings.Repeat("a", 40)}},
	}
}

// P1-FR-82: AddEvents stores each payload sealed for its row, and Events
// opens it again; the command line never reaches the database files.
func TestAddEventsEncrypted(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	meta, err := OpenMeta(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	c := newPayloadCipher(t, payloadKey, payloadWS)
	want := testEvents()
	if err := meta.AddEvents(ctx, c, want); err != nil {
		t.Fatal(err)
	}
	got, err := meta.Events(ctx, c, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	for i := range want {
		want[i].ID = int64(i + 1)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Events =\n%+v\nwant\n%+v", got, want)
	}
	// Paging by id.
	if page, err := meta.Events(ctx, c, 2, 1); err != nil || len(page) != 1 || page[0].ID != 3 {
		t.Fatalf("Events after 2, limit 1 = %+v, %v", page, err)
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
		for _, secret := range []string{"hunter2", "src/main.go"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s holds %q in plain text", filepath.Base(f), secret)
			}
		}
	}

	// A payload copied to another row fails authentication, and Events
	// says which row.
	if _, err := meta.db.ExecContext(ctx, `UPDATE events SET payload = (SELECT payload FROM events WHERE id = 2) WHERE id = 3`); err != nil {
		t.Fatal(err)
	}
	if _, err := meta.Events(ctx, c, 0, 10); !errors.Is(err, ErrPayloadAuth) || !strings.Contains(err.Error(), "event 3") {
		t.Fatalf("Events over a moved payload: %v, want ErrPayloadAuth naming event 3", err)
	}
}

// A failed insert leaves no row of the call.
func TestAddEventsAllOrNothing(t *testing.T) {
	ctx := t.Context()
	meta, err := OpenMeta(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	c := newPayloadCipher(t, payloadKey, payloadWS)
	if _, err := meta.db.ExecContext(ctx, `CREATE TRIGGER no_git BEFORE INSERT ON events WHEN NEW.source = 3
		BEGIN SELECT RAISE(ABORT, 'no git'); END`); err != nil {
		t.Fatal(err)
	}
	if err := meta.AddEvents(ctx, c, testEvents()); err == nil {
		t.Fatal("AddEvents succeeded past the trigger")
	}
	if got, err := meta.Events(ctx, c, 0, 10); err != nil || len(got) != 0 {
		t.Fatalf("rows after a failed AddEvents: %+v, %v", got, err)
	}
}

// Events take numbers of the workspace sequence too, so after a restart
// the sequence goes on after the highest of versions and events.
func TestLastSeqCoversEvents(t *testing.T) {
	ctx := t.Context()
	meta, err := OpenMeta(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	c := newPayloadCipher(t, payloadKey, payloadWS)
	if _, err := meta.db.ExecContext(ctx, `INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (1, 'a', 5), (2, 'b', 6);
		INSERT INTO versions(path_id, seq, kind, captured_at_ms) VALUES (1, 5, 1, 1);
		INSERT INTO checkpoints(seq, at_ms, reason, barrier_ok) VALUES (8, 1, 'barrier', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := meta.AddEvents(ctx, c, []Event{
		{Seq: 9, Source: SourceEditor, AtMS: 1, Data: EventData{Path: "a"}},
		{Seq: 7, Source: SourceEditor, AtMS: 1, Data: EventData{Path: "a"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := meta.LastSeq(ctx); err != nil || got != 9 {
		t.Fatalf("LastSeq = %d, %v; want 9, the highest event above version 5, path 6 and checkpoint 8", got, err)
	}
	// The events count with the other columns, not instead of them.
	if _, err := meta.db.ExecContext(ctx, `INSERT INTO checkpoints(seq, at_ms, reason, barrier_ok) VALUES (10, 1, 'barrier', 1)`); err != nil {
		t.Fatal(err)
	}
	if got, err := meta.LastSeq(ctx); err != nil || got != 10 {
		t.Fatalf("LastSeq = %d, %v; want 10, the checkpoint above event 9", got, err)
	}
}
