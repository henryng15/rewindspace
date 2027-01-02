//go:build linux

package capture

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The synthetic workspace of the memory test and the benchmarks: half a
// JS monorepo (packages/<pkg>/src/<area>/<feature>/<Component>/<file>)
// and half a Go module with vendored dependencies
// (vendor/github.com/<org>/<repo>/<pkg>/<sub>/<file>), so paths share
// deep directory prefixes the way real repositories do.
var (
	jsPackages = []string{
		"web-dashboard", "mobile-app", "design-system", "api-client", "shared-utils",
		"admin-console", "billing-service", "notifications", "auth-gateway", "search-indexer",
		"analytics-pipeline", "checkout-flow", "user-profile", "media-uploader", "feature-flags",
		"i18n-messages", "graphql-schema", "e2e-tests", "cli-tools", "docs-site",
	}
	jsAreas    = []string{"components", "features", "hooks", "pages", "utils", "services", "store"}
	jsFeatures = []string{
		"account", "billing", "checkout", "dashboard", "editor", "invoices",
		"onboarding", "reports", "search", "settings", "subscriptions", "team",
	}
	jsComponents = []string{"DataTable", "FilterPanel", "InvoiceList", "ModalDialog", "NavigationBar", "UserAvatar"}
	jsFiles      = []string{"%s.tsx", "%s.test.tsx", "%s.module.css", "%s.stories.tsx", "index.ts"}

	goOrgs = []string{
		"prometheus", "grpc-ecosystem", "hashicorp", "kubernetes", "golang",
		"spf13", "stretchr", "uber-go", "open-telemetry", "aws",
	}
	goRepos = []string{
		"client-golang", "go-grpc-middleware", "terraform-plugin-sdk", "apimachinery", "protobuf",
		"cobra", "testify", "zap", "opentelemetry-go", "aws-sdk-go-v2",
	}
	goPkgs  = []string{"internal", "pkg", "encoding", "transport", "metrics", "config", "storage", "runtime", "util", "api"}
	goSubs  = []string{"v1", "codec", "middleware", "testutil", "types"}
	goFiles = []string{
		"client.go", "client_test.go", "doc.go", "errors.go", "options.go",
		"server.go", "server_test.go", "types.go", "zz_generated_deepcopy.go", "helpers_linux.go",
	}
)

// digits splits i into mixed-radix digits, the last list varying fastest.
func digits(i int, lists ...[]string) []string {
	out := make([]string, len(lists))
	for k := len(lists) - 1; k >= 0; k-- {
		out[k] = lists[k][i%len(lists[k])]
		i /= len(lists[k])
	}
	return out
}

// synthPath returns the i-th path of the synthetic workspace (at most
// 100800 distinct paths): even i from the JS half, odd i from the Go half.
func synthPath(i int) string {
	if i%2 == 0 {
		d := digits(i/2, jsPackages, jsAreas, jsFeatures, jsComponents, jsFiles)
		comp := strings.ToUpper(d[2][:1]) + d[2][1:] + d[3]
		file := d[4]
		if strings.Contains(file, "%s") {
			file = fmt.Sprintf(file, comp)
		}
		return "packages/" + d[0] + "/src/" + d[1] + "/" + d[2] + "/" + comp + "/" + file
	}
	d := digits(i/2, goOrgs, goRepos, goPkgs, goSubs, goFiles)
	return "vendor/github.com/" + d[0] + "/" + d[1] + "/" + d[2] + "/" + d[3] + "/" + d[4]
}

// entryFor is a distinct entry for the i-th path.
func entryFor(i int) Entry {
	return Entry{
		Stat: Stat{
			Mode:    0o100644,
			Size:    int64(1000 + i),
			MtimeNs: 1_766_000_000_000_000_000 + int64(i),
			CtimeNs: 1_766_000_000_000_000_001 + int64(i),
			Inode:   uint64(4_000_000 + i),
		},
		Version:  int64(i + 1),
		State:    PathClean,
		Deadline: int64(i) * 7,
	}
}

// set stores e for path and fails the test on an error.
func set(t testing.TB, tab *Table, path string, e Entry) {
	t.Helper()
	if err := tab.Upsert(path, func(old *Entry) { *old = e }); err != nil {
		t.Fatalf("Upsert(%q): %v", path, err)
	}
}

// contents returns every entry of the subtree dir of tab.
func contents(tab *Table, dir string) map[string]Entry {
	got := map[string]Entry{}
	for p, e := range tab.Subtree(dir) {
		got[p] = e
	}
	return got
}

// prefixes counts the distinct path nodes the paths need: every path and
// every directory above it, plus the root.
func prefixes(paths []string) int {
	seen := map[string]bool{}
	for _, p := range paths {
		for {
			seen[p] = true
			i := strings.LastIndexByte(p, '/')
			if i < 0 {
				break
			}
			p = p[:i]
		}
	}
	return len(seen) + 1
}

// heapInUse returns the live heap after a full collection.
func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// TestTableMemory100k is the Done when of T1.2.5: 100k paths of a
// realistic workspace take at most 15 MiB of heap, and Bytes, the figure
// the RSS ceiling logic (P1-FR-73) will read, is within 5% of the heap
// the table really holds.
func TestTableMemory100k(t *testing.T) {
	const n = 100_000
	before := heapInUse()
	tab := NewTable()
	pathBytes := 0
	for i := range n {
		p := synthPath(i)
		pathBytes += len(p)
		set(t, tab, p, entryFor(i))
	}
	after := heapInUse()
	if tab.Len() != n {
		t.Fatalf("Len = %d, want %d", tab.Len(), n)
	}
	for _, i := range []int{0, 1, n / 2, n - 1} {
		if e, ok := tab.Lookup(synthPath(i)); !ok || e != entryFor(i) {
			t.Fatalf("Lookup(%q) = %+v, %v; want %+v", synthPath(i), e, ok, entryFor(i))
		}
	}
	heap := int64(after) - int64(before)
	acct := tab.Bytes()
	runtime.KeepAlive(tab)
	t.Logf("%d paths (%d nodes, mean path %d bytes): heap %d bytes (%.1f MiB, %.0f bytes/path), Bytes() %d",
		n, tab.nodesInUse(), pathBytes/n, heap, float64(heap)/(1<<20), float64(heap)/n, acct)
	if heap > 15<<20 {
		t.Errorf("heap %d bytes for %d paths, want at most 15 MiB", heap, n)
	}
	if diff := acct - heap; max(diff, -diff) > heap/20 {
		t.Errorf("Bytes() = %d, measured heap %d: off by %d, more than 5%%", acct, heap, diff)
	}
}

// TestTableLookupUpsert checks the entry round trip and that Upsert sees
// the stored entry.
func TestTableLookupUpsert(t *testing.T) {
	tab := NewTable()
	if _, ok := tab.Lookup("a.txt"); ok {
		t.Fatal("empty table has a.txt")
	}
	set(t, tab, "a.txt", entryFor(1))
	set(t, tab, "src/main.go", entryFor(2))
	set(t, tab, "src/lib/util.go", entryFor(3))
	for p, i := range map[string]int{"a.txt": 1, "src/main.go": 2, "src/lib/util.go": 3} {
		if e, ok := tab.Lookup(p); !ok || e != entryFor(i) {
			t.Errorf("Lookup(%q) = %+v, %v; want %+v", p, e, ok, entryFor(i))
		}
	}
	for _, p := range []string{"src", "src/lib", "src/main", "src/main.go/x", "b.txt", "SRC/main.go"} {
		if e, ok := tab.Lookup(p); ok {
			t.Errorf("Lookup(%q) = %+v, want none", p, e)
		}
	}
	if tab.Len() != 3 {
		t.Errorf("Len = %d, want 3", tab.Len())
	}

	var seen Entry
	err := tab.Upsert("src/main.go", func(e *Entry) {
		seen = *e
		e.State = PathDirty
		e.Deadline = 99
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen != entryFor(2) {
		t.Errorf("Upsert saw %+v, want %+v", seen, entryFor(2))
	}
	want := entryFor(2)
	want.State, want.Deadline = PathDirty, 99
	if e, _ := tab.Lookup("src/main.go"); e != want {
		t.Errorf("after Upsert: %+v, want %+v", e, want)
	}
	if tab.Len() != 3 {
		t.Errorf("Len after update = %d, want 3", tab.Len())
	}

	// A new path is seen as the zero entry, and leaving State zero
	// stores nothing: an update of known paths only.
	err = tab.Upsert("new/x.txt", func(e *Entry) {
		seen = *e
		e.Version = 5
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen != (Entry{}) {
		t.Errorf("Upsert of a new path saw %+v, want the zero entry", seen)
	}
	if _, ok := tab.Lookup("new/x.txt"); ok {
		t.Error("an entry left with State 0 was stored")
	}
	if got, want := tab.nodesInUse(), prefixes([]string{"a.txt", "src/main.go", "src/lib/util.go"}); got != want {
		t.Errorf("nodes in use = %d, want %d: the unstored path left nodes", got, want)
	}
	// Setting State to zero on a stored entry removes it.
	if err := tab.Upsert("a.txt", func(e *Entry) { e.State = 0 }); err != nil {
		t.Fatal(err)
	}
	if _, ok := tab.Lookup("a.txt"); ok || tab.Len() != 2 {
		t.Errorf("a.txt still there (Len %d) after its State was set to 0", tab.Len())
	}
}

// TestTableFileAndDir checks a path that holds an entry and is also the
// directory of other entries, as after a file is replaced by a directory
// before the file's delete is handled.
func TestTableFileAndDir(t *testing.T) {
	tab := NewTable()
	set(t, tab, "a", entryFor(1))
	set(t, tab, "a/b", entryFor(2))
	if e, ok := tab.Lookup("a"); !ok || e != entryFor(1) {
		t.Errorf("Lookup(a) = %+v, %v", e, ok)
	}
	if e, ok := tab.Delete("a"); !ok || e != entryFor(1) {
		t.Errorf("Delete(a) = %+v, %v; want %+v", e, ok, entryFor(1))
	}
	if e, ok := tab.Lookup("a/b"); !ok || e != entryFor(2) {
		t.Errorf("Lookup(a/b) after Delete(a) = %+v, %v", e, ok)
	}
	if _, ok := tab.Delete("a"); ok {
		t.Error("second Delete(a) found an entry")
	}
	if _, ok := tab.Delete("a/b"); !ok {
		t.Error("Delete(a/b) found nothing")
	}
	if tab.Len() != 0 || tab.nodesInUse() != 1 {
		t.Errorf("empty table: Len %d, nodes %d; want 0, 1", tab.Len(), tab.nodesInUse())
	}
}

// TestTableInvalidPath checks that paths that are not clean relative
// paths with components the kernel allows are refused and change
// nothing.
func TestTableInvalidPath(t *testing.T) {
	tab := NewTable()
	set(t, tab, "ok.txt", entryFor(1))
	long := strings.Repeat("x", 256)
	for _, p := range []string{"", ".", "/a", "a/", "a//b", "./a", "a/./b", "../a", "a/..", long, "d/" + long} {
		called := false
		err := tab.Upsert(p, func(e *Entry) { called = true; e.State = PathDirty })
		if !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Upsert(%q): %v, want ErrInvalidPath", p, err)
		}
		if called {
			t.Errorf("Upsert(%q) called fn", p)
		}
		if _, ok := tab.Lookup(p); ok {
			t.Errorf("Lookup(%q) found an entry", p)
		}
	}
	if tab.Len() != 1 || tab.nodesInUse() != 2 {
		t.Errorf("Len %d, nodes %d; want 1, 2", tab.Len(), tab.nodesInUse())
	}
	// The longest component the kernel allows (NAME_MAX) is fine.
	set(t, tab, "d/"+long[:255], entryFor(2))
	if _, ok := tab.Lookup("d/" + long[:255]); !ok {
		t.Error("a 255-byte component was not stored")
	}
}

// TestTableSubtree checks subtree iteration and subtree delete, the
// operations of a directory removal or move (phase 1 section 5.4).
func TestTableSubtree(t *testing.T) {
	paths := []string{"a.txt", "ab/x", "a/b.txt", "a/b/c.txt", "a/b/d/e.txt", "a/bc/f.txt", "z/y/x/w.txt"}
	fill := func() *Table {
		tab := NewTable()
		for i, p := range paths {
			set(t, tab, p, entryFor(i))
		}
		return tab
	}
	want := func(keep func(p string) bool) map[string]Entry {
		m := map[string]Entry{}
		for i, p := range paths {
			if keep(p) {
				m[p] = entryFor(i)
			}
		}
		return m
	}
	tab := fill()
	for _, dir := range []string{".", "a", "a/b", "a/b/c.txt", "a/bc", "z", "z/y/x/w.txt", "missing", "a/b/c.txt/x", "a/b/c"} {
		w := want(func(p string) bool { return inSubtree(p, dir) })
		if got := contents(tab, dir); !maps.Equal(got, w) {
			t.Errorf("Subtree(%q) = %v, want %v", dir, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(w)))
		}
		stats := map[string]Stat{}
		for p, st := range tab.SubtreeStats(dir) {
			stats[p] = st
		}
		if len(stats) != len(w) {
			t.Errorf("SubtreeStats(%q) yields %d paths, want %d", dir, len(stats), len(w))
		}
		for p, e := range w {
			if stats[p] != e.Stat {
				t.Errorf("SubtreeStats(%q)[%q] = %+v, want %+v", dir, p, stats[p], e.Stat)
			}
		}
	}
	// Stopping early stops.
	n := 0
	for range tab.Subtree(".") {
		n++
		break
	}
	if n != 1 {
		t.Errorf("break after one entry yielded %d", n)
	}

	for _, dir := range []string{"a", "a/b", "a/b/c.txt", "z/y", ".", "missing"} {
		tab := fill()
		removed := map[string]Entry{}
		got := tab.DeleteSubtree(dir, func(p string, e Entry) { removed[p] = e })
		w := want(func(p string) bool { return inSubtree(p, dir) })
		if got != len(w) || !maps.Equal(removed, w) {
			t.Errorf("DeleteSubtree(%q) = %d, removed %v; want %v", dir, got, slices.Sorted(maps.Keys(removed)), slices.Sorted(maps.Keys(w)))
		}
		rest := want(func(p string) bool { return !inSubtree(p, dir) })
		if left := contents(tab, "."); !maps.Equal(left, rest) {
			t.Errorf("after DeleteSubtree(%q): %v, want %v", dir, slices.Sorted(maps.Keys(left)), slices.Sorted(maps.Keys(rest)))
		}
		if tab.Len() != len(rest) {
			t.Errorf("after DeleteSubtree(%q): Len %d, want %d", dir, tab.Len(), len(rest))
		}
		if got, want := tab.nodesInUse(), prefixes(slices.Collect(maps.Keys(rest))); got != want {
			t.Errorf("after DeleteSubtree(%q): %d nodes in use, want %d", dir, got, want)
		}
	}
	// A nil callback is allowed.
	if got := fill().DeleteSubtree("a", nil); got != 4 {
		t.Errorf("DeleteSubtree(a, nil) = %d, want 4", got)
	}
}

// TestTableModel runs random operations on the table and on a map and
// checks after each one that both hold the same entries and that the
// table keeps no node that no entry needs. Paths come from a small tree,
// so deletes, reuse of freed nodes, index deletion and name compaction
// all happen many times.
func TestTableModel(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	names := []string{"a", "b", "src", "lib", "node.js", "x_test.go", "README.md", "deeply-nested-directory"}
	randPath := func() string {
		segs := make([]string, 1+r.IntN(4))
		for i := range segs {
			segs[i] = names[r.IntN(len(names))]
		}
		// A fresh name now and then makes the name arena grow and
		// compact.
		if r.IntN(4) == 0 {
			segs[len(segs)-1] = fmt.Sprintf("tmp-%d.swp", r.IntN(1_000_000))
		}
		return strings.Join(segs, "/")
	}
	tab := NewTable()
	model := map[string]Entry{}
	maxBytes := int64(0)
	for step := range 30_000 {
		p := randPath()
		switch op := r.IntN(10); {
		case op < 4:
			e := entryFor(step)
			e.State = PathState(1 + r.IntN(6))
			set(t, tab, p, e)
			model[p] = e
		case op < 5:
			// Update a known path only.
			_, known := model[p]
			if err := tab.Upsert(p, func(e *Entry) {
				if e.State != 0 {
					e.Deadline++
				}
			}); err != nil {
				t.Fatal(err)
			}
			if known {
				e := model[p]
				e.Deadline++
				model[p] = e
			}
		case op < 8:
			// Delete a path the model holds, or a random one.
			if len(model) > 0 && r.IntN(2) == 0 {
				keys := slices.Sorted(maps.Keys(model))
				p = keys[r.IntN(len(keys))]
			}
			e, ok := tab.Delete(p)
			me, mok := model[p]
			if ok != mok || e != me {
				t.Fatalf("step %d: Delete(%q) = %+v, %v; model %+v, %v", step, p, e, ok, me, mok)
			}
			delete(model, p)
		case op < 9:
			dir := p
			if r.IntN(50) == 0 {
				dir = "."
			} else if i := strings.LastIndexByte(p, '/'); i > 0 && r.IntN(2) == 0 {
				dir = p[:i]
			}
			removed := 0
			got := tab.DeleteSubtree(dir, func(q string, e Entry) {
				if model[q] != e {
					t.Fatalf("step %d: DeleteSubtree(%q) removed %q %+v, model %+v", step, dir, q, e, model[q])
				}
				removed++
			})
			want := 0
			for q := range model {
				if inSubtree(q, dir) {
					delete(model, q)
					want++
				}
			}
			if got != want || removed != want {
				t.Fatalf("step %d: DeleteSubtree(%q) = %d (%d callbacks), want %d", step, dir, got, removed, want)
			}
		default:
			e, ok := tab.Lookup(p)
			me, mok := model[p]
			if ok != mok || e != me {
				t.Fatalf("step %d: Lookup(%q) = %+v, %v; model %+v, %v", step, p, e, ok, me, mok)
			}
		}
		if step%97 == 0 || step == 29_999 {
			if got := contents(tab, "."); !maps.Equal(got, model) {
				t.Fatalf("step %d: table holds %d entries, model %d", step, len(got), len(model))
			}
			if tab.Len() != len(model) {
				t.Fatalf("step %d: Len %d, model %d", step, tab.Len(), len(model))
			}
			if got, want := tab.nodesInUse(), prefixes(slices.Collect(maps.Keys(model))); got != want {
				t.Fatalf("step %d: %d nodes in use, want %d", step, got, want)
			}
		}
		maxBytes = max(maxBytes, tab.Bytes())
	}
	if maxBytes == 0 {
		t.Error("Bytes() was always 0")
	}
}

// TestTableChurnBounded checks that memory stays bounded when paths come
// and go, as editor temp files do: freed nodes and the names of deleted
// paths are reused or compacted, not kept.
func TestTableChurnBounded(t *testing.T) {
	tab := NewTable()
	for i := range 1000 {
		set(t, tab, synthPath(i), entryFor(i))
	}
	base := tab.Bytes()
	var peak int64
	for i := range 200_000 {
		p := fmt.Sprintf("packages/web-dashboard/src/.Editor.tsx.%d.tmp", i)
		set(t, tab, p, entryFor(i))
		if _, ok := tab.Delete(p); !ok {
			t.Fatalf("Delete(%q) found nothing", p)
		}
		peak = max(peak, tab.Bytes())
	}
	t.Logf("1000 paths: %d bytes; peak during churn %d bytes", base, peak)
	if base == 0 || peak > 2*base+64<<10 {
		t.Errorf("Bytes() grew from %d to %d under churn of 200k temp paths", base, peak)
	}
	if tab.Len() != 1000 {
		t.Errorf("Len = %d, want 1000", tab.Len())
	}
	for _, i := range []int{0, 999} {
		if e, ok := tab.Lookup(synthPath(i)); !ok || e != entryFor(i) {
			t.Errorf("Lookup(%q) after churn = %+v, %v", synthPath(i), e, ok)
		}
	}
}

// TestTableConcurrent runs writers, readers and iterators at once; with
// -race it checks that the table is safe for the goroutines of the
// capture pipeline (watcher events, reconcile scans, reader and commit
// results).
func TestTableConcurrent(t *testing.T) {
	tab := NewTable()
	for i := range 2000 {
		set(t, tab, synthPath(i), entryFor(i))
	}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(g), 9))
			for k := range 3000 {
				i := r.IntN(4000)
				p := synthPath(i)
				switch r.IntN(4) {
				case 0:
					e := entryFor(i)
					if err := tab.Upsert(p, func(old *Entry) { *old = e }); err != nil {
						t.Errorf("Upsert(%q): %v", p, err)
					}
				case 1:
					tab.Delete(p)
				case 2:
					if e, ok := tab.Lookup(p); ok && e.Stat != entryFor(i).Stat {
						t.Errorf("Lookup(%q) = %+v, want stat %+v", p, e, entryFor(i).Stat)
					}
				default:
					if k%100 == 0 {
						dir := p[:strings.LastIndexByte(p, '/')]
						for q, e := range tab.Subtree(dir) {
							if !inSubtree(q, dir) || e.State == 0 {
								t.Errorf("Subtree(%q) yielded %q %+v", dir, q, e)
							}
						}
						_ = tab.Bytes()
						_ = tab.Len()
					}
				}
			}
		})
	}
	wg.Go(func() {
		for range 20 {
			tab.DeleteSubtree("packages/web-dashboard/src/hooks", nil)
		}
	})
	wg.Wait()
	n := 0
	for range tab.Subtree(".") {
		n++
	}
	if n != tab.Len() {
		t.Errorf("Subtree(.) yields %d, Len %d", n, tab.Len())
	}
}

// TestScanWithTable checks that the table serves as the scanner's known
// state (T1.2.4) and gives the same result as a map with its entries.
func TestScanWithTable(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	put(t, root, "src/a.go", "a")
	put(t, root, "src/b.go", "b")
	put(t, root, "src/sub/c.go", "c")
	put(t, root, "README.md", "r")
	scope := scopeFor(t, root)
	first, err := Scan(root, scope, ".", NewTable())
	if err != nil {
		t.Fatal(err)
	}
	wantChanges(t, first,
		"created README.md", "created src/a.go", "created src/b.go", "created src/sub/c.go")
	tab := NewTable()
	for p, st := range first.State {
		set(t, tab, p, Entry{Stat: st, State: PathClean, Version: 1})
	}
	if res, err := Scan(root, scope, ".", tab); err != nil {
		t.Fatal(err)
	} else {
		wantChanges(t, res)
	}

	put(t, root, "src/a.go", "a changed")
	if err := os.Remove(filepath.Join(root, "src/sub/c.go")); err != nil {
		t.Fatal(err)
	}
	put(t, root, "src/new.go", "n")
	for _, dir := range []string{".", "src", "src/sub"} {
		viaTable, err := Scan(root, scope, dir, tab)
		if err != nil {
			t.Fatal(err)
		}
		viaMap := scanOK(t, root, scope, dir, maps.Collect(tab.SubtreeStats(".")))
		if got, want := changeList(viaTable), changeList(viaMap); !slices.Equal(got, want) {
			t.Errorf("Scan(%q) with the table: %q, with a map: %q", dir, got, want)
		}
		if !maps.Equal(viaTable.State, viaMap.State) {
			t.Errorf("Scan(%q) state with the table differs from the map's", dir)
		}
	}
	res, _ := Scan(root, scope, ".", tab)
	wantChanges(t, res, "modified src/a.go", "created src/new.go", "deleted src/sub/c.go")
}

// BenchmarkTableLookup looks up paths of a table of 100k paths.
func BenchmarkTableLookup(b *testing.B) {
	const n = 100_000
	tab := NewTable()
	paths := make([]string, n)
	for i := range n {
		paths[i] = synthPath(i)
		set(b, tab, paths[i], entryFor(i))
	}
	i := 0
	for b.Loop() {
		if _, ok := tab.Lookup(paths[i]); !ok {
			b.Fatalf("Lookup(%q) found nothing", paths[i])
		}
		i = (i + 7919) % n
	}
}

// BenchmarkTableUpsert updates the entries of a table of 100k paths, as
// watcher events and commits do.
func BenchmarkTableUpsert(b *testing.B) {
	const n = 100_000
	tab := NewTable()
	paths := make([]string, n)
	for i := range n {
		paths[i] = synthPath(i)
		set(b, tab, paths[i], entryFor(i))
	}
	i := 0
	for b.Loop() {
		d := int64(i)
		if err := tab.Upsert(paths[i], func(e *Entry) { e.State = PathDirty; e.Deadline = d }); err != nil {
			b.Fatal(err)
		}
		i = (i + 7919) % n
	}
}

// BenchmarkTableInsert builds a table of 100k paths from empty.
func BenchmarkTableInsert(b *testing.B) {
	const n = 100_000
	paths := make([]string, n)
	for i := range n {
		paths[i] = synthPath(i)
	}
	for b.Loop() {
		tab := NewTable()
		for i, p := range paths {
			set(b, tab, p, entryFor(i))
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/path")
}

// TestTableNilKnown is issue #56 item 3: a nil *Table passed as Known is
// the empty state, as a nil Known is, and does not panic.
func TestTableNilKnown(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	put(t, root, "a.txt", "a")
	var tab *Table
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Scan with a nil *Table panicked: %v", r)
		}
	}()
	res, err := Scan(root, scopeFor(t, root), ".", tab)
	if err != nil {
		t.Fatal(err)
	}
	wantChanges(t, res, "created a.txt")
}

// nodesInUse returns the number of nodes in use, the root included.
func (t *Table) nodesInUse() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.indexed + 1
}
