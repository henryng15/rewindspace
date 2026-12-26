package doctor

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/store"
)

// workspaceStore creates the metadata database of workspace id under
// dataDir and runs the statements in it.
func workspaceStore(t *testing.T, dataDir, id string, stmts ...string) {
	t.Helper()
	dir := filepath.Join(dataDir, "workspaces", id)
	m, err := store.OpenMeta(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, store.MetaFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// Issue #23 item 5: the summary is built from objects.corrupt and
// packs.scrubbed_at_ms of every workspace store.
func TestIntegrity(t *testing.T) {
	check := func(t *testing.T, dataDir, want string, problem bool) {
		t.Helper()
		got := Integrity(t.Context(), dataDir)
		if got != (Item{Name: "integrity", Value: want, Problem: problem}) {
			t.Errorf("Integrity = %+v, want value %q, problem %v", got, want, problem)
		}
	}
	t.Run("no store yet", func(t *testing.T) {
		data := t.TempDir()
		check(t, filepath.Join(data, "missing"), "no store yet", false)
		check(t, data, "no store yet", false)
		if err := os.MkdirAll(filepath.Join(data, "workspaces", "w1"), 0o700); err != nil {
			t.Fatal(err)
		}
		check(t, data, "no store yet", false) // a workspace directory without its database
		if _, err := os.Stat(filepath.Join(data, "workspaces", "w1", store.MetaFileName)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Integrity created a database: %v", err)
		}
	})
	t.Run("nothing stored", func(t *testing.T) {
		data := t.TempDir()
		workspaceStore(t, data, "w1")
		check(t, data, "no stored copies yet", false)
	})
	t.Run("never checked", func(t *testing.T) {
		data := t.TempDir()
		workspaceStore(t, data, "w1", `INSERT INTO packs(id, path, size, live_bytes, sealed) VALUES (1, '0000000001.pack.open', 1, 1, 0)`)
		check(t, data, "no stored copy failed verification; never checked", false)
	})
	t.Run("checked", func(t *testing.T) {
		data := t.TempDir()
		workspaceStore(t, data, "w1",
			`INSERT INTO packs(id, path, size, live_bytes, sealed, scrubbed_at_ms) VALUES (1, '0000000001.pack', 1, 1, 1, 1766500000000)`)
		workspaceStore(t, data, "w2",
			`INSERT INTO packs(id, path, size, live_bytes, sealed, scrubbed_at_ms) VALUES (1, '0000000001.pack', 1, 1, 1, 1766600000000)`)
		check(t, data, "no stored copy failed verification; last check 2025-12-24T18:13:20Z", false)
	})
	t.Run("corrupt", func(t *testing.T) {
		data := t.TempDir()
		workspaceStore(t, data, "w1",
			`INSERT INTO packs(id, path, size, live_bytes, sealed, scrubbed_at_ms) VALUES (1, '0000000001.pack', 1, 1, 1, 1766500000000),
				(2, '0000000002.pack.open', 1, 1, 0, NULL)`,
			`INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len, corrupt) VALUES (x'01', 0, 1, 1, 29, 1, 1)`)
		workspaceStore(t, data, "w2",
			`INSERT INTO packs(id, path, size, live_bytes, sealed, scrubbed_at_ms) VALUES (1, '0000000001.pack', 1, 1, 1, 1766600000000)`)
		check(t, data, "1 stored copy failed verification and cannot be restored; last check 2025-12-24T18:13:20Z; 1 of 3 packs not checked yet", true)
		workspaceStore(t, data, "w2", `INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len, corrupt) VALUES
			(x'02', 0, 1, 1, 29, 1, 1)`)
		check(t, data, "2 stored copies failed verification and cannot be restored; last check 2025-12-24T18:13:20Z; 1 of 3 packs not checked yet", true)
	})
	t.Run("unreadable", func(t *testing.T) {
		data := t.TempDir()
		dir := filepath.Join(data, "workspaces", "w1")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, store.MetaFileName), []byte("not a database, just text that is long enough"), 0o600); err != nil {
			t.Fatal(err)
		}
		got := Integrity(t.Context(), data)
		if got.Name != "integrity" || !got.Problem || len(got.Value) < len("unknown (") || got.Value[:len("unknown (")] != "unknown (" {
			t.Errorf("Integrity with a broken database = %+v, want an unknown problem", got)
		}
	})
}

// T1.5.5 Done when: the result and time of a scrub are in the integrity
// line.
func TestIntegrityAfterScrub(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "workspaces", "w1")
	m, err := store.OpenMeta(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s, err := store.OpenObjectStore(t.Context(), m, store.PackDir(dir), [16]byte{1},
		store.DeriveKeys([store.MasterKeySize]byte{1}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Put(t.Context(), []byte("content")); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	if _, err := s.Scrub(t.Context(), now, 0); err != nil {
		t.Fatal(err)
	}
	want := Item{Name: "integrity", Value: "no stored copy failed verification; last check 2026-12-26T10:00:00Z"}
	if got := Integrity(t.Context(), data); got != want {
		t.Errorf("Integrity = %+v, want %+v", got, want)
	}
}

// The daemon version match (engineering standards section 6).
func TestDaemon(t *testing.T) {
	for _, tc := range []struct {
		name          string
		daemonVersion string
		err           error
		want          Item
	}{
		{"same", "1.2.3", nil, Item{Name: "daemon", Value: "1.2.3 (same as rws)"}},
		{"not running", "", ErrDaemonNotRunning, Item{Name: "daemon", Value: "not running"}},
		{"not running, wrapped", "", errors.Join(errors.New("dial"), ErrDaemonNotRunning), Item{Name: "daemon", Value: "not running"}},
		{"other version", "1.2.0", nil, Item{Name: "daemon",
			Value: "1.2.0, but rws is 1.2.3. Use rws and rewindspaced from the same release: restart the daemon after an upgrade.", Problem: true}},
		{"no answer", "", errors.New("the daemon did not answer within 5s"), Item{Name: "daemon",
			Value: "unknown (the daemon did not answer within 5s)", Problem: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Daemon("1.2.3", tc.daemonVersion, tc.err); got != tc.want {
				t.Errorf("Daemon = %+v, want %+v", got, tc.want)
			}
		})
	}
}
