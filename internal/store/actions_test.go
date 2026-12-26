package store

// Tests of the Timeline queries (T1.3.6).

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// timelineDB is a workspace database that the tests fill row by row.
type timelineDB struct {
	t      *testing.T
	m      *Meta
	labels *LabelCipher
	paths  map[string]int64
}

// The label key and workspace id of the tests.
var (
	labelKey = [MasterKeySize]byte{9, 8, 7}
	labelWS  = [16]byte{6, 5, 4}
)

func newLabelCipher(t testing.TB) *LabelCipher {
	t.Helper()
	c, err := NewLabelCipher(labelKey, labelWS)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newTimelineDB(t *testing.T) *timelineDB {
	t.Helper()
	m := mustOpen(t, t.TempDir())
	t.Cleanup(func() { m.Close() })
	return &timelineDB{t: t, m: m, labels: newLabelCipher(t), paths: map[string]int64{}}
}

func (d *timelineDB) exec(query string, args ...any) sql.Result {
	d.t.Helper()
	res, err := d.m.db.Exec(query, args...)
	if err != nil {
		d.t.Fatalf("%s: %v", query, err)
	}
	return res
}

// path returns the id of rel, adding it as first seen at firstSeq.
func (d *timelineDB) path(rel string, firstSeq int64) int64 {
	d.t.Helper()
	if id, ok := d.paths[rel]; ok {
		return id
	}
	id, err := d.exec(`INSERT INTO paths(rel_path, first_seen_seq) VALUES (?, ?)`, rel, firstSeq).LastInsertId()
	if err != nil {
		d.t.Fatal(err)
	}
	d.paths[rel] = id
	return id
}

// action adds an actions row. endedSeq and endedMS 0 store NULL, label ""
// stores NULL; any other label is sealed as AddActions seals it.
func (d *timelineDB) action(kind ActionKind, label string, startedSeq, endedSeq, startedMS, endedMS int64) int64 {
	d.t.Helper()
	null := func(v int64) any {
		if v == 0 {
			return nil
		}
		return v
	}
	id, err := d.exec(`INSERT INTO actions(kind, started_seq, ended_seq, started_at_ms, ended_at_ms)
		VALUES (?, ?, ?, ?, ?)`, int64(kind), startedSeq, null(endedSeq), startedMS, null(endedMS)).LastInsertId()
	if err != nil {
		d.t.Fatal(err)
	}
	if label != "" {
		sealed := d.labels.Seal(ActionRow{ID: id, Kind: int64(kind), StartedSeq: startedSeq, StartedAtMS: startedMS}, label)
		d.exec(`UPDATE actions SET label = ? WHERE id = ?`, sealed, id)
	}
	return id
}

// Version kinds of the versions table.
const (
	vContent   = 0
	vTombstone = 1
	vSymlink   = 2
	vMissed    = 3
)

// version adds a versions row of rel at seq; actionID 0 stores NULL, and a
// tombstone or missed marker has no size.
func (d *timelineDB) version(rel string, seq int64, kind int, size, actionID int64) {
	d.t.Helper()
	var sz, act any
	if kind == vContent || kind == vSymlink {
		sz = size
	}
	if actionID != 0 {
		act = actionID
	}
	d.exec(`INSERT INTO versions(path_id, seq, kind, size, captured_at_ms, action_id) VALUES (?, ?, ?, ?, 0, ?)`,
		d.path(rel, seq), seq, kind, sz, act)
}

func (d *timelineDB) gap(fromMS, toMS int64, reason string) {
	d.t.Helper()
	var to any
	if toMS != 0 {
		to = toMS
	}
	d.exec(`INSERT INTO gaps(from_ms, to_ms, reason) VALUES (?, ?, ?)`, fromMS, to, reason)
}

func (d *timelineDB) list(q TimelineQuery) ([]TimelineAction, int64) {
	d.t.Helper()
	page, next, err := d.m.Timeline(context.Background(), d.labels, q)
	if err != nil {
		d.t.Fatalf("Timeline(%+v): %v", q, err)
	}
	return page, next
}

func actionIDs(page []TimelineAction) []int64 {
	out := []int64{}
	for _, a := range page {
		out = append(out, a.ID)
	}
	return out
}

func TestActionKindNames(t *testing.T) {
	for k := ActionTerminalCommand; int(k) < len(actionKindNames); k++ {
		got, ok := ParseActionKind(k.String())
		if !ok || got != k {
			t.Errorf("ParseActionKind(%q) = %v, %v, want %v", k.String(), got, ok, k)
		}
	}
	for k, want := range map[ActionKind]string{
		ActionTerminalCommand: "terminal_command", ActionGitOp: "git_op", ActionEditorSession: "editor_session",
		ActionExternalBurst: "external_burst", ActionRestore: "restore", ActionManualCheckpoint: "manual_checkpoint",
		ActionKind(99): "ActionKind(99)",
	} {
		if got := k.String(); got != want {
			t.Errorf("ActionKind(%d).String() = %q, want %q", int(k), got, want)
		}
	}
	for _, s := range []string{"", "bogus", "Terminal_Command", "ActionKind(1)"} {
		if _, ok := ParseActionKind(s); ok {
			t.Errorf("ParseActionKind(%q) is ok", s)
		}
	}
}

// Pages come newest first; each page's next is the Before of the following
// one, and the last page has none.
func TestTimelinePages(t *testing.T) {
	d := newTimelineDB(t)
	bySeq := map[int64]int64{}
	for s := int64(10); s <= 100; s += 10 {
		id := d.action(ActionExternalBurst, "", s, s, s*100, s*100)
		d.version(fmt.Sprintf("f%d", s), s, vContent, 1, id)
		bySeq[s] = id
	}
	want := func(seqs ...int64) []int64 {
		out := []int64{}
		for _, s := range seqs {
			out = append(out, bySeq[s])
		}
		return out
	}
	steps := []struct {
		page []int64
		next int64
	}{
		{want(100, 90, 80), 80},
		{want(70, 60, 50), 50},
		{want(40, 30, 20), 20},
		{want(10), 0},
	}
	before := int64(math.MaxInt64)
	for i, st := range steps {
		page, next := d.list(TimelineQuery{Before: before, Limit: 3})
		if !slices.Equal(actionIDs(page), st.page) || next != st.next {
			t.Fatalf("page %d: %v next %d, want %v next %d", i, actionIDs(page), next, st.page, st.next)
		}
		before = next
	}
	if page, next := d.list(TimelineQuery{Before: 55, Limit: 3}); !slices.Equal(actionIDs(page), want(50, 40, 30)) || next != 30 {
		t.Errorf("before 55: %v next %d", actionIDs(page), next)
	}
	if page, next := d.list(TimelineQuery{Before: 10, Limit: 3}); len(page) != 0 || next != 0 {
		t.Errorf("before 10: %v next %d, want none", actionIDs(page), next)
	}
	if page, next := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10}); len(page) != 10 || next != 0 {
		t.Errorf("limit 10 of 10: %d actions next %d, want 10 and no next", len(page), next)
	}
}

// Actions with the same started_seq are never split across pages, so a
// cursor of one seq skips none and repeats none.
func TestTimelinePageTies(t *testing.T) {
	d := newTimelineDB(t)
	a50 := d.action(ActionExternalBurst, "", 50, 50, 5000, 5000)
	a40 := d.action(ActionManualCheckpoint, "first", 40, 40, 4000, 4000)
	b40 := d.action(ActionManualCheckpoint, "second", 40, 40, 4000, 4000)
	c40 := d.action(ActionManualCheckpoint, "third", 40, 40, 4000, 4000)
	a30 := d.action(ActionExternalBurst, "", 30, 30, 3000, 3000)

	steps := []struct {
		before int64
		page   []int64
		next   int64
	}{
		// The tie at 40 would cross the page end: it moves to the next page.
		{math.MaxInt64, []int64{a50}, 50},
		// The tie alone is more than a page: the page holds all of it.
		{50, []int64{c40, b40, a40}, 40},
		{40, []int64{a30}, 0},
	}
	for i, st := range steps {
		page, next := d.list(TimelineQuery{Before: st.before, Limit: 2})
		if !slices.Equal(actionIDs(page), st.page) || next != st.next {
			t.Fatalf("step %d: %v next %d, want %v next %d", i, actionIDs(page), next, st.page, st.next)
		}
	}
	// A page that ends after the tie keeps it whole.
	if page, next := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 4}); !slices.Equal(actionIDs(page), []int64{a50, c40, b40, a40}) || next != 40 {
		t.Errorf("limit 4: %v next %d", actionIDs(page), next)
	}
}

func TestTimelineCounts(t *testing.T) {
	d := newTimelineDB(t)
	// History from before the action.
	d.version("a.txt", 1, vContent, 10, 0)
	d.version("c.txt", 2, vContent, 30, 0)
	d.path("e.txt", 3) // its rows before the action were removed by GC
	d.version("f.txt", 4, vTombstone, 0, 0)
	d.version("g.txt", 5, vContent, 8, 0)

	a := d.action(ActionTerminalCommand, "make clean all", 10, 19, 10_000, 12_000)
	d.version("a.txt", 10, vContent, 15, a) // modified twice: the newest counts
	d.version("a.txt", 11, vContent, 20, a)
	d.version("b.txt", 12, vContent, 7, a)                   // created
	d.version("c.txt", 13, vTombstone, 0, a)                 // deleted: its size before counts
	d.version("d.txt", 14, vContent, 5, a)                   // created and deleted inside the action
	d.version("d.txt", 15, vTombstone, 0, a)                 //
	d.version("e.txt", 16, vContent, 9, a)                   // existed before, rows gone: modified
	d.version("f.txt", 17, vContent, 4, a)                   // deleted before: created
	d.version("g.txt", 18, vMissed, 0, a)                    // a change not captured: modified
	d.version("link", 19, vSymlink, 3, a)                    // a symlink exists: created
	b := d.action(ActionEditorSession, "", 30, 0, 30_000, 0) // still open
	d.version("h.txt", 30, vContent, 100, b)
	d.version("a.txt", 40, vContent, 1, 0) // after the action: not counted
	c := d.action(ActionManualCheckpoint, "before refactor", 50, 50, 50_000, 50_000)

	page, _ := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10})
	want := []TimelineAction{
		{ID: c, Kind: ActionManualCheckpoint, Label: "before refactor", StartedSeq: 50, EndedSeq: 50, StartedAtMS: 50_000, EndedAtMS: 50_000},
		{ID: b, Kind: ActionEditorSession, StartedSeq: 30, StartedAtMS: 30_000, Files: 1, Path: "h.txt", Created: 1, BytesChanged: 100},
		{ID: a, Kind: ActionTerminalCommand, Label: "make clean all", StartedSeq: 10, EndedSeq: 19, StartedAtMS: 10_000, EndedAtMS: 12_000,
			Files: 8, Created: 3, Modified: 3, Deleted: 1, BytesChanged: 20 + 7 + 30 + 9 + 4 + 0 + 3},
	}
	if !slices.Equal(page, want) {
		t.Errorf("page:\n got %+v\nwant %+v", page, want)
	}
}

func TestTimelineFilters(t *testing.T) {
	d := newTimelineDB(t)
	a1 := d.action(ActionTerminalCommand, "pytest", 10, 10, 1000, 1000)
	d.version("src/a.py", 10, vContent, 1, a1)
	a2 := d.action(ActionGitOp, "checkout: moving from main to fix", 20, 20, 2000, 2000)
	d.version("README.md", 20, vContent, 1, a2)
	a3 := d.action(ActionExternalBurst, "", 30, 31, 3000, 3000)
	d.version("src/lib/b.py", 30, vContent, 1, a3)
	d.version("docs/x.md", 31, vContent, 1, a3)
	a4 := d.action(ActionManualCheckpoint, "cp", 40, 40, 4000, 4000)

	all := int64(math.MaxInt64)
	tests := []struct {
		name string
		q    TimelineQuery
		want []int64
	}{
		{"none", TimelineQuery{}, []int64{a4, a3, a2, a1}},
		{"kinds", TimelineQuery{Kinds: []ActionKind{ActionTerminalCommand, ActionExternalBurst}}, []int64{a3, a1}},
		{"one kind", TimelineQuery{Kinds: []ActionKind{ActionManualCheckpoint}}, []int64{a4}},
		{"since", TimelineQuery{SinceMS: 2000}, []int64{a4, a3, a2}},
		{"until is exclusive", TimelineQuery{UntilMS: 3000}, []int64{a2, a1}},
		{"since and until", TimelineQuery{SinceMS: 2000, UntilMS: 3000}, []int64{a2}},
		{"glob across folders", TimelineQuery{Path: "src/*.py"}, []int64{a3, a1}},
		{"glob on extension", TimelineQuery{Path: "*.md"}, []int64{a3, a2}},
		{"glob under folder", TimelineQuery{Path: "src/lib/*"}, []int64{a3}},
		{"exact path", TimelineQuery{Path: "README.md"}, []int64{a2}},
		{"glob is case sensitive", TimelineQuery{Path: "readme.md"}, []int64{}},
		{"glob set", TimelineQuery{Path: "src/[a]*"}, []int64{a1}},
		{"no match", TimelineQuery{Path: "nothing"}, []int64{}},
		{"every path keeps no versionless action", TimelineQuery{Path: "*"}, []int64{a3, a2, a1}},
		{"all filters", TimelineQuery{Path: "*.py", Kinds: []ActionKind{ActionExternalBurst}, SinceMS: 1000, UntilMS: 5000}, []int64{a3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.q.Before, tt.q.Limit = all, 10
			page, next := d.list(tt.q)
			if !slices.Equal(actionIDs(page), tt.want) || next != 0 {
				t.Errorf("got %v next %d, want %v", actionIDs(page), next, tt.want)
			}
		})
	}

	// The counts of a filtered action cover all its files.
	page, _ := d.list(TimelineQuery{Before: all, Limit: 10, Path: "src/*"})
	if len(page) != 2 || page[0].Files != 2 || page[0].Created != 2 {
		t.Errorf("filtered page %+v, want a3 with its 2 files first", page)
	}

	// Paging goes over the filtered actions only.
	before, got := all, []int64{}
	for range 5 {
		page, next := d.list(TimelineQuery{Before: before, Limit: 1, Path: "*"})
		got = append(got, actionIDs(page)...)
		if next == 0 {
			break
		}
		before = next
	}
	if !slices.Equal(got, []int64{a3, a2, a1}) {
		t.Errorf("paged by one with a path filter: %v", got)
	}
}

// An action is paused when it started inside a gap with reason paused; an
// open pause has no end.
func TestTimelinePaused(t *testing.T) {
	d := newTimelineDB(t)
	d.gap(5000, 8000, "paused")
	d.gap(0, 100_000, "daemon_stopped")
	d.gap(10_000, 0, "paused")
	want := map[int64]bool{}
	for i, at := range []int64{4999, 5000, 7999, 8000, 9999, 10_000, 50_000} {
		id := d.action(ActionExternalBurst, "", int64(i+1), int64(i+1), at, at)
		want[id] = at >= 5000 && at < 8000 || at >= 10_000
	}
	page, _ := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10})
	if len(page) != len(want) {
		t.Fatalf("%d actions, want %d", len(page), len(want))
	}
	for _, a := range page {
		if a.Paused != want[a.ID] {
			t.Errorf("action at %d ms: paused %v, want %v", a.StartedAtMS, a.Paused, want[a.ID])
		}
	}
}

// A row the binary cannot name is an error, not a guess.
func TestTimelineUnknownKind(t *testing.T) {
	d := newTimelineDB(t)
	d.action(ActionKind(42), "", 1, 1, 1, 1)
	if _, _, err := d.m.Timeline(context.Background(), d.labels, TimelineQuery{Before: math.MaxInt64, Limit: 10}); err == nil {
		t.Error("no error for an actions row of kind 42")
	}
}

// BenchmarkTimeline100k measures the Timeline over 100k actions (P1-FR-47,
// P1-NFR-11): each action has 3 versions over 20k paths, so most paths have
// versions before the action. "first page" opens the database as the daemon
// does on every call and fails above the 300 ms of P1-NFR-11.
//
//	go test -run '^$' -bench Timeline100k -benchtime 20x ./internal/store
func BenchmarkTimeline100k(b *testing.B) {
	const actions, perAction, paths, pageSize = 100_000, 3, 20_000, 200
	dir := b.TempDir()
	m, err := OpenMeta(context.Background(), dir)
	if err != nil {
		b.Fatal(err)
	}
	defer m.Close()
	start := time.Now()
	seedTimeline(b, m, actions, perAction, paths)
	b.Logf("seeded %d actions, %d versions in %v", actions, actions*perAction, time.Since(start).Round(time.Millisecond))
	ctx := context.Background()
	all := int64(math.MaxInt64)
	labels := newLabelCipher(b)

	run := func(name string, q TimelineQuery, open bool, maxMS float64) {
		b.Run(name, func(b *testing.B) {
			n := 0
			for b.Loop() {
				mm := m
				if open {
					if mm, err = OpenExistingMeta(ctx, dir); err != nil {
						b.Fatal(err)
					}
				}
				page, _, err := mm.Timeline(ctx, labels, q)
				if err != nil {
					b.Fatal(err)
				}
				n = len(page)
				if open {
					mm.Close()
				}
			}
			ms := float64(b.Elapsed().Microseconds()) / 1000 / float64(b.N)
			b.ReportMetric(ms, "ms/op")
			b.ReportMetric(float64(n), "actions")
			if maxMS > 0 && ms > maxMS {
				b.Errorf("%.1f ms per page, target %.0f ms", ms, maxMS)
			}
		})
	}
	run("first page", TimelineQuery{Before: all, Limit: pageSize}, true, 300)
	run("first page, query only", TimelineQuery{Before: all, Limit: pageSize}, false, 0)
	run("largest page", TimelineQuery{Before: all, Limit: 500}, false, 0)
	run("middle page", TimelineQuery{Before: actions / 2 * perAction, Limit: pageSize}, false, 0)
	run("last page", TimelineQuery{Before: 100 * perAction, Limit: pageSize}, false, 0)
	run("kind filter", TimelineQuery{Before: all, Limit: pageSize, Kinds: []ActionKind{ActionGitOp}}, false, 0)
	run("time filter", TimelineQuery{Before: all, Limit: pageSize, SinceMS: 10_000_000, UntilMS: 20_000_000}, false, 0)
	run("path filter, 1 in 100 paths", TimelineQuery{Before: all, Limit: pageSize, Path: "src/pkg007/*"}, false, 0)
	run("path filter, no match", TimelineQuery{Before: all, Limit: pageSize, Path: "nothing/*"}, false, 0)
}

// seedTimeline writes actions actions of perAction versions each, one
// second apart, cycling through paths paths and the four Phase 1 kinds that
// hold versions, with a paused gap over the last thousand. Each has a
// sealed label.
func seedTimeline(b *testing.B, m *Meta, actions, perAction, paths int) {
	b.Helper()
	labels := newLabelCipher(b)
	tx, err := m.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	prep := func(q string) *sql.Stmt {
		s, err := tx.Prepare(q)
		if err != nil {
			b.Fatal(err)
		}
		return s
	}
	addPath := prep(`INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (?, ?, ?)`)
	addAction := prep(`INSERT INTO actions(id, kind, started_seq, ended_seq, started_at_ms, ended_at_ms, label) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	addVersion := prep(`INSERT INTO versions(path_id, seq, kind, size, captured_at_ms, action_id) VALUES (?, ?, ?, ?, ?, ?)`)
	for p := range paths {
		if _, err := addPath.Exec(p+1, filepath.ToSlash(fmt.Sprintf("src/pkg%03d/file%05d.go", p%100, p)), 1); err != nil {
			b.Fatal(err)
		}
	}
	kinds := []ActionKind{ActionTerminalCommand, ActionGitOp, ActionEditorSession, ActionExternalBurst}
	for a := range actions {
		first := int64(a*perAction + 1)
		at := int64(a) * 1000
		kind := int64(kinds[a%len(kinds)])
		label := labels.Seal(ActionRow{ID: int64(a + 1), Kind: kind, StartedSeq: first, StartedAtMS: at},
			fmt.Sprintf("npm run build -- --step %d", a))
		if _, err := addAction.Exec(a+1, kind, first, first+int64(perAction)-1, at, at+500, label); err != nil {
			b.Fatal(err)
		}
		for v := range perAction {
			seq := first + int64(v)
			kind := vContent
			if (a+v)%10 == 0 {
				kind = vTombstone
			}
			var size any
			if kind == vContent {
				size = 1000 + seq%5000
			}
			if _, err := addVersion.Exec((a*perAction+v)%paths+1, seq, kind, size, at, a+1); err != nil {
				b.Fatal(err)
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO gaps(from_ms, to_ms, reason) VALUES (?, NULL, 'paused')`, int64(actions-1000)*1000); err != nil {
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
}

// A page finds its actions rows by the index of migration 5, so its cost
// does not grow with the history; the sorts left are of the page's own rows
// (BenchmarkTimeline100k).
func TestTimelinePlanUsesIndex(t *testing.T) {
	d := newTimelineDB(t)
	for _, where := range []string{"a.started_seq < ?", "a.started_seq < ? AND a.kind IN (?)"} {
		args := []any{int64(math.MaxInt64)}
		if strings.Contains(where, "kind") {
			args = append(args, 1)
		}
		rows, err := d.m.db.Query("EXPLAIN QUERY PLAN "+fmt.Sprintf(timelineQuery, where), append(args, 201)...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		text := strings.Join(plan, "\n")
		if !strings.Contains(text, "actions_started") {
			t.Errorf("%s: plan does not use actions_started:\n%s", where, text)
		}
	}
}
