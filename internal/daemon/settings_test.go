package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// registeredWorkspace registers a new root and returns the registry, the
// workspace id and the root.
func registeredWorkspace(t *testing.T) (*registry, string, string) {
	t.Helper()
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	res, rerr := r.register(context.Background(), proto.WorkspaceRegisterParams{Root: root})
	if rerr != nil {
		t.Fatal(rerr)
	}
	return r, res.WorkspaceID, root
}

func setSetting(r *registry, id, key, value string) *rpcError {
	p := proto.SettingsSetParams{WorkspaceID: id, Key: key}
	if value != "" {
		p.Value = json.RawMessage(value)
	}
	_, rerr := r.setSetting(context.Background(), p)
	return rerr
}

// stored reads the settings and protect_secrets from the database of
// workspace id.
func stored(t *testing.T, r *registry, id string) (store.Settings, bool) {
	t.Helper()
	m, err := store.OpenMeta(context.Background(), filepath.Join(r.dataDir, workspacesDir, id))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s, err := m.Settings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	info, ok, err := m.Workspace(context.Background())
	if err != nil || !ok {
		t.Fatalf("workspace row: %v, %v", ok, err)
	}
	return s, info.ProtectSecrets
}

func state(t *testing.T, r *registry, id string) wsState {
	t.Helper()
	st, err := r.workspaceState(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// T1.2.15 Done when: a handler test per key. Each value is applied to the
// in-memory state and stored in the workspace database.
func TestSettingsSetEachKey(t *testing.T) {
	quota := 2.5
	for _, tc := range []struct {
		key, value string
		want       func(s *store.Settings, protect *bool)
	}{
		{"enabled", "false", func(s *store.Settings, _ *bool) { s.Enabled = false }},
		{"maxFileSizeMiB", "8", func(s *store.Settings, _ *bool) { s.MaxFileSizeMiB = 8 }},
		{"quotaGiB", "2.5", func(s *store.Settings, _ *bool) { s.QuotaGiB = &quota }},
		{"quotaGiB", "null", func(s *store.Settings, _ *bool) { s.QuotaGiB = nil }},
		{"retentionDays", "30", func(s *store.Settings, _ *bool) { s.RetentionDays = 30 }},
		{"exclude", `["dist/", "*.log"]`, func(s *store.Settings, _ *bool) { s.Exclude = []string{"dist/", "*.log"} }},
		{"exclude", `[]`, func(s *store.Settings, _ *bool) { s.Exclude = []string{} }},
		{"protectSecrets", "true", func(_ *store.Settings, p *bool) { *p = true }},
		{"protectSecrets", "null", func(*store.Settings, *bool) {}}, // not answered yet: the stored answer (true) stays
		{"protectGitDir", "false", func(s *store.Settings, _ *bool) { s.ProtectGitDir = false }},
		{"riskyAction.minDeletedFiles", "5", func(s *store.Settings, _ *bool) { s.RiskyMinDeletedFiles = 5 }},
		{"riskyAction.minChangedMiB", "1", func(s *store.Settings, _ *bool) { s.RiskyMinChangedMiB = 1 }},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			r, id, _ := registeredWorkspace(t)
			want, protect := store.DefaultSettings(), false
			if tc.key == "quotaGiB" && tc.value == "null" {
				if rerr := setSetting(r, id, "quotaGiB", "7"); rerr != nil {
					t.Fatal(rerr)
				}
			}
			if tc.key == "protectSecrets" && tc.value == "null" {
				// A stored true tells "keep the stored answer" apart from
				// "set false" (PR #89 review).
				if rerr := setSetting(r, id, "protectSecrets", "true"); rerr != nil {
					t.Fatal(rerr)
				}
				protect = true
			}
			tc.want(&want, &protect)
			if rerr := setSetting(r, id, tc.key, tc.value); rerr != nil {
				t.Fatalf("settings.set %s = %s: %+v", tc.key, tc.value, rerr)
			}
			st := state(t, r, id)
			if !reflect.DeepEqual(st.settings, want) || st.protectSecrets != protect {
				t.Errorf("state = %+v protect %v, want %+v protect %v", st.settings, st.protectSecrets, want, protect)
			}
			if s, p := stored(t, r, id); !reflect.DeepEqual(s, want) || p != protect {
				t.Errorf("stored = %+v protect %v, want %+v protect %v", s, p, want, protect)
			}
		})
	}
}

// T1.2.15 Done when: an invalid value, an unknown or later-phase key and a
// call without workspace_id are rejected with -32602 and change nothing.
func TestSettingsSetRejects(t *testing.T) {
	r, id, _ := registeredWorkspace(t)
	before, protect := stored(t, r, id)
	for _, tc := range []struct{ id, key, value string }{
		{"", "enabled", "false"},
		{"0123456789abcdef0123456789abcdef", "enabled", "false"}, // not registered
		{"not-an-id", "enabled", "false"},
		{id, "nope", "1"},
		{id, "barrier.timeoutMs", "5000"}, // Phase 2
		{id, "staleContext.mode", `"warn"`},
		{id, "rewindspace.enabled", "false"}, // keys come without the prefix
		{id, "enabled", ""},                  // no value
		{id, "enabled", `"false"`},
		{id, "enabled", "null"},
		{id, "maxFileSizeMiB", "0"},
		{id, "maxFileSizeMiB", "-1"},
		{id, "maxFileSizeMiB", "1.5"},
		{id, "maxFileSizeMiB", `"32"`},
		{id, "maxFileSizeMiB", "null"},
		{id, "maxFileSizeMiB", "3000000000"},
		{id, "maxFileSizeMiB", "1025"}, // over 1 GiB (spec 1.1)
		{id, "quotaGiB", "0"},
		{id, "quotaGiB", "-2"},
		{id, "quotaGiB", `"5"`},
		{id, "retentionDays", "0"},
		{id, "retentionDays", "7.5"},
		{id, "exclude", `"dist/"`},
		{id, "exclude", "null"},
		{id, "exclude", "[1]"},
		{id, "exclude", `["ok", "[abc"]`},
		{id, "protectSecrets", `"yes"`},
		{id, "protectGitDir", "null"},
		{id, "protectGitDir", "1"},
		{id, "riskyAction.minDeletedFiles", "0"},
		{id, "riskyAction.minChangedMiB", "2.5"},
	} {
		rerr := setSetting(r, tc.id, tc.key, tc.value)
		if rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("settings.set {%q, %q, %s} = %+v, want -32602", tc.id, tc.key, tc.value, rerr)
		}
	}
	if s, p := stored(t, r, id); !reflect.DeepEqual(s, before) || p != protect {
		t.Errorf("a rejected settings.set changed the database: %+v protect %v, want %+v protect %v", s, p, before, protect)
	}
	if st := state(t, r, id); !reflect.DeepEqual(st.settings, before) || st.protectSecrets != protect {
		t.Errorf("a rejected settings.set changed the state: %+v", st)
	}
}

// T1.2.15 Done when: a value survives a daemon restart.
func TestSettingsSurviveRestart(t *testing.T) {
	r, id, _ := registeredWorkspace(t)
	for key, value := range map[string]string{"exclude": `["build/"]`, "retentionDays": "14", "protectSecrets": "true"} {
		if rerr := setSetting(r, id, key, value); rerr != nil {
			t.Fatal(rerr)
		}
	}
	restarted := restart(t, r)
	st := state(t, restarted, id)
	want := store.DefaultSettings()
	want.Exclude, want.RetentionDays = []string{"build/"}, 14
	if !reflect.DeepEqual(st.settings, want) || !st.protectSecrets {
		t.Errorf("state after a restart = %+v protect %v, want %+v protect true", st.settings, st.protectSecrets, want)
	}
	if d := st.scope.Decide("build/out.js", false); d.Class != capture.ExcludedUser {
		t.Errorf("scope after a restart: build/out.js is %v, want excluded by the stored rule", d.Class)
	}
}

// T1.2.15 Done when: a change to exclude takes effect without a restart.
// The scope of the workspace state is rebuilt from the new rules; capture
// reads that scope once T1.2.12 wires it in.
func TestSettingsExcludeTakesEffectWithoutRestart(t *testing.T) {
	r, id, _ := registeredWorkspace(t)
	class := func() capture.Class { return state(t, r, id).scope.Decide("dist/app.js", false).Class }
	if c := class(); c != capture.InScope {
		t.Fatalf("dist/app.js before the change: %v, want in scope", c)
	}
	if rerr := setSetting(r, id, "exclude", `["dist/"]`); rerr != nil {
		t.Fatal(rerr)
	}
	if c := class(); c != capture.ExcludedUser {
		t.Errorf("dist/app.js after exclude [dist/]: %v, want excluded by the user", c)
	}
	if rerr := setSetting(r, id, "exclude", `[]`); rerr != nil {
		t.Fatal(rerr)
	}
	if c := class(); c != capture.InScope {
		t.Errorf("dist/app.js after exclude []: %v, want in scope again", c)
	}
}

// protectSecrets from settings.set and from a re-register both rebuild
// the scope.
func TestSettingsProtectSecretsRebuildsScope(t *testing.T) {
	r, id, root := registeredWorkspace(t)
	class := func() capture.Class { return state(t, r, id).scope.Decide(".env", false).Class }
	if c := class(); c != capture.ExcludedSecret {
		t.Fatalf(".env before: %v, want excluded as a secret", c)
	}
	if rerr := setSetting(r, id, "protectSecrets", "true"); rerr != nil {
		t.Fatal(rerr)
	}
	if c := class(); c != capture.InScope {
		t.Errorf(".env after protectSecrets true: %v, want in scope", c)
	}
	if _, rerr := r.register(context.Background(), proto.WorkspaceRegisterParams{Root: root, ProtectSecrets: false}); rerr != nil {
		t.Fatal(rerr)
	}
	if c := class(); c != capture.ExcludedSecret || state(t, r, id).protectSecrets {
		t.Errorf(".env after a re-register without protect_secrets: %v, want excluded as a secret", c)
	}
}

// restart stops r, as the daemon stops, and returns a new registry on its
// data directory, started as the daemon starts and stopped at the end of
// the test.
func restart(t *testing.T, r *registry) *registry {
	t.Helper()
	r.stop()
	n := newRegistry(r.dataDir, r.kc, r.log)
	n.readMounts, n.procFS, n.fakeMountIDs = r.readMounts, r.procFS, r.fakeMountIDs
	n.start(context.Background())
	t.Cleanup(n.stop)
	return n
}

// PR #89 review: a settings.set for a workspace whose directory or
// database was removed while its state is cached must not create a new
// database. It is rejected as not registered, the cached state is
// dropped, and after a restart a new root still registers (an empty or
// rowless database would make every new root store_damaged).
func TestSettingsSetWorkspaceDatabaseGone(t *testing.T) {
	for _, remove := range []string{"directory", "database"} {
		for _, kv := range [][2]string{{"exclude", `["dist/"]`}, {"protectSecrets", "true"}} {
			t.Run(remove+"/"+kv[0], func(t *testing.T) {
				r, id, _ := registeredWorkspace(t)
				state(t, r, id) // cache it
				dir := filepath.Join(r.dataDir, workspacesDir, id)
				gone := dir
				if remove == "database" {
					gone = filepath.Join(dir, store.MetaFileName)
				}
				if err := os.RemoveAll(gone); err != nil {
					t.Fatal(err)
				}
				// The -wal and -shm files go with the database.
				for _, ext := range []string{"-wal", "-shm"} {
					os.Remove(filepath.Join(dir, store.MetaFileName+ext))
				}

				rerr := setSetting(r, id, kv[0], kv[1])
				if rerr == nil || rerr.Code != proto.CodeInvalidParams {
					t.Errorf("settings.set %s after the %s is gone = %+v, want -32602", kv[0], remove, rerr)
				}
				if _, err := os.Stat(gone); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("settings.set recreated %s: %v", gone, err)
				}
				r.mu.Lock()
				_, cached := r.states[id]
				r.mu.Unlock()
				if cached {
					t.Errorf("the state of a workspace without a database is still cached")
				}

				restarted := restart(t, r)
				if _, rerr := restarted.register(context.Background(), proto.WorkspaceRegisterParams{Root: realTemp(t)}); rerr != nil {
					t.Errorf("register of a new root after a restart: %+v", rerr)
				}
			})
		}
	}
}

// PR #89 review: a cached state does not skip the store check. After
// store.toml is removed, settings.set fails with store_damaged, as
// workspace.register does, and writes nothing.
func TestSettingsSetDamagedStoreWithCachedState(t *testing.T) {
	r, id, _ := registeredWorkspace(t)
	before := state(t, r, id).settings
	if err := os.Remove(filepath.Join(r.dataDir, storeFileName)); err != nil {
		t.Fatal(err)
	}
	rerr := setSetting(r, id, "retentionDays", "9")
	if rerr == nil || rerr.Code != proto.CodeStoreDamaged {
		t.Fatalf("settings.set on a store without store.toml = %+v, want store_damaged", rerr)
	}
	if d, ok := rerr.Data.(proto.StoreDamagedData); !ok || d.Reason != proto.StoreTOMLMissing {
		t.Errorf("store_damaged data = %#v, want reason %s", rerr.Data, proto.StoreTOMLMissing)
	}
	if s, _ := stored(t, r, id); !reflect.DeepEqual(s, before) {
		t.Errorf("a refused settings.set changed the database: %+v, want %+v", s, before)
	}
}

// PR #89 review: the first settings.set on a version 2 database (written
// by a daemon before T1.2.15) migrates it to version 3 and stores the
// value, with the defaults for every other key.
func TestSettingsSetMigratesV2Database(t *testing.T) {
	r, id, _ := registeredWorkspace(t)
	path := filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"ALTER TABLE workspace DROP COLUMN enabled",
		"ALTER TABLE workspace DROP COLUMN max_file_size_mib",
		"ALTER TABLE workspace DROP COLUMN quota_gib",
		"ALTER TABLE workspace DROP COLUMN retention_days",
		"ALTER TABLE workspace DROP COLUMN exclude",
		"ALTER TABLE workspace DROP COLUMN protect_git_dir",
		"ALTER TABLE workspace DROP COLUMN risky_min_deleted_files",
		"ALTER TABLE workspace DROP COLUMN risky_min_changed_mib",
		"ALTER TABLE versions DROP COLUMN ctime_ns",
		"ALTER TABLE versions DROP COLUMN inode",
		"ALTER TABLE versions DROP COLUMN young",
		"DROP INDEX actions_started",
		"ALTER TABLE workspace DROP COLUMN unregistered_at_ms",
		"DROP INDEX objects_pack",
		"DROP INDEX versions_object",
		"DROP INDEX chunks_chunk",
		"DROP INDEX versions_restore",
		"ALTER TABLE versions DROP COLUMN restore_id",
		"ALTER TABLE actions DROP COLUMN risky",
		"ALTER TABLE versions DROP COLUMN no_event",
		"DROP TABLE paused_paths",
		"ALTER TABLE actions DROP COLUMN resumed_seq",
		"ALTER TABLE actions DROP COLUMN paused",
		"DELETE FROM schema_migrations WHERE version >= 3",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var v int
	if err := db.QueryRow("SELECT max(version) FROM schema_migrations").Scan(&v); err != nil || v != 2 {
		t.Fatalf("schema version after the downgrade = %d, %v; want 2", v, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	n := restart(t, r) // no cached state: the first settings.set opens the v2 database
	if rerr := setSetting(n, id, "retentionDays", "9"); rerr != nil {
		t.Fatalf("settings.set on a version 2 database: %+v", rerr)
	}
	want := store.DefaultSettings()
	want.RetentionDays = 9
	if s, _ := stored(t, n, id); !reflect.DeepEqual(s, want) {
		t.Errorf("settings after the first settings.set on a v2 database = %+v, want %+v", s, want)
	}
}

// T1.2.14: protectGitDir reaches the workspace's scope, live and after a
// restart: false excludes the content of .git/ by the rule
// rewindspace.protectGitDir (spec 1.5).
func TestSettingsProtectGitDirRebuildsScope(t *testing.T) {
	r, id, _ := registeredWorkspace(t)
	decide := func(r *registry, rel string) capture.Decision { return state(t, r, id).scope.Decide(rel, false) }
	if d := decide(r, ".git/HEAD"); d.Class != capture.InScope {
		t.Fatalf(".git/HEAD by default: %+v, want in scope", d)
	}
	if d := decide(r, ".git/objects/ab/cdef"); d.Class != capture.GitObjects {
		t.Fatalf(".git/objects/ab/cdef by default: %+v, want Git objects", d)
	}
	if rerr := setSetting(r, id, "protectGitDir", "false"); rerr != nil {
		t.Fatal(rerr)
	}
	want := capture.Decision{Class: capture.ExcludedUser, Rule: "rewindspace.protectGitDir"}
	for _, rel := range []string{".git/HEAD", ".git/objects/ab/cdef"} {
		if d := decide(r, rel); d != want {
			t.Errorf("%s after protectGitDir false: %+v, want %+v", rel, d, want)
		}
	}
	restarted := restart(t, r)
	if d := decide(restarted, ".git/HEAD"); d != want {
		t.Errorf(".git/HEAD after a restart: %+v, want %+v", d, want)
	}
	if rerr := setSetting(restarted, id, "protectGitDir", "true"); rerr != nil {
		t.Fatal(rerr)
	}
	if d := decide(restarted, ".git/HEAD"); d.Class != capture.InScope {
		t.Errorf(".git/HEAD after protectGitDir true: %+v, want in scope", d)
	}
}
