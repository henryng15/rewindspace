package main

// Daemon integration test of settings.set over the socket (T1.2.15).

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

func TestSettingsSet(t *testing.T) {
	root := workspace(t)
	e := newEnv(t)
	p := start(t, e)
	c := dial(t, e)
	id := registerID(t, c, root, false)

	set := func(c *client, key, value string) rpcReply {
		t.Helper()
		return mustCall(t, c, proto.MethodSettingsSet, proto.SettingsSetParams{WorkspaceID: id, Key: key, Value: json.RawMessage(value)})
	}
	r := set(c, "exclude", `["dist/"]`)
	if r.Error != nil || string(r.Result) != `{}` {
		t.Fatalf("settings.set exclude: result %s, error %+v; want {}", r.Result, r.Error)
	}
	r = mustCall(t, c, proto.MethodSettingsSet, map[string]any{"key": "exclude", "value": []string{}})
	if r.Error == nil || r.Error.Code != -32602 {
		t.Fatalf("settings.set without workspace_id: error %+v, want -32602", r.Error)
	}
	stop(t, e, p)

	// A restarted daemon starts from the stored settings: changing one key
	// keeps the exclude rules set before the restart.
	p = start(t, e)
	c = dial(t, e)
	if r := set(c, "retentionDays", `30`); r.Error != nil {
		t.Fatalf("settings.set retentionDays after restart: %+v", r.Error)
	}
	stop(t, e, p)

	m, err := store.OpenMeta(context.Background(), filepath.Join(e.dataDir(), "workspaces", id))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	got, err := m.Settings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := store.DefaultSettings()
	want.Exclude = []string{"dist/"}
	want.RetentionDays = 30
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stored settings = %+v, want %+v", got, want)
	}
}
