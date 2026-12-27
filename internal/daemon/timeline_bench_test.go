package daemon

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// BenchmarkTimelineList100k is the first page of timeline.list, with the
// protection summary of each action (T1.4.6), on a store of 100k versions
// over 20k paths whose newest action changed every path (a git checkout of
// 20k files), against P1-NFR-11 (300 ms).
func BenchmarkTimelineList100k(b *testing.B) {
	const paths, perAction, small, base = 20_000, 3, 26_667, 1_000_000
	r := newRegistry(filepath.Join(b.TempDir(), "data"), &memKeychain{items: map[string]string{}},
		slog.New(slog.NewJSONHandler(io.Discard, nil)))
	r.readMounts = func() ([]mounts.Mount, error) { return rootExt4, nil }
	r.procFS = fstest.MapFS{}
	r.start(context.Background())
	b.Cleanup(r.stop)
	root, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	reg, rerr := r.register(context.Background(), proto.WorkspaceRegisterParams{Root: root})
	if rerr != nil {
		b.Fatal(rerr)
	}
	id := reg.WorkspaceID
	r.mu.Lock()
	labels, err := r.labelCipher(id)
	r.mu.Unlock()
	if err != nil {
		b.Fatal(err)
	}

	start := time.Now()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		b.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	prep := func(q string) *sql.Stmt {
		s, err := tx.Prepare(q)
		if err != nil {
			b.Fatal(err)
		}
		return s
	}
	addPath := prep(`INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (?, ?, ?)`)
	addAction := prep(`INSERT INTO actions(id, kind, started_seq, ended_seq, started_at_ms, ended_at_ms, label) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	addObject := prep(`INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len) VALUES (?, 0, 100, 1, 0, 140)`)
	addVersion := prep(`INSERT INTO versions(path_id, seq, kind, object_id, size, captured_at_ms, action_id) VALUES (?, ?, 0, ?, 100, ?, ?)`)
	for p := range paths {
		if _, err := addPath.Exec(base+p, fmt.Sprintf("src/pkg%03d/file%05d.go", p%100, p), base); err != nil {
			b.Fatal(err)
		}
	}
	now := time.Now().UnixMilli()
	seq, versions := int64(base), 0
	action := func(aid int64, kind int64, n int, path func(i int) int) {
		first := seq + 1
		at := now - 3_600_000 - int64(small+1-int(aid-base))*1000 // before the registration
		label := labels.Seal(store.ActionRow{ID: aid, Kind: kind, StartedSeq: first, StartedAtMS: at}, "npm run build")
		if _, err := addAction.Exec(aid, kind, first, first+int64(n)-1, at, at+500, label); err != nil {
			b.Fatal(err)
		}
		for i := range n {
			seq++
			obj := make([]byte, 32)
			obj[0], obj[1], obj[2] = byte(seq), byte(seq>>8), byte(seq>>16)
			if _, err := addObject.Exec(obj); err != nil {
				b.Fatal(err)
			}
			if _, err := addVersion.Exec(base+path(i), seq, obj, at, aid); err != nil {
				b.Fatal(err)
			}
			versions++
		}
	}
	for a := range small {
		action(int64(base+a), int64(a%4), perAction, func(i int) int { return (a*perAction + i) % paths })
	}
	action(int64(base+small), int64(store.ActionGitOp), paths, func(i int) int { return i })
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	db.Close()
	b.Logf("seeded %d actions, %d versions in %v", small+1, versions, time.Since(start).Round(time.Millisecond))

	ctx := context.Background()
	list := func(b *testing.B, known bool) {
		page, rerr := r.timeline(ctx, proto.TimelineListParams{WorkspaceID: id, Limit: 200})
		if rerr != nil {
			b.Fatal(rerr)
		}
		a := page.Actions[0]
		if a.Files != paths || (a.Restorable != nil) != known || known && *a.Restorable != paths {
			b.Fatalf("first action %+v, restorable %v; want the checkout of %d files, all restorable, known %v", a, a.Restorable, paths, known)
		}
	}
	// cold: no summary is kept (after a daemon start, a GC or a purge), so
	// the page leaves them out and starts the fill; fill: the background
	// fill of that page, until the summaries are kept; warm: they are kept.
	// P1-NFR-11 applies to cold and warm.
	for _, name := range []string{"cold", "fill", "warm"} {
		b.Run(name, func(b *testing.B) {
			if name == "warm" {
				r.fills.Wait()
				r.summaries.drop(id)
				list(b, false)
				r.fills.Wait()
			}
			for b.Loop() {
				switch name {
				case "cold":
					b.StopTimer()
					r.fills.Wait()
					r.summaries.drop(id)
					b.StartTimer()
					list(b, false)
				case "fill":
					r.summaries.drop(id)
					list(b, false)
					r.fills.Wait()
				default:
					list(b, true)
				}
			}
			ms := float64(b.Elapsed().Microseconds()) / 1000 / float64(b.N)
			b.ReportMetric(ms, "ms/op")
			if name != "fill" && ms > 300 {
				b.Errorf("%.1f ms per first page, target 300 ms (P1-NFR-11)", ms)
			}
		})
	}
	r.fills.Wait()
}
