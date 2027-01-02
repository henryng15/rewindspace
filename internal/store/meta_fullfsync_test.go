package store

import (
	"context"
	"runtime"
	"testing"
)

// TestFullfsyncPragma reads both full sync pragmas back from every kind of
// connection the store opens (T1.9.8): on darwin a plain fsync does not
// flush the drive cache, elsewhere SQLite's defaults stay.
func TestFullfsyncPragma(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	want := 0
	if runtime.GOOS == "darwin" {
		want = 1
	}
	check := func(kind string, m *Meta) {
		t.Helper()
		// Two connections held at once, so the pool has to open a new one.
		for range 2 {
			c, err := m.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for _, name := range []string{"fullfsync", "checkpoint_fullfsync"} {
				var got int
				if err := c.QueryRowContext(ctx, "PRAGMA "+name).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("%s connection: PRAGMA %s = %d, want %d", kind, name, got, want)
				}
			}
		}
	}

	m := mustOpen(t, dir)
	defer mustClose(t, m)
	check("writer", m)

	existing, err := OpenExistingMeta(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, existing)
	check("existing writer", existing)

	ro, err := openMetaReadOnly(ctx, dir, SchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, ro)
	check("read-only", ro)
}
