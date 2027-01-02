package model

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/store"
)

// A content that died is matched with a row of the history of its path.
// When the same content (kind and object) comes back to the path, a
// version stored from then on may be of the later content, so it must
// not stand for the one that died.
func TestDeathMatch(t *testing.T) {
	x := [32]byte{1}
	other := [32]byte{2}
	sym := func(seq, ms int64) version {
		return version{seq: seq, kind: store.VersionSymlink, object: x[:], capturedMS: ms}
	}
	file := func(seq int64, id [32]byte, ms int64) version {
		return version{seq: seq, kind: store.VersionContent, object: id[:], capturedMS: ms}
	}
	for _, tc := range []struct {
		name     string
		d        death
		hist     []version
		want     string
		wantUsed int64
	}{{
		name: "symlink deleted unread and made again with the same target",
		d:    death{kind: store.VersionSymlink, id: x, born: 100, at: 150, until: 180},
		hist: []version{sym(1, 200)},
	}, {
		name: "symlink stored, deleted and made again with the same target",
		d:    death{kind: store.VersionSymlink, id: x, born: 100, at: 150, until: 180},
		hist: []version{sym(1, 140), {seq: 2, kind: store.VersionTombstone, capturedMS: 150}, sym(3, 200)},
		want: "stored", wantUsed: 1,
	}, {
		name: "file lost and made again with the same bytes",
		d:    death{kind: store.VersionContent, id: x, born: 100, at: 110, until: 120},
		hist: []version{file(1, other, 50), file(2, x, 300)},
	}, {
		name: "file lost with a marker and made again with the same bytes",
		d:    death{kind: store.VersionContent, id: x, born: 100, at: 110, until: 120},
		hist: []version{file(1, other, 50), {seq: 2, kind: store.VersionMissed, capturedMS: 115}, file(3, x, 300)},
		want: "missed", wantUsed: 2,
	}, {
		name: "the same content did not come back",
		d:    death{kind: store.VersionContent, id: x, born: 100, at: 110},
		hist: []version{file(1, x, 300)},
		want: "stored", wantUsed: 1,
	}} {
		used := map[int64]bool{}
		if got := tc.d.match(tc.hist, used); got != tc.want {
			t.Errorf("%s: match = %q, want %q", tc.name, got, tc.want)
		}
		if tc.want != "" && !used[tc.wantUsed] {
			t.Errorf("%s: used %v, want row %d used", tc.name, used, tc.wantUsed)
		}
	}
}

// The end-to-end form of TestDeathMatch: a symlink deleted before it is
// read and made again with the same target, and a file whose new bytes
// are deleted before they are read and written again. Each lost content
// needs its own row, which the later content cannot give: here a missed
// marker, since the daemon noticed the change (P1-FR-15, spec 2.1).
func TestLostThenSameContent(t *testing.T) {
	e := newEnv(t)
	ws := filepath.Join(e.root, "s1")
	p := func(n string) string { return filepath.Join(ws, n) }
	mustT(t, os.Mkdir(ws, 0o755))
	mustT(t, os.WriteFile(p("f"), []byte("old"), 0o644))
	e.barrierOK(t)

	var deaths []death
	born := now()
	mustT(t, os.Symlink("t", p("l")))
	at := now()
	mustT(t, os.Remove(p("l")))
	until := now()
	mustT(t, os.Symlink("t", p("l")))
	deaths = append(deaths, death{rel: "l", kind: store.VersionSymlink, id: e.objectID([]byte("t")), born: born, at: at, until: until})

	born = now()
	mustT(t, os.WriteFile(p("f"), []byte("lost"), 0))
	at = now()
	mustT(t, os.Remove(p("f")))
	until = now()
	mustT(t, os.WriteFile(p("f"), []byte("lost"), 0o644))
	deaths = append(deaths, death{rel: "f", kind: store.VersionContent, id: e.objectID([]byte("lost")), born: born, at: at, until: until})

	// Well past the settle delay.
	time.Sleep(500 * time.Millisecond)
	e.barrierOK(t)
	for _, d := range deaths {
		hist, err := e.history("s1/" + d.rel)
		mustT(t, err)
		if len(hist) == 0 || hist[len(hist)-1].kind != d.kind || string(hist[len(hist)-1].object) != string(d.id[:]) {
			t.Errorf("%s: history %v, want the content made again (%x) last", d.rel, hist, d.id[:4])
		}
		// macOS (G3): the content lived within one delivery, so it may
		// have no row of its own.
		if got := d.match(hist, map[int64]bool{}); got == "" && runtime.GOOS != "darwin" {
			t.Errorf("%s: history %v has no row for the content lost at %d (there since %d), apart from the same content made again at %d",
				d.rel, hist, d.at, d.born, d.until)
		}
	}
}
