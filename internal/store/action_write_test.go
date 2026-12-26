package store

// Tests of the actions the timeline writer stores (T1.3.7): AddActions,
// Ungrouped and the encrypted label.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"
)

const secretCommand = "gh auth login --with-token ghp_abcdefghijklmnopqrstuvwxyz0123"

// actionOf reads the action_id of each version row, by version id; 0 for
// NULL.
func (d *timelineDB) actionOf() map[int64]int64 {
	d.t.Helper()
	rows, err := d.m.db.Query(`SELECT id, coalesce(action_id, 0) FROM versions`)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, action int64
		if err := rows.Scan(&id, &action); err != nil {
			d.t.Fatal(err)
		}
		out[id] = action
	}
	return out
}

// versionID returns the id of the version of rel at seq.
func (d *timelineDB) versionID(rel string, seq int64) int64 {
	d.t.Helper()
	var id int64
	if err := d.m.db.QueryRow(`SELECT id FROM versions WHERE path_id = ? AND seq = ?`, d.paths[rel], seq).Scan(&id); err != nil {
		d.t.Fatal(err)
	}
	return id
}

// TestActionLabelEncrypted: the stored label does not hold the command
// line, it decrypts only for its own row and workspace, and a label copied
// to another row fails authentication.
func TestActionLabelEncrypted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m := mustOpen(t, dir)
	defer m.Close()
	d := &timelineDB{t: t, m: m, labels: newLabelCipher(t), paths: map[string]int64{}}
	d.version("a.txt", 1, vContent, 10, 0)
	d.version("b.txt", 2, vContent, 10, 0)
	err := m.AddActions(ctx, d.labels, []Action{
		{Kind: ActionTerminalCommand, Label: secretCommand, StartedSeq: 1, EndedSeq: 1, StartedAtMS: 1000, EndedAtMS: 1000,
			VersionIDs: []int64{d.versionID("a.txt", 1)}},
		{Kind: ActionTerminalCommand, Label: "make", StartedSeq: 2, EndedSeq: 2, StartedAtMS: 2000, EndedAtMS: 2000,
			VersionIDs: []int64{d.versionID("b.txt", 2)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var stored []byte
	var id, kind, seq, at int64
	if err := m.db.QueryRow(`SELECT id, kind, started_seq, started_at_ms, label FROM actions WHERE started_seq = 1`).
		Scan(&id, &kind, &seq, &at, &stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte("ghp_")) || bytes.Contains(stored, []byte("auth login")) {
		t.Errorf("stored label holds the command: %q", stored)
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
		if bytes.Contains(b, []byte("abcdefghijklmnopqrstuvwxyz0123")) {
			t.Errorf("%s holds the command line", filepath.Base(f))
		}
	}

	// The layout and associated data of architecture section 4.2.
	const head = 1 + chacha20poly1305.NonceSizeX
	if len(stored) != head+len(secretCommand)+chacha20poly1305.Overhead || stored[0] != 1 {
		t.Fatalf("stored label = %x", stored)
	}
	ad := append([]byte("RWSA\x01"), labelWS[:]...)
	for _, v := range []int64{id, kind, seq, at} {
		ad = binary.LittleEndian.AppendUint64(ad, uint64(v))
	}
	aead, err := chacha20poly1305.NewX(labelKey[:])
	if err != nil {
		t.Fatal(err)
	}
	if got, err := aead.Open(nil, stored[1:head], stored[head:], ad); err != nil || string(got) != secretCommand {
		t.Fatalf("decrypt by hand = %q, %v", got, err)
	}

	// Another workspace, another key, or another row of the same
	// workspace: authentication fails.
	row := ActionRow{ID: id, Kind: kind, StartedSeq: seq, StartedAtMS: at}
	other := func(key [MasterKeySize]byte, ws [16]byte) *LabelCipher {
		c, err := NewLabelCipher(key, ws)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for name, c := range map[string]*LabelCipher{"other workspace": other(labelKey, [16]byte{1}), "other key": other([MasterKeySize]byte{1}, labelWS)} {
		if got, err := c.Open(row, stored); !errors.Is(err, ErrLabelAuth) || got != "" {
			t.Errorf("%s: Open = %q, %v", name, got, err)
		}
	}
	for name, r := range map[string]ActionRow{
		"other id":    {id + 1, kind, seq, at},
		"other kind":  {id, kind + 1, seq, at},
		"other seq":   {id, kind, seq + 1, at},
		"other start": {id, kind, seq, at + 1},
	} {
		if got, err := d.labels.Open(r, stored); !errors.Is(err, ErrLabelAuth) || got != "" {
			t.Errorf("%s: Open = %q, %v", name, got, err)
		}
	}
	if _, err := d.labels.Open(row, stored[:head]); !errors.Is(err, ErrLabelMalformed) {
		t.Errorf("short label: %v, want ErrLabelMalformed", err)
	}

	// Copied to the other row, the label is not shown: the Timeline
	// reports it and shows no label, and the first row still reads.
	if _, err := m.db.Exec(`UPDATE actions SET label = ? WHERE started_seq = 2`, stored); err != nil {
		t.Fatal(err)
	}
	page, _ := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10})
	if len(page) != 2 {
		t.Fatalf("page = %+v", page)
	}
	if a := page[0]; !errors.Is(a.LabelErr, ErrLabelAuth) || a.Label != "" {
		t.Errorf("copied label: %q, %v, want ErrLabelAuth and no label", a.Label, a.LabelErr)
	}
	if a := page[1]; a.LabelErr != nil || a.Label != secretCommand {
		t.Errorf("own label: %q, %v", a.Label, a.LabelErr)
	}
}

// TestAddActions: the rows and the versions' action_id; an empty label is
// NULL; writing the same actions again changes nothing; Ungrouped lists
// the versions in no action.
func TestAddActions(t *testing.T) {
	ctx := context.Background()
	d := newTimelineDB(t)
	d.version("a", 1, vContent, 1, 0)
	d.version("b", 2, vContent, 1, 0)
	d.version("c", 3, vTombstone, 0, 0)
	d.version("d", 4, vContent, 1, 0)
	a, b, c, dd := d.versionID("a", 1), d.versionID("b", 2), d.versionID("c", 3), d.versionID("d", 4)
	got, err := d.m.Ungrouped(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Change{{VersionID: a, Seq: 1, Path: "a"}, {VersionID: b, Seq: 2, Path: "b"},
		{VersionID: c, Seq: 3, Path: "c"}, {VersionID: dd, Seq: 4, Path: "d"}}; !slices.Equal(got, want) {
		t.Errorf("Ungrouped = %+v, want %+v", got, want)
	}

	actions := []Action{
		{Kind: ActionGitOp, Label: "checkout: moving from main to fix", StartedSeq: 1, EndedSeq: 2, StartedAtMS: 10, EndedAtMS: 20,
			VersionIDs: []int64{a, b}},
		{Kind: ActionExternalBurst, StartedSeq: 3, EndedSeq: 3, StartedAtMS: 30, EndedAtMS: 30, VersionIDs: []int64{c, 999}},
	}
	for range 2 {
		if err := d.m.AddActions(ctx, d.labels, actions); err != nil {
			t.Fatal(err)
		}
	}
	page, _ := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10})
	if len(page) != 2 {
		t.Fatalf("page = %+v, want the 2 actions once", page)
	}
	burst, git := page[0], page[1]
	if git.Kind != ActionGitOp || git.Label != actions[0].Label || git.EndedSeq != 2 || git.EndedAtMS != 20 || git.Files != 2 {
		t.Errorf("git_op = %+v", git)
	}
	var label []byte
	if err := d.m.db.QueryRow(`SELECT label FROM actions WHERE id = ?`, burst.ID).Scan(&label); err != nil || label != nil {
		t.Errorf("burst label = %q, %v, want NULL", label, err)
	}
	if want := map[int64]int64{a: git.ID, b: git.ID, c: burst.ID, dd: 0}; !maps.Equal(d.actionOf(), want) {
		t.Errorf("action_id = %v, want %v", d.actionOf(), want)
	}
	if got, err := d.m.Ungrouped(ctx); err != nil || len(got) != 1 || got[0].VersionID != dd {
		t.Errorf("Ungrouped = %+v, %v, want only d", got, err)
	}
}

// EventIDBefore gives the afterID of Events that starts the read at the
// first row, in id order, at or after a time, or past every row when none
// is.
func TestEventIDBefore(t *testing.T) {
	ctx := context.Background()
	m, err := OpenMeta(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	c, err := NewPayloadCipher([MasterKeySize]byte{1}, [16]byte{2})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := m.EventIDBefore(ctx, 0, 0); err != nil || got != 0 {
		t.Errorf("no rows: %d, %v, want 0", got, err)
	}
	// In id order the at_ms are 100, 300, 200, 400: a row can be stored
	// after a later one.
	var rows []Event
	for i, at := range []int64{100, 300, 200, 400} {
		rows = append(rows, Event{Seq: int64(i + 1), Source: SourceEditor, AtMS: at, Data: EventData{Path: "a"}})
	}
	if err := m.AddEvents(ctx, c, rows); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ after, at, want int64 }{
		{0, math.MinInt64, 0},
		{0, 100, 0},
		{0, 150, 1},
		{0, 250, 1},
		{0, 350, 3},
		{0, 401, 4},
		{2, 150, 2},
		{2, 401, 4},
		{4, 0, 4},
		{9, 0, 9},
	} {
		if got, err := m.EventIDBefore(ctx, tc.after, tc.at); err != nil || got != tc.want {
			t.Errorf("EventIDBefore(%d, %d) = %d, %v, want %d", tc.after, tc.at, got, err, tc.want)
		}
	}
}
