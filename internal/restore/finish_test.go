package restore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// finishByScan is the rule of finish written the plain way: every delete
// against every path left as it is.
func finishByScan(p Plan, unselected ...string) Plan {
	refused := slices.Clone(p.NotRestorable)
	for _, rel := range unselected {
		refused = append(refused, Entry{Path: rel})
	}
	p.Items = slices.DeleteFunc(p.Items, func(it Item) bool {
		swap := it.Target == nil && slices.ContainsFunc(refused, func(e Entry) bool {
			return e.Path != it.Path && (under(e.Path, it.Path) || under(it.Path, e.Path))
		})
		if swap {
			p.NotRestorable = append(p.NotRestorable, Entry{it.Path, FileFolderSwap})
			p.Uncovered = slices.DeleteFunc(p.Uncovered, func(e Entry) bool { return e.Path == it.Path })
		}
		return swap
	})
	slices.SortFunc(p.NotRestorable, func(x, y Entry) int { return strings.Compare(x.Path, y.Path) })
	for _, it := range p.Items {
		if it.Target == nil {
			p.Deletes++
			continue
		}
		p.Files++
		p.Bytes += it.Target.Size
	}
	return p
}

func clonePlan(p Plan) Plan {
	p.Items = slices.Clone(p.Items)
	p.Uncovered = slices.Clone(p.Uncovered)
	p.NotRestorable = slices.Clone(p.NotRestorable)
	return p
}

func TestFinishSwapsMatchScan(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	// Names that share prefixes and sort around "/".
	names := []string{"a", "b", "a.b", "a-", "a0", "ab"}
	randPath := func() string {
		segs := make([]string, 1+r.IntN(4))
		for i := range segs {
			segs[i] = names[r.IntN(len(names))]
		}
		return strings.Join(segs, "/")
	}
	swaps := 0
	for round := range 5000 {
		var p Plan
		for range r.IntN(12) {
			it := Item{Path: randPath()}
			if r.IntN(3) == 0 {
				it.Target = &Version{Size: int64(r.IntN(100))}
			}
			p.Items = append(p.Items, it)
			if r.IntN(2) == 0 {
				p.Uncovered = append(p.Uncovered, Entry{it.Path, OverSize})
			}
		}
		for range r.IntN(5) {
			p.NotRestorable = append(p.NotRestorable, Entry{randPath(), Corrupt})
		}
		var unselected []string
		for range r.IntN(4) {
			unselected = append(unselected, randPath())
		}
		if r.IntN(100) == 0 {
			unselected = append(unselected, []string{"", "."}[r.IntN(2)])
		}
		want := finishByScan(clonePlan(p), unselected...)
		b := &builder{plan: clonePlan(p)}
		got := b.finish(unselected...)
		if !slices.Equal(got.Items, want.Items) || !slices.Equal(got.NotRestorable, want.NotRestorable) ||
			!slices.Equal(got.Uncovered, want.Uncovered) || got.Files != want.Files ||
			got.Deletes != want.Deletes || got.Bytes != want.Bytes {
			t.Fatalf("round %d: plan %+v, unselected %q:\ngot  %+v\nwant %+v", round, p, unselected, got, want)
		}
		swaps += len(p.Items) - len(got.Items)
	}
	if swaps == 0 {
		t.Fatal("no round had a swap")
	}
}

// BenchmarkFinishSwaps is a large undo: 20k deletes and 5k refused paths,
// one delete in 100 under a refused path.
func BenchmarkFinishSwaps(b *testing.B) {
	var p Plan
	for i := range 20000 {
		rel := fmt.Sprintf("src/d%d/f%d", i%200, i)
		p.Items = append(p.Items, Item{Path: rel})
		if i%10 == 0 {
			p.Uncovered = append(p.Uncovered, Entry{rel, OverSize})
		}
	}
	for i := range 5000 {
		rel := fmt.Sprintf("other/d%d/f%d", i%200, i)
		if i%25 == 0 {
			rel = fmt.Sprintf("src/d%d/f%d/x", i*4%200, i*4)
		}
		p.NotRestorable = append(p.NotRestorable, Entry{rel, Corrupt})
	}
	for b.Loop() {
		bl := &builder{plan: clonePlan(p)}
		bl.finish()
	}
}
